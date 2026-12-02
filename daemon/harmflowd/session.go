package harmflowd

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/adapters/harness/procutil"
	"github.com/harmflow/harmflow-app/daemon/internal/app"
	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// SessionOptions is what StartSession opens a session with.
type SessionOptions struct {
	// Harness is the harness the session runs on, as the inventory names it: "claude-code" or "codex". It must be ready.
	Harness string
	// Items is a directory the module ships, whose agents (agents/*.md) and skills (skills/*/SKILL.md) the session hands
	// its harness at every turn, as the daemon hands an attempt its own built-ins; empty, it hands none.
	Items string
}

// Session is a harness session a registration holds outside any task: it belongs to no task and no execution, so no
// list of executions, history, event log, or total of the Overview counts it, and it never fails over to another
// harness. It runs at the harness's default model and effort, under the read_only profile, in a session directory of
// its own, which is no workspace. Each turn runs the harness once, resuming what the turns before it said, in the
// session the harness keeps of its own.
type Session struct {
	app     *app.App
	harness string
	dir     *SessionDir
	items   []DeliveredItem
	turns   *sessionTurns
	// mu is held while a turn runs, so the session runs one turn at a time, and End waits for it.
	mu     sync.Mutex
	number int
	resume string // the session the first turn's harness started, which each later turn resumes
	ended  bool
}

// SessionReply is what the harness says while a turn runs: the agent's message, or its token use so far.
type SessionReply struct {
	// Message is the agent's message; empty for a report of usage.
	Message string
	// Usage is the turn's token use so far, on a report of usage; nil for a message.
	Usage *domain.Usage
}

// TurnEnd is how a turn ended.
type TurnEnd struct {
	// Class is "" for a turn that ended well, "quota_exhausted" for one its harness ended for its quota, "cancelled" for
	// one whose context ended or that the daemon's stop ended, and another class of an attempt's end otherwise.
	Class domain.ErrorClass
	// Error says what went wrong, in the daemon's words or the harness's own; empty when nothing did.
	Error domain.Text
	// FinalText is the agent's last message.
	FinalText string
	// Usage is the turn's token use, with its cost estimated at API prices, or as the harness reported it.
	Usage *domain.Usage
	// ResetsAt is when an exhausted quota resets, when the harness said so.
	ResetsAt time.Time
}

// ErrSessionEnded is the error of a turn sent to a session that has ended, or once the daemon stops.
var ErrSessionEnded = errors.New("the session has ended")

// turnGrace is how long a turn's harness has to end once the turn's context ends.
const turnGrace = 5 * time.Second

// StartSession opens a session on a harness that is ready, in a new session directory, into which it delivers the
// module's items. No harness runs until the first turn. A harness that is unknown or not ready is an error, and leaves
// no directory behind.
func (d *Daemon) StartSession(ctx context.Context, o SessionOptions) (*Session, error) {
	if err := d.app.CheckSessionHarness(ctx, o.Harness); err != nil {
		return nil, err
	}
	dir, err := d.NewSessionDir()
	if err != nil {
		return nil, err
	}
	var delivered []DeliveredItem
	if o.Items != "" {
		if delivered, err = dir.Deliver(o.Items); err != nil {
			return nil, errors.Join(err, dir.Remove())
		}
	}
	return &Session{app: d.app, harness: o.Harness, dir: dir, items: delivered, turns: &d.turns}, nil
}

// Dir is the session's directory.
func (s *Session) Dir() string { return s.dir.Path() }

// Items are the module's agents and skills the session hands its harness.
func (s *Session) Items() []DeliveredItem { return s.items }

// Send runs one turn: the harness reads message, after what the turns before it said, and onReply, when given,
// receives each message and each report of usage as they arrive, on another goroutine, until Send returns. The turn
// ends when its harness has answered, when ctx ends, or when the daemon stops, which end it as cancelled. A harness
// that is not ready, or a turn that cannot start, is an error; how a turn that ran ended, a quota error included, is
// its TurnEnd.
func (s *Session) Send(ctx context.Context, message string, onReply func(SessionReply)) (TurnEnd, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return TurnEnd{}, ErrSessionEnded
	}
	ctx, done, ok := s.turns.begin(ctx)
	if !ok {
		return TurnEnd{}, ErrSessionEnded
	}
	defer done()
	turn := app.SessionTurn{Number: s.number + 1, Dir: s.dir.Path(), Message: message, Resume: s.resume}
	for _, it := range s.items {
		item := ports.ResolvedItem{Name: it.Name, Kind: it.Kind, Builtin: true, Path: it.Path, Description: it.Description}
		if it.Kind == "agent" {
			turn.Agents = append(turn.Agents, item)
		} else {
			turn.Skills = append(turn.Skills, item)
		}
	}
	prepared, err := s.app.PrepareSessionTurn(ctx, s.harness, turn)
	if err != nil {
		return TurnEnd{}, err
	}
	s.number = turn.Number
	end, session, err := runTurn(ctx, prepared, onReply)
	if session != "" {
		s.resume = session
	}
	return end, err
}

// End ends the session, once the turn that runs has ended, and removes its directory; a turn sent after it is refused
// with ErrSessionEnded. What the harness kept of the session stays where the harness keeps its own sessions.
func (s *Session) End() error {
	s.mu.Lock()
	s.ended = true
	s.mu.Unlock()
	return s.dir.Remove()
}

// runTurn starts a prepared turn's harness and follows it to its end, which ctx's end brings about too. It returns how
// the turn ended and the session its harness started or resumed, empty when it named none. A request for an approval is
// declined: the read_only profile asks none, and nobody is there to answer it.
func runTurn(ctx context.Context, p app.PreparedTurn, onReply func(SessionReply)) (TurnEnd, string, error) {
	conv, _ := p.Parser.(ports.Conversation)
	// Written by the reader alone, which ends before Wait returns.
	var session string
	proc, err := procutil.Start(p.Invocation, nil, func(line []byte) {
		for _, he := range p.Parser.Line(line) {
			switch he.Kind {
			case ports.HarnessStarted:
				if he.SessionID != "" {
					session = he.SessionID
				}
			case ports.HarnessMessage:
				if onReply != nil {
					onReply(SessionReply{Message: he.Message})
				}
			case ports.HarnessUsage:
				if onReply != nil && he.Usage != nil {
					onReply(SessionReply{Usage: he.Usage})
				}
			case ports.HarnessApprovalRequested:
				if conv != nil && he.Approval != nil {
					// A request no longer pending has nothing left to decline.
					_ = conv.Answer(he.Approval.ID, domain.ApprovalDecline)
				}
			}
		}
	})
	if err == nil && p.Invocation.Interactive && conv != nil {
		if berr := conv.Begin(proc.Stdin()); berr != nil {
			proc.Stop(0)
			<-proc.Done()
			err = berr
		}
	}
	if err != nil {
		return TurnEnd{}, "", fmt.Errorf("starting %s: %w", p.Harness, err)
	}
	proc.Wait(ctx, turnGrace)
	end := p.Parser.Finish(proc.ExitCode(), proc.StderrTail(), false, !proc.ExitedOnItsOwn())
	if end.SessionID != "" {
		session = end.SessionID
	}
	return TurnEnd{Class: end.Class, Error: end.Error, FinalText: end.FinalText, Usage: end.Usage,
		ResetsAt: end.ResetsAt}, session, nil
}

// sessionTurns are the turns that run in the sessions of the registrations, which the daemon's stop ends and waits for
// before it removes the session directories.
type sessionTurns struct {
	mu      sync.Mutex
	stopped bool
	stop    chan struct{} // closed as the daemon stops
	running sync.WaitGroup
}

// begin starts a turn under ctx, which the daemon's stop ends too; done ends the turn. ok is false once the daemon
// stops.
func (t *sessionTurns) begin(ctx context.Context) (turn context.Context, done func(), ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return nil, nil, false
	}
	if t.stop == nil {
		t.stop = make(chan struct{})
	}
	t.running.Add(1)
	turn, cancel := context.WithCancel(ctx)
	ended := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-t.stop:
			cancel()
		case <-ended:
		}
	}()
	return turn, func() {
		close(ended)
		<-watched
		cancel()
		t.running.Done()
	}, true
}

// end ends the turns that run, waits until each has, and refuses any new one.
func (t *sessionTurns) end() {
	t.mu.Lock()
	if !t.stopped {
		t.stopped = true
		if t.stop != nil {
			close(t.stop)
		}
	}
	t.mu.Unlock()
	t.running.Wait()
}
