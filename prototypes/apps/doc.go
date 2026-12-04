// Package apps implements three offline validation harnesses built atop
// HarnessKit's prototype toolkits (sse, typedtool, prompt, toolexec):
//
//  1. Educational Tutor Harness (LearnHarness-inspired phases, side-chat forks, NarrationGuard, bounded workers)
//  2. Parallel Research Harness (4 concurrent subagents, shared KV prefix, EpochCache blackboard, budget cap)
//  3. Coding Harness (os.OpenRoot sandbox, hierarchical DAG, FSM auto-check turn elision, doom-loop breaker)
package apps
