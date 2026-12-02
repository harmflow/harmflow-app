package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// SessionTurn is one turn of a module's session outside any task, as PrepareSessionTurn prepares it.
type SessionTurn struct {
	// Number counts the session's turns from 1.
	Number int
	// Dir is the session's own directory, which is no workspace: the harness's working directory.
	Dir string
	// Message is what the harness reads in this turn.
	Message string
	// Resume is the session an earlier turn's harness started, which this turn takes up again; empty for the first.
	Resume string
	// Agents and Skills are the module's own items, which the turn hands the harness as the daemon hands its built-ins
	// to an attempt.
	Agents []ports.ResolvedItem
	Skills []ports.ResolvedItem
}

// PreparedTurn is the process a session's turn runs and the parser of its output. The turn belongs to no task and no
// execution: nothing records it, no event names it, and it never fails over to another harness.
type PreparedTurn struct {
	Invocation ports.Invocation
	Parser     ports.OutputParser
	// Harness is the harness's name, as its errors name it.
	Harness string
}

// CheckSessionHarness says whether a module's session can run on the harness: an error says that the daemon has no
// harness of that ID, or why it is not ready.
func (a *App) CheckSessionHarness(ctx context.Context, harness string) error {
	_, _, err := a.sessionHarness(ctx, harness)
	return err
}

// PrepareSessionTurn prepares one turn of a module's session on the harness, which must be ready: the harness runs at
// its default model and effort, under the read_only profile with no workspace, in the session's directory, with an
// environment that names no execution and no task. It keeps the session where it keeps its own, so that the next
// turn can resume it. What the harness is handed for the turn is kept in a folder of the session's directory.
func (a *App) PrepareSessionTurn(ctx context.Context, harness string, turn SessionTurn) (PreparedTurn, error) {
	ad, info, err := a.sessionHarness(ctx, harness)
	if err != nil {
		return PreparedTurn{}, err
	}
	dir := filepath.Join(turn.Dir, "turns", strconv.Itoa(turn.Number))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return PreparedTurn{}, err
	}
	req := ports.RunRequest{Prompt: turn.Message, Agents: turn.Agents, Skills: turn.Skills, KeepSession: true,
		Resume: turn.Resume, WorkDir: turn.Dir, Permissions: sessionPermissions(), ExecutionDir: dir,
		Env: ports.SessionEnv(a.d.HarnessEnv)}
	inv, parser, err := ad.Prepare(info, req)
	if err != nil {
		return PreparedTurn{}, err
	}
	return PreparedTurn{Invocation: inv, Parser: parser, Harness: ad.Name()}, nil
}

// sessionHarness is the adapter of the harness and what detection last found of it, when it is ready; an error says
// that there is no such harness, or why it is not ready.
func (a *App) sessionHarness(ctx context.Context, harness string) (ports.HarnessAdapter, ports.HarnessInfo, error) {
	ad, ok := a.adapters[harness]
	if !ok {
		return nil, ports.HarnessInfo{}, fmt.Errorf("no harness %q", harness)
	}
	info := a.harnessInfo(ctx, harness)
	if !info.Ready() {
		if why := info.DiagnosticText().Message; why != "" {
			return nil, info, fmt.Errorf("%s is not ready: %s", ad.Name(), why)
		}
		return nil, info, fmt.Errorf("%s is not ready", ad.Name())
	}
	return ad, info, nil
}

// sessionPermissions are the read_only profile, with a task's defaults for the rest.
func sessionPermissions() domain.Permissions {
	p := *domain.TaskDocument{}.Effective().Spec.Permissions
	p.Profile = domain.ProfileReadOnly
	return p
}
