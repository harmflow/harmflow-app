package app

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// conversingHarness is the fake harness of its fakeHarness's ID, spoken to while it runs as Codex's app server is: its
// script reads the answers from its stdin.
type conversingHarness struct {
	*fakeHarness
}

var _ ports.HarnessAdapter = (*conversingHarness)(nil)

func (c *conversingHarness) Prepare(info ports.HarnessInfo, req ports.RunRequest) (ports.Invocation, ports.OutputParser, error) {
	inv, out, err := c.fakeHarness.Prepare(info, req)
	if err != nil {
		return inv, out, err
	}
	inv.Interactive = true
	return inv, &conversingParser{fakeParser: out.(*fakeParser)}, nil
}

// conversingParser reads `ASK <id> <command>` as an approval request and writes each answer back as a line of its
// own, `<id> <decision>`. As Codex's conversation does, it keeps a request pending when its answer could not be
// written.
type conversingParser struct {
	*fakeParser
	mu      sync.Mutex
	in      io.WriteCloser
	pending map[string]domain.ApprovalRequest
}

var _ ports.Conversation = (*conversingParser)(nil)

func (p *conversingParser) Begin(stdin io.WriteCloser) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.in = stdin
	return nil
}

func (p *conversingParser) Line(b []byte) []ports.HarnessEvent {
	if rest, ok := strings.CutPrefix(string(b), "ASK "); ok {
		id, command, _ := strings.Cut(rest, " ")
		q := domain.ApprovalRequest{ID: id, Kind: domain.ApprovalCommand, Command: command, Cwd: "/w"}
		p.mu.Lock()
		if p.pending == nil {
			p.pending = map[string]domain.ApprovalRequest{}
		}
		p.pending[id] = q
		p.mu.Unlock()
		return []ports.HarnessEvent{{Kind: ports.HarnessApprovalRequested, Approval: &q}}
	}
	return p.fakeParser.Line(b)
}

func (p *conversingParser) Answer(id string, d domain.ApprovalDecision) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.pending[id]; !ok {
		return domain.TextErr("approval_not_pending", "no approval request {{id}} waits for an answer", "id", id)
	}
	if _, err := io.WriteString(p.in, id+" "+string(d)+"\n"); err != nil {
		return err
	}
	delete(p.pending, id)
	return nil
}

func (p *conversingParser) Pending() []domain.ApprovalRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []domain.ApprovalRequest
	for _, q := range p.pending {
		out = append(out, q)
	}
	return out
}

// conversing starts an env whose Claude Code stand-in is spoken to while it runs.
func conversing(t *testing.T, configure ...func(*env)) *env {
	t.Helper()
	return newEnv(t, append([]func(*env){func(e *env) { e.signer = &conversingHarness{fakeHarness: e.claude} }},
		configure...)...)
}

// harmflow-app#465: an approval request waits for the owner. The execution says it waits, the owner is notified with
// the command, though the task chose no notice of its own, and HarmFlow sends exactly the decision the owner gave; the
// events record it, with who gave it and when. A request is answered once.
func TestApprovalWaitsForTheOwnersAnswer(t *testing.T) {
	e := conversing(t)
	e.claude.setScript(func(ports.RunRequest) string {
		// The attempt succeeds only when the harness read exactly the owner's decision.
		return `echo 'ASK 7 curl https://example.com'; read -r answer; ` +
			`if [ "$answer" = "7 accept_for_session" ]; then echo 'END ok'; else echo 'END wrong'; fi`
	})
	e.create("asks", "  notifications:\n    native:\n      events: []\n")
	r, err := e.app.RunTask("asks")
	if err != nil {
		t.Fatal(err)
	}
	if !e.poll(10*time.Second, func() bool { return len(e.eventsOf(r.ExecutionID, domain.EventApprovalRequested)) == 1 }) {
		t.Fatalf("approval.requested events of %s = %d after 10s, want 1", r.ExecutionID,
			len(e.eventsOf(r.ExecutionID, domain.EventApprovalRequested)))
	}
	asked := e.eventsOf(r.ExecutionID, domain.EventApprovalRequested)[0]
	if asked.Payload["requestId"] != "7" || asked.Payload["command"] != "curl https://example.com" ||
		asked.Payload["cwd"] != "/w" {
		t.Errorf("approval.requested payload %v, want the request in full", asked.Payload)
	}
	// The request's event and the waiting step are two writes, so a loaded host, such as CI's race-detector run, can read
	// the execution between them: the step is polled until it says the execution waits, as the event was.
	var x ExecutionView
	e.poll(10*time.Second, func() bool {
		x, _ = e.app.GetExecution(r.ExecutionID)
		return x.CurrentStepKey == "step_waiting_approval" || x.Status.IsTerminal()
	})
	if x.Status != domain.StatusRunning || x.CurrentStepKey != "step_waiting_approval" {
		t.Errorf("execution %s, step %q (%s); want running and waiting for the owner", x.Status, x.CurrentStepKey,
			x.CurrentStep)
	}
	var notice *Notification
	for _, n := range e.app.Notifications(false) {
		if n.EventType == domain.EventApprovalRequested && n.ExecutionID == r.ExecutionID {
			notice = &n
		}
	}
	if notice == nil || notice.Params["command"] != "curl https://example.com" {
		t.Errorf("notice %+v, want one for the request, naming its command", notice)
	}

	if err := e.app.AnswerApproval(r.ExecutionID, "7", "cancel"); err == nil {
		t.Error("AnswerApproval(cancel) = nil, want it refused: HarmFlow does not offer cancel")
	}
	if err := e.app.AnswerApproval(r.ExecutionID, "8", domain.ApprovalAccept); err == nil {
		t.Error("AnswerApproval(8) = nil, want it refused: no request 8 waits")
	}
	if err := e.app.AnswerApproval(r.ExecutionID, "7", domain.ApprovalAcceptForSession); err != nil {
		t.Fatalf("AnswerApproval(7) = %v", err)
	}
	e.wait(r.ExecutionID, domain.StatusCompleted, domain.StatusNoWork)
	answered := e.eventsOf(r.ExecutionID, domain.EventApprovalAnswered)
	if len(answered) != 1 || answered[0].Payload["decision"] != "accept_for_session" || answered[0].Payload["by"] != "owner" ||
		answered[0].Payload["answeredAt"] == nil {
		t.Errorf("approval.answered %+v, want the owner's accept_for_session, with its time", answered)
	}
	if err := e.app.AnswerApproval(r.ExecutionID, "7", domain.ApprovalDecline); err == nil {
		t.Errorf("second AnswerApproval(%s, 7, decline) = nil, want an error", r.ExecutionID)
	}
}

// harmflow-app#465: no timeout accepts a request. One still unanswered when the execution reaches its time limit is
// declined, and the execution says so.
func TestApprovalDeclinedAtTheTimeLimit(t *testing.T) {
	// The limit counts from the execution's start, before its harness starts and asks. On a loaded host, such as CI's
	// race-detector run beside the integration suite, two seconds fired before request 3 was read; ten leave it pending
	// first, which the test checks before it reads the decline.
	const limitSeconds = 10
	e := conversing(t, func(e *env) { e.timeoutUnit = time.Second })
	e.claude.setScript(func(ports.RunRequest) string {
		return `echo 'ASK 3 rm -rf /tmp/x'; read -r answer; echo "GOT $answer" >&2; sleep 30`
	})
	e.create("slow", fmt.Sprintf("  execution:\n    timeoutMinutes: %d\n    cancelGraceSeconds: 1\n", limitSeconds))
	r, err := e.app.RunTask("slow")
	if err != nil {
		t.Fatal(err)
	}
	if !e.poll(limitSeconds*time.Second, func() bool {
		return len(e.eventsOf(r.ExecutionID, domain.EventApprovalRequested)) == 1
	}) {
		t.Fatalf("approval.requested events of %s = %d within the %ds time limit, want request 3 pending before it fires",
			r.ExecutionID, len(e.eventsOf(r.ExecutionID, domain.EventApprovalRequested)), limitSeconds)
	}
	x := e.waitWithin(30*time.Second, r.ExecutionID, domain.StatusFailed)
	if x.ErrorKey != "execution_timed_out" {
		t.Errorf("the execution failed with %q (%s), want execution_timed_out", x.ErrorKey, x.ErrorMessage)
	}
	asked := e.eventsOf(r.ExecutionID, domain.EventApprovalRequested)
	answered := e.eventsOf(r.ExecutionID, domain.EventApprovalAnswered)
	if len(answered) != 1 || answered[0].Payload["requestId"] != "3" || answered[0].Payload["decision"] != "decline" ||
		answered[0].Payload["by"] != "time_limit" || answered[0].MessageKey != "approval_declined_time_limit" {
		t.Fatalf("approval.answered %+v, want request 3 declined by the time limit, saying so", answered)
	}
	if asked[0].ID >= answered[0].ID {
		t.Errorf("approval.requested is event %d and approval.answered event %d, want the request recorded first",
			asked[0].ID, answered[0].ID)
	}
}

// harmflow-app#1235: a request pending at the time limit is declined, and the decline recorded, though the harness
// exits on SIGTERM before it reads the decline. The decline is written before the harness is signalled to stop, so it
// waits in the stdin of a harness that never reads it; one whose stdin is closed cannot be sent at all, and the time
// limit still declined it.
func TestApprovalDeclinedAtTheTimeLimitWhenTheHarnessExitsOnSIGTERM(t *testing.T) {
	const limitSeconds = 10
	for _, tc := range []struct {
		name   string
		script string
	}{
		// The trap exits at once, so the stand-in never reads what its stdin holds.
		{"never reads its stdin", `trap 'exit 143' TERM; echo 'ASK 5 rm -rf /tmp/z'; sleep 60 & wait`},
		// With its stdin closed, no decline reaches the stand-in: writing it fails.
		{"closed its stdin", `exec 0<&-; trap 'exit 143' TERM; echo 'ASK 5 rm -rf /tmp/z'; sleep 60 & wait`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := conversing(t, func(e *env) { e.timeoutUnit = time.Second })
			e.claude.setScript(func(ports.RunRequest) string { return tc.script })
			e.create("dies", fmt.Sprintf("  execution:\n    timeoutMinutes: %d\n    cancelGraceSeconds: 1\n", limitSeconds))
			r, err := e.app.RunTask("dies")
			if err != nil {
				t.Fatal(err)
			}
			if !e.poll(limitSeconds*time.Second, func() bool {
				return len(e.eventsOf(r.ExecutionID, domain.EventApprovalRequested)) == 1
			}) {
				t.Fatalf("approval.requested events of %s = %d within the %ds time limit, want request 5 pending before it fires",
					r.ExecutionID, len(e.eventsOf(r.ExecutionID, domain.EventApprovalRequested)), limitSeconds)
			}
			x := e.waitWithin(30*time.Second, r.ExecutionID, domain.StatusFailed)
			if x.ErrorKey != "execution_timed_out" {
				t.Errorf("the execution failed with %q (%s), want execution_timed_out", x.ErrorKey, x.ErrorMessage)
			}
			asked := e.eventsOf(r.ExecutionID, domain.EventApprovalRequested)
			answered := e.eventsOf(r.ExecutionID, domain.EventApprovalAnswered)
			if len(answered) != 1 || answered[0].Payload["requestId"] != "5" || answered[0].Payload["decision"] != "decline" ||
				answered[0].Payload["by"] != "time_limit" || answered[0].MessageKey != "approval_declined_time_limit" {
				t.Fatalf("approval.answered %+v, want request 5 declined by the time limit, saying so", answered)
			}
			if asked[0].ID >= answered[0].ID {
				t.Errorf("approval.requested is event %d and approval.answered event %d, want the request recorded first",
					asked[0].ID, answered[0].ID)
			}
		})
	}
}

// harmflow-app#1150: a request that arrives once the execution reached its time limit, while its harness is being
// stopped, is declined by the time limit as one pending at the limit is. It never waits for the owner: no request is
// recorded, no step says it waits, and the owner gets no notice.
func TestApprovalAfterTheTimeLimitIsDeclined(t *testing.T) {
	// The harness asks from its SIGTERM trap, so its request comes after the limit however loaded the host is. The limit
	// only gives it time to start and set the trap first, as in TestApprovalDeclinedAtTheTimeLimit; the grace period
	// costs nothing once it reads its answer and exits.
	const limitSeconds = 10
	e := conversing(t, func(e *env) { e.timeoutUnit = time.Second })
	e.claude.setScript(func(ports.RunRequest) string {
		return `trap 'echo "ASK 4 rm -rf /tmp/y"; read -r answer; echo "GOT $answer" >&2; exit 0' TERM; sleep 60 & wait`
	})
	e.create("late", fmt.Sprintf("  execution:\n    timeoutMinutes: %d\n    cancelGraceSeconds: 10\n", limitSeconds))
	r, err := e.app.RunTask("late")
	if err != nil {
		t.Fatal(err)
	}
	// A step from running to running writes no event, so the step is read from the execution while it runs. A request
	// left waiting would show it for the whole grace period, while the stand-in waits for an answer.
	var x ExecutionView
	waited := false
	e.poll(40*time.Second, func() bool {
		x, _ = e.app.GetExecution(r.ExecutionID)
		if x.CurrentStepKey == "step_waiting_approval" {
			waited = true
		}
		return x.Status.IsTerminal()
	})
	if x.Status != domain.StatusFailed || x.ErrorKey != "execution_timed_out" {
		t.Fatalf("execution %s is %s with %q (%s), want failed with execution_timed_out", r.ExecutionID, x.Status,
			x.ErrorKey, x.ErrorMessage)
	}
	if waited {
		t.Error("the execution's step said it waited for the owner's approval, want no such step after the time limit")
	}
	answered := e.eventsOf(r.ExecutionID, domain.EventApprovalAnswered)
	if len(answered) != 1 || answered[0].Payload["requestId"] != "4" ||
		answered[0].Payload["command"] != "rm -rf /tmp/y" || answered[0].Payload["decision"] != "decline" ||
		answered[0].Payload["by"] != "time_limit" || answered[0].MessageKey != "approval_declined_time_limit" {
		t.Fatalf("approval.answered %+v, want request 4 declined by the time limit, saying so", answered)
	}
	if asked := e.eventsOf(r.ExecutionID, domain.EventApprovalRequested); len(asked) != 0 {
		t.Errorf("approval.requested %+v, want none for a request that arrived after the time limit", asked)
	}
	for _, n := range e.app.Notifications(false) {
		if n.EventType == domain.EventApprovalRequested && n.ExecutionID == r.ExecutionID {
			t.Errorf("notice %+v asks the owner to answer a request of an execution that is ending, want none", n)
		}
	}
}
