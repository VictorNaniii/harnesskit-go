package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/prompt"
	"github.com/VictorNaniii/harnesskit-go/session"
	"github.com/VictorNaniii/harnesskit-go/tool"
	"github.com/VictorNaniii/harnesskit-go/toolexec"
	"iter"
)

const maxPooledRunnerBufCap = 64 << 10

var runnerBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4<<10))
	},
}

func getRunnerBuf() *bytes.Buffer {
	b := runnerBufPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

func putRunnerBuf(b *bytes.Buffer) {
	if b == nil || b.Cap() > maxPooledRunnerBufCap {
		return
	}
	b.Reset()
	runnerBufPool.Put(b)
}

var errStreamConsumerStopped = errors.New("harness: stream consumer stopped")

// Config configures a Runner. Zero fields select sensible defaults.
type Config struct {
	Model        string
	Dialect      tool.Dialect
	Manifest     *tool.Manifest
	System       []model.SystemPart
	StaticPrefix []model.Message
	Tree         *session.Tree
	Artifacts    session.ArtifactStore
	Compiler     *prompt.Compiler
	Scheduler    *toolexec.Scheduler
	Ledger       *budget.Ledger
	Pricing      budget.PriceSchedule
	LoopDetector *toolexec.LoopDetector
	Hooks        Hooks
	Observer     Observer
	MaxTurns     int
	Branch       string
	ScopeID      string
	IsSubagent   bool
	Temperature  *float64
	MaxTokens    *int
	AllowRepeat  map[string]bool
	CachePolicy  map[string]toolexec.CachePolicy
	Freshness    map[string]toolexec.FreshnessFn
}

// RunInput specifies one harness turn sequence invocation.
type RunInput struct {
	Prompt       string
	Branch       string
	VolatileTail []model.Message
}

// RunResult summarizes a completed harness execution.
type RunResult struct {
	FinalText    string
	Turns        int
	LLMCalls     int
	Usage        model.Usage
	CostUSD      float64
	BudgetStatus budget.Status
	LoopBroken   bool
	PrefixHashes [4][32]byte
	StopReason   model.StopReason
}

// Runner orchestrates multi-turn model + tool execution over a session Tree.
type Runner struct {
	provider model.Provider
	cfg      Config
}

// New constructs a Runner backed by provider p and cfg.
func New(p model.Provider, cfg Config) *Runner {
	if cfg.Tree == nil {
		cfg.Tree = session.NewTree("main", "")
	}
	if cfg.Artifacts == nil {
		cfg.Artifacts = session.NewMemArtifactStore()
	}
	if cfg.Compiler == nil {
		cfg.Compiler = prompt.NewCompiler(prompt.Config{
			Policy:         prompt.PolicyIngestOffloadWatermarkMasking,
			TargetProvider: model.ProviderAnthropic,
			TargetModel:    cfg.Model,
		}, cfg.Artifacts, prompt.NewTokenEstimator())
	}
	if cfg.Scheduler == nil {
		cfg.Scheduler = &toolexec.Scheduler{MaxConcurrency: 4}
	}
	if cfg.Ledger == nil {
		cfg.Ledger = budget.NewLedger(budget.Envelope{})
	}
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = 16
	}
	if cfg.Branch == "" {
		cfg.Branch = "main"
	}
	return &Runner{
		provider: p,
		cfg:      cfg,
	}
}

// Run executes in until completion, budget limit, or error, draining Stream.
func (r *Runner) Run(ctx context.Context, in RunInput) (*RunResult, error) {
	var final *RunResult
	for ev, err := range r.Stream(ctx, in) {
		if err != nil {
			return final, err
		}
		if ev.Kind == EventDone && ev.Result != nil {
			final = ev.Result
		}
	}
	if final == nil {
		final = &RunResult{}
	}
	return final, nil
}

// Stream runs the harness loop lazily as an iter.Seq2[Event, error]. Early loop
// break terminates upstream provider iteration and closes stream resources.
func (r *Runner) Stream(ctx context.Context, in RunInput) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		if r.provider == nil {
			yield(Event{}, errors.New("harness: nil model provider"))
			return
		}
		branch := in.Branch
		if branch == "" {
			branch = r.cfg.Branch
		}

		emit := func(ev Event) bool {
			if r.cfg.Observer != nil {
				r.cfg.Observer.OnEvent(ctx, ev)
			}
			return yield(ev, nil)
		}

		if in.Prompt != "" {
			userGroupID := fmt.Sprintf("u_%s_%d", branch, len(r.cfg.Tree.Groups(branch))+1)
			if _, err := r.cfg.Tree.AppendGroup(ctx, branch, session.TurnGroup{
				ID: userGroupID,
				Messages: []model.Message{{
					Role:  model.RoleUser,
					Parts: []model.Part{{Kind: model.PartText, Text: in.Prompt}},
				}},
			}); err != nil {
				yield(Event{}, err)
				return
			}
			if r.cfg.Scheduler.Cache != nil && !r.cfg.IsSubagent {
				r.cfg.Scheduler.Cache.NewHumanTurn()
			}
		}

		staticPrefix := buildStaticPrefix(r.cfg.System, r.cfg.StaticPrefix)
		var (
			result       RunResult
			softNotified bool
		)

		for turn := 1; turn <= r.cfg.MaxTurns; turn++ {
			result.Turns = turn
			if r.cfg.Ledger.Check() == budget.StatusHardLimit {
				snap := r.cfg.Ledger.Snapshot()
				result.BudgetStatus = snap.Status
				result.CostUSD = snap.Cost.TotalUSD
				yield(Event{}, &budget.BudgetError{
					Status:   budget.StatusHardLimit,
					SpentUSD: snap.Cost.TotalUSD,
					Reason:   "hard budget limit already reached",
				})
				return
			}

			if !emit(Event{Kind: EventTurnStart, Turn: turn, Branch: branch}) {
				return
			}

			var volatile []model.Message
			volatile = append(volatile, in.VolatileTail...)
			if r.cfg.Ledger.Check() == budget.StatusSoftLimit {
				if !softNotified {
					softNotified = true
					if !emit(Event{Kind: EventBudgetSoftLimit, Turn: turn, Branch: branch}) {
						return
					}
				}
				volatile = append(volatile, model.Message{
					Role:  model.RoleUser,
					Parts: []model.Part{{Kind: model.PartText, Text: "[budget notice: soft limit reached; finish concisely]"}},
				})
			}

			steers := r.cfg.Tree.PendingSteers(branch)
			for _, st := range steers {
				volatile = append(volatile, model.Message{
					Role:  model.RoleUser,
					Parts: []model.Part{{Kind: model.PartText, Text: "[steer] " + st.Text}},
				})
			}

			compiled, err := r.cfg.Compiler.CompileBranch(ctx, r.cfg.Tree, branch, staticPrefix, volatile)
			if err != nil {
				yield(Event{}, err)
				return
			}
			result.PrefixHashes = compiled.PrefixHashes

			var tools []model.ToolSpec
			if r.cfg.Manifest != nil {
				tools = r.cfg.Manifest.Specs(r.cfg.Dialect)
			}
			req := &model.Request{
				Model:       r.cfg.Model,
				System:      r.cfg.System,
				Messages:    compiled.Messages,
				Tools:       tools,
				Breakpoints: compiled.Breakpoints,
				Temperature: r.cfg.Temperature,
				MaxTokens:   r.cfg.MaxTokens,
			}
			if r.cfg.Hooks.BeforeModel != nil {
				if herr := r.cfg.Hooks.BeforeModel(ctx, req, compiled); herr != nil {
					yield(Event{}, herr)
					return
				}
			}

			resp, err := r.collectModelStream(ctx, req, turn, branch, emit)
			if err != nil {
				if errors.Is(err, errStreamConsumerStopped) {
					return
				}
				yield(Event{}, err)
				return
			}
			result.LLMCalls++
			result.Usage.Add(resp.Usage)
			result.StopReason = resp.StopReason

			if r.cfg.Hooks.AfterModel != nil {
				r.cfg.Hooks.AfterModel(ctx, resp)
			}

			bStatus, bErr := r.cfg.Ledger.Record(resp.Usage, r.cfg.Pricing)
			snap := r.cfg.Ledger.Snapshot()
			result.BudgetStatus = bStatus
			result.CostUSD = snap.Cost.TotalUSD
			if bErr != nil {
				yield(Event{}, bErr)
				return
			}

			if len(resp.ToolCalls) == 0 {
				if _, aerr := r.cfg.Tree.AppendGroup(ctx, branch, session.TurnGroup{
					ID:       fmt.Sprintf("a_%s_%d", branch, turn),
					Messages: []model.Message{resp.Message},
				}); aerr != nil {
					yield(Event{}, aerr)
					return
				}
				for _, st := range steers {
					if aerr := r.cfg.Tree.AckSteer(ctx, branch, st.ID); aerr != nil {
						yield(Event{}, aerr)
						return
					}
				}
				result.FinalText = extractAssistantText(resp.Message)
				if !emit(Event{Kind: EventTurnEnd, Turn: turn, Branch: branch}) {
					return
				}
				resCopy := result
				emit(Event{Kind: EventDone, Turn: turn, Branch: branch, Result: &resCopy})
				return
			}

			specs := make([]toolexec.CallSpec, len(resp.ToolCalls))
			blocked := make([]*toolexec.Result, len(resp.ToolCalls))
			nudged := make([]bool, len(resp.ToolCalls))
			var runIdxs []int
			var toRun []toolexec.CallSpec

			for i, tc := range resp.ToolCalls {
				tcCopy := tc
				if !emit(Event{Kind: EventToolStart, Turn: turn, Branch: branch, ToolCall: &tcCopy}) {
					return
				}

				if r.cfg.Hooks.BeforeTool != nil {
					if reason := r.cfg.Hooks.BeforeTool(ctx, tc, resp); reason != "" {
						r := toolexec.Result{
							CallID: tc.ID,
							Name:   tc.Name,
							Result: tool.Result{Text: reason, IsError: true},
						}
						blocked[i] = &r
						continue
					}
				}

				if r.cfg.LoopDetector != nil {
					var epoch uint64 = 1
					if r.cfg.Scheduler.Cache != nil {
						epoch = r.cfg.Scheduler.Cache.Epoch()
					}
					dec := r.cfg.LoopDetector.Check(tc.Name, tc.Input, epoch, r.cfg.AllowRepeat[tc.Name])
					switch dec {
					case toolexec.DecisionHardBreak:
						result.LoopBroken = true
						msg := "circuit breaker: repeated identical failing call; pivot strategy"
						if !emit(Event{Kind: EventLoopBreak, Turn: turn, Branch: branch, ToolCall: &tcCopy, Message: msg}) {
							return
						}
						r := toolexec.Result{
							CallID: tc.ID,
							Name:   tc.Name,
							Result: tool.Result{Text: msg, IsError: true},
						}
						blocked[i] = &r
						continue
					case toolexec.DecisionSoftNudge:
						nudged[i] = true
						msg := "loop warning: repeated identical arguments on unchanged state"
						if !emit(Event{Kind: EventLoopNudge, Turn: turn, Branch: branch, ToolCall: &tcCopy, Message: msg}) {
							return
						}
					}
				}

				var entry *tool.Entry
				if r.cfg.Manifest != nil {
					entry, _ = r.cfg.Manifest.Get(tc.Name)
				}
				if entry == nil {
					r := toolexec.Result{
						CallID: tc.ID,
						Name:   tc.Name,
						Result: tool.Result{Text: "unknown tool: " + tc.Name, IsError: true},
					}
					blocked[i] = &r
					continue
				}

				specs[i] = toolexec.NewCallSpecFromEntry(
					tc.ID,
					entry,
					tc.Input,
					r.cfg.ScopeID,
					r.cfg.CachePolicy[tc.Name],
					r.cfg.Freshness[tc.Name],
				)
				runIdxs = append(runIdxs, i)
				toRun = append(toRun, specs[i])
			}

			execResults, _ := r.cfg.Scheduler.Execute(ctx, toRun)

			finalResults := make([]toolexec.Result, len(resp.ToolCalls))
			for i := range resp.ToolCalls {
				if blocked[i] != nil {
					finalResults[i] = *blocked[i]
				}
			}
			for pos, origIdx := range runIdxs {
				finalResults[origIdx] = execResults[pos]
				if tool.IsFatal(execResults[pos].Err) {
					yield(Event{}, execResults[pos].Err)
					return
				}
			}

			toolResultParts := make([]model.Part, 0, len(resp.ToolCalls))
			for i, tc := range resp.ToolCalls {
				tr := finalResults[i]
				if r.cfg.Hooks.AfterTool != nil {
					r.cfg.Hooks.AfterTool(ctx, tc, tr, resp)
				}
				if r.cfg.Hooks.PostMutateCheck != nil && !tr.Result.IsError {
					if extra := r.cfg.Hooks.PostMutateCheck(ctx, tc, tr); extra != "" {
						if tr.Result.Text != "" {
							tr.Result.Text += "\n" + extra
						} else {
							tr.Result.Text = extra
						}
					}
				}
				if nudged[i] {
					tr.Result.Text += "\n[loop warning: identical action repeated on unchanged state; inspect failure before retrying]"
				}

				if r.cfg.LoopDetector != nil && blocked[i] == nil {
					var epoch uint64 = 1
					if r.cfg.Scheduler.Cache != nil {
						epoch = r.cfg.Scheduler.Cache.Epoch()
					}
					if d := r.cfg.LoopDetector.RecordOutcome(tc.Name, tc.Input, epoch, tr.Result.Text, tr.Result.IsError); d == toolexec.DecisionHardBreak {
						result.LoopBroken = true
					}
				}

				trCopy := tr
				if !emit(Event{Kind: EventToolResult, Turn: turn, Branch: branch, ToolCall: &tc, ToolResult: &trCopy}) {
					return
				}

				toolResultParts = append(toolResultParts, model.Part{
					Kind:       model.PartToolResult,
					ToolCallID: tc.ID,
					ToolName:   tc.Name,
					Text:       tr.Result.Text,
					IsError:    tr.Result.IsError,
				})
			}

			if _, aerr := r.cfg.Tree.AppendGroup(ctx, branch, session.TurnGroup{
				ID: fmt.Sprintf("tg_%s_%d", branch, turn),
				Messages: []model.Message{
					resp.Message,
					{Role: model.RoleUser, Parts: toolResultParts},
				},
			}); aerr != nil {
				yield(Event{}, aerr)
				return
			}
			for _, st := range steers {
				if aerr := r.cfg.Tree.AckSteer(ctx, branch, st.ID); aerr != nil {
					yield(Event{}, aerr)
					return
				}
			}

			if !emit(Event{Kind: EventTurnEnd, Turn: turn, Branch: branch}) {
				return
			}
		}

		resCopy := result
		emit(Event{Kind: EventDone, Turn: result.Turns, Branch: branch, Result: &resCopy})
	}
}

type activeCall struct {
	id   string
	name string
	buf  *bytes.Buffer
	done bool
	raw  json.RawMessage
}

func (r *Runner) collectModelStream(
	ctx context.Context,
	req *model.Request,
	turn int,
	branch string,
	emit func(Event) bool,
) (*model.Response, error) {
	textBuf := getRunnerBuf()
	defer putRunnerBuf(textBuf)

	thinkBuf := getRunnerBuf()
	defer putRunnerBuf(thinkBuf)

	var (
		hasThinking bool
		thinkMeta   model.ThinkingPart
		calls       []*activeCall
		callMap     = make(map[string]int)
		usage       model.Usage
		stopReason  model.StopReason
	)
	defer func() {
		for _, tc := range calls {
			putRunnerBuf(tc.buf)
		}
	}()

	ensureCall := func(id, name string) *activeCall {
		if id != "" {
			if idx, ok := callMap[id]; ok {
				if name != "" && calls[idx].name == "" {
					calls[idx].name = name
				}
				return calls[idx]
			}
		}
		if id == "" && len(calls) > 0 && !calls[len(calls)-1].done {
			return calls[len(calls)-1]
		}
		tc := &activeCall{
			id:   id,
			name: name,
			buf:  getRunnerBuf(),
		}
		if id != "" {
			callMap[id] = len(calls)
		}
		calls = append(calls, tc)
		return tc
	}

	for mev, err := range r.provider.Stream(ctx, req) {
		if err != nil {
			return nil, err
		}
		mevCopy := mev
		if !emit(Event{Kind: EventModelEvent, Turn: turn, Branch: branch, Model: &mevCopy}) {
			return nil, errStreamConsumerStopped
		}

		switch mev.Kind {
		case model.EventTextDelta:
			textBuf.WriteString(mev.Text)
		case model.EventThinkingDelta:
			hasThinking = true
			if mev.Thinking != nil {
				if mev.Thinking.Provider != "" {
					thinkMeta.Provider = mev.Thinking.Provider
				}
				if mev.Thinking.Model != "" {
					thinkMeta.Model = mev.Thinking.Model
				}
				if mev.Thinking.Signature != "" {
					thinkMeta.Signature = mev.Thinking.Signature
				}
				if mev.Thinking.Text != "" {
					thinkBuf.WriteString(mev.Thinking.Text)
				}
			}
			if mev.Text != "" {
				thinkBuf.WriteString(mev.Text)
			}
		case model.EventToolCallStart:
			ensureCall(mev.ToolCallID, mev.ToolName)
		case model.EventToolCallDelta:
			tc := ensureCall(mev.ToolCallID, mev.ToolName)
			tc.buf.WriteString(mev.ArgsDelta)
		case model.EventToolCallDone:
			if mev.ToolCall != nil {
				tc := ensureCall(mev.ToolCall.ID, mev.ToolCall.Name)
				tc.done = true
				if len(mev.ToolCall.Input) > 0 {
					tc.raw = bytes.Clone(mev.ToolCall.Input)
				}
			} else {
				tc := ensureCall(mev.ToolCallID, mev.ToolName)
				tc.done = true
			}
		case model.EventUsage:
			if mev.Usage != nil {
				usage.Add(*mev.Usage)
			}
		case model.EventDone:
			if mev.Usage != nil {
				usage.Add(*mev.Usage)
			}
			if mev.StopReason != "" {
				stopReason = mev.StopReason
			}
		}
	}

	var parts []model.Part
	if hasThinking {
		tp := thinkMeta
		tp.Text = thinkBuf.String()
		parts = append(parts, model.Part{Kind: model.PartThinking, Thinking: &tp})
	}
	if textBuf.Len() > 0 {
		parts = append(parts, model.Part{Kind: model.PartText, Text: textBuf.String()})
	}

	outCalls := make([]model.ToolCall, 0, len(calls))
	for _, tc := range calls {
		input := tc.raw
		if len(input) == 0 && tc.buf.Len() > 0 {
			input = bytes.Clone(tc.buf.Bytes())
		}
		if len(input) == 0 {
			input = json.RawMessage(`{}`)
		}
		c := model.ToolCall{ID: tc.id, Name: tc.name, Input: input}
		outCalls = append(outCalls, c)
		parts = append(parts, model.Part{
			Kind:       model.PartToolUse,
			ToolCallID: c.ID,
			ToolName:   c.Name,
			ToolInput:  c.Input,
		})
	}

	if stopReason == "" {
		if len(outCalls) > 0 {
			stopReason = model.StopToolUse
		} else {
			stopReason = model.StopEndTurn
		}
	}

	return &model.Response{
		Message:    model.Message{Role: model.RoleAssistant, Parts: parts},
		ToolCalls:  outCalls,
		Usage:      usage,
		StopReason: stopReason,
	}, nil
}

func buildStaticPrefix(sys []model.SystemPart, extra []model.Message) []model.Message {
	var out []model.Message
	if len(sys) > 0 {
		parts := make([]model.Part, len(sys))
		for i, sp := range sys {
			parts[i] = model.Part{Kind: model.PartText, Text: sp.Text}
		}
		out = append(out, model.Message{Role: model.RoleSystem, Parts: parts})
	}
	out = append(out, extra...)
	return out
}

func extractAssistantText(m model.Message) string {
	var buf bytes.Buffer
	for _, p := range m.Parts {
		if p.Kind == model.PartText {
			buf.WriteString(p.Text)
		}
	}
	return buf.String()
}
