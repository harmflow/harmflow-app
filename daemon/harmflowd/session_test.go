package harmflowd

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/app"
	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// A fake module's session on a harness the daemon does not know is refused, and leaves no session directory behind,
// though the module's items were delivered into it first.
func TestARegistrationsSessionOnAnUnknownHarnessLeavesNothing(t *testing.T) {
	var d *Daemon
	start(t, keep(&d))
	root := t.TempDir()
	write(t, filepath.Join(root, "agents", "mod-guide.md"), "---\nname: mod-guide\ndescription: Guides the user\n---\nGuide.\n")
	if s, err := d.StartSession(context.Background(), SessionOptions{Harness: "nobody", Items: root}); err == nil {
		t.Fatalf("StartSession(an unknown harness) = %v, want an error", s)
	}
	entries, err := os.ReadDir(d.Paths().Sessions)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("after a refused StartSession, %s holds %d entries, want none", d.Paths().Sessions, len(entries))
	}
}

// turnParser is a fake harness's parser: "STARTED <id>" starts the session id, "USAGE" reports usage, "APPROVE <id>"
// asks for an approval, and "END <class>" says how the turn ends; any other line is the agent's message. As a
// Conversation, its answer closes the harness's stdin, which ends the fake harness.
type turnParser struct {
	mu       sync.Mutex
	class    domain.ErrorClass
	last     string
	in       io.WriteCloser
	answered map[string]domain.ApprovalDecision
}

var _ ports.Conversation = (*turnParser)(nil)

func (p *turnParser) Line(b []byte) []ports.HarnessEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := string(b)
	switch {
	case strings.HasPrefix(s, "STARTED "):
		return []ports.HarnessEvent{{Kind: ports.HarnessStarted, SessionID: strings.TrimPrefix(s, "STARTED ")}}
	case s == "USAGE":
		return []ports.HarnessEvent{{Kind: ports.HarnessUsage, Usage: &domain.Usage{Status: domain.UsagePartial}}}
	case strings.HasPrefix(s, "APPROVE "):
		return []ports.HarnessEvent{{Kind: ports.HarnessApprovalRequested,
			Approval: &domain.ApprovalRequest{ID: strings.TrimPrefix(s, "APPROVE ")}}}
	case strings.HasPrefix(s, "END "):
		p.class = domain.ErrorClass(strings.TrimPrefix(s, "END "))
		return nil
	}
	p.last = s
	return []ports.HarnessEvent{{Kind: ports.HarnessMessage, Message: s}}
}

func (p *turnParser) Finish(_ int, _ string, _, cancelled bool) domain.AttemptEnd {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cancelled {
		return domain.AttemptEnd{Class: domain.ClassCancelled}
	}
	return domain.AttemptEnd{Class: p.class, FinalText: p.last, Usage: &domain.Usage{Status: domain.UsageReported}}
}

func (p *turnParser) Begin(stdin io.WriteCloser) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.in = stdin
	return nil
}

func (p *turnParser) Answer(id string, decision domain.ApprovalDecision) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.answered == nil {
		p.answered = map[string]domain.ApprovalDecision{}
	}
	p.answered[id] = decision
	return p.in.Close()
}

func (p *turnParser) Pending() []domain.ApprovalRequest { return nil }

// fakeTurn is a prepared turn that runs script with /bin/sh, its output read by a turnParser.
func fakeTurn(script string, interactive bool) (app.PreparedTurn, *turnParser) {
	p := &turnParser{}
	return app.PreparedTurn{Harness: "fake", Parser: p, Invocation: ports.Invocation{Path: "/bin/sh",
		Args: []string{"-c", script}, Interactive: interactive}}, p
}

// A turn's replies reach the module as they arrive, then its end, with the session its harness started, which the
// next turn resumes; a quota error is reported as such.
func TestASessionTurnReportsItsRepliesAndItsEnd(t *testing.T) {
	cases := []struct {
		name  string
		end   string
		class domain.ErrorClass
	}{
		{"a turn that ends well", "", domain.ClassNone},
		{"a turn its quota ends", "quota_exhausted", domain.ClassQuotaExhausted},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			turn, _ := fakeTurn("echo 'STARTED sess-1'; echo 'hello back'; echo USAGE; echo 'END "+c.end+"'", false)
			var replies []SessionReply
			end, session, err := runTurn(context.Background(), turn, func(r SessionReply) { replies = append(replies, r) })
			if err != nil {
				t.Fatalf("runTurn() = %v", err)
			}
			if end.Class != c.class || end.FinalText != "hello back" || end.Usage == nil || session != "sess-1" {
				t.Errorf("runTurn() = %+v, session %q, want class %q, the last message, its usage, and sess-1", end, session,
					c.class)
			}
			if len(replies) != 2 || replies[0].Message != "hello back" || replies[1].Usage == nil {
				t.Errorf("runTurn() replies = %+v, want the message, then the usage", replies)
			}
		})
	}
}

// A turn's harness that asks for an approval is declined, since nobody is there to answer it.
func TestASessionTurnDeclinesAnApproval(t *testing.T) {
	turn, p := fakeTurn("echo 'APPROVE req-1'; read answer; echo 'END '", true)
	if _, _, err := runTurn(context.Background(), turn, nil); err != nil {
		t.Fatalf("runTurn() = %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if got := p.answered["req-1"]; got != domain.ApprovalDecline {
		t.Errorf("the approval req-1 was answered %q, want %q", got, domain.ApprovalDecline)
	}
}

// The end of a turn's context ends its harness, and the turn reads as cancelled.
func TestASessionTurnEndsWithItsContext(t *testing.T) {
	turn, _ := fakeTurn("echo 'thinking'; exec sleep 30", false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	end, _, err := runTurn(ctx, turn, func(r SessionReply) {
		if r.Message == "thinking" {
			cancel()
		}
	})
	if err != nil || end.Class != domain.ClassCancelled {
		t.Errorf("runTurn() = %+v, %v, want a cancelled turn", end, err)
	}
}

// The daemon's stop ends the turn that runs in a session and waits for it to end, before it removes the session
// directories, and a turn sent after the stop is refused.
func TestTheDaemonsStopEndsTheSessionsTurns(t *testing.T) {
	var turns sessionTurns
	ctx, done, ok := turns.begin(context.Background())
	if !ok {
		t.Fatal("begin() before the stop = not ok, want a turn")
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		turns.end()
	}()
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the stop did not end the turn's context within 10 seconds")
	}
	select {
	case <-stopped:
		t.Fatal("the stop returned while the turn still ran, want it to wait for the turn")
	case <-time.After(50 * time.Millisecond):
	}
	done()
	<-stopped
	if _, _, ok := turns.begin(context.Background()); ok {
		t.Error("begin() after the stop = ok, want the turn refused")
	}
}

// Once the daemon stops, no session directory is created: one a module's goroutine asked for then would be removed
// only at the next start.
func TestNoSessionDirAfterTheStop(t *testing.T) {
	o := &sessionDirs{root: t.TempDir()}
	o.removeAll(log.New(io.Discard, "", 0))
	if s, err := o.create(); !errors.Is(err, ErrStopped) {
		t.Errorf("create() after the stop = %v, %v, want ErrStopped", s, err)
	}
}
