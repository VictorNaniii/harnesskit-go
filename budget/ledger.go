package budget

import (
	"errors"
	"fmt"
	"sync"

	"github.com/VictorNaniii/harnesskit-go/model"
)

// Status represents the budget threshold state of a Ledger.
type Status uint8

const (
	StatusOK Status = iota
	StatusSoftLimit
	StatusHardLimit
)

func (s Status) String() string {
	switch s {
	case StatusOK:
		return "ok"
	case StatusSoftLimit:
		return "soft_limit"
	case StatusHardLimit:
		return "hard_limit"
	default:
		return "unknown"
	}
}

// Envelope configures soft warnings and hard caps across USD and call/token counts.
type Envelope struct {
	SoftLimitUSD    float64
	HardLimitUSD    float64
	MaxInputTokens  int
	MaxOutputTokens int
	MaxCalls        int
}

// BudgetError is returned by Record when a hard envelope limit is reached.
type BudgetError struct {
	Status   Status
	SpentUSD float64
	LimitUSD float64
	Reason   string
}

func (e *BudgetError) Error() string {
	if e == nil {
		return "budget: exceeded"
	}
	return fmt.Sprintf("budget: %s (spent=$%.5f limit=$%.5f)", e.Reason, e.SpentUSD, e.LimitUSD)
}

// IsExceeded reports whether err wraps a *BudgetError.
func IsExceeded(err error) bool {
	_, ok := errors.AsType[*BudgetError](err)
	return ok
}

// ChildSnapshot holds rolled-up usage and cost recorded via a named child Ledger.
type ChildSnapshot struct {
	Name  string
	Calls int
	Usage model.Usage
	Cost  CostBreakdown
}

// Snapshot is an immutable point-in-time view of a Ledger.
type Snapshot struct {
	Calls        int
	Usage        model.Usage
	Cost         CostBreakdown
	CacheHitRate float64
	Status       Status
	Children     []ChildSnapshot
}

type childAcc struct {
	name  string
	calls int
	usage model.Usage
	cost  CostBreakdown
}

// Ledger tracks concurrent token usage, USD cost, and limit status across a
// run and optional child worker Ledgers.
//
// Lock ordering is strictly child -> parent so parent snapshots never lock
// child Ledgers.
type Ledger struct {
	mu         sync.Mutex
	env        Envelope
	calls      int
	usage      model.Usage
	cost       CostBreakdown
	parent     *Ledger
	childName  string
	childOrder []string
	childMap   map[string]*childAcc
}

// NewLedger constructs a root Ledger enforcing env.
func NewLedger(env Envelope) *Ledger {
	return &Ledger{
		env:      env,
		childMap: make(map[string]*childAcc),
	}
}

// Child creates a named child Ledger that rolls all recorded calls and usage
// up into l without double-counting.
func (l *Ledger) Child(name string) *Ledger {
	if l == nil {
		return NewLedger(Envelope{})
	}
	l.mu.Lock()
	if _, ok := l.childMap[name]; !ok {
		l.childOrder = append(l.childOrder, name)
		l.childMap[name] = &childAcc{name: name}
	}
	l.mu.Unlock()

	return &Ledger{
		parent:    l,
		childName: name,
		childMap:  make(map[string]*childAcc),
	}
}

// Record adds u billed at schedule s, returns the resulting Status, and returns
// a *BudgetError when a hard limit is reached or exceeded.
func (l *Ledger) Record(u model.Usage, s PriceSchedule) (Status, error) {
	bd := EstimateCost(u, s)

	l.mu.Lock()
	l.calls++
	l.usage.Add(u)
	l.cost.Add(bd)
	localStatus, localErr := l.evalLocked()
	parent := l.parent
	childName := l.childName
	l.mu.Unlock()

	if parent != nil {
		pStatus, pErr := parent.recordFromChild(childName, u, bd)
		if pStatus > localStatus {
			localStatus = pStatus
		}
		if pErr != nil && localErr == nil {
			localErr = pErr
		}
	}
	return localStatus, localErr
}

func (l *Ledger) recordFromChild(childName string, u model.Usage, bd CostBreakdown) (Status, error) {
	l.mu.Lock()
	l.calls++
	l.usage.Add(u)
	l.cost.Add(bd)
	ca, ok := l.childMap[childName]
	if !ok {
		l.childOrder = append(l.childOrder, childName)
		ca = &childAcc{name: childName}
		l.childMap[childName] = ca
	}
	ca.calls++
	ca.usage.Add(u)
	ca.cost.Add(bd)
	st, err := l.evalLocked()
	parent := l.parent
	selfName := l.childName
	l.mu.Unlock()

	if parent != nil {
		pStatus, pErr := parent.recordFromChild(selfName, u, bd)
		if pStatus > st {
			st = pStatus
		}
		if pErr != nil && err == nil {
			err = pErr
		}
	}
	return st, err
}

// Check returns the current limit status without recording new usage.
func (l *Ledger) Check() Status {
	l.mu.Lock()
	st, _ := l.evalLocked()
	parent := l.parent
	l.mu.Unlock()

	if parent != nil {
		if ps := parent.Check(); ps > st {
			st = ps
		}
	}
	return st
}

// Snapshot returns a consistent point-in-time summary including rolled-up
// child sub-ledgers.
func (l *Ledger) Snapshot() Snapshot {
	l.mu.Lock()
	defer l.mu.Unlock()

	st, _ := l.evalLocked()
	totalIn := l.usage.TotalInputTokens()
	var hitRate float64
	if totalIn > 0 {
		hitRate = float64(l.usage.CacheReadTokens) / float64(totalIn)
	}

	var children []ChildSnapshot
	if len(l.childOrder) > 0 {
		children = make([]ChildSnapshot, 0, len(l.childOrder))
		for _, name := range l.childOrder {
			ca := l.childMap[name]
			children = append(children, ChildSnapshot{
				Name:  ca.name,
				Calls: ca.calls,
				Usage: ca.usage,
				Cost:  ca.cost,
			})
		}
	}

	return Snapshot{
		Calls:        l.calls,
		Usage:        l.usage,
		Cost:         l.cost,
		CacheHitRate: hitRate,
		Status:       st,
		Children:     children,
	}
}

func (l *Ledger) evalLocked() (Status, error) {
	if l.env.HardLimitUSD > 0 && l.cost.TotalUSD >= l.env.HardLimitUSD {
		return StatusHardLimit, &BudgetError{
			Status:   StatusHardLimit,
			SpentUSD: l.cost.TotalUSD,
			LimitUSD: l.env.HardLimitUSD,
			Reason:   "hard USD limit exceeded",
		}
	}
	if l.env.MaxCalls > 0 && l.calls >= l.env.MaxCalls {
		return StatusHardLimit, &BudgetError{
			Status:   StatusHardLimit,
			SpentUSD: l.cost.TotalUSD,
			Reason:   fmt.Sprintf("max calls (%d) reached", l.env.MaxCalls),
		}
	}
	if l.env.MaxInputTokens > 0 && l.usage.TotalInputTokens() >= l.env.MaxInputTokens {
		return StatusHardLimit, &BudgetError{
			Status:   StatusHardLimit,
			SpentUSD: l.cost.TotalUSD,
			Reason:   fmt.Sprintf("max input tokens (%d) reached", l.env.MaxInputTokens),
		}
	}
	if l.env.MaxOutputTokens > 0 && (l.usage.OutputTokens+l.usage.ReasoningTokens) >= l.env.MaxOutputTokens {
		return StatusHardLimit, &BudgetError{
			Status:   StatusHardLimit,
			SpentUSD: l.cost.TotalUSD,
			Reason:   fmt.Sprintf("max output tokens (%d) reached", l.env.MaxOutputTokens),
		}
	}
	if l.env.SoftLimitUSD > 0 && l.cost.TotalUSD >= l.env.SoftLimitUSD {
		return StatusSoftLimit, nil
	}
	return StatusOK, nil
}
