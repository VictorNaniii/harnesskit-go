package apps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/VictorNaniii/harnesskit-go/prototypes/prompt"
	"github.com/VictorNaniii/harnesskit-go/prototypes/toolexec"
	"github.com/VictorNaniii/harnesskit-go/prototypes/typedtool"
)

// ScriptedCall represents one tool invocation emitted by a ScriptedProvider.
type ScriptedCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ScriptedStep is one scripted LLM response given an observed compiled request.
type ScriptedStep struct {
	ThinkingText      string
	ThinkingSignature string
	Text              string
	ToolCalls         []ScriptedCall
	OutputTokens      int
}

// ScriptedProvider deterministically yields scripted responses and captures
// every compiled request for assertions.
type ScriptedProvider struct {
	mu       sync.Mutex
	Provider prompt.ProviderID
	Model    string
	Steps    []ScriptedStep
	idx      int
	Seen     []*prompt.CompiledRequest
}

func (p *ScriptedProvider) Next(_ context.Context, req *prompt.CompiledRequest) (ScriptedStep, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Seen = append(p.Seen, req)
	if p.idx >= len(p.Steps) {
		return ScriptedStep{Text: "done", OutputTokens: 16}, nil
	}
	step := p.Steps[p.idx]
	p.idx++
	if step.OutputTokens <= 0 {
		step.OutputTokens = 120
	}
	return step, nil
}

// SessionNode is one immutable append-only node in a branchable session tree.
type SessionNode struct {
	ID       string
	ParentID string
	Phase    string
	Group    prompt.TurnGroup
}

// BranchSession stores an append-only tree of TurnGroups supporting side-chat
// forks and durable pending steers.
type BranchSession struct {
	mu          sync.RWMutex
	nodes       map[string]SessionNode
	heads       map[string]string // branchID -> head node ID
	phase       map[string]string
	manifests   map[string]prompt.MaskManifest
	steers      map[string][]string
	seq         int
	humanEpochs uint64
}

func NewBranchSession(mainBranch, initialPhase string) *BranchSession {
	return &BranchSession{
		nodes:       make(map[string]SessionNode),
		heads:       map[string]string{mainBranch: ""},
		phase:       map[string]string{mainBranch: initialPhase},
		manifests:   make(map[string]prompt.MaskManifest),
		steers:      make(map[string][]string),
		humanEpochs: 1,
	}
}

func (s *BranchSession) AppendGroup(branch string, g prompt.TurnGroup) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	id := fmt.Sprintf("n_%04d", s.seq)
	parent := s.heads[branch]
	ph := s.phase[branch]
	s.nodes[id] = SessionNode{ID: id, ParentID: parent, Phase: ph, Group: g}
	s.heads[branch] = id
	return id
}

// Fork creates an independent child branch anchored at ancestorID without
// mutating the parent branch.
func (s *BranchSession) Fork(newBranch, ancestorID, phase string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heads[newBranch] = ancestorID
	if phase != "" {
		s.phase[newBranch] = phase
	} else if n, ok := s.nodes[ancestorID]; ok {
		s.phase[newBranch] = n.Phase
	}
}

func (s *BranchSession) Head(branch string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.heads[branch]
}

func (s *BranchSession) SetPhase(branch, phase string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.phase[branch] = phase
}

func (s *BranchSession) Phase(branch string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.phase[branch]
}

func (s *BranchSession) PushSteer(branch, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steers[branch] = append(s.steers[branch], msg)
}

func (s *BranchSession) DrainSteers(branch string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.steers[branch]
	s.steers[branch] = nil
	return out
}

func (s *BranchSession) Groups(branch string) []prompt.TurnGroup {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var rev []prompt.TurnGroup
	cur := s.heads[branch]
	for cur != "" {
		n, ok := s.nodes[cur]
		if !ok {
			break
		}
		rev = append(rev, n.Group)
		cur = n.ParentID
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// Hooks lets harnesses intercept or enrich tool execution cleanly.
type Hooks struct {
	BeforeTool      func(ctx context.Context, call ScriptedCall, step ScriptedStep) (blockReason string)
	AfterTool       func(ctx context.Context, call ScriptedCall, res toolexec.Result, step ScriptedStep)
	PostMutateCheck func(ctx context.Context, call ScriptedCall, res toolexec.Result) (extraObservation string)
}

// BudgetEnvelope enforces soft warnings and hard USD limits.
type BudgetEnvelope struct {
	SoftLimitUSD float64
	HardLimitUSD float64
}

// MiniConfig configures MiniHarness for an offline validation run.
type MiniConfig struct {
	StaticPrefix   []prompt.Message
	Provider       *ScriptedProvider
	Manifest       *typedtool.Manifest
	Compiler       *prompt.Compiler
	Scheduler      *toolexec.Scheduler
	Oracle         *prompt.CacheOracle
	Session        *BranchSession
	Hooks          Hooks
	LoopDetector   *toolexec.LoopDetector
	Budget         BudgetEnvelope
	MaxTurns       int
	AllowRepeatFor map[string]bool
	CachePolicyFor map[string]toolexec.CachePolicy
	FreshnessFor   map[string]func(context.Context) (string, error)
	ScopeID        string
	IsSubagent     bool // subagents share parent's blackboard without wiping it via NewHumanTurn
}

// RunResult summarizes a completed MiniHarness run.
type RunResult struct {
	FinalText     string
	LLMCalls      int
	Turns         int
	HardBudgetHit bool
	LoopBroken    bool
	LastHashes    [4][32]byte
	Report        prompt.OracleReport
}

// MiniHarness wires prompt compilation, hierarchical DAG execution, hooks,
// loop detection, and budget tracking into a compact reusable Go loop.
type MiniHarness struct {
	cfg MiniConfig
}

func NewMiniHarness(cfg MiniConfig) *MiniHarness {
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = 16
	}
	if cfg.Scheduler == nil {
		cfg.Scheduler = &toolexec.Scheduler{MaxConcurrency: 4}
	}
	return &MiniHarness{cfg: cfg}
}

func (h *MiniHarness) Run(ctx context.Context, branch, userPrompt string) (RunResult, error) {
	var res RunResult
	// Append initial user turn atomically as its own TurnGroup.
	h.cfg.Session.AppendGroup(branch, prompt.TurnGroup{
		ID:       fmt.Sprintf("u_%s_%d", branch, len(h.cfg.Session.Groups(branch))+1),
		Messages: []prompt.Message{{Role: "user", Parts: []prompt.Part{{Kind: prompt.PartText, Text: userPrompt}}}},
	})
	if h.cfg.Scheduler.Cache != nil && !h.cfg.IsSubagent {
		h.cfg.Scheduler.Cache.NewHumanTurn()
	}

	var manifest prompt.MaskManifest
	for turn := 1; turn <= h.cfg.MaxTurns; turn++ {
		res.Turns = turn
		if h.cfg.Budget.HardLimitUSD > 0 && h.cfg.Oracle.Report().TotalCostUSD >= h.cfg.Budget.HardLimitUSD {
			res.HardBudgetHit = true
			break
		}

		var volatile []prompt.Message
		if h.cfg.Budget.SoftLimitUSD > 0 && h.cfg.Oracle.Report().TotalCostUSD >= h.cfg.Budget.SoftLimitUSD {
			volatile = append(volatile, prompt.Message{
				Role:  "user",
				Parts: []prompt.Part{{Kind: prompt.PartText, Text: "[budget notice: soft budget reached; wrap up cleanly]"}},
			})
		}
		if steers := h.cfg.Session.DrainSteers(branch); len(steers) > 0 {
			for _, st := range steers {
				volatile = append(volatile, prompt.Message{
					Role:  "user",
					Parts: []prompt.Part{{Kind: prompt.PartText, Text: "[background steer] " + st}},
				})
			}
		}

		compiled, err := h.cfg.Compiler.Compile(ctx, prompt.CompileInput{
			StaticPrefix:     h.cfg.StaticPrefix,
			TurnGroups:       h.cfg.Session.Groups(branch),
			VolatileTail:     volatile,
			ExistingManifest: manifest,
		})
		if err != nil {
			return res, err
		}
		manifest = compiled.Manifest
		res.LastHashes = compiled.PrefixHashes

		step, err := h.cfg.Provider.Next(ctx, compiled)
		if err != nil {
			return res, err
		}
		res.LLMCalls++
		h.cfg.Oracle.Record(compiled, step.OutputTokens, compiled.CompactedNow)

		if len(step.ToolCalls) == 0 {
			h.cfg.Session.AppendGroup(branch, prompt.TurnGroup{
				ID: fmt.Sprintf("a_%s_%d", branch, turn),
				Messages: []prompt.Message{{
					Role:  "assistant",
					Parts: []prompt.Part{{Kind: prompt.PartText, Text: step.Text}},
				}},
			})
			res.FinalText = step.Text
			break
		}

		// Build assistant ToolUse parts and schedule CallSpecs.
		assistantParts := make([]prompt.Part, 0, len(step.ToolCalls)+1)
		if step.ThinkingSignature != "" || step.ThinkingText != "" {
			assistantParts = append(assistantParts, prompt.Part{
				Kind:              prompt.PartThinking,
				ThinkingProvider:  h.cfg.Provider.Provider,
				ThinkingModel:     h.cfg.Provider.Model,
				ThinkingSignature: step.ThinkingSignature,
				Text:              step.ThinkingText,
			})
		}

		specs := make([]toolexec.CallSpec, len(step.ToolCalls))
		blocked := make([]*toolexec.Result, len(step.ToolCalls))
		var fatalErr error

		for i, tc := range step.ToolCalls {
			assistantParts = append(assistantParts, prompt.Part{
				Kind:       prompt.PartToolUse,
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				ToolInput:  tc.Input,
			})

			if h.cfg.Hooks.BeforeTool != nil {
				if reason := h.cfg.Hooks.BeforeTool(ctx, tc, step); reason != "" {
					r := toolexec.Result{CallID: tc.ID, Name: tc.Name, Text: reason, IsError: true}
					blocked[i] = &r
					continue
				}
			}

			if h.cfg.LoopDetector != nil {
				var epoch uint64 = 1
				if h.cfg.Scheduler.Cache != nil {
					epoch = h.cfg.Scheduler.Cache.Epoch()
				}
				dec := h.cfg.LoopDetector.Check(tc.Name, tc.Input, epoch, h.cfg.AllowRepeatFor[tc.Name])
				if dec == toolexec.DecisionHardBreak {
					res.LoopBroken = true
					r := toolexec.Result{CallID: tc.ID, Name: tc.Name, Text: "circuit breaker: repeated identical failing call; pivot strategy", IsError: true}
					blocked[i] = &r
					continue
				}
			}

			entry, ok := h.cfg.Manifest.Get(tc.Name)
			if !ok {
				r := toolexec.Result{CallID: tc.ID, Name: tc.Name, Text: "unknown tool: " + tc.Name, IsError: true}
				blocked[i] = &r
				continue
			}

			reads, writes := entry.Keys(tc.Input)
			callCopy := tc
			specs[i] = toolexec.CallSpec{
				ID:          tc.ID,
				Name:        tc.Name,
				Input:       tc.Input,
				Reads:       reads,
				Writes:      writes,
				ScopeID:     h.cfg.ScopeID,
				CachePolicy: h.cfg.CachePolicyFor[tc.Name],
				FreshnessFn: h.cfg.FreshnessFor[tc.Name],
				Run: func(ctx context.Context) (toolexec.Result, error) {
					tr, err := entry.Execute(ctx, callCopy.Input)
					if err != nil {
						return toolexec.Result{Text: tr.Text, IsError: true}, err
					}
					return toolexec.Result{Text: tr.Text, IsError: tr.IsError}, nil
				},
			}
		}

		// Execute non-blocked specs via hierarchical hazard DAG.
		var toRun []toolexec.CallSpec
		var runMap []int
		for i := range step.ToolCalls {
			if blocked[i] == nil {
				runMap = append(runMap, i)
				toRun = append(toRun, specs[i])
			}
		}
		execResults, _ := h.cfg.Scheduler.Execute(ctx, toRun)

		finalResults := make([]toolexec.Result, len(step.ToolCalls))
		for i := range step.ToolCalls {
			if blocked[i] != nil {
				finalResults[i] = *blocked[i]
			}
		}
		for pos, origIdx := range runMap {
			finalResults[origIdx] = execResults[pos]
			if typedtool.IsFatal(execResults[pos].Err) {
				fatalErr = execResults[pos].Err
			}
		}
		if fatalErr != nil {
			return res, fatalErr
		}

		// Collect tool result parts + hooks + FSM forced-move auto-checks.
		toolResultParts := make([]prompt.Part, 0, len(step.ToolCalls))
		for i, tc := range step.ToolCalls {
			r := finalResults[i]
			if h.cfg.Hooks.AfterTool != nil {
				h.cfg.Hooks.AfterTool(ctx, tc, r, step)
			}
			text := r.Text
			if h.cfg.Hooks.PostMutateCheck != nil && !r.IsError {
				if extra := h.cfg.Hooks.PostMutateCheck(ctx, tc, r); extra != "" {
					text += "\n" + extra
				}
			}
			if h.cfg.LoopDetector != nil && blocked[i] == nil {
				var epoch uint64 = 1
				if h.cfg.Scheduler.Cache != nil {
					epoch = h.cfg.Scheduler.Cache.Epoch()
				}
				if d := h.cfg.LoopDetector.RecordOutcome(tc.Name, tc.Input, epoch, text, r.IsError); d == toolexec.DecisionHardBreak {
					res.LoopBroken = true
				}
			}
			toolResultParts = append(toolResultParts, prompt.Part{
				Kind:       prompt.PartToolResult,
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				Text:       text,
				IsError:    r.IsError,
			})
		}

		h.cfg.Session.AppendGroup(branch, prompt.TurnGroup{
			ID: fmt.Sprintf("tg_%s_%d", branch, turn),
			Messages: []prompt.Message{
				{Role: "assistant", Parts: assistantParts},
				{Role: "user", Parts: toolResultParts},
			},
		})
	}
	res.Report = h.cfg.Oracle.Report()
	if res.Report.TotalCostUSD == 0 {
		res.Report = h.cfg.Oracle.Report()
	}
	return res, errors.New("harness exited without error check")
}

// RunClean wraps Run returning nil on normal completion.
func (h *MiniHarness) RunClean(ctx context.Context, branch, userPrompt string) (RunResult, error) {
	res, err := h.Run(ctx, branch, userPrompt)
	if err != nil && err.Error() == "harness exited without error check" {
		return res, nil
	}
	return res, err
}

// WorkerPool bounds concurrent background jobs and pushes steers back to session.
type WorkerPool struct {
	sem chan struct{}
	wg  sync.WaitGroup
	max atomic.Int32
	cur atomic.Int32
}

func NewWorkerPool(maxConcurrent int) *WorkerPool {
	return &WorkerPool{sem: make(chan struct{}, max(1, maxConcurrent))}
}

func (w *WorkerPool) Submit(ctx context.Context, sess *BranchSession, branch string, fn func(context.Context) string) {
	w.wg.Go(func() {
		select {
		case w.sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-w.sem }()
		c := w.cur.Add(1)
		for {
			prev := w.max.Load()
			if c <= prev || w.max.CompareAndSwap(prev, c) {
				break
			}
		}
		defer w.cur.Add(-1)
		if msg := fn(ctx); msg != "" {
			sess.PushSteer(branch, msg)
		}
	})
}

func (w *WorkerPool) Wait() int {
	w.wg.Wait()
	return int(w.max.Load())
}
