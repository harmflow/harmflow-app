package app

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// Each turn of a module's session is prepared on the harness asked for alone, under the read_only profile, at the
// harness's default model and effort, in the session's directory with no workspace, kept so the next turn resumes it,
// with the module's items handed over as the daemon's built-ins are and an environment that names no execution. Nothing
// of it is an execution: no record, and no event.
func TestASessionTurnIsPreparedOnItsHarnessAndIsNoExecution(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var events []domain.Event
	e.events.setHook(func(ev domain.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	dir := t.TempDir()
	agent := ports.ResolvedItem{Name: "guide", Kind: "agent", Builtin: true, Path: filepath.Join(dir, "agents", "guide.md")}
	ctx := context.Background()
	if err := e.app.CheckSessionHarness(ctx, domain.HarnessClaudeCode); err != nil {
		t.Fatalf("CheckSessionHarness() = %v, want a ready harness", err)
	}
	for i, resume := range []string{"", "sess-1"} {
		turn := SessionTurn{Number: i + 1, Dir: dir, Message: "hello", Resume: resume, Agents: []ports.ResolvedItem{agent}}
		prepared, err := e.app.PrepareSessionTurn(ctx, domain.HarnessClaudeCode, turn)
		if err != nil {
			t.Fatalf("PrepareSessionTurn(turn %d) = %v", turn.Number, err)
		}
		prepared.Parser.Finish(0, "", false, false) // the fake counts a prepared turn as live until its end
		if prepared.Harness != domain.HarnessClaudeCode || prepared.Invocation.Dir != dir {
			t.Errorf("PrepareSessionTurn(turn %d) = %+v, want the harness run in the session's directory", turn.Number, prepared)
		}
	}
	e.claude.mu.Lock()
	runs := slices.Clone(e.claude.runs)
	e.claude.mu.Unlock()
	if len(runs) != 2 {
		t.Fatalf("the harness was prepared %d times, want once per turn", len(runs))
	}
	for i, run := range runs {
		req := run.req
		if req.Permissions.Profile != domain.ProfileReadOnly || req.Model != "" || req.Effort != "" || req.WorkDir != dir ||
			len(req.AdditionalDirs) != 0 || !req.KeepSession || filepath.Dir(filepath.Dir(req.ExecutionDir)) != dir {
			t.Errorf("turn %d request = %+v, want read_only at the defaults, in the session's directory, kept", i+1, req)
		}
		if req.Prompt != "hello" || len(req.Agents) != 1 || req.Agents[0] != agent {
			t.Errorf("turn %d request = %+v, want the message and the module's agent as a built-in", i+1, req)
		}
		if req.ExecutionID != "" || req.TaskID != "" || slices.ContainsFunc(req.Env, func(kv string) bool {
			return strings.HasPrefix(kv, "HARMFLOW_")
		}) {
			t.Errorf("turn %d request names an execution or a task: %+v", i+1, req)
		}
	}
	if runs[0].req.Resume != "" || runs[1].req.Resume != "sess-1" {
		t.Errorf("turns resume %q then %q, want a new session, then sess-1", runs[0].req.Resume, runs[1].req.Resume)
	}
	e.codex.mu.Lock()
	if len(e.codex.runs) != 0 {
		t.Errorf("the other harness was prepared %d times, want none: a session never fails over", len(e.codex.runs))
	}
	e.codex.mu.Unlock()
	if page := e.app.ListExecutions(ExecutionFilter{}); page.Total != 0 {
		t.Errorf("ListExecutions() total = %d after the session's turns, want none", page.Total)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, ev := range events {
		if ev.ExecutionID != "" || ev.Type == domain.EventHarnessStarted {
			t.Errorf("the session emitted %+v, want no event of an execution", ev)
		}
	}
}

// A session runs only on a harness the daemon knows and that is ready; a turn on any other is refused, saying why.
func TestASessionNeedsAReadyHarness(t *testing.T) {
	e := newEnv(t, func(e *env) { e.codex.unavailable = true })
	ctx := context.Background()
	if err := e.app.CheckSessionHarness(ctx, "nobody"); err == nil {
		t.Error("CheckSessionHarness(an unknown harness) = nil, want an error")
	}
	if err := e.app.CheckSessionHarness(ctx, domain.HarnessCodex); err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Errorf("CheckSessionHarness(a signed-out harness) = %v, want why it is not ready", err)
	}
	turn := SessionTurn{Number: 1, Dir: t.TempDir(), Message: "hello"}
	if _, err := e.app.PrepareSessionTurn(ctx, domain.HarnessCodex, turn); err == nil {
		t.Error("PrepareSessionTurn(a signed-out harness) = nil, want an error")
	}
}
