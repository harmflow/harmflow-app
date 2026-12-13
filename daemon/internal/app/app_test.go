package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/harmflow/harmflow-app/daemon/internal/adapters/eventlog"
	"github.com/harmflow/harmflow-app/daemon/internal/adapters/fsstore"
	"github.com/harmflow/harmflow-app/daemon/internal/adapters/harness/claudecode"
	"github.com/harmflow/harmflow-app/daemon/internal/adapters/harness/codex"
	"github.com/harmflow/harmflow-app/daemon/internal/adapters/schema"
	"github.com/harmflow/harmflow-app/daemon/internal/adapters/workspace"
	"github.com/harmflow/harmflow-app/daemon/internal/contracts"
	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

var _ ports.Clock = (*fakeClock)(nil)

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// fakeWake is the machine's sleep as the test makes it: the test says when the machine woke.
type fakeWake struct {
	mu sync.Mutex
	at time.Time
}

var _ ports.WakeMonitor = (*fakeWake)(nil)

func (w *fakeWake) LastWake() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.at
}

func (w *fakeWake) woke(at time.Time) {
	w.mu.Lock()
	w.at = at
	w.mu.Unlock()
}

// fakeHarness runs /bin/sh with a script the test chooses. The script prints the outcome on its last line:
// "END ok", "END quota", "END rate", "END network", "END unavailable" (signed out), "END budget" (the cost cap), or
// "END error"; "STARTED <model>
// <effort>" reports what the session runs with, and "WINDOW <percent>" a plan window used that much. Its user
// configuration holds the skill user-skill and the agent user-agent, each at a path of its own harness, and the skill
// review-notes and the agent review-agent for Claude Code only.
type fakeHarness struct {
	id          string
	mu          sync.Mutex
	unavailable bool // signed out
	// notInstalled makes Detect find no CLI, with the diagnostic the real adapter gives.
	notInstalled bool
	// missing, when set, is the path Prepare runs instead of /bin/sh: a file that does not exist, as a CLI removed
	// after its check, so the attempt cannot start.
	missing string
	// lacks names the user's agents and skills this machine's configuration does not hold, of those it holds otherwise:
	// another machine, where a file exported here is imported.
	lacks   map[string]bool
	script  func(req ports.RunRequest) string
	prompts []string
	live    int           // attempts prepared to run whose parser has not finished
	gate    chan struct{} // Detect waits for it to close, when set
	held    int           // Detect calls waiting for the gate
	// cutLag is how long a held Detect takes to return once its context ends, as a CLI takes time to exit.
	cutLag time.Duration
	// ignoresCancel makes a held Detect wait for the gate alone, as a check whose process outlives its context does.
	ignoresCancel bool
	// quota answers ReadQuota when set; otherwise every read finds a quota with nothing used. quotaReads counts them.
	quota      func() (domain.Quota, error)
	quotaReads int
	// restrictions are what Prepare reports, at a save's policy check and at each attempt; none by default, as a harness
	// that enforces everything.
	restrictions []ports.Restriction
	// restrictionsFor, when set, gives what Prepare reports in place of restrictions, from the request: a harness whose
	// restrictions depend on whether its sandbox runs, say.
	restrictionsFor func(req ports.RunRequest) []ports.Restriction
	// homes, when set, are the installations Detect lists, by identifier, each with its home under /homes; the first is
	// the one in use, and one in signedOut reads signed out. preparedOn are the homes each attempt was prepared with.
	homes      []string
	signedOut  map[string]bool
	preparedOn []string
	// homeSkills are the skills UserItems lists for an installation, by its home; none for one it leaves out. quotaHomes
	// are the homes ReadQuota read with, one per read.
	homeSkills map[string][]string
	quotaHomes []string
	// itemLookups counts the agents and skills UserItem was asked for.
	itemLookups int
	// runs are the installation and the request each attempt was prepared with, in order.
	runs []preparedRun
	// parsedBy, when set, is the adapter whose parser reads each attempt's output in place of the fake's own, so that a
	// script replaying what a real CLI printed ends as that CLI's adapter classifies it.
	parsedBy ports.HarnessAdapter
}

// replayed reads an attempt's output with another adapter's parser, and still tells the fake's parser when the attempt
// finished, so the attempt stops counting as live.
type replayed struct {
	ports.OutputParser
	fake *fakeParser
}

func (r replayed) Finish(exit int, stderrTail string, timedOut, cancelled bool) domain.AttemptEnd {
	r.fake.Finish(exit, stderrTail, timedOut, cancelled)
	return r.OutputParser.Finish(exit, stderrTail, timedOut, cancelled)
}

// preparedRun is what an attempt was prepared with: the installation detection gave it and the request.
type preparedRun struct {
	info ports.HarnessInfo
	req  ports.RunRequest
}

var _ ports.HarnessAdapter = (*fakeHarness)(nil)
var _ ports.ExtraUsageReporter = (*fakeHarness)(nil)
var _ ports.QuotaReader = (*fakeHarness)(nil)
var _ ports.SessionKeeper = (*fakeHarness)(nil)

func (f *fakeHarness) ID() string   { return f.id }
func (f *fakeHarness) Name() string { return f.id }
func (f *fakeHarness) Detect(ctx context.Context, _ string) ports.HarnessInfo {
	f.mu.Lock()
	if gate := f.gate; gate != nil {
		f.held++
		cut := ctx.Done()
		if f.ignoresCancel {
			cut = nil
		}
		f.mu.Unlock()
		select {
		case <-gate:
		case <-cut:
			f.mu.Lock()
			lag := f.cutLag
			f.mu.Unlock()
			time.Sleep(lag)
		}
		f.mu.Lock()
		f.held--
	}
	defer f.mu.Unlock()
	info := ports.HarnessInfo{ID: f.id, Name: f.id, Detected: true, Path: "/bin/sh", Version: "1.0.0",
		Authentication: "valid", Readiness: "ready", Models: []ports.ModelInfo{{ID: "default"}}, Efforts: []string{"default"}}
	switch {
	case f.notInstalled:
		info = ports.HarnessInfo{ID: f.id, Name: f.id, Authentication: "unknown", Readiness: "not_installed",
			Models: []ports.ModelInfo{}, Efforts: []string{}}
		if f.id == domain.HarnessCodex {
			info.SetDiagnostic(domain.T("codex_not_found",
				"codex was not found on PATH, in Codex.app, or in the usual install locations"))
		} else {
			info.SetDiagnostic(domain.T("claude_not_found", "claude was not found on PATH or in the usual install locations"))
		}
	case f.unavailable:
		info.Readiness, info.Authentication = "not_ready", "invalid"
		info.SetDiagnostic(domain.T("not_signed_in", "{{name}} is not signed in; run `{{command}}` in a terminal",
			"name", f.id, "command", "login"))
	}
	if len(f.homes) > 0 && info.Detected {
		var homes []ports.HarnessInfo
		for _, id := range f.homes {
			h := info
			h.InstallationID, h.Home = id, filepath.Join("/homes", id)
			if f.signedOut[id] {
				h.Readiness, h.Authentication = "not_ready", "invalid"
			}
			homes = append(homes, h)
		}
		info = homes[0]
		info.Homes = homes
	}
	return info
}
func (f *fakeHarness) ValidateProfile(ports.HarnessInfo, string, string) error { return nil }

// ReportsExtraUsage says what the real adapter of the same harness says: only Claude Code reports extra usage as
// it runs.
func (f *fakeHarness) ReportsExtraUsage() bool { return f.id == domain.HarnessClaudeCode }

// CapsCost says what the real adapter of the same harness says: only Claude Code stops a session at a cost cap.
func (f *fakeHarness) CapsCost() bool { return f.id == domain.HarnessClaudeCode }

// KeepsSessions says what the real adapter of the same harness says: only Codex can keep a session.
func (f *fakeHarness) KeepsSessions() bool { return f.id == domain.HarnessCodex }

func (f *fakeHarness) ReadQuota(_ context.Context, info ports.HarnessInfo) (domain.Quota, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.quotaReads++
	if info.Home != "" {
		f.quotaHomes = append(f.quotaHomes, info.Home)
	}
	if f.quota == nil {
		return domain.Quota{}, nil
	}
	return f.quota()
}

func (f *fakeHarness) setQuota(q func() (domain.Quota, error)) {
	f.mu.Lock()
	f.quota = q
	f.mu.Unlock()
}

func (f *fakeHarness) reads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.quotaReads
}
func (f *fakeHarness) UserItem(_ context.Context, _ ports.HarnessInfo, kind, name, _ string, _ []string) (ports.ResolvedItem, bool, []ports.DiscoveryError, error) {
	f.mu.Lock()
	f.itemLookups++
	lacked := f.lacks[name]
	f.mu.Unlock()
	found := kind == "skill" && name == "user-skill" || kind == "agent" && name == "user-agent" ||
		kind == "skill" && name == "review-notes" && f.id == domain.HarnessClaudeCode ||
		kind == "agent" && name == "review-agent" && f.id == domain.HarnessClaudeCode
	if !found || lacked {
		return ports.ResolvedItem{}, false, nil, nil
	}
	return ports.ResolvedItem{Name: name, Kind: kind, Path: filepath.Join("/", f.id, kind+"s", name)}, true, nil, nil
}
func (f *fakeHarness) UserItems(_ context.Context, info ports.HarnessInfo, kind, _ string, _ []string) ([]ports.ResolvedItem, []ports.DiscoveryError, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if kind != "skill" || info.Home == "" {
		return nil, nil, nil
	}
	var items []ports.ResolvedItem
	for _, name := range f.homeSkills[info.Home] {
		items = append(items, ports.ResolvedItem{Name: name, Kind: kind, Path: filepath.Join(info.Home, "skills", name)})
	}
	return items, nil, nil
}
func (f *fakeHarness) Prepare(info ports.HarnessInfo, req ports.RunRequest) (ports.Invocation, ports.OutputParser, error) {
	f.mu.Lock()
	var real ports.OutputParser
	if f.parsedBy != nil {
		var err error
		if _, real, err = f.parsedBy.Prepare(info, req); err != nil {
			f.mu.Unlock()
			return ports.Invocation{}, nil, err
		}
	}
	parser := &fakeParser{}
	path := "/bin/sh"
	if f.missing != "" {
		path = f.missing
	}
	if req.Prompt != "" { // validation's policy check prepares with no prompt
		f.prompts = append(f.prompts, req.Prompt)
		f.preparedOn = append(f.preparedOn, info.Home)
		f.runs = append(f.runs, preparedRun{info: info, req: req})
	}
	// An attempt whose program cannot start never reaches its parser's Finish, so it never counts as live.
	if req.Prompt != "" && path == "/bin/sh" {
		f.live++
		parser.finished = func() {
			f.mu.Lock()
			f.live--
			f.mu.Unlock()
		}
	}
	script := "echo 'END ok'"
	if f.script != nil {
		script = f.script(req)
	}
	restrictions := slices.Clone(f.restrictions)
	if f.restrictionsFor != nil {
		restrictions = f.restrictionsFor(req)
	}
	f.mu.Unlock()
	var out ports.OutputParser = parser
	if real != nil {
		out = replayed{OutputParser: real, fake: parser}
	}
	return ports.Invocation{Path: path, Args: []string{"-c", script}, Env: req.Env, Dir: req.WorkDir,
		Restrictions: restrictions}, out, nil
}

func (f *fakeHarness) setScript(s func(ports.RunRequest) string) {
	f.mu.Lock()
	f.script = s
	f.mu.Unlock()
}

func (f *fakeHarness) running() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live > 0
}

// hold makes Detect wait until the returned release is called, or its context ends; the test's end releases it too.
func (f *fakeHarness) hold(t *testing.T) (release func()) {
	gate := make(chan struct{})
	f.mu.Lock()
	f.gate = gate
	f.mu.Unlock()
	release = sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	return release
}

// holding reports whether a Detect call is waiting for the gate.
func (f *fakeHarness) holding() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held > 0
}

// fakeParser also reads "KEPT <session> <folder>", a session started that the harness keeps in folder,
// "USAGE <input tokens>", the usage so far, which is final once the attempt ends well, "CMD <command>", a shell command
// the session ran to success, "BEGIN <command>", one that starts and succeeds at the next "RAN", "DECLINED <command>",
// one the harness declined before it ran, and "OVERRIDE <notice>", the harness's notice that its requirements override
// a setting HarmFlow ran it with. "WAIT network" is a wait for the network, as Codex prints one again and again without
// exiting: the first of a stretch is an event, and a timeout that ends a wait is a network failure. Any other line is
// the agent's message, and the last one is what a quota end reports as its final text, as the real adapters do.
type fakeParser struct {
	last     string
	text     string
	input    int64
	tools    int
	waiting  bool   // the last line was a wait for the network
	finished func() // the executor calls Finish once the process has exited and its output is drained
}

var _ ports.OutputParser = (*fakeParser)(nil)

func (p *fakeParser) Line(b []byte) []ports.HarnessEvent {
	s := string(b)
	wasWaiting := p.waiting
	if p.waiting = s == "WAIT network"; p.waiting {
		if wasWaiting {
			return nil
		}
		return []ports.HarnessEvent{{Kind: ports.HarnessNetworkWait, Message: "Reconnecting... waiting for network"}}
	}
	if strings.HasPrefix(s, "END ") {
		p.last = strings.TrimPrefix(s, "END ")
		return nil
	}
	if rest, ok := strings.CutPrefix(s, "STARTED "); ok {
		model, effort, _ := strings.Cut(rest, " ")
		return []ports.HarnessEvent{{Kind: ports.HarnessStarted, Model: model, Effort: effort}}
	}
	if rest, ok := strings.CutPrefix(s, "KEPT "); ok {
		session, dir, _ := strings.Cut(rest, " ")
		return []ports.HarnessEvent{{Kind: ports.HarnessStarted, SessionID: session, SessionDir: dir}}
	}
	if s == "EXTRA usage" {
		// A plan window used up and the session going on with extra usage, as Claude Code reports it.
		return []ports.HarnessEvent{{Kind: ports.HarnessQuota, Quota: &domain.Quota{UsingExtraUsage: true,
			Windows: []domain.QuotaWindow{{Name: "five_hour", UsedPercent: 100}}}}}
	}
	if n, ok := strings.CutPrefix(s, "WINDOW "); ok {
		// A plan window used at n%, with no extra usage, as a rate-limit report of a running Claude Code attempt says.
		used, _ := strconv.ParseFloat(n, 64)
		return []ports.HarnessEvent{{Kind: ports.HarnessQuota, Quota: &domain.Quota{
			Windows: []domain.QuotaWindow{{Name: "five_hour", UsedPercent: used}}}}}
	}
	if n, ok := strings.CutPrefix(s, "USAGE "); ok {
		p.input, _ = strconv.ParseInt(n, 10, 64)
		return []ports.HarnessEvent{{Kind: ports.HarnessUsage, Usage: p.usage(domain.UsagePartial)}}
	}
	if notice, ok := strings.CutPrefix(s, "OVERRIDE "); ok {
		return []ports.HarnessEvent{{Kind: ports.HarnessSettingOverridden, Message: notice}}
	}
	if cmd, ok := strings.CutPrefix(s, "BEGIN "); ok {
		p.tools++
		return []ports.HarnessEvent{{Kind: ports.HarnessToolStarted, ToolID: "tool-" + strconv.Itoa(p.tools), Tool: "Bash",
			Command: cmd}}
	}
	if s == "RAN" {
		return []ports.HarnessEvent{{Kind: ports.HarnessToolDone, ToolID: "tool-" + strconv.Itoa(p.tools), Tool: "Bash"}}
	}
	if cmd, ok := strings.CutPrefix(s, "CMD "); ok {
		p.tools++
		id := "tool-" + strconv.Itoa(p.tools)
		return []ports.HarnessEvent{{Kind: ports.HarnessToolStarted, ToolID: id, Tool: "Bash", Command: cmd},
			{Kind: ports.HarnessToolDone, ToolID: id, Tool: "Bash"}}
	}
	if cmd, ok := strings.CutPrefix(s, "DECLINED "); ok {
		p.tools++
		id := "tool-" + strconv.Itoa(p.tools)
		return []ports.HarnessEvent{{Kind: ports.HarnessToolStarted, ToolID: id, Tool: "shell", Command: cmd},
			{Kind: ports.HarnessToolDone, ToolID: id, Tool: "shell", Declined: true}}
	}
	if cmd, ok := strings.CutPrefix(s, "FAILED "); ok {
		p.tools++
		id := "tool-" + strconv.Itoa(p.tools)
		return []ports.HarnessEvent{{Kind: ports.HarnessToolStarted, ToolID: id, Tool: "Bash", Command: cmd},
			{Kind: ports.HarnessToolDone, ToolID: id, Tool: "Bash", IsError: true}}
	}
	if s == "REFUSED last" {
		// The harness says, after the call ended, that it refused the last call, as Claude Code's result line does.
		return []ports.HarnessEvent{{Kind: ports.HarnessToolDone, ToolID: "tool-" + strconv.Itoa(p.tools), Tool: "Bash",
			Declined: true}}
	}
	p.text = s
	return []ports.HarnessEvent{{Kind: ports.HarnessMessage, Message: s}}
}

func (p *fakeParser) usage(s domain.UsageStatus) *domain.Usage {
	if p.input == 0 {
		return domain.NotReported()
	}
	return &domain.Usage{Status: s, Models: []domain.ModelUsage{{Model: "fake", Tokens: domain.Tokens{Input: p.input}}}}
}

func (p *fakeParser) Finish(exit int, _ string, timedOut, cancelled bool) domain.AttemptEnd {
	if p.finished != nil {
		p.finished()
		p.finished = nil
	}
	switch {
	case cancelled:
		return domain.AttemptEnd{Class: domain.ClassCancelled, Usage: p.usage(domain.UsagePartial)}
	case timedOut && p.waiting:
		return domain.AttemptEnd{Class: domain.ClassNetwork, Error: domain.Text{Message: "Reconnecting... waiting for network"}}
	case timedOut:
		return domain.AttemptEnd{Class: domain.ClassTimeout}
	}
	switch p.last {
	case "ok":
		return domain.AttemptEnd{FinalText: "done", Usage: p.usage(domain.UsageReported)}
	case "quota":
		return domain.AttemptEnd{Class: domain.ClassQuotaExhausted, Error: domain.Text{Message: "usage limit reached"},
			FinalText: p.text, Usage: p.usage(domain.UsagePartial)}
	case "rate":
		return domain.AttemptEnd{Class: domain.ClassRateLimited, Error: domain.Text{Message: "429"}, RetryAfter: 10 * time.Millisecond}
	case "network":
		return domain.AttemptEnd{Class: domain.ClassNetwork, Error: domain.Text{Message: "connect ECONNREFUSED 127.0.0.1:443"}}
	case "unavailable":
		return domain.AttemptEnd{Class: domain.ClassHarnessUnavailable, Error: domain.Text{Message: "Not logged in"},
			SignedOut: true}
	case "budget":
		// The cost cap stopped the session, as Claude Code's --max-budget-usd ends it.
		return domain.AttemptEnd{Class: domain.ClassBudgetExhausted, Error: domain.T("attempt_budget_exhausted",
			"the attempt reached the task's cost cap"), Usage: p.usage(domain.UsageReported)}
	}
	return domain.AttemptEnd{Class: domain.ClassTaskError, Error: domain.Text{Message: fmt.Sprintf("exit %d", exit)}}
}

// hookedEvents runs the test's hook on each event before it is appended, on the goroutine that emits it. It then checks
// the event as the log wrote it against event.schema.json, so every test's events follow the event model; the problems
// are reported when the test ends, since an event may come from another goroutine.
type hookedEvents struct {
	*eventlog.Log
	schema  *schema.Validator
	mu      sync.Mutex
	hook    func(domain.Event)
	deleted func(executionID string)
	checked map[string]int // events checked, by type
	invalid []string
	count   atomic.Int64 // events appended
}

var _ ports.EventLog = (*hookedEvents)(nil)

func newHookedEvents(t *testing.T, log *eventlog.Log, v *schema.Validator) *hookedEvents {
	h := &hookedEvents{Log: log, schema: v, checked: map[string]int{}}
	// Registered before the App's own cleanup, this runs after it, and so sees daemon.stopping too.
	t.Cleanup(func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, problem := range h.invalid {
			t.Errorf("an event does not fit event.schema.json: %s", problem)
		}
	})
	return h
}

func (h *hookedEvents) Append(ev domain.Event) domain.Event {
	h.mu.Lock()
	hook := h.hook
	h.mu.Unlock()
	if hook != nil {
		hook(ev)
	}
	stored := h.Log.Append(ev)
	h.count.Add(1)
	h.check(stored)
	return stored
}

// appended is how many events were appended so far.
func (h *hookedEvents) appended() int64 { return h.count.Load() }

// check validates the JSON the log writes for the event, as a line of its execution's JSONL and as its SSE data.
func (h *hookedEvents) check(ev domain.Event) {
	data, err := json.Marshal(ev)
	var issues []schema.Issue
	if err == nil {
		var doc any
		if doc, err = schema.FromJSON(data); err == nil {
			issues = h.schema.ValidateEvent(doc)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.checked[ev.Type]++
	switch {
	case err != nil:
		h.invalid = append(h.invalid, fmt.Sprintf("%s: %v", ev.Type, err))
	case len(issues) > 0:
		problems := make([]string, len(issues))
		for i, is := range issues {
			problems[i] = is.Path + " " + trimTo(is.Message, 120)
		}
		h.invalid = append(h.invalid, fmt.Sprintf("%s in %s", strings.Join(problems, "; "), data))
	}
}

// checkedTypes is how many events of each type were checked so far.
func (h *hookedEvents) checkedTypes() map[string]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return maps.Clone(h.checked)
}

func (h *hookedEvents) setHook(hook func(domain.Event)) {
	h.mu.Lock()
	h.hook = hook
	h.mu.Unlock()
}

// DeleteLog runs the test's delete hook, if any, once the log is deleted and before its caller goes on.
func (h *hookedEvents) DeleteLog(executionID string) error {
	err := h.Log.DeleteLog(executionID)
	h.mu.Lock()
	hook := h.deleted
	h.mu.Unlock()
	if hook != nil {
		hook(executionID)
	}
	return err
}

func (h *hookedEvents) setDeleteHook(hook func(executionID string)) {
	h.mu.Lock()
	h.deleted = hook
	h.mu.Unlock()
}

type env struct {
	t      *testing.T
	app    *App
	clock  *fakeClock
	claude *fakeHarness
	codex  *fakeHarness
	events *hookedEvents
	wake   *fakeWake
	home   string
	paths  Paths
	// service stands in for the launchd agent, when a test sets one; the App has none otherwise.
	service ports.HostServiceManager
	// systemJobs stands in for the reader of the system's scheduler, when a test sets one; the App has none otherwise.
	systemJobs ports.SystemJobReader
	// startCtx is the context the App starts under, when a test sets one; the test's own otherwise.
	startCtx context.Context
	// timeoutUnit is what a task's timeoutMinutes counts, when a test sets it; a minute otherwise.
	timeoutUnit time.Duration
	// records is the execution repository the App starts on, which a configure may wrap.
	records ports.ExecutionRepository
	// state is the state store the App starts on, which a configure may wrap.
	state ports.StateStore
	// signer stands in for the harness of its ID, claude or codex, when a test sets one: a harness the daemon can sign
	// in.
	signer ports.HarnessAdapter
	// signInTimeout is how long a sign-in waits for the browser, when a test sets it; the default otherwise.
	signInTimeout time.Duration
	// harnessTokens is where the harnesses' long-lived tokens are kept, when a test sets it; none otherwise.
	harnessTokens func(string) ports.SecretStore
	// identify reads a script's process identity, when a test sets it; procutil's reading otherwise.
	identify func(ctx context.Context, pid int) (domain.ProcessIdentity, error)
	// logger is what the App writes its log to, when a test sets one; the log is discarded otherwise.
	logger *log.Logger
	// location is the machine's time zone, when a test sets one; UTC otherwise.
	location *time.Location
	// stopDetectionWait and stopExecutionsWait are how long Stop waits for the detection and the executions, when a test
	// sets them; the defaults otherwise.
	stopDetectionWait  time.Duration
	stopExecutionsWait time.Duration
	// revision and dirty are the daemon build's full commit and its uncommitted changes, when a test sets them; the build
	// names no commit otherwise.
	revision string
	dirty    bool
	// loginAgent stands for a daemon the login agent started, when a test sets it.
	loginAgent bool
}

// newEnv starts an App on fake harnesses; configure sets up the env, its fakes included, before the App starts.
func newEnv(t *testing.T, configure ...func(*env)) *env {
	t.Helper()
	return openEnv(t, t.TempDir(), configure...)
}

// openEnv starts a daemon over home, which recovers what it finds there; configure is as for newEnv.
func openEnv(t *testing.T, home string, configure ...func(*env)) *env {
	t.Helper()
	builtins := t.TempDir()
	_ = os.MkdirAll(filepath.Join(builtins, "skills", "hf-pr-notes"), 0o700)
	_ = os.WriteFile(filepath.Join(builtins, "skills", "hf-pr-notes", "SKILL.md"), []byte("---\nname: hf-pr-notes\ndescription: d\n---\n"), 0o600)
	_ = os.MkdirAll(filepath.Join(builtins, "agents"), 0o700)
	e := &env{t: t, clock: &fakeClock{now: time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)}, wake: &fakeWake{},
		home: home, paths: NewPaths(home, t.TempDir(), builtins), claude: &fakeHarness{id: domain.HarnessClaudeCode},
		codex: &fakeHarness{id: domain.HarnessCodex}}
	e.start(t, configure...)
	return e
}

// start runs a new App on the env's data directory, with adapters of its own as a new daemon process has; configure
// runs once they exist, before the App starts.
func (e *env) start(t *testing.T, configure ...func(*env)) {
	t.Helper()
	tasks, _ := fsstore.NewTasks(e.paths.Tasks)
	templates, _ := fsstore.NewTasks(e.paths.Templates)
	state, _ := fsstore.NewState(e.paths.State)
	execs, _ := fsstore.NewExecutions(e.paths.Executions)
	e.records = execs
	e.state = state
	events, _ := eventlog.New(e.paths.Logs, time.Now)
	v, err := schema.New()
	if err != nil {
		t.Fatal(err)
	}
	e.events = newHookedEvents(t, events, v)
	for _, c := range configure {
		c(e)
	}
	harnesses := []ports.HarnessAdapter{e.claude, e.codex}
	for i, h := range harnesses {
		if e.signer != nil && h.ID() == e.signer.ID() {
			harnesses[i] = e.signer
		}
	}
	logger := e.logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	loc := e.location
	if loc == nil {
		loc = time.UTC
	}
	a, err := New(Deps{Paths: e.paths, Version: "test", Revision: e.revision, Dirty: e.dirty, Clock: e.clock,
		Wake: e.wake, Location: loc, Tasks: tasks,
		Templates: templates, State: e.state, Executions: e.records, Events: e.events, Validator: v, Harnesses: harnesses,
		Service: e.service, SystemJobs: e.systemJobs, Workspace: &workspace.Reader{}, TickInterval: time.Hour, QuotaTick: time.Hour, TimeoutUnit: e.timeoutUnit,
		SignInTimeout: e.signInTimeout, HarnessTokens: e.harnessTokens, Identify: e.identify,
		StopDetectionWait: e.stopDetectionWait, StopExecutionsWait: e.stopExecutionsWait,
		StartedByLoginAgent: e.loginAgent, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	e.app = a
	ctx := e.startCtx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Stop(domain.Text{Message: "test done"}) })
}

// restart stops the daemon, if it still runs, and starts a new App on the same data directory, fake clock, time zone,
// and stand-in harnesses, as a daemon restart does; configure is as for newEnv. The scheduler loop of a test ticks
// hourly, so the clock may move before the restart as if the daemon were already down.
func (e *env) restart(t *testing.T, configure ...func(*env)) *env {
	t.Helper()
	e.app.Stop(domain.Text{Message: "restart"})
	n := &env{t: t, clock: e.clock, wake: e.wake, claude: e.claude, codex: e.codex, home: e.home, paths: e.paths,
		location: e.location}
	n.start(t, configure...)
	return n
}

// in is the env with its helpers reporting to t, for a subtest: a helper must not fail its parent test.
func (e *env) in(t *testing.T) *env {
	c := *e
	c.t = t
	return &c
}

// published lists the events of a type the daemon published since it started, from its replay buffer.
func (e *env) published(eventType string) []domain.Event {
	ch, _, cancel := e.app.Subscribe(1)
	defer cancel()
	var out []domain.Event
	for {
		select {
		case ev := <-ch:
			if ev.Type == eventType {
				out = append(out, ev)
			}
		default:
			return out
		}
	}
}

func taskYAML(id string, extra string) string {
	return fmt.Sprintf(`apiVersion: harmflow/v1alpha1
kind: Task
metadata:
  id: %s
  name: Task %s
spec:
  type: general
  prompt: Do the work of %s.
  harness:
    preferred:
      provider: claude-code
%s`, id, id, id, extra)
}

func (e *env) create(id, extra string) {
	e.t.Helper()
	if _, err := e.app.CreateTask(e.t.Context(), TaskInput{YAML: taskYAML(id, extra)}); err != nil {
		e.t.Fatalf("create %s: %v", id, err)
	}
}

// A loaded host can take seconds to run each process an execution starts — a fake harness, a script task's program,
// and the ps and sysctl that identify the program — while the daemon's own work stays fast. poll spends its budget only
// while no fake attempt is running, from Prepare to its parser's Finish, and no script program is, from its attempt's
// start to its end, so a daemon that hangs still fails within the budget. Slow processes stretch it up to
// processCeiling after the daemon's last event, so a run that goes on logging its steps is never cut short, and one
// that stalls is.
const processCeiling = 3 * time.Minute

// poll checks cond every 20 ms until it holds, and reports whether it did.
func (e *env) poll(budget time.Duration, cond func() bool) bool {
	moved, last := time.Now(), time.Now()
	seen := e.events.appended()
	for spent := time.Duration(0); ; time.Sleep(20 * time.Millisecond) {
		if cond() {
			return true
		}
		now := time.Now()
		if !e.claude.running() && !e.codex.running() && !e.programRunning() {
			spent += now.Sub(last)
		}
		if n := e.events.appended(); n != seen {
			seen, moved = n, now
		}
		last = now
		if spent >= budget || now.Sub(moved) >= processCeiling {
			return false
		}
	}
}

// programRunning reports whether a script task's program is running: its attempt started and has not ended.
func (e *env) programRunning() bool {
	e.app.mu.Lock()
	defer e.app.mu.Unlock()
	for _, x := range e.app.executions {
		if at := x.CurrentAttempt(); x.Script != nil && at != nil && at.Outcome == domain.AttemptRunning {
			return true
		}
	}
	return false
}

// wait returns the execution once it has one of the statuses; a final status it does not want fails at once.
func (e *env) wait(id string, want ...domain.ExecutionStatus) ExecutionView {
	e.t.Helper()
	return e.waitWithin(10*time.Second, id, want...)
}

// waitWithin is wait with a budget of its own, for an execution whose end comes later by design, such as after a grace
// period.
func (e *env) waitWithin(budget time.Duration, id string, want ...domain.ExecutionStatus) ExecutionView {
	e.t.Helper()
	var x ExecutionView
	e.poll(budget, func() bool {
		x, _ = e.app.GetExecution(id)
		return slices.Contains(want, x.Status) || x.Status.IsTerminal()
	})
	if !slices.Contains(want, x.Status) {
		e.t.Fatalf("execution %s is %s, want %v", id, x.Status, want)
	}
	return x
}

// prepared waits until the harness has prepared a run. An execution is running before its harness prepares the script,
// so a test that changes the script while a run goes on waits for this first, or the run may take the new script.
func (e *env) prepared(h *fakeHarness) {
	e.t.Helper()
	if !e.poll(10*time.Second, h.running) {
		e.t.Fatalf("%s never prepared a run", h.id)
	}
}

func (e *env) executions(task string) []ExecutionSummary {
	return e.app.ListExecutions(ExecutionFilter{TaskID: task}).Rows
}

// idle waits until the task's execution has returned and freed the task.
func (e *env) idle(task string) {
	e.t.Helper()
	if !e.poll(10*time.Second, func() bool {
		e.app.mu.Lock()
		defer e.app.mu.Unlock()
		_, busy := e.app.running[task]
		return !busy
	}) {
		e.t.Fatalf("task %s is still running", task)
	}
}

const slow = "echo working; sleep 30; echo 'END ok'"

// harmflow-app#700: the command that writes a progress line recording a pull request leaves that pull request as the
// execution's last operation, whether the daemon reads the line before the command ends or after. A command that does
// not name the progress file, and one that starts once the line was read, still become the last operation.
func TestProgressLineKeepsItsPullRequestAsTheLastOperation(t *testing.T) {
	const url = "https://github.com/o/r/pull/9"
	const writer = `E=dir; printf line >> "$E/progress.jsonl"`
	const push = "git push -u origin harmflow/9-x"
	line := `printf '%s\n' '{"type":"pull_request.created","url":"` + url +
		`","number":9,"message":"Opened a draft"}' >> "$P"`
	// Waits until the execution's log has a text, so that the next step follows what the daemon already took in.
	logged := func(text string) string { return `until grep -qF '` + text + `' "$L"; do sleep 0.05; done` }
	for _, tc := range []struct {
		name  string
		steps []string
		want  string
	}{
		{"writer ends after the line is read", []string{"echo 'BEGIN " + writer + "'", line, logged("Opened a draft"),
			"echo RAN"}, "pull_request.created " + url},
		{"writer ends before the line is read", []string{"echo 'BEGIN " + writer + "'", "echo RAN",
			logged("tool.completed"), line, logged("Opened a draft")}, "pull_request.created " + url},
		{"another command ends after the line is read", []string{"echo 'BEGIN " + push + "'", line,
			logged("Opened a draft"), "echo RAN"}, push},
		{"a later command names the progress file", []string{line, logged("Opened a draft"), "echo 'CMD " + writer + "'"},
			writer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.create("progress", "")
			logs := e.app.d.Paths.Logs
			e.claude.setScript(func(ports.RunRequest) string {
				return `P="$HARMFLOW_EXECUTION_DIR/progress.jsonl"; L="` + logs + `/$HARMFLOW_EXECUTION_ID.jsonl"
` + strings.Join(tc.steps, "\n") + "\necho 'END ok'"
			})
			r, _ := e.app.RunTask("progress")
			if x := e.wait(r.ExecutionID, domain.StatusCompleted); x.LastOperation != tc.want {
				t.Errorf("last operation %q, want %q", x.LastOperation, tc.want)
			}
		})
	}
}

// harmflow-app#441: a command the harness declined never ran. Its record and its tool.completed read declined, the
// event is a warning of its own, and the attempt's last operation stays the last command that ran.
func TestDeclinedCommand(t *testing.T) {
	e := newEnv(t)
	e.create("declined", "")
	const pushed, declined = "git push -u origin harmflow/7-x", "python3 /outside/script.py"
	e.claude.setScript(func(ports.RunRequest) string {
		return "echo 'CMD " + pushed + "'; echo 'DECLINED " + declined + "'; echo 'END ok'"
	})
	r, _ := e.app.RunTask("declined")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	if len(x.Commands) != 2 || x.Commands[0].Status != "succeeded" || x.Commands[1].Command != declined ||
		x.Commands[1].Status != "declined" || x.Commands[1].EndedAt == nil || x.Commands[1].ExitCode != nil {
		t.Errorf("commands %+v; want %q succeeded, then %q declined with an end and no exit code", x.Commands, pushed,
			declined)
	}
	if x.LastOperation != pushed {
		t.Errorf("last operation %q, want %q", x.LastOperation, pushed)
	}
	events, _, err := e.app.ExecutionEvents(r.ExecutionID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ends []domain.Event
	for _, ev := range events {
		if ev.Type == domain.EventToolCompleted {
			ends = append(ends, ev)
		}
	}
	if len(ends) != 2 || ends[1].Payload["status"] != "declined" || ends[1].Severity != domain.SeverityWarning ||
		ends[1].MessageKey != "tool_declined" || ends[1].Message != "shell was declined" {
		t.Errorf("tool.completed events %+v; want the second declined, a warning, \"shell was declined\" as "+
			"tool_declined", ends)
	}
}

// harmflow-app#541: a call the harness says it refused only after the call ended, as Claude Code does at the session's
// end, is logged failed, then corrected. Its record reads declined, with no exit code and the time it ended, and the
// log keeps both ends.
func TestCommandCorrectedToDeclined(t *testing.T) {
	e := newEnv(t)
	e.create("corrected", "")
	const refused = "cd /tmp && git push -q -u origin harmflow/7-x 2>&1"
	e.claude.setScript(func(ports.RunRequest) string {
		return "echo 'FAILED " + refused + "'; sleep 0.2; echo 'REFUSED last'; echo 'END ok'"
	})
	r, _ := e.app.RunTask("corrected")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	events, _, err := e.app.ExecutionEvents(r.ExecutionID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ends []domain.Event
	for _, ev := range events {
		if ev.Type == domain.EventToolCompleted {
			ends = append(ends, ev)
		}
	}
	if len(ends) != 2 || ends[0].Payload["status"] != "failed" || ends[1].Payload["status"] != "declined" ||
		ends[1].MessageKey != "tool_declined" {
		t.Fatalf("tool.completed events %+v; want the call failed, then declined as tool_declined", ends)
	}
	if len(x.Commands) != 1 || x.Commands[0].Status != "declined" || x.Commands[0].ExitCode != nil ||
		x.Commands[0].EndedAt == nil {
		t.Fatalf("commands %+v; want %q declined, with an end and no exit code", x.Commands, refused)
	}
	if ended := *x.Commands[0].EndedAt; ended.After(ends[0].Timestamp) {
		t.Errorf("command ended at %v, after its first end was logged at %v; want the time it ended kept", ended,
			ends[0].Timestamp)
	}
}

// harmflow-app#1054: a call Claude Code refuses ends failed, then the session's end corrects it to declined. It never
// ran, so it never becomes the last operation: that stays the last command that ran before it.
func TestCorrectedCallIsNotTheLastOperation(t *testing.T) {
	e := newEnv(t)
	e.create("corrected", "")
	const pushed, refused = "git push -u origin harmflow/7-x", "python3 /outside/script.py"
	e.claude.setScript(func(ports.RunRequest) string {
		return "echo 'CMD " + pushed + "'; echo 'FAILED " + refused + "'; sleep 0.2; echo 'REFUSED last'; echo 'END ok'"
	})
	r, _ := e.app.RunTask("corrected")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	if len(x.Commands) != 2 || x.Commands[0].Command != pushed || x.Commands[0].Status != "succeeded" ||
		x.Commands[1].Command != refused || x.Commands[1].Status != "declined" {
		t.Fatalf("commands %+v; want %q succeeded, then %q declined", x.Commands, pushed, refused)
	}
	if x.LastOperation != pushed {
		t.Errorf("last operation %q, want %q", x.LastOperation, pushed)
	}
}

func TestRunAndReport(t *testing.T) {
	e := newEnv(t)
	e.create("reporter", "")
	e.claude.setScript(func(req ports.RunRequest) string {
		report := `{"outcome":"completed","summary":"opened a draft","workItems":[{"key":"o/r#7","outcome":"completed",` +
			`"pullRequest":{"url":"https://github.com/o/r/pull/9","created":true},"tests":{"status":"failed"}}]}`
		return fmt.Sprintf(`echo '{"type":"work_item.selected","workItem":"o/r#7","message":"Fix it"}' >> %[1]s/progress.jsonl
sleep 1.2; printf '%%s' '%[2]s' > %[1]s/report.json; echo 'END ok'`, req.ExecutionDir, report)
	})
	res, err := e.app.RunTask("reporter")
	if err != nil || res.Outcome != "started" {
		t.Fatalf("run: %v %+v", err, res)
	}
	x := e.wait(res.ExecutionID, domain.StatusCompleted)
	if x.PullRequestURL != "https://github.com/o/r/pull/9" || x.TestsStatus != "failed" || x.WorkItem != "o/r#7" {
		t.Errorf("report not applied: %+v", x.ExecutionSummary)
	}
	// A draft PR with failing tests is completed, and its item stays resumable.
	q := e.app.Queue()
	if len(q.WorkItems) != 1 || q.WorkItems[0].Status != domain.WorkItemInProgress {
		t.Errorf("work items: %+v", q.WorkItems)
	}
	types := map[string]bool{}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline) && !types[domain.EventExecutionCompleted]; {
		events, _, _ := e.app.ExecutionEvents(res.ExecutionID, 0, 0)
		for _, ev := range events {
			types[ev.Type] = true
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, want := range []string{domain.EventExecutionStarted, domain.EventHarnessStarted, domain.EventWorkItemSelected,
		domain.EventPullRequestCreated, domain.EventTestFailed, domain.EventExecutionCompleted} {
		if !types[want] {
			t.Errorf("missing event %s", want)
		}
	}
	// A no_work report is not a failure.
	e.claude.setScript(func(req ports.RunRequest) string {
		return fmt.Sprintf(`printf '{"outcome":"no_work"}' > %s/report.json; echo 'END ok'`, req.ExecutionDir)
	})
	res, _ = e.app.RunTask("reporter")
	e.wait(res.ExecutionID, domain.StatusNoWork)
}

// runOneItemReport runs a stand-in session of the task reporter that selects o/r#7 through progress.jsonl, then writes
// a report whose top level holds outcome and whose one work item, o/r#7, holds item, with its branch and the path of a
// real Git worktree. It waits for the execution to end as want, and returns the workspaces, the worktree's path, and
// the execution.
func runOneItemReport(t *testing.T, outcome, item string, want domain.ExecutionStatus) (*workspaces, string,
	ExecutionView) {
	t.Helper()
	w := newWorkspaces(t)
	w.create("reporter", "")
	p := w.worktree("reporter", "r-7")
	report := `{` + outcome + `"summary":"could not open the pull request","workItems":[{"key":"o/r#7",` + item +
		`,"branch":"harmflow/7-fix","worktreePath":"` + p + `"}]}`
	x := runTask(w.env, "reporter", want, `P="$HARMFLOW_EXECUTION_DIR/progress.jsonl"; L="`+
		w.app.d.Paths.Logs+`/$HARMFLOW_EXECUTION_ID.jsonl"
printf '%s\n' '{"type":"work_item.selected","workItem":"o/r#7","message":"Fix it"}' >> "$P"
until grep -qF 'Fix it' "$L"; do sleep 0.05; done
`+withReport(report))
	if len(x.WorkItems) != 1 || x.WorkItems[0].Branch != "harmflow/7-fix" || x.WorkItems[0].WorktreePath != p {
		t.Errorf("work items of the execution %+v; want o/r#7 with its branch and worktree path %s", x.WorkItems, p)
	}
	return w, p, x
}

// harmflow-app#615: a report whose one work item failed with no pull request ends the execution failed, whatever its
// own outcome says, with a reason that names the item. The item keeps its branch and worktree path, the clean-up keeps
// its worktree while the execution's log is kept, and the log holds the execution's events.
func TestPullRequestNotOpenedFailsTheExecution(t *testing.T) {
	for _, tc := range []struct{ name, outcome string }{
		{"the report completed", `"outcome":"completed",`},
		{"the report with no outcome", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, p, x := runOneItemReport(t, tc.outcome, `"outcome":"failed","tests":{"status":"passed"}`,
				domain.StatusFailed)

			item := ledgerItem(w.env, "reporter", "o/r#7")
			if x.ErrorKey != "pull_request_not_opened" || x.ErrorParams["workItem"] != "o/r#7" ||
				!strings.Contains(x.ErrorMessage, "o/r#7") {
				t.Errorf("error of the execution: %q %v %q; want pull_request_not_opened naming o/r#7", x.ErrorKey,
					x.ErrorParams, x.ErrorMessage)
			}
			if item == nil || item.Status != domain.WorkItemFailed || item.Failures != 1 || item.Branch != "harmflow/7-fix" {
				t.Errorf("o/r#7 in the ledger: %+v; want failed, with one failure and its branch", item)
			}
			keys := w.eventKeys(x.ID, domain.EventExecutionFailed)
			if _, ok := keys[domain.EventWorkItemSelected]; !ok || keys[domain.EventExecutionFailed] != "pull_request_not_opened" {
				t.Errorf("events of the execution by type, with their keys: %v; want its selection, and its end as "+
					"pull_request_not_opened", keys)
			}
			w.present(w.app.CleanWorkspaces(), p, "until its execution's log expires")
		})
	}
}

// harmflow-app#892: a report of several work items, some of them failed with no pull request, never ends the execution
// as a plain success. It needs attention, or fails when the report's outcome is failed or when no item's pull request
// was opened, with a reason under pull_requests_not_opened that names each item not opened. Each such item reads
// failed with one failure and keeps its branch and worktree path, and the clean-up keeps its worktree while the
// execution's log is kept. A report whose items all had their pull request opened, one with failing tests, completes.
func TestPullRequestsNotOpenedOfSeveralWorkItems(t *testing.T) {
	const (
		opened      = `"outcome":"completed","pullRequest":{"url":"https://github.com/o/r/pull/9"}`
		testsFailed = `"outcome":"completed","pullRequest":{"url":"https://github.com/o/r/pull/9"},"tests":{"status":"failed"}`
		notOpened   = `"outcome":"failed","tests":{"status":"passed"}`
	)
	for _, tc := range []struct {
		name, outcome, first, second string
		want                         domain.ExecutionStatus
		notOpened                    []string // the keys the reason names, in the report's order
	}{
		{"one not opened, the report completed", `"outcome":"completed",`, opened, notOpened,
			domain.StatusNeedsAttention, []string{"o/r#2"}},
		{"one not opened, the report with no outcome", "", notOpened, opened, domain.StatusNeedsAttention,
			[]string{"o/r#1"}},
		{"one not opened, the report failed", `"outcome":"failed",`, notOpened, opened, domain.StatusFailed,
			[]string{"o/r#1"}},
		{"none opened", `"outcome":"completed",`, notOpened, notOpened, domain.StatusFailed,
			[]string{"o/r#1", "o/r#2"}},
		{"both opened, one with failing tests", `"outcome":"completed",`, opened, testsFailed, domain.StatusCompleted,
			nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorkspaces(t)
			w.create("reporter", "")
			paths := map[string]string{"o/r#1": w.worktree("reporter", "r-1"), "o/r#2": w.worktree("reporter", "r-2")}
			item := func(key, result string) string {
				return `{"key":"` + key + `",` + result + `,"branch":"harmflow/` + strings.TrimPrefix(key, "o/r#") +
					`-fix","worktreePath":"` + paths[key] + `"}`
			}
			report := `{` + tc.outcome + `"summary":"two items","workItems":[` + item("o/r#1", tc.first) + `,` +
				item("o/r#2", tc.second) + `]}`
			x := runTask(w.env, "reporter", tc.want, selectTwo(w.app.d.Paths.Logs)+withReport(report))

			end := domain.TerminalEventFor(tc.want)
			keys := w.eventKeys(x.ID, end)
			if tc.notOpened == nil {
				if x.ErrorKey != "" {
					t.Errorf("error of the execution: %q %v; want none", x.ErrorKey, x.ErrorParams)
				}
				return
			}
			named := strings.Join(tc.notOpened, ", ")
			if x.ErrorKey != "pull_requests_not_opened" || x.ErrorParams["workItems"] != named ||
				!strings.Contains(x.ErrorMessage, named) {
				t.Errorf("error of the execution: %q %v %q; want pull_requests_not_opened naming %s", x.ErrorKey,
					x.ErrorParams, x.ErrorMessage, named)
			}
			if keys[end] != "pull_requests_not_opened" {
				t.Errorf("events of the execution by type, with their keys: %v; want its end as "+
					"pull_requests_not_opened", keys)
			}
			for _, key := range tc.notOpened {
				branch := "harmflow/" + strings.TrimPrefix(key, "o/r#") + "-fix"
				if got := ledgerItem(w.env, "reporter", key); got == nil || got.Status != domain.WorkItemFailed ||
					got.Failures != 1 || got.Branch != branch {
					t.Errorf("%s in the ledger: %+v; want failed, with one failure and the branch %s", key, got, branch)
				}
				if !slices.ContainsFunc(x.WorkItems, func(r domain.WorkItemResult) bool {
					return r.Key == key && r.Branch == branch && r.WorktreePath == paths[key]
				}) {
					t.Errorf("work items of the execution %+v; want %s with its branch and worktree path %s",
						x.WorkItems, key, paths[key])
				}
			}
			// A failed execution keeps the worktree until its log expires; one that needs attention keeps it longer,
			// until the item ends.
			kept := "until its execution's log expires"
			if tc.want == domain.StatusNeedsAttention {
				kept = "its work item has not ended"
			}
			res := w.app.CleanWorkspaces()
			for _, key := range tc.notOpened {
				w.present(res, paths[key], kept)
			}
		})
	}
}

// An execution's record holds its report's first work item with that item's own pull request, or with none when the
// report gives that item none, never another item's, whatever repository it is in and whichever item the session
// selected last.
func TestRecordPairsItsWorkItemWithItsOwnPullRequest(t *testing.T) {
	const docsPR, appPR = "https://github.com/acme/docs/pull/337", "https://github.com/acme/app/pull/605"
	item := func(key, url string) string {
		if url == "" {
			return `{"key":"` + key + `","outcome":"completed"}`
		}
		return `{"key":"` + key + `","outcome":"completed","pullRequest":{"url":"` + url + `"}}`
	}
	// The session selects both items through progress.jsonl, the report's second one last, and reports once the
	// daemon has logged that selection in the log under {{logs}}.
	const selectBoth = `P="$HARMFLOW_EXECUTION_DIR/progress.jsonl"; L="{{logs}}/$HARMFLOW_EXECUTION_ID.jsonl"
printf '%s\n' '{"type":"work_item.selected","workItem":"acme/docs#337","message":"Select the docs"}' \
	'{"type":"work_item.selected","workItem":"acme/app#605","message":"Select the app"}' >> "$P"
until grep -qF 'Select the app' "$L"; do sleep 0.05; done
`
	for _, tc := range []struct {
		name, progress, first, second, wantURL string
	}{
		{name: "each item with its own pull request", first: item("acme/docs#337", docsPR),
			second: item("acme/app#605", appPR), wantURL: docsPR},
		{name: "the first item without one", first: item("acme/docs#337", ""), second: item("acme/app#605", appPR)},
		{name: "the second item selected last", progress: selectBoth, first: item("acme/docs#337", docsPR),
			second: item("acme/app#605", appPR), wantURL: docsPR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.create("pairing", "")
			script := strings.ReplaceAll(tc.progress, "{{logs}}", e.app.d.Paths.Logs) +
				withReport(`{"outcome":"completed","summary":"two items","workItems":[`+tc.first+`,`+tc.second+`]}`)
			x := runTask(e, "pairing", domain.StatusCompleted, script)
			if x.WorkItem != "acme/docs#337" || x.PullRequestURL != tc.wantURL {
				t.Errorf("record = work item %q, pull request %q, want %q, %q", x.WorkItem, x.PullRequestURL,
					"acme/docs#337", tc.wantURL)
			}
			if len(x.WorkItems) != 2 {
				t.Errorf("record lists %d work items, want the report's 2: %+v", len(x.WorkItems), x.WorkItems)
			}
		})
	}
}

// harmflow-app#615: a draft opened with failing tests is not a pull request left unopened: its execution still ends
// completed, with no error, and its item stays in progress to resume, its worktree kept.
func TestDraftWithFailingTestsCompletesTheExecution(t *testing.T) {
	w, p, x := runOneItemReport(t, `"outcome":"completed",`, `"outcome":"completed",`+
		`"pullRequest":{"url":"https://github.com/o/r/pull/9","created":true},"tests":{"status":"failed"}`,
		domain.StatusCompleted)

	item := ledgerItem(w.env, "reporter", "o/r#7")
	if x.ErrorKey != "" || item == nil || item.Status != domain.WorkItemInProgress {
		t.Errorf("error %q, item %+v; want no error, and the item in progress to resume", x.ErrorKey, item)
	}
	w.present(w.app.CleanWorkspaces(), p, "its work item has not ended")
}

// Each pull request is announced once: one the session announced through progress.jsonl gets no event when its report
// names it again, and one the session did not announce gets one from the report, however many of its work items name
// it.
func TestReportAnnouncesEachPullRequestOnce(t *testing.T) {
	e := newEnv(t)
	e.create("announcer", "")
	const announced, unannounced = "https://github.com/o/r/pull/9", "https://github.com/o/r/pull/10"
	e.claude.setScript(func(req ports.RunRequest) string {
		item := func(key, url string) string {
			return `{"key":"` + key + `","outcome":"completed","pullRequest":{"url":"` + url + `","created":true}}`
		}
		report := `{"outcome":"completed","summary":"opened two drafts","workItems":[` + item("o/r#7", announced) + `,` +
			item("o/r#8", unannounced) + `,` + item("o/r#11", unannounced) + `]}`
		return fmt.Sprintf(`echo '{"type":"pull_request.created","url":"%[3]s","number":9,"workItem":"o/r#7"}' >> %[1]s/progress.jsonl
printf '%%s' '%[2]s' > %[1]s/report.json; echo 'END ok'`, req.ExecutionDir, report, announced)
	})
	res, err := e.app.RunTask("announcer")
	if err != nil || res.Outcome != "started" {
		t.Fatalf("run: %v %+v", err, res)
	}
	e.wait(res.ExecutionID, domain.StatusCompleted)
	e.eventKeys(res.ExecutionID, domain.EventExecutionCompleted)
	events, _, err := e.app.ExecutionEvents(res.ExecutionID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, ev := range events {
		if ev.Type == domain.EventPullRequestCreated {
			url, _ := ev.Payload["url"].(string)
			got[url]++
		}
	}
	if want := map[string]int{announced: 1, unannounced: 1}; !maps.Equal(got, want) {
		t.Errorf("pull_request.created events by URL: %v, want %v", got, want)
	}
}

// A report that omits created does not log an update for a pull request the session announced as opened: its URL keeps
// the one pull_request.created. One the session did not announce still gets its pull_request.updated from the report.
func TestReportWithoutCreatedKeepsAnOpenedPullRequestOpened(t *testing.T) {
	e := newEnv(t)
	e.create("announcer", "")
	const opened, unannounced = "https://github.com/o/r/pull/2", "https://github.com/o/r/pull/3"
	e.claude.setScript(func(req ports.RunRequest) string {
		item := func(key, url string, number int) string {
			return fmt.Sprintf(`{"key":"%s","outcome":"completed","pullRequest":{"number":%d,"url":"%s"}}`, key, number, url)
		}
		report := `{"outcome":"completed","summary":"opened a draft","workItems":[` + item("o/r#1", opened, 2) + `,` +
			item("o/r#4", unannounced, 3) + `]}`
		return fmt.Sprintf(`echo '{"type":"pull_request.created","workItem":"o/r#1","url":"%[3]s","number":2,"branch":"fix/1-x"}' >> %[1]s/progress.jsonl
printf '%%s' '%[2]s' > %[1]s/report.json; echo 'END ok'`, req.ExecutionDir, report, opened)
	})
	res, err := e.app.RunTask("announcer")
	if err != nil || res.Outcome != "started" {
		t.Fatalf("run: %v %+v", err, res)
	}
	e.wait(res.ExecutionID, domain.StatusCompleted)
	e.eventKeys(res.ExecutionID, domain.EventExecutionCompleted)
	events, _, err := e.app.ExecutionEvents(res.ExecutionID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, ev := range events {
		if ev.Type == domain.EventPullRequestCreated || ev.Type == domain.EventPullRequestUpdated {
			url, _ := ev.Payload["url"].(string)
			got[ev.Type+" "+url]++
		}
	}
	want := map[string]int{
		domain.EventPullRequestCreated + " " + opened:      1,
		domain.EventPullRequestUpdated + " " + unannounced: 1,
	}
	if !maps.Equal(got, want) {
		t.Errorf("pull request events by type and URL: %v, want %v", got, want)
	}
}

// An execution's record holds its report's first work item with that item's own tests status, or with none when the
// report gives that item none, never another item's, whichever item the session selected last.
func TestRecordPairsItsWorkItemWithItsOwnTestsStatus(t *testing.T) {
	item := func(key, status string) string {
		if status == "" {
			return `{"key":"` + key + `","outcome":"completed"}`
		}
		return `{"key":"` + key + `","outcome":"completed","tests":{"status":"` + status + `"}}`
	}
	// The session selects both items through progress.jsonl, the report's second one last, and reports once the
	// daemon has logged that selection in the log under {{logs}}.
	const selectBoth = `P="$HARMFLOW_EXECUTION_DIR/progress.jsonl"; L="{{logs}}/$HARMFLOW_EXECUTION_ID.jsonl"
printf '%s\n' '{"type":"work_item.selected","workItem":"acme/docs#337","message":"Select the docs"}' \
	'{"type":"work_item.selected","workItem":"acme/app#605","message":"Select the app"}' >> "$P"
until grep -qF 'Select the app' "$L"; do sleep 0.05; done
`
	for _, tc := range []struct {
		name, progress, first, second, wantStatus string
	}{
		{name: "each item with its own tests status", first: item("acme/docs#337", "passed"),
			second: item("acme/app#605", "failed"), wantStatus: "passed"},
		{name: "the first item without one", first: item("acme/docs#337", ""), second: item("acme/app#605", "failed")},
		{name: "the second item selected last", progress: selectBoth, first: item("acme/docs#337", "passed"),
			second: item("acme/app#605", "failed"), wantStatus: "passed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.create("pairing", "")
			script := strings.ReplaceAll(tc.progress, "{{logs}}", e.app.d.Paths.Logs) +
				withReport(`{"outcome":"completed","summary":"two items","workItems":[`+tc.first+`,`+tc.second+`]}`)
			x := runTask(e, "pairing", domain.StatusCompleted, script)
			if x.WorkItem != "acme/docs#337" || x.TestsStatus != tc.wantStatus {
				t.Errorf("record = work item %q, tests status %q, want %q, %q", x.WorkItem, x.TestsStatus,
					"acme/docs#337", tc.wantStatus)
			}
			if len(x.WorkItems) != 2 {
				t.Errorf("record lists %d work items, want the report's 2: %+v", len(x.WorkItems), x.WorkItems)
			}
		})
	}
}

// harmflow-app#742: an execution's record holds its report's first work item with that item's own repository — the one
// the item gives, else the one the session's selection of it gave, else its key's — or with none when nothing names
// it, never another item's, whichever item the session selected last.
func TestRecordPairsItsWorkItemWithItsOwnRepository(t *testing.T) {
	const app = `{"key":"acme/app#605","repository":"acme/app","outcome":"completed"}`
	// The session selects both items through progress.jsonl, each with its repository, the report's second one last,
	// and reports once the daemon has logged that selection in the log under {{logs}}.
	const selectBoth = `P="$HARMFLOW_EXECUTION_DIR/progress.jsonl"; L="{{logs}}/$HARMFLOW_EXECUTION_ID.jsonl"
printf '%s\n' '{"type":"work_item.selected","workItem":"acme/docs#337","repository":"acme/docs","message":"Select the docs"}' \
	'{"type":"work_item.selected","workItem":"acme/app#605","repository":"acme/app","message":"Select the app"}' >> "$P"
until grep -qF 'Select the app' "$L"; do sleep 0.05; done
`
	for _, tc := range []struct {
		name, progress, first, wantItem, wantRepository string
	}{
		{name: "the first item without a repository", first: `{"key":"acme/docs#337","outcome":"completed"}`,
			wantItem: "acme/docs#337", wantRepository: "acme/docs"},
		{name: "the second item selected last", progress: selectBoth,
			first: `{"key":"acme/docs#337","outcome":"completed"}`, wantItem: "acme/docs#337",
			wantRepository: "acme/docs"},
		{name: "the first item with its own repository",
			first:    `{"key":"acme/docs#337","repository":"acme/handbook","outcome":"completed"}`,
			wantItem: "acme/docs#337", wantRepository: "acme/handbook"},
		{name: "a first item nothing names", first: `{"key":"docs-337","outcome":"completed"}`, wantItem: "docs-337"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.create("pairing", "")
			script := strings.ReplaceAll(tc.progress, "{{logs}}", e.app.d.Paths.Logs) +
				withReport(`{"outcome":"completed","summary":"two items","workItems":[`+tc.first+`,`+app+`]}`)
			x := runTask(e, "pairing", domain.StatusCompleted, script)
			if x.WorkItem != tc.wantItem || x.Repository != tc.wantRepository {
				t.Errorf("record = work item %q, repository %q, want %q, %q", x.WorkItem, x.Repository,
					tc.wantItem, tc.wantRepository)
			}
		})
	}
}

// A conflict the agent met keeps its code in the record, and its log holds it as a warning that a replay returns; the
// execution continues.
func TestConflictingActivityIsLogged(t *testing.T) {
	e := newEnv(t)
	e.create("conflict", "")
	const said = "someone pushed to the work branch; rebased and continued"
	e.claude.setScript(func(req ports.RunRequest) string {
		report := `{"outcome":"completed","summary":"opened a draft","workItems":[{"key":"o/r#7","outcome":"completed"}],` +
			`"warnings":[{"code":"conflicting_activity","message":"` + said + `","repository":"o/r"}]}`
		return fmt.Sprintf(`printf '%%s' '%s' > %s/report.json; echo 'END ok'`, report, req.ExecutionDir)
	})
	r, _ := e.app.RunTask("conflict")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	if len(x.Warnings) != 1 || x.Warnings[0].Code != domain.WarningConflictingActivity ||
		x.Warnings[0].Subject != "o/r" || x.Warnings[0].Message != said {
		t.Errorf("warnings %+v", x.Warnings)
	}
	e.eventKeys(r.ExecutionID, domain.EventExecutionCompleted)
	conflict := func(ev domain.Event) bool {
		return ev.Type == domain.EventWorkItemConflicting && ev.Severity == domain.SeverityWarning && ev.Message == said &&
			ev.Payload["code"] == domain.WarningConflictingActivity && ev.Payload["subject"] == "o/r"
	}
	data, err := os.ReadFile(filepath.Join(e.home, "logs", r.ExecutionID+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var logged []domain.Event
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var ev domain.Event
		if json.Unmarshal([]byte(line), &ev) == nil && conflict(ev) {
			logged = append(logged, ev)
		}
	}
	if len(logged) != 1 {
		t.Fatalf("%d conflict events in the log, want 1:\n%s", len(logged), data)
	}
	// A log opened afresh, as after the daemon restarts, replays it from the file.
	fresh, _ := eventlog.New(filepath.Join(e.home, "logs"), time.Now)
	replayed, _, err := fresh.Replay(r.ExecutionID, 0, 0)
	if err != nil || !slices.ContainsFunc(replayed, func(ev domain.Event) bool { return ev.ID == logged[0].ID && conflict(ev) }) {
		t.Errorf("the replay lacks the conflict (%v): %+v", err, replayed)
	}
	var contract struct {
		Defs struct {
			EventType struct{ Enum []string } `json:"eventType"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(contracts.EventSchema, &contract); err != nil ||
		!slices.Contains(contract.Defs.EventType.Enum, domain.EventWorkItemConflicting) {
		t.Errorf("%s is not an event type of the contract (%v)", domain.EventWorkItemConflicting, err)
	}
}

// harmflow-app#388: a conflict whose warning names a work item is logged under that item, and the record keeps it
// beside the code, the repository, and the message, whatever order the session selected the items in. A warning that
// names none belongs to the report's only work item, and to none when the report has several: never to the item the
// session selected last.
func TestConflictingActivityNamesItsWorkItem(t *testing.T) {
	const said = "someone pushed to the work branch; rebased and continued"
	for _, tc := range []struct {
		name     string
		selected []string // the work items the session selects, in order, which are the report's
		named    string   // the work item the warning names
		want     string   // the work item of the event and of the recorded warning
	}{
		{"named first, selected first", []string{"o/r#1", "o/r#2"}, "o/r#1", "o/r#1"},
		{"named first, selected last", []string{"o/r#2", "o/r#1"}, "o/r#1", "o/r#1"},
		{"none named, one work item", []string{"o/r#1"}, "", "o/r#1"},
		{"none named, two work items", []string{"o/r#1", "o/r#2"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.create("conflict", "")
			e.claude.setScript(func(req ports.RunRequest) string {
				var lines, items []string
				for _, key := range tc.selected {
					lines = append(lines, `{"type":"work_item.selected","workItem":"`+key+`","repository":"o/r","message":"Fix it"}`)
					items = append(items, `{"key":"`+key+`","repository":"o/r","outcome":"completed"}`)
				}
				warning := `{"code":"conflicting_activity","message":"` + said + `","repository":"o/r"`
				if tc.named != "" {
					warning += `,"workItem":"` + tc.named + `"`
				}
				report := `{"outcome":"completed","summary":"opened the drafts","workItems":[` + strings.Join(items, ",") +
					`],"warnings":[` + warning + `}]}`
				return fmt.Sprintf(`printf '%%s\n' '%[2]s' >> %[1]s/progress.jsonl
printf '%%s' '%[3]s' > %[1]s/report.json; echo 'END ok'`, req.ExecutionDir, strings.Join(lines, `' '`), report)
			})
			r, err := e.app.RunTask("conflict")
			if err != nil {
				t.Fatalf("RunTask(conflict): %v", err)
			}
			x := e.wait(r.ExecutionID, domain.StatusCompleted)
			if first := tc.selected[0]; x.WorkItem != first {
				t.Errorf("GetExecution(%s).WorkItem = %q, want %q, the report's first", x.ID, x.WorkItem, first)
			}
			if len(x.Warnings) != 1 || x.Warnings[0].Code != domain.WarningConflictingActivity ||
				x.Warnings[0].Subject != "o/r" || x.Warnings[0].Message != said || x.Warnings[0].WorkItem != tc.want {
				t.Errorf("GetExecution(%s).Warnings = %+v, want one %s for o/r saying %q, of work item %q", x.ID,
					x.Warnings, domain.WarningConflictingActivity, said, tc.want)
			}
			e.eventKeys(r.ExecutionID, domain.EventExecutionCompleted)
			events, _, err := e.app.ExecutionEvents(r.ExecutionID, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			var logged []domain.Event
			for _, ev := range events {
				if ev.Type == domain.EventWorkItemConflicting {
					logged = append(logged, ev)
				}
			}
			if len(logged) != 1 || logged[0].WorkItemID != tc.want || logged[0].Message != said {
				t.Errorf("%s events = %+v, want one saying %q, of work item %q", domain.EventWorkItemConflicting, logged,
					said, tc.want)
			}
		})
	}
}

// An unprotected base branch's warning, as the worktree skill writes it — a progress line, the report's warning, or
// both — reaches the record once with the skill's message, and the log once as a warning that a replay returns; the
// execution continues.
func TestUnprotectedBaseBranchIsWarnedOnce(t *testing.T) {
	const (
		noProtection = "main has no branch protection; merges without review are possible"
		noReview     = "main requires a pull request but no approving review; merges without review are possible"
	)
	for _, tc := range []struct {
		name             string
		message          string
		progress, report bool
	}{
		{"no protection, both forms", noProtection, true, true},
		{"no approving review, both forms", noReview, true, true},
		{"no protection, progress line only", noProtection, true, false},
		{"no protection, report only", noProtection, false, true},
		{"no approving review, progress line only", noReview, true, false},
		{"no approving review, report only", noReview, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			x, data, logged := e.unprotectedRun(tc.message, tc.progress, tc.report)
			if len(x.Warnings) != 1 || x.Warnings[0].Code != domain.WarningRepositoryUnprotected ||
				x.Warnings[0].Subject != "o/r" || x.Warnings[0].Message != tc.message {
				t.Errorf("GetExecution(%s).Warnings = %+v, want one %s for o/r saying %q", x.ID, x.Warnings,
					domain.WarningRepositoryUnprotected, tc.message)
			}
			if len(logged) != 1 {
				t.Fatalf("%d %s events in the log, want 1:\n%s", len(logged), domain.EventRepositoryUnprotected, data)
			}
			if logged[0].Severity != domain.SeverityWarning || logged[0].Message != tc.message {
				t.Errorf("logged %+v, want a warning saying %q", logged[0], tc.message)
			}
			// A log opened afresh, as after the daemon restarts, replays it from the file.
			fresh, err := eventlog.New(filepath.Join(e.home, "logs"), time.Now)
			if err != nil {
				t.Fatal(err)
			}
			replayed, _, err := fresh.Replay(x.ID, 0, 0)
			if err != nil || !slices.ContainsFunc(replayed, func(ev domain.Event) bool {
				return ev.ID == logged[0].ID && ev.Type == domain.EventRepositoryUnprotected &&
					ev.Severity == domain.SeverityWarning && ev.Message == tc.message
			}) {
				t.Errorf("Replay(%s, 0, 0) = %+v, %v, want the warning among them", x.ID, replayed, err)
			}
		})
	}
	var contract struct {
		Defs struct {
			EventType struct{ Enum []string } `json:"eventType"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(contracts.EventSchema, &contract); err != nil ||
		!slices.Contains(contract.Defs.EventType.Enum, domain.EventRepositoryUnprotected) {
		t.Errorf("%s is not an event type of the contract (%v)", domain.EventRepositoryUnprotected, err)
	}
}

// A session whose base branch is protected writes neither form of the warning, and its execution gets no such warning
// in its record or its log.
func TestProtectedBaseBranchIsNotWarned(t *testing.T) {
	e := newEnv(t)
	x, data, logged := e.unprotectedRun("", false, false)
	if slices.ContainsFunc(x.Warnings, func(w domain.Warning) bool { return w.Code == domain.WarningRepositoryUnprotected }) {
		t.Errorf("GetExecution(%s).Warnings = %+v, want none with code %s", x.ID, x.Warnings,
			domain.WarningRepositoryUnprotected)
	}
	if len(logged) != 0 {
		t.Errorf("%d %s events in the log, want none:\n%s", len(logged), domain.EventRepositoryUnprotected, data)
	}
}

// unprotectedRun runs a session that writes a progress line, then the unprotected base branch's warning saying message
// as a progress line, as the report's warning, both, or neither. It returns the completed execution, its JSONL log,
// and the repository.unprotected events that log holds.
func (e *env) unprotectedRun(message string, progress, report bool) (ExecutionView, []byte, []domain.Event) {
	e.t.Helper()
	e.create("unprotected", "")
	e.claude.setScript(func(req ports.RunRequest) string {
		script := fmt.Sprintf(`echo '{"type":"step.started","phase":"preparing","message":"Reading the task context"}' >> %s/progress.jsonl
`, req.ExecutionDir)
		if progress {
			script += fmt.Sprintf(`echo '{"type":"repository.unprotected","repository":"o/r","message":"%s"}' >> %s/progress.jsonl
`, message, req.ExecutionDir)
		}
		warnings := ""
		if report {
			warnings = `,"warnings":[{"code":"repository_unprotected","message":"` + message + `","repository":"o/r"}]`
		}
		summary := `{"outcome":"completed","summary":"opened a draft","workItems":[{"key":"o/r#7","outcome":"completed"}]` +
			warnings + `}`
		return script + fmt.Sprintf(`printf '%%s' '%s' > %s/report.json; echo 'END ok'`, summary, req.ExecutionDir)
	})
	r, err := e.app.RunTask("unprotected")
	if err != nil {
		e.t.Fatalf("RunTask(unprotected): %v", err)
	}
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	e.eventKeys(r.ExecutionID, domain.EventExecutionCompleted)
	data, err := os.ReadFile(filepath.Join(e.home, "logs", r.ExecutionID+".jsonl"))
	if err != nil {
		e.t.Fatal(err)
	}
	var logged []domain.Event
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var ev domain.Event
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Type == domain.EventRepositoryUnprotected {
			logged = append(logged, ev)
		}
	}
	return x, data, logged
}

// Every event the use cases append follows event.schema.json. hookedEvents checks each one in every test; this one
// runs a success, a failover, a cancellation, and a no_work outcome, and makes sure each was checked.
func TestEventsFitTheirSchema(t *testing.T) {
	e := newEnv(t)
	e.create("succeeds", "")
	e.create("fails-over", "    fallback:\n      candidates:\n        - provider: codex\n")
	e.create("cancelled", "")
	e.create("finds-nothing", "")
	e.claude.setScript(func(req ports.RunRequest) string {
		switch {
		case strings.Contains(req.Prompt, "fails-over"):
			return "echo 'END quota'"
		case strings.Contains(req.Prompt, "cancelled"):
			return slow
		case strings.Contains(req.Prompt, "finds-nothing"):
			return fmt.Sprintf(`printf '{"outcome":"no_work"}' > %s/report.json; echo 'END ok'`, req.ExecutionDir)
		}
		return "echo 'Working on it'; echo 'END ok'"
	})
	e.codex.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	ids := map[string]string{}
	for _, task := range []string{"succeeds", "fails-over", "cancelled", "finds-nothing"} {
		r, err := e.app.RunTask(task)
		if err != nil || r.Outcome != "started" {
			t.Fatalf("run %s: %v %+v", task, err, r)
		}
		ids[task] = r.ExecutionID
	}
	e.wait(ids["cancelled"], domain.StatusRunning)
	if err := e.app.CancelExecution(ids["cancelled"]); err != nil {
		t.Fatal(err)
	}
	e.wait(ids["succeeds"], domain.StatusCompleted)
	if x := e.wait(ids["fails-over"], domain.StatusCompleted); x.HarnessSwitches != 1 {
		t.Errorf("the failover switched %d times", x.HarnessSwitches)
	}
	e.wait(ids["cancelled"], domain.StatusCancelled)
	e.wait(ids["finds-nothing"], domain.StatusNoWork)
	// A record reads its final status before its terminal event is appended.
	want := map[string]int{domain.EventExecutionCreated: 4, domain.EventHarnessMessage: 1,
		domain.EventHarnessQuotaExhausted: 1, domain.EventHarnessSwitched: 1, domain.EventExecutionCompleted: 2,
		domain.EventExecutionCancelled: 1, domain.EventExecutionNoWork: 1}
	var checked map[string]int
	enough := e.poll(10*time.Second, func() bool {
		checked = e.events.checkedTypes()
		for typ, n := range want {
			if checked[typ] < n {
				return false
			}
		}
		return true
	})
	if !enough {
		t.Errorf("events checked against the schema, by type: %v; want at least %v", checked, want)
	}
}

// A task never runs twice at once; one firing waits and the next coalesce into it.
func TestOverlapQueueCoalesces(t *testing.T) {
	e := newEnv(t)
	e.create("busy", "")
	e.claude.setScript(func(ports.RunRequest) string { return slow })
	first, _ := e.app.RunTask("busy")
	e.wait(first.ExecutionID, domain.StatusRunning)
	e.prepared(e.claude)
	second, _ := e.app.RunTask("busy")
	third, _ := e.app.RunTask("busy")
	fourth, _ := e.app.RunTask("busy")
	if second.Outcome != "queued" || third.Outcome != "coalesced" || fourth.Outcome != "coalesced" ||
		third.ExecutionID != second.ExecutionID {
		t.Fatalf("got %+v %+v %+v", second, third, fourth)
	}
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	if err := e.app.CancelExecution(first.ExecutionID); err != nil {
		t.Fatal(err)
	}
	e.wait(first.ExecutionID, domain.StatusCancelled)
	e.wait(second.ExecutionID, domain.StatusCompleted)
	if n := len(e.executions("busy")); n != 2 {
		t.Errorf("%d executions, want 2", n)
	}
}

// With skip, an overlapping firing is dropped and logged.
func TestOverlapSkip(t *testing.T) {
	e := newEnv(t)
	e.create("skipper", "  concurrency:\n    overlappingRuns: skip\n")
	e.claude.setScript(func(ports.RunRequest) string { return slow })
	first, _ := e.app.RunTask("skipper")
	e.wait(first.ExecutionID, domain.StatusRunning)
	if r, _ := e.app.RunTask("skipper"); r.Outcome != "skipped" {
		t.Fatalf("got %+v", r)
	}
	// The dropped firing is in the log of the execution it was skipped for, so it outlives the replay buffer.
	events, _, err := e.app.ExecutionEvents(first.ExecutionID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var skipped []domain.Event
	for _, ev := range events {
		if ev.Type == domain.EventFiringSkipped {
			skipped = append(skipped, ev)
		}
	}
	if len(skipped) != 1 || skipped[0].Payload["trigger"] != string(domain.TriggerManual) {
		t.Errorf("firing.skipped in the running execution's log: %+v", skipped)
	}
	_ = e.app.CancelExecution(first.ExecutionID)
	e.wait(first.ExecutionID, domain.StatusCancelled)
	if n := len(e.executions("skipper")); n != 1 {
		t.Errorf("%d executions, want 1", n)
	}
}

// With skip, a firing that comes while a script task's program runs is dropped, and the running execution's log records
// it.
func TestScriptOverlapSkip(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	e.createScript("skipper", fmt.Sprintf("  script:\n    command: [/bin/sh, -c, \"echo $$ > %s/pid; sleep 600\"]\n"+
		"  concurrency:\n    overlappingRuns: skip\n  execution:\n    cancelGraceSeconds: 1\n", dir))
	first, err := e.app.RunTask("skipper")
	if err != nil || first.Outcome != "started" {
		t.Fatalf("RunTask(skipper) = %+v, %v, want started", first, err)
	}
	waitForPid(t, filepath.Join(dir, "pid"))
	if r, _ := e.app.RunTask("skipper"); r.Outcome != "skipped" {
		t.Fatalf("RunTask(skipper) while its program runs = %+v, want skipped", r)
	}
	events, _, err := e.app.ExecutionEvents(first.ExecutionID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var skipped []domain.Event
	for _, ev := range events {
		if ev.Type == domain.EventFiringSkipped {
			skipped = append(skipped, ev)
		}
	}
	if len(skipped) != 1 || skipped[0].Payload["trigger"] != string(domain.TriggerManual) {
		t.Errorf("firing.skipped in the running execution's log = %+v, want one for the manual run", skipped)
	}
	if err := e.app.CancelExecution(first.ExecutionID); err != nil {
		t.Fatal(err)
	}
	e.wait(first.ExecutionID, domain.StatusCancelled)
	e.idle("skipper")
	if n := len(e.executions("skipper")); n != 1 {
		t.Errorf("%d executions, want 1", n)
	}
}

// Different tasks run in parallel on the same harness; cancelling one leaves the others.
func TestParallelTasksAndIsolatedCancel(t *testing.T) {
	e := newEnv(t)
	for _, id := range []string{"a", "b", "c"} {
		e.create(id, "")
	}
	e.claude.setScript(func(ports.RunRequest) string { return slow })
	var ids []string
	for _, id := range []string{"a", "b", "c"} {
		r, _ := e.app.RunTask(id)
		ids = append(ids, r.ExecutionID)
	}
	for _, id := range ids {
		e.wait(id, domain.StatusRunning)
	}
	_ = e.app.CancelExecution(ids[0])
	e.wait(ids[0], domain.StatusCancelled)
	for _, id := range ids[1:] {
		if x, _ := e.app.GetExecution(id); x.Status != domain.StatusRunning {
			t.Errorf("%s is %s after cancelling another task", id, x.Status)
		}
		_ = e.app.CancelExecution(id)
	}
}

// A script task runs at the same time as a general task, and cancelling either execution leaves the other running to
// its own end. The program and the harness each wait for a gate file of their own, a minute at most.
func TestScriptTaskRunsBesideAnotherTask(t *testing.T) {
	e := newEnv(t)
	gates := t.TempDir()
	wait := func(gate string) string {
		return fmt.Sprintf("i=0; while [ ! -e %s ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done",
			filepath.Join(gates, gate))
	}
	e.createScript("script", fmt.Sprintf("  script:\n    command: [/bin/sh, -c, %q]\n  execution:\n    cancelGraceSeconds: 1\n",
		wait("script")))
	e.create("general", "")
	e.claude.setScript(func(ports.RunRequest) string { return "echo working; " + wait("general") + "; echo 'END ok'" })
	open := func(gate string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(gates, gate), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	start := func() (script, general string) {
		t.Helper()
		for _, id := range []string{"script", "general"} {
			r, err := e.app.RunTask(id)
			if err != nil || r.Outcome != "started" {
				t.Fatalf("RunTask(%s) = %+v, %v, want started", id, r, err)
			}
			if id == "script" {
				script = r.ExecutionID
			} else {
				general = r.ExecutionID
			}
		}
		e.wait(script, domain.StatusRunning)
		e.wait(general, domain.StatusRunning)
		e.prepared(e.claude)
		return script, general
	}

	// Cancelling the script task's execution leaves the general task's running, and it completes.
	script, general := start()
	if err := e.app.CancelExecution(script); err != nil {
		t.Fatal(err)
	}
	e.wait(script, domain.StatusCancelled)
	e.idle("script")
	if x, _ := e.app.GetExecution(general); x.Status != domain.StatusRunning {
		t.Errorf("the general task's execution is %s after cancelling the script task's, want running", x.Status)
	}
	open("general")
	e.wait(general, domain.StatusCompleted)
	e.idle("general")

	// Cancelling the general task's execution leaves the script task's running, and its program completes.
	if err := os.Remove(filepath.Join(gates, "general")); err != nil {
		t.Fatal(err)
	}
	script, general = start()
	if err := e.app.CancelExecution(general); err != nil {
		t.Fatal(err)
	}
	e.wait(general, domain.StatusCancelled)
	e.idle("general")
	if x, _ := e.app.GetExecution(script); x.Status != domain.StatusRunning {
		t.Errorf("the script task's execution is %s after cancelling the general task's, want running", x.Status)
	}
	open("script")
	if x := e.wait(script, domain.StatusCompleted); x.Script == nil || x.Script.ExitCode == nil || *x.Script.ExitCode != 0 {
		t.Errorf("the script task's record = %+v, want the program's exit code 0", x.Script)
	}
	e.idle("script")
}

// Three tasks run at once on the same harness; one fails when its harness exits with an error, and the other two keep
// running, then complete, their records and attempts untouched by the failure.
func TestFailureLeavesTheOthersRunning(t *testing.T) {
	e := newEnv(t)
	tasks := []string{"a", "b", "c"}
	for _, id := range tasks {
		e.create(id, "")
	}
	// Each attempt waits for its gate file, a minute at most; b's harness then exits with an error.
	gates := t.TempDir()
	e.claude.setScript(func(req ports.RunRequest) string {
		gate, end := "done", "echo 'END ok'"
		if req.Prompt == "Do the work of b." {
			gate, end = "fail", "echo 'the harness crashed' >&2; exit 3"
		}
		return fmt.Sprintf("echo working; i=0; while [ ! -e %s ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done; %s",
			filepath.Join(gates, gate), end)
	})
	open := func(gate string) {
		if err := os.WriteFile(filepath.Join(gates, gate), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ids := map[string]string{}
	for _, id := range tasks {
		r, err := e.app.RunTask(id)
		if err != nil || r.Outcome != "started" {
			t.Fatalf("run %s: %v %+v", id, err, r)
		}
		ids[id] = r.ExecutionID
	}
	for _, id := range tasks {
		e.wait(ids[id], domain.StatusRunning)
	}

	open("fail")
	failed := e.wait(ids["b"], domain.StatusFailed)
	if len(failed.Attempts) != 1 || failed.Attempts[0].Outcome != domain.AttemptFailed {
		t.Errorf("the failed execution's attempts: %+v", failed.Attempts)
	}
	for _, id := range []string{"a", "c"} {
		if x, _ := e.app.GetExecution(ids[id]); x.Status != domain.StatusRunning {
			t.Errorf("%s is %s after another task failed", id, x.Status)
		}
	}

	open("done")
	for _, id := range []string{"a", "c"} {
		x := e.wait(ids[id], domain.StatusCompleted)
		if x.ErrorMessage != "" || x.CancelRequestedAt != nil || x.HarnessSwitches != 0 || len(x.Attempts) != 1 ||
			x.Attempts[0].Harness != domain.HarnessClaudeCode || x.Attempts[0].Outcome != domain.AttemptSucceeded ||
			x.Attempts[0].ErrorMessage != "" {
			t.Errorf("%s after another task failed: error %q, attempts %+v", id, x.ErrorMessage, x.Attempts)
		}
		events, _, err := e.app.ExecutionEvents(ids[id], 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range events {
			if ev.Type == domain.EventExecutionFailed || ev.Severity == domain.SeverityError {
				t.Errorf("%s's log holds %s: %s", id, ev.Type, ev.Message)
			}
		}
		if n := len(e.executions(id)); n != 1 {
			t.Errorf("%s has %d executions, want 1", id, n)
		}
	}
}

// Cancelling a's execution ends the helper its harness started, which daemonized and carries a's execution id, as
// gpg-agent does, and names it in a's log. b's execution, which used that helper, keeps running: its next use fails,
// as a gpg signature would, and it goes on to complete. The test binary stands in for the helper, as its environment
// can be read, and a FIFO for the helper's socket: a use opens it without waiting, so once the helper, the FIFO's only
// reader, is gone, the use fails at once.
func TestCancelLeavesRunningAnExecutionWhoseHelperItEnded(t *testing.T) {
	needProcessTable(t)
	e := newEnv(t)
	e.create("a", "  execution:\n    cancelGraceSeconds: 1\n")
	e.create("b", "")
	dir := t.TempDir()
	fifo, uses, agentFile, harnessFile, gate := filepath.Join(dir, "agent"), filepath.Join(dir, "uses"),
		filepath.Join(dir, "agent.pid"), filepath.Join(dir, "harness.pid"), filepath.Join(dir, "go")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("Mkfifo(%s): %v", fifo, err)
	}
	e.claude.setScript(func(req ports.RunRequest) string {
		if req.Prompt == "Do the work of a." {
			// The harness writes its pid once the helper's first half has exited, so launchd has adopted the helper.
			return fmt.Sprintf(`%s=daemonize APP_FIFO='%s' APP_USES='%s' APP_PIDFILE='%s' '%s'; echo $$ > '%s'; `+
				`echo working; sleep 300`, helperVariable, fifo, uses, agentFile, os.Args[0], harnessFile)
		}
		// Each use writes one line to the helper; it waits for the gate, a minute at most, between the two.
		return fmt.Sprintf(`use() { perl -MFcntl -e 'sysopen(F, $ARGV[0], O_WRONLY|O_NONBLOCK) && `+
			`syswrite(F, "$ARGV[1]\n") or exit 1' '%[1]s' "$1"; }; `+
			`if use first; then echo 'used the helper'; else echo 'the helper failed'; fi; `+
			`i=0; while [ ! -e '%[2]s' ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done; `+
			`if use second; then echo 'used the helper'; else echo 'the helper failed'; fi; echo 'END ok'`, fifo, gate)
	})
	a, err := e.app.RunTask("a")
	if err != nil || a.Outcome != "started" {
		t.Fatalf("run a: %v %+v", err, a)
	}
	helper := waitForPid(t, agentFile)
	gone := false
	t.Cleanup(func() {
		if !gone {
			_ = syscall.Kill(helper, syscall.SIGKILL)
		}
	})
	waitForPid(t, harnessFile)
	b, err := e.app.RunTask("b")
	if err != nil || b.Outcome != "started" {
		t.Fatalf("run b: %v %+v", err, b)
	}
	e.wait(a.ExecutionID, domain.StatusRunning)
	e.wait(b.ExecutionID, domain.StatusRunning)
	if !e.poll(10*time.Second, func() bool {
		data, _ := os.ReadFile(uses)
		return string(data) == "first\n"
	}) {
		data, _ := os.ReadFile(uses)
		t.Fatalf("the helper recorded %q, want b's first use", data)
	}

	if err := e.app.CancelExecution(a.ExecutionID); err != nil {
		t.Fatal(err)
	}
	e.wait(a.ExecutionID, domain.StatusCancelled)
	if alive(helper) {
		t.Fatalf("the helper %d, which a's harness started and which carries a's id, survived a's cancel", helper)
	}
	gone = true
	events, _, err := e.app.ExecutionEvents(a.ExecutionID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(os.Args[0])
	if len(name) > 16 {
		name = name[:16]
	}
	named := false
	for _, ev := range events {
		named = named || ev.Type == domain.EventProcessEnded && ev.MessageKey == "process_ended" &&
			fmt.Sprint(ev.Payload["pid"]) == strconv.Itoa(helper) && ev.Payload["executable"] == name
	}
	if !named {
		t.Errorf("a's log does not name the helper %d, %s, among the processes it ended: %+v", helper, name, events)
	}
	if x, _ := e.app.GetExecution(b.ExecutionID); x.Status != domain.StatusRunning {
		t.Fatalf("b is %s once the helper it used is gone, want running", x.Status)
	}

	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	x := e.wait(b.ExecutionID, domain.StatusCompleted)
	if x.ErrorMessage != "" || x.CancelRequestedAt != nil || x.HarnessSwitches != 0 || len(x.Attempts) != 1 ||
		x.Attempts[0].Outcome != domain.AttemptSucceeded || x.Attempts[0].ErrorMessage != "" {
		t.Errorf("b after the helper it used was ended: error %q, attempts %+v", x.ErrorMessage, x.Attempts)
	}
	events, _, err = e.app.ExecutionEvents(b.ExecutionID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, ev := range events {
		if ev.Type == domain.EventExecutionFailed || ev.Severity == domain.SeverityError {
			t.Errorf("b's log holds %s: %s", ev.Type, ev.Message)
		}
		if ev.Type == domain.EventHarnessMessage && strings.Contains(ev.Message, "helper") {
			said = append(said, ev.Message)
		}
	}
	if want := []string{"used the helper", "the helper failed"}; !slices.Equal(said, want) {
		t.Errorf("b's harness said %q, want %q: its second use did not fail once the helper was gone", said, want)
	}
	if data, _ := os.ReadFile(uses); string(data) != "first\n" {
		t.Errorf("the helper recorded %q, want b's first use alone", data)
	}
}

// A harness that exits on its own keeps the outcome its exit gives, though a cancel comes while the process it left
// running, which ignores SIGTERM, is ended over the grace period; that process is gone once the execution ends.
//
// $! is the subshell the harness forks, which ignores SIGTERM only once it has run its trap, and the daemon sends
// SIGTERM to what the harness left as soon as the harness exits. Under load the harness could exit before that trap
// ran: the subshell died of the SIGTERM, nothing was left for the grace period, and the execution ended before the
// cancel came. So the subshell marks its trap in place before it execs sleep, and the harness polls for the mark, 100
// times at most, before it writes the child's pid and exits; a trap never set fails the wait for that pid rather than
// the cancel.
func TestHarnessExitKeepsItsOutcomeThroughACancel(t *testing.T) {
	e := newEnv(t)
	e.create("late", "  execution:\n    cancelGraceSeconds: 2\n")
	dir := t.TempDir()
	e.claude.setScript(func(ports.RunRequest) string {
		return fmt.Sprintf("(trap '' TERM; : > %[1]s/trapped; exec sleep 600) >/dev/null 2>&1 & c=$!; i=0; "+
			"while [ ! -e %[1]s/trapped ] && [ $i -lt 100 ]; do sleep 0.05; i=$((i+1)); done; "+
			"[ -e %[1]s/trapped ] && echo $c > %[1]s/child; echo $$ > %[1]s/harness; echo 'END ok'", dir)
	})
	r, err := e.app.RunTask("late")
	if err != nil || r.Outcome != "started" {
		t.Fatalf("run late: %v %+v", err, r)
	}
	child := waitForPid(t, filepath.Join(dir, "child"))
	waitReaped(t, waitForPid(t, filepath.Join(dir, "harness")))
	if err := e.app.CancelExecution(r.ExecutionID); err != nil {
		t.Fatal(err)
	}
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	e.idle("late")
	if len(x.Attempts) != 1 || x.Attempts[0].Outcome != domain.AttemptSucceeded {
		t.Errorf("attempts %+v", x.Attempts)
	}
	if alive(child) {
		t.Errorf("the background child %d survived the harness's exit", child)
	}
}

// An execution cancelled or dropped while it is still queued never runs, even when its task was already claimed for
// it: fire and startQueued claim the task before the executor leaves queued.
func TestCancelBeforeItStarts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel func(e *env, id string) error
	}{
		{"cancelled", func(e *env, id string) error { return e.app.CancelExecution(id) }},
		{"disabled", func(e *env, _ string) error { _, err := e.app.SetEnabled(t.Context(), "early", false); return err }},
		{"deleted", func(e *env, _ string) error { _, err := e.app.DeleteTask("early"); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.create("early", "")
			var once sync.Once
			e.events.setHook(func(ev domain.Event) {
				// fire announces the execution after it claimed the task and before the executor starts.
				if ev.Type == domain.EventExecutionCreated {
					once.Do(func() {
						if err := tc.cancel(e, ev.ExecutionID); err != nil {
							t.Error(err)
						}
					})
				}
			})
			r, err := e.app.RunTask("early")
			if err != nil || r.Outcome != "started" {
				t.Fatalf("run: %v %+v", err, r)
			}
			e.idle("early")
			x, _ := e.app.GetExecution(r.ExecutionID)
			e.claude.mu.Lock()
			prompts := len(e.claude.prompts)
			e.claude.mu.Unlock()
			if x.Status != domain.StatusCancelled || x.StartedAt != nil || len(x.Attempts) != 0 || prompts != 0 {
				t.Errorf("the harness ran for a cancelled execution: status %s, started at %v, %d attempts, %d prompts",
					x.Status, x.StartedAt, len(x.Attempts), prompts)
			}
		})
	}
}

// Quota on the preferred harness fails over to the fallback in the same execution.
func TestQuotaFailover(t *testing.T) {
	e := newEnv(t)
	e.create("failover", "    fallback:\n      candidates:\n        - provider: codex\n")
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'END quota'" })
	e.codex.setScript(func(req ports.RunRequest) string { return "echo 'END ok'" })
	r, _ := e.app.RunTask("failover")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	if len(x.Attempts) != 2 || x.Attempts[0].Outcome != domain.AttemptQuotaExhausted || x.Attempts[1].Harness != domain.HarnessCodex ||
		x.HarnessSwitches != 1 {
		t.Fatalf("attempts: %+v", x.Attempts)
	}
	// The alternative gets the same prompt; the summary of the previous attempt is in its context.
	if got := e.codex.prompts[len(e.codex.prompts)-1]; got != "Do the work of failover." {
		t.Errorf("prompt %q", got)
	}
	// With the switch used up, a second quota has no alternative and the execution ends out of quota, not failed.
	e.codex.setScript(func(ports.RunRequest) string { return "echo 'END quota'" })
	r, _ = e.app.RunTask("failover")
	x = e.wait(r.ExecutionID, domain.StatusOutOfQuota)
	if !strings.Contains(x.ErrorMessage, "no alternative") {
		t.Errorf("error %q", x.ErrorMessage)
	}
}

// harmflow-app#212: a network failure is recorded as one, in the record on disk too, and does not fail over even with a
// fallback configured, as the specification asks.
func TestNetworkFailureRecordedWithoutFailover(t *testing.T) {
	e := newEnv(t)
	e.create("offline", "    fallback:\n      candidates:\n        - provider: codex\n")
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'END network'" })
	e.codex.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	r, _ := e.app.RunTask("offline")
	x := e.wait(r.ExecutionID, domain.StatusFailed)
	if len(x.Attempts) != 1 || x.Attempts[0].Outcome != domain.AttemptNetworkFailed || x.HarnessSwitches != 0 {
		t.Fatalf("attempts %+v, %d switches", x.Attempts, x.HarnessSwitches)
	}
	e.codex.mu.Lock()
	prompts := len(e.codex.prompts)
	e.codex.mu.Unlock()
	if prompts != 0 {
		t.Errorf("Codex got %d prompts", prompts)
	}
	events, _, _ := e.app.ExecutionEvents(r.ExecutionID, 0, 0)
	for _, ev := range events {
		if ev.Type == domain.EventHarnessSwitched {
			t.Errorf("a %s event followed the network failure", ev.Type)
		}
	}
	e.idle("offline")
	data, err := os.ReadFile(filepath.Join(e.home, "state", "executions", r.ExecutionID+".json"))
	var saved domain.Execution
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil || len(saved.Attempts) != 1 || saved.Attempts[0].Outcome != domain.AttemptNetworkFailed {
		t.Errorf("the record on disk lacks the network outcome (%v):\n%s", err, data)
	}
}

// harmflow-app#442: a harness's notice that its requirements override a setting HarmFlow ran it with does not stop the
// attempt. The execution completes, carries one warning that quotes the notice with no key of its own, and logs it at
// warning severity.
func TestSettingOverriddenIsAWarning(t *testing.T) {
	e := newEnv(t)
	e.create("overridden", "")
	notice := "Configured value for `approval_policy` is disallowed by requirements; falling back to required value " +
		"OnRequest. Details: invalid value for `approval_policy`: `Never` is not in the allowed set [OnRequest, UnlessTrusted]"
	// The same notice twice records one warning; the single quotes keep the backquotes literal.
	e.claude.setScript(func(ports.RunRequest) string {
		return fmt.Sprintf("echo 'OVERRIDE %[1]s'; echo 'OVERRIDE %[1]s'; echo working; echo 'END ok'", notice)
	})
	res, err := e.app.RunTask("overridden")
	if err != nil {
		t.Fatalf("RunTask(overridden) = %v, want no error", err)
	}
	x := e.wait(res.ExecutionID, domain.StatusCompleted)
	want := []domain.Warning{{Code: domain.WarningOther, Text: domain.Text{Message: notice}}}
	if !reflect.DeepEqual(x.Warnings, want) {
		t.Errorf("warnings %+v, want %+v", x.Warnings, want)
	}
	var logged []domain.Event
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline) && len(logged) == 0; {
		events, _, _ := e.app.ExecutionEvents(res.ExecutionID, 0, 0)
		for _, ev := range events {
			if ev.Type == domain.EventHarnessOutput && ev.Message == notice {
				logged = append(logged, ev)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(logged) != 1 || logged[0].Severity != domain.SeverityWarning || logged[0].MessageKey != "" {
		t.Errorf("events quoting the notice %+v, want one %s at warning severity with no key", logged,
			domain.EventHarnessOutput)
	}
}

// harmflow-app#250: a Codex that cannot reach its provider waits for the network until the execution's timeout ends
// it. The attempt records a network failure, the timeline shows the wait once, the execution fails for its timeout, and
// no failover follows, even with a fallback configured.
func TestNetworkWaitUntilTheTimeout(t *testing.T) {
	e := newEnv(t, func(e *env) { e.timeoutUnit = time.Second })
	doc := strings.Replace(taskYAML("waiting", "    fallback:\n      candidates:\n        - provider: claude-code\n"+
		"  execution:\n    timeoutMinutes: 2\n    cancelGraceSeconds: 1\n"), "provider: claude-code", "provider: codex", 1)
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: doc}); err != nil {
		t.Fatal(err)
	}
	e.codex.setScript(func(ports.RunRequest) string {
		return "echo 'WAIT network'; echo 'WAIT network'; echo 'WAIT network'; sleep 30"
	})
	r, _ := e.app.RunTask("waiting")
	x := e.wait(r.ExecutionID, domain.StatusFailed)
	if x.ErrorKey != "execution_timed_out" {
		t.Errorf("the execution failed with %q (%s), want execution_timed_out", x.ErrorKey, x.ErrorMessage)
	}
	if len(x.Attempts) != 1 || x.Attempts[0].Harness != domain.HarnessCodex ||
		x.Attempts[0].Outcome != domain.AttemptNetworkFailed || x.HarnessSwitches != 0 {
		t.Fatalf("attempts %+v, %d switches", x.Attempts, x.HarnessSwitches)
	}
	e.claude.mu.Lock()
	prompts := len(e.claude.prompts)
	e.claude.mu.Unlock()
	if prompts != 0 {
		t.Errorf("Claude Code got %d prompts", prompts)
	}
	events, _, _ := e.app.ExecutionEvents(r.ExecutionID, 0, 0)
	waits := 0
	for _, ev := range events {
		switch ev.Type {
		case domain.EventHarnessSwitched:
			t.Errorf("a %s event followed the wait for the network", ev.Type)
		case domain.EventHarnessNetworkWaiting:
			waits++
			if ev.Severity != domain.SeverityWarning || ev.Message != "Reconnecting... waiting for network" {
				t.Errorf("the wait's event: %+v", ev)
			}
		}
	}
	if waits != 1 {
		t.Errorf("%d %s events, want 1", waits, domain.EventHarnessNetworkWaiting)
	}
}

// requests keeps what a fake harness received for each attempt, leaving out validation's policy check, which prepares
// with no prompt.
type requests struct {
	mu   sync.Mutex
	sent []ports.RunRequest
}

func (q *requests) add(req ports.RunRequest) {
	if req.Prompt == "" {
		return
	}
	q.mu.Lock()
	q.sent = append(q.sent, req)
	q.mu.Unlock()
}

func (q *requests) all() []ports.RunRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.sent)
}

// promptCount is how many attempts the harness was prepared for.
func (f *fakeHarness) promptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.prompts)
}

// eventCounts counts an execution's logged events by type, and keeps the last one of each.
func (e *env) eventCounts(executionID string) (map[string]int, map[string]domain.Event) {
	e.t.Helper()
	events, _, err := e.app.ExecutionEvents(executionID, 0, 0)
	if err != nil {
		e.t.Fatalf("ExecutionEvents(%s): %v", executionID, err)
	}
	counts, last := map[string]int{}, map[string]domain.Event{}
	for _, ev := range events {
		counts[ev.Type]++
		last[ev.Type] = ev
	}
	return counts, last
}

const codexFallback = "    fallback:\n      candidates:\n        - provider: codex\n"

// harmflow-app#473: each profile's ephemeral setting reaches its own attempt. Claude Code, whose profile leaves it out,
// runs ephemeral; the Codex fallback whose profile sets ephemeral false is asked to keep its session. The session Codex
// keeps is an event of the execution's log, at info, with its id and folder.
func TestKeptSessionReachesTheAttemptAndTheLog(t *testing.T) {
	e := newEnv(t)
	e.create("kept", codexFallback+"          ephemeral: false\n")
	var q requests
	e.claude.setScript(func(req ports.RunRequest) string { q.add(req); return "echo 'END quota'" })
	e.codex.setScript(func(req ports.RunRequest) string {
		q.add(req)
		if req.KeepSession {
			return "echo 'KEPT thread-1 /codex/sessions'; echo 'END ok'"
		}
		return "echo 'END ok'"
	})
	r, _ := e.app.RunTask("kept")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	sent := q.all()
	if len(sent) != 2 || len(x.Attempts) != 2 || x.Attempts[1].Harness != domain.HarnessCodex {
		t.Fatalf("%d requests, attempts %+v; want 2, the second on Codex", len(sent), x.Attempts)
	}
	if sent[0].KeepSession || !sent[1].KeepSession {
		t.Errorf("KeepSession of the attempts = %t, %t; want false for Claude Code, true for Codex",
			sent[0].KeepSession, sent[1].KeepSession)
	}
	events, _, err := e.app.ExecutionEvents(r.ExecutionID, 0, 0)
	if err != nil {
		t.Fatalf("ExecutionEvents(%s): %v", r.ExecutionID, err)
	}
	var kept []domain.Event
	for _, ev := range events {
		if ev.MessageKey == "harness_session_kept" {
			kept = append(kept, ev)
		}
	}
	if len(kept) != 1 || kept[0].Type != domain.EventHarnessOutput || kept[0].Severity != domain.SeverityInfo ||
		kept[0].Payload["sessionId"] != "thread-1" || kept[0].Payload["sessionDir"] != "/codex/sessions" ||
		kept[0].Params["folder"] != "/codex/sessions" {
		t.Errorf("harness_session_kept events = %+v, want one at info naming thread-1 and /codex/sessions", kept)
	}
}

// harmflow-app#215: Claude Code exhausts its quota and Codex, its only fallback, is not ready. The execution fails,
// never completes, says that no alternative was available and why, and notifies the user natively. The executor checks
// a harness only as it is about to run it, so the quota is recorded as a switch first (HarnessSwitches 1 and a
// harness.switched event); Codex is then found not ready, and the reason the execution gives is Codex's, unavailable,
// while harness.quota_exhausted keeps Claude Code's.
func TestQuotaWithNoReadyAlternative(t *testing.T) {
	e := newEnv(t)
	e.create("stranded", codexFallback)
	e.codex.mu.Lock()
	e.codex.unavailable = true
	e.codex.mu.Unlock()
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'END quota'" })
	r, _ := e.app.RunTask("stranded")
	x := e.wait(r.ExecutionID, domain.StatusFailed)
	e.idle("stranded") // the notice is decided once the execution has returned
	if len(x.Attempts) != 1 || x.Attempts[0].Harness != domain.HarnessClaudeCode ||
		x.Attempts[0].Outcome != domain.AttemptQuotaExhausted || x.HarnessSwitches != 1 {
		t.Fatalf("attempts %+v, %d switches; want one quota-exhausted Claude Code attempt and 1 switch", x.Attempts,
			x.HarnessSwitches)
	}
	if x.ErrorKey != "no_alternative_harness_detail" || !strings.Contains(x.ErrorMessage, "no alternative harness is available") ||
		!strings.Contains(x.ErrorMessage, "codex is unavailable: codex is not signed in") {
		t.Errorf("the execution's error is %q (%s), want no_alternative_harness_detail naming Codex's sign-in",
			x.ErrorMessage, x.ErrorKey)
	}
	if e.codex.promptCount() != 0 {
		t.Errorf("Codex got %d prompts, want 0", e.codex.promptCount())
	}
	counts, last := e.eventCounts(r.ExecutionID)
	for _, typ := range []string{domain.EventHarnessQuotaExhausted, domain.EventHarnessSwitched,
		domain.EventHarnessUnavailable, domain.EventHarnessNoAlternative, domain.EventExecutionFailed} {
		if counts[typ] != 1 {
			t.Errorf("%d %s events, want 1", counts[typ], typ)
		}
	}
	if counts[domain.EventExecutionCompleted] != 0 {
		t.Errorf("an execution.completed event was logged")
	}
	if ev := last[domain.EventHarnessQuotaExhausted]; ev.Harness != domain.HarnessClaudeCode {
		t.Errorf("%s names %q, want %s", ev.Type, ev.Harness, domain.HarnessClaudeCode)
	}
	if ev := last[domain.EventHarnessUnavailable]; ev.Harness != domain.HarnessCodex {
		t.Errorf("%s names %q, want %s", ev.Type, ev.Harness, domain.HarnessCodex)
	}
	none := last[domain.EventHarnessNoAlternative]
	if none.Severity != domain.SeverityError || none.Payload["harness"] != domain.HarnessCodex ||
		none.Payload["reason"] != string(domain.ClassHarnessUnavailable) {
		t.Errorf("%s = %+v, want an error naming Codex, unavailable", none.Type, none)
	}
	var notices []Notification
	for _, n := range e.app.Notifications(false) {
		if n.EventType == domain.EventHarnessNoAlternative && n.ExecutionID == r.ExecutionID {
			notices = append(notices, n)
		}
	}
	if len(notices) != 1 || notices[0].Severity != "error" || notices[0].Body == "" {
		t.Errorf("notices of %s = %+v, want one error notice", domain.EventHarnessNoAlternative, notices)
	}
}

// harmflow-app#215: a Claude Code attempt that ends signed out fails over to Codex, which completes the execution.
func TestSignedOutDuringAnAttemptFailsOver(t *testing.T) {
	e := newEnv(t)
	e.create("signed-out", codexFallback)
	e.claude.setScript(func(ports.RunRequest) string { return "echo working; echo 'END unavailable'" })
	e.codex.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	r, _ := e.app.RunTask("signed-out")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	if len(x.Attempts) != 2 || x.HarnessSwitches != 1 ||
		x.Attempts[0].Harness != domain.HarnessClaudeCode || x.Attempts[0].Outcome != domain.AttemptHarnessUnavailable ||
		x.Attempts[1].Harness != domain.HarnessCodex || x.Attempts[1].Outcome != domain.AttemptSucceeded {
		t.Fatalf("attempts %+v, %d switches; want Claude Code signed out, then Codex succeeding", x.Attempts,
			x.HarnessSwitches)
	}
	counts, last := e.eventCounts(r.ExecutionID)
	switched := last[domain.EventHarnessSwitched]
	if counts[domain.EventHarnessSwitched] != 1 || switched.Payload["from"] != domain.HarnessClaudeCode ||
		switched.Payload["to"] != domain.HarnessCodex || switched.Payload["reason"] != string(domain.ClassHarnessUnavailable) {
		t.Errorf("%d %s events, the last %+v; want one from Claude Code to Codex for harness_unavailable",
			counts[domain.EventHarnessSwitched], domain.EventHarnessSwitched, switched)
	}
}

// harmflow-app#215: with Codex configured as a fallback, neither an attempt that reaches the execution's timeout nor
// one that fails with a task error fails over: the execution fails after one attempt, with no harness.switched event.
func TestNoFailoverOnATimeoutOrATaskError(t *testing.T) {
	for _, c := range []struct {
		name, script string
		outcome      domain.AttemptOutcome
		key, message string // the execution's error
	}{
		{"timeout", "echo working; sleep 30", domain.AttemptTimedOut, "execution_timed_out", "the execution timeout elapsed"},
		{"task error", "echo working; echo 'END error'", domain.AttemptFailed, "", "exit 0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, func(e *env) { e.timeoutUnit = time.Second })
			e.create("stay", codexFallback+"  execution:\n    timeoutMinutes: 2\n    cancelGraceSeconds: 1\n")
			e.claude.setScript(func(ports.RunRequest) string { return c.script })
			e.codex.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
			r, _ := e.app.RunTask("stay")
			x := e.wait(r.ExecutionID, domain.StatusFailed)
			if len(x.Attempts) != 1 || x.Attempts[0].Harness != domain.HarnessClaudeCode ||
				x.Attempts[0].Outcome != c.outcome || x.HarnessSwitches != 0 {
				t.Fatalf("attempts %+v, %d switches; want one Claude Code attempt %s and no switch", x.Attempts,
					x.HarnessSwitches, c.outcome)
			}
			if x.ErrorKey != c.key || x.ErrorMessage != c.message {
				t.Errorf("the execution's error is %q (%q), want %q (%q)", x.ErrorMessage, x.ErrorKey, c.message, c.key)
			}
			if n := e.codex.promptCount(); n != 0 {
				t.Errorf("Codex got %d prompts, want 0", n)
			}
			if counts, _ := e.eventCounts(r.ExecutionID); counts[domain.EventHarnessSwitched] != 0 {
				t.Errorf("%d %s events, want 0", counts[domain.EventHarnessSwitched], domain.EventHarnessSwitched)
			}
		})
	}
}

// harmflow-app#215, harmflow-app#755: one timeout covers every attempt of an execution. The first attempt exhausts its
// quota and fails over, and the alternative, which outlives SIGTERM, is asked to stop when the same timeout elapses,
// and killed once its grace is over, so its attempt records SIGKILL's exit code, 137. A timeout started afresh for the
// alternative would ask it to stop no earlier than the quota plus the timeout, and end the execution no earlier than
// that plus the grace: the quota's 3 s later than one timeout does on both counts.
//
// The first attempt reports its quota once it reads the line the test writes 3 s in, so its shell's start counts
// within those 3 s, not after them, and no sleep has to start. The rest of the timeout's 8 s is for the alternative's
// process to start and trap SIGTERM, or nothing tests its grace. The timeout is no longer so that 50 runs, which show
// the test holds under the load of a full test run, fit within go test's default 10 minutes, about 9 s each.
//
// The margins. Between the timeout and SIGTERM, and between SIGKILL and the execution's end, the daemon starts no
// process: it ends the alternative's tree from the process table it reads in its own process, or by its group where it
// cannot read one, then records the end, which wait sees within its 20 ms poll. Its delays there are a goroutine's wait
// for a CPU, which the stress run's two busy processes per core lengthen to tens of milliseconds, not the seconds a
// loaded host takes to start a process. stopMargin, 1 s, leaves room for many times that past the timeout before
// SIGTERM; endMargin, 1.5 s, past the timeout and its grace, adds room for the kill, the reap, and the record. Both
// stay below the quota's 3 s, so a stop or an end that a fresh timeout, or a stop delayed by the quota's offset, would
// bring fails. stampLag allows for a file's modification time, which Linux takes from a clock that ticks every few
// milliseconds, reading earlier than the instant Go's clock would.
func TestOneTimeoutAcrossAFailover(t *testing.T) {
	const timeout, grace, quotaAfter = 8 * time.Second, time.Second, 3 * time.Second
	const stopMargin, endMargin, stampLag = time.Second, 1500 * time.Millisecond, 20 * time.Millisecond
	e := newEnv(t, func(e *env) { e.timeoutUnit = time.Second })
	e.create("shared", codexFallback+"  execution:\n    timeoutMinutes: 8\n    cancelGraceSeconds: 1\n")
	dir := t.TempDir()
	fifo := filepath.Join(dir, "quota")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("Mkfifo(%s): %v", fifo, err)
	}
	// Read-write, so the open does not wait for the shell, and the shell's own open does not wait for the test.
	feed, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open %s: %v", fifo, err)
	}
	t.Cleanup(func() { _ = feed.Close() }) // a reader still waiting then reads the end of the file
	e.claude.setScript(func(ports.RunRequest) string { return fmt.Sprintf("read quota < %s; echo 'END quota'", fifo) })
	// Codex's shell traps SIGTERM to record when it came in the file term, and its sleep ignores SIGTERM, so the
	// attempt lasts until SIGKILL. The sleep runs in the background: a shell runs a trap only once its foreground
	// command ends, but a trapped signal makes wait return at once, and the loop waits again while the sleep runs.
	e.codex.setScript(func(ports.RunRequest) string {
		return fmt.Sprintf("trap ': > %[1]s/term' TERM; echo $$ > %[1]s/codex; echo working; "+
			"(trap '' TERM; exec sleep 30) & while kill -0 $! 2>/dev/null; do wait $!; done; echo 'END ok'", dir)
	})
	began := time.Now()
	r, _ := e.app.RunTask("shared")
	time.Sleep(quotaAfter - time.Since(began))
	// Taken before the write: the first attempt cannot read the line, and so end, any earlier.
	quota := time.Since(began)
	if _, err := feed.WriteString("quota\n"); err != nil {
		t.Fatalf("write %s: %v", fifo, err)
	}
	x := e.wait(r.ExecutionID, domain.StatusFailed)
	elapsed := time.Since(began)
	if len(x.Attempts) != 2 {
		t.Fatalf("%d attempts %+v, the quota %s in; want 2: the quota did not fail over before the timeout",
			len(x.Attempts), x.Attempts, quota)
	}
	if x.ErrorKey != "execution_timed_out" || x.HarnessSwitches != 1 {
		t.Errorf("the execution failed with %q (%s) after %d switches, want execution_timed_out after 1", x.ErrorMessage,
			x.ErrorKey, x.HarnessSwitches)
	}
	if at := x.Attempts[1]; at.Harness != domain.HarnessCodex || at.Outcome != domain.AttemptTimedOut || at.EndedAt == nil {
		t.Errorf("Codex's attempt %+v, want it ended, timed out", at)
	}
	if c := x.Attempts[1].ExitCode; c == nil || *c != 137 {
		got := "none"
		if c != nil {
			got = strconv.Itoa(*c)
		}
		t.Errorf("Codex's attempt recorded exit code %s, want 137, SIGKILL's once its grace was over", got)
	}
	// Codex's shell writes its pid once it traps SIGTERM, so the file is there when the execution ends unless the
	// timeout's SIGTERM ended the shell as it started.
	trapped, err := os.Stat(filepath.Join(dir, "codex"))
	if err != nil {
		t.Fatalf("Codex's pid file: %v, the quota %s in; want it written before the timeout, once Codex trapped SIGTERM",
			err, quota)
	}
	term, err := os.Stat(filepath.Join(dir, "term"))
	if err != nil {
		t.Fatalf("Codex's SIGTERM file: %v, the quota %s in; want it written when the timeout asked Codex to stop", err,
			quota)
	}
	stopped := term.ModTime().Sub(began)
	t.Logf("the quota %s in, Codex trapping SIGTERM %s in, asked to stop %s in, and the execution ended %s in", quota,
		trapped.ModTime().Sub(began), stopped, elapsed)
	if stopped < timeout-stampLag || stopped >= timeout+stopMargin {
		t.Errorf("Codex was asked to stop %s in, the quota %s in; want from %s, the timeout, to before %s, the "+
			"timeout and its margin, well before %s, the mark of a timeout started afresh", stopped, quota, timeout,
			timeout+stopMargin, quota+timeout)
	}
	if elapsed < timeout+grace || elapsed >= timeout+grace+endMargin {
		t.Errorf("the execution ended after %s, the quota %s in; want from %s, the timeout and its grace, to before "+
			"%s, those and the margin, well before %s, the earliest end of a timeout started afresh", elapsed, quota,
			timeout+grace, timeout+grace+endMargin, quota+timeout+grace)
	}
	if pid := waitForPid(t, filepath.Join(dir, "codex")); alive(pid) {
		t.Errorf("Codex's process %d outlived the execution", pid)
	}
}

// harmflow-app#216: after a quota failover from Claude Code, Codex runs with the permissions, work directory, and
// additional directories of the first attempt, its issue task's repository among them, and, with the sandbox turned
// on, its prepared sandbox is workspace-write over the same directories.
func TestFailoverKeepsThePermissions(t *testing.T) {
	e := newEnv(t)
	turnOnTheSandbox(t, e)
	work := filepath.Join(e.app.Paths().UserHome, "worktree")
	repo := mkdir(t, filepath.Join(e.app.Paths().UserHome, "repo"))
	doc := strings.Replace(taskYAML("confined", codexFallback+"  workspace:\n    path: "+work+"\n"+
		"  permissions:\n    profile: workspace_write\n    restrictToWorkspace: true\n"+
		fmt.Sprintf("  github:\n    repositories:\n      - name: o/r\n        localPath: %q\n", repo)),
		"type: general", "type: github", 1)
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: doc}); err != nil {
		t.Fatalf("CreateTask(confined): %v", err)
	}
	var q requests
	e.claude.setScript(func(req ports.RunRequest) string { q.add(req); return "echo 'END quota'" })
	e.codex.setScript(func(req ports.RunRequest) string { q.add(req); return "echo 'END ok'" })
	r, _ := e.app.RunTask("confined")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	sent := q.all()
	if len(sent) != 2 || len(x.Attempts) != 2 || x.Attempts[1].Harness != domain.HarnessCodex {
		t.Fatalf("%d requests, attempts %+v; want 2, the second on Codex", len(sent), x.Attempts)
	}
	first, second := sent[0], sent[1]
	if !first.Sandbox || !second.Sandbox {
		t.Errorf("the attempts' requests ask for the sandbox %v and %v, want true for both", first.Sandbox, second.Sandbox)
	}
	if p := first.Permissions; p.Profile != domain.ProfileWorkspaceWrite || p.RestrictToWorkspace == nil ||
		!*p.RestrictToWorkspace {
		t.Errorf("the first attempt's permissions %+v, want workspace_write restricted to the workspace", p)
	}
	if !reflect.DeepEqual(second.Permissions, first.Permissions) {
		t.Errorf("the second attempt's permissions %+v, want the first's %+v", second.Permissions, first.Permissions)
	}
	resolved, _ := domain.ResolvePath(work)
	if first.WorkDir != resolved || second.WorkDir != first.WorkDir {
		t.Errorf("work directories %q and %q, want %q for both", first.WorkDir, second.WorkDir, resolved)
	}
	resolvedRepo, _ := domain.ResolvePath(repo)
	if want := []string{resolvedRepo}; !slices.Equal(first.AdditionalDirs, want) ||
		!slices.Equal(second.AdditionalDirs, first.AdditionalDirs) {
		t.Errorf("additional directories %q and %q, want %q for both", first.AdditionalDirs, second.AdditionalDirs, want)
	}
	info := ports.HarnessInfo{Path: "codex", Features: map[string]bool{"app-server": true}}
	inv, out, err := (&codex.Adapter{Home: t.TempDir()}).Prepare(info, second)
	if err != nil {
		t.Fatalf("codex Prepare(second attempt): %v", err)
	}
	// The app server reads the thread's settings from the session's first request, which the parser writes.
	in := &lineRecorder{}
	if err := out.(ports.Conversation).Begin(in); err != nil {
		t.Fatal(err)
	}
	out.Line([]byte(`{"id":1,"result":{}}`))
	thread := in.String()
	for _, want := range []string{`"sandbox":"workspace-write"`, `"cwd":"` + second.WorkDir + `"`, `"` + resolvedRepo + `"`} {
		if !strings.Contains(thread, want) || inv.Dir != second.WorkDir {
			t.Errorf("codex Prepare(second attempt) sent %s in %s, want %s", thread, inv.Dir, want)
		}
	}
}

// turnOnTheSandbox turns on the experimental setting that runs each AI tool in its own sandbox.
func turnOnTheSandbox(t *testing.T, e *env) {
	t.Helper()
	on := true
	if _, err := e.app.UpdateSettings(SettingsPatch{HarnessSandbox: &on}); err != nil {
		t.Fatalf("UpdateSettings(harnessSandbox: true): %v", err)
	}
}

// harmflow-app#1163: an attempt asks its harness for no sandbox while the experimental setting is off, its default,
// and for the sandbox once the setting is turned on.
func TestAttemptsAskForTheSandboxOnlyWhenTheSettingIsOn(t *testing.T) {
	e := newEnv(t)
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: taskYAML("plain", "")}); err != nil {
		t.Fatalf("CreateTask(plain): %v", err)
	}
	var q requests
	e.claude.setScript(func(req ports.RunRequest) string { q.add(req); return "echo 'END ok'" })
	r, _ := e.app.RunTask("plain")
	e.wait(r.ExecutionID, domain.StatusCompleted)
	turnOnTheSandbox(t, e)
	r, _ = e.app.RunTask("plain")
	e.wait(r.ExecutionID, domain.StatusCompleted)
	sent := q.all()
	if len(sent) != 2 || sent[0].Sandbox || !sent[1].Sandbox {
		var asked []bool
		for _, req := range sent {
			asked = append(asked, req.Sandbox)
		}
		t.Errorf("the attempts asked for the sandbox %v, want [false true]", asked)
	}
}

// lineRecorder stands in for a harness's stdin, keeping what was written.
type lineRecorder struct {
	mu sync.Mutex
	b  strings.Builder
}

func (r *lineRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.b.Write(p)
}

func (r *lineRecorder) Close() error { return nil }

func (r *lineRecorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.b.String()
}

// harmflow-app#1025: after a quota failover from Codex, Claude Code runs with the permissions, work directory, and
// additional directories of the first attempt, and, with the sandbox turned on, its adapter prepares it with its
// sandbox on, over the same directories, with restrictToWorkspace enforced: the shell stays confined as Codex confined
// it.
func TestFailoverToClaudeCodeKeepsTheRestriction(t *testing.T) {
	e := newEnv(t)
	turnOnTheSandbox(t, e)
	work := filepath.Join(e.app.Paths().UserHome, "worktree")
	repo := mkdir(t, filepath.Join(e.app.Paths().UserHome, "repo"))
	doc := strings.Replace(strings.Replace(taskYAML("confined", "    fallback:\n      candidates:\n"+
		"        - provider: claude-code\n  workspace:\n    path: "+work+"\n"+
		"  permissions:\n    profile: workspace_write\n    restrictToWorkspace: true\n"+
		fmt.Sprintf("  github:\n    repositories:\n      - name: o/r\n        localPath: %q\n", repo)),
		"type: general", "type: github", 1), "provider: claude-code", "provider: codex", 1)
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: doc}); err != nil {
		t.Fatalf("CreateTask(confined): %v", err)
	}
	var q requests
	e.codex.setScript(func(req ports.RunRequest) string { q.add(req); return "echo 'END quota'" })
	e.claude.setScript(func(req ports.RunRequest) string { q.add(req); return "echo 'END ok'" })
	r, _ := e.app.RunTask("confined")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	sent := q.all()
	if len(sent) != 2 || len(x.Attempts) != 2 || x.Attempts[0].Harness != domain.HarnessCodex ||
		x.Attempts[1].Harness != domain.HarnessClaudeCode {
		t.Fatalf("%d requests, attempts %+v; want 2, the first on Codex and the second on Claude Code", len(sent), x.Attempts)
	}
	first, second := sent[0], sent[1]
	if !first.Sandbox || !second.Sandbox {
		t.Errorf("the attempts' requests ask for the sandbox %v and %v, want true for both", first.Sandbox, second.Sandbox)
	}
	if p := first.Permissions; p.Profile != domain.ProfileWorkspaceWrite || p.RestrictToWorkspace == nil ||
		!*p.RestrictToWorkspace {
		t.Errorf("the first attempt's permissions %+v, want workspace_write restricted to the workspace", p)
	}
	if !reflect.DeepEqual(second.Permissions, first.Permissions) {
		t.Errorf("the second attempt's permissions %+v, want the first's %+v", second.Permissions, first.Permissions)
	}
	resolved, _ := domain.ResolvePath(work)
	if first.WorkDir != resolved || second.WorkDir != first.WorkDir {
		t.Errorf("work directories %q and %q, want %q for both", first.WorkDir, second.WorkDir, resolved)
	}
	resolvedRepo, _ := domain.ResolvePath(repo)
	if want := []string{resolvedRepo}; !slices.Equal(first.AdditionalDirs, want) ||
		!slices.Equal(second.AdditionalDirs, first.AdditionalDirs) {
		t.Errorf("additional directories %q and %q, want %q for both", first.AdditionalDirs, second.AdditionalDirs, want)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // no settings of the user's own widen the sandbox
	info := ports.HarnessInfo{Path: "claude", Version: claudecode.SandboxMinVersion, Features: map[string]bool{}}
	second.Env = []string{"PATH=/bin"}
	inv, _, err := (&claudecode.Adapter{Home: t.TempDir()}).Prepare(info, second)
	if err != nil {
		t.Fatalf("claudecode Prepare(second attempt): %v", err)
	}
	settings, ok := "", false
	for i, arg := range inv.Args {
		if arg == "--settings" && i+1 < len(inv.Args) {
			settings, ok = inv.Args[i+1], true
		}
	}
	var parsed struct {
		Sandbox struct {
			Enabled bool `json:"enabled"`
		} `json:"sandbox"`
	}
	if !ok || json.Unmarshal([]byte(settings), &parsed) != nil || !parsed.Sandbox.Enabled {
		t.Errorf("claudecode Prepare(second attempt) args %q, want --settings with the sandbox enabled", inv.Args)
	}
	if inv.Dir != second.WorkDir || !strings.Contains(strings.Join(inv.Args, " "), "--add-dir "+resolvedRepo) {
		t.Errorf("claudecode Prepare(second attempt) runs in %q with args %q, want %q and --add-dir %s", inv.Dir,
			inv.Args, second.WorkDir, resolvedRepo)
	}
	found := false
	for _, r := range inv.Restrictions {
		if r.Name == "restrictToWorkspace" {
			found = true
			if !r.Enforced {
				t.Errorf("claudecode Prepare(second attempt) restrictToWorkspace = %+v, want enforced", r)
			}
		}
	}
	if !found {
		t.Errorf("claudecode Prepare(second attempt) restrictions %+v, want restrictToWorkspace", inv.Restrictions)
	}
}

// harmflow-app#216: the first attempt writes a file in the workspace, then exhausts its quota. The second runs in the
// same directory with the file present, and receives the task's prompt, its agents and skills resolved for Codex, and
// the summary of the first attempt.
func TestFailoverKeepsTheWorkspaceAndInput(t *testing.T) {
	e := newEnv(t)
	e.create("handover", codexFallback+"  agents: [user-agent]\n  skills: [user-skill, hf-pr-notes]\n")
	var q requests
	e.claude.setScript(func(req ports.RunRequest) string {
		q.add(req)
		return "echo draft > notes.txt; echo 'Wrote notes.txt'; echo 'END quota'"
	})
	// Codex succeeds only if it finds the first attempt's file where it runs.
	e.codex.setScript(func(req ports.RunRequest) string {
		q.add(req)
		return `if [ "$(cat notes.txt)" = draft ]; then echo 'END ok'; else echo 'END error'; fi`
	})
	r, _ := e.app.RunTask("handover")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	sent := q.all()
	if len(sent) != 2 || len(x.Attempts) != 2 || x.Attempts[1].Harness != domain.HarnessCodex {
		t.Fatalf("%d requests, attempts %+v; want 2, the second on Codex", len(sent), x.Attempts)
	}
	first, second := sent[0], sent[1]
	if second.WorkDir != first.WorkDir || x.WorkspacePath != first.WorkDir {
		t.Errorf("work directories %q and %q, workspace %q; want one", first.WorkDir, second.WorkDir, x.WorkspacePath)
	}
	if data, err := os.ReadFile(filepath.Join(second.WorkDir, "notes.txt")); err != nil || string(data) != "draft\n" {
		t.Errorf("notes.txt in the second attempt's directory = %q (%v), want the first attempt's draft", data, err)
	}
	if second.Prompt != "Do the work of handover." {
		t.Errorf("the second attempt's prompt %q, want the task's", second.Prompt)
	}
	items := func(list []ports.ResolvedItem) []string {
		var out []string
		for _, it := range list {
			out = append(out, it.Kind+" "+it.Name+" "+it.Path)
		}
		return out
	}
	builtin := filepath.Join(e.app.d.Paths.Builtins, "skills", "hf-pr-notes")
	if got, want := items(second.Agents), []string{"agent user-agent /codex/agents/user-agent"}; !slices.Equal(got, want) {
		t.Errorf("the second attempt's agents %q, want %q", got, want)
	}
	if got, want := items(second.Skills), []string{"skill user-skill /codex/skills/user-skill",
		"skill hf-pr-notes " + builtin}; !slices.Equal(got, want) {
		t.Errorf("the second attempt's skills %q, want %q", got, want)
	}
	if want := "The previous attempt ran on claude-code and ended: quota exhausted. Its last message: Wrote notes.txt"; !strings.Contains(second.Context, want) {
		t.Errorf("the second attempt's context does not hold %q:\n%s", want, second.Context)
	}
}

// checkpointBeforeCodex runs task, whose Claude Code attempt runs script and exhausts its quota, and returns the first
// attempt's checkpoint as the record held it when Codex was being prepared, before its attempt started, and the
// context Codex got.
func (e *env) checkpointBeforeCodex(task, script string) (*domain.Checkpoint, string) {
	e.t.Helper()
	e.claude.setScript(func(ports.RunRequest) string { return script + "; echo 'END quota'" })
	var mu sync.Mutex
	var seen *domain.Checkpoint
	var sent string
	e.codex.setScript(func(req ports.RunRequest) string {
		x, err := e.app.GetExecution(req.ExecutionID)
		mu.Lock()
		defer mu.Unlock()
		if err == nil && len(x.Attempts) == 2 { // the second attempt is recorded before its harness is prepared
			seen = x.Attempts[0].Checkpoint
		}
		sent = req.Context
		return "echo 'END ok'"
	})
	r, _ := e.app.RunTask(task)
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	if len(x.Attempts) != 2 || x.Attempts[0].Outcome != domain.AttemptQuotaExhausted {
		e.t.Fatalf("attempts %+v, want a quota ending, then Codex", x.Attempts)
	}
	if x.Attempts[1].Checkpoint != nil {
		e.t.Errorf("the last attempt's checkpoint = %+v, want none: no switch followed it", x.Attempts[1].Checkpoint)
	}
	mu.Lock()
	defer mu.Unlock()
	return seen, sent
}

// writeOld writes a file whose modification time is an hour before now, as one left before the attempt.
func writeOld(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

// gitIn runs git in dir with no user or system configuration, failing the test when it fails.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=HarmFlow", "-c",
		"user.email=harmflow@example.invalid"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
}

// harmflow-app#214: the attempt creates a work item's worktree directly under its workspace, as a GitHub task's session
// does, commits a file there, and leaves another written by a shell command, which no adapter event reports, before its
// quota ends. Before Codex starts, the first attempt's checkpoint lists both with their status, measured from the
// commit the worktree was created from, and Codex's context names them. The file the worktree started with is not
// listed.
func TestCheckpointListsShellWrittenFilesInAWorktree(t *testing.T) {
	e := newEnv(t)
	origin := t.TempDir()
	gitIn(t, origin, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(origin, "README.md"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, origin, "add", "README.md")
	gitIn(t, origin, "commit", "-q", "-m", "base")
	e.create("worktree", codexFallback)
	git := `GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 git -c user.name=HarmFlow -c user.email=harmflow@example.invalid`
	c, sent := e.checkpointBeforeCodex("worktree", git+` -C '`+origin+`' worktree add -q -b fix/1-shell "$PWD/harmflow-1" main && `+
		`cd harmflow-1 && echo fix > fix.txt && `+git+` add fix.txt && `+git+` commit -q -m fix && `+
		`sed -i.bak 's/base/changed/' README.md && rm README.md.bak && echo wip > wip.txt`)
	if c == nil {
		t.Fatalf("no checkpoint on the first attempt before Codex started; Codex's context:\n%s", sent)
	}
	want := []domain.CheckpointFile{{Path: "harmflow-1/README.md", Status: domain.FileModified},
		{Path: "harmflow-1/fix.txt", Status: domain.FileAdded}, {Path: "harmflow-1/wip.txt", Status: domain.FileUntracked}}
	if !slices.Equal(c.Files, want) || c.More != 0 || c.ScanLimited {
		t.Errorf("checkpoint %+v, want the files %+v", c, want)
	}
	// The workspace itself is a plain folder, so the part outside the worktree was scanned.
	if !c.Scanned {
		t.Errorf("checkpoint %+v: the workspace outside the worktree is not marked as scanned", c)
	}
	for _, f := range []string{"harmflow-1/README.md (modified)", "harmflow-1/fix.txt (added)", "harmflow-1/wip.txt (untracked)"} {
		if !strings.Contains(sent, f) {
			t.Errorf("Codex's context does not name %q:\n%s", f, sent)
		}
	}
}

// harmflow-app#214: in a workspace that is not a Git repository, the attempt writes a file from a shell command before
// its quota ends. Before Codex starts, the checkpoint lists it, found by its modification time, and not the file left
// there before the attempt; Codex's context names it and says what a scan cannot see.
func TestCheckpointListsAShellWrittenFileOutsideGit(t *testing.T) {
	e := newEnv(t)
	e.create("plain", codexFallback)
	work := filepath.Join(e.paths.Workspace, "plain")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	writeOld(t, filepath.Join(work, "old.txt"))
	c, sent := e.checkpointBeforeCodex("plain", "mkdir -p notes && echo half > notes/partial.txt")
	if c == nil {
		t.Fatalf("no checkpoint on the first attempt before Codex started; Codex's context:\n%s", sent)
	}
	want := []domain.CheckpointFile{{Path: "notes/partial.txt", Status: domain.FileModified}}
	if !slices.Equal(c.Files, want) || !c.Scanned || c.ScanLimited || c.More != 0 {
		t.Errorf("checkpoint %+v, want the scanned files %+v", c, want)
	}
	for _, s := range []string{"notes/partial.txt (modified)",
		"a file it deleted, or one whose modification time was kept, is not listed"} {
		if !strings.Contains(sent, s) {
			t.Errorf("Codex's context does not hold %q:\n%s", s, sent)
		}
	}
}

// harmflow-app#609: the attempt prints a message longer than the summary keeps and writes a file from a shell command
// before its quota ends. Before Codex starts, the first attempt's checkpoint holds the file and the attempt's partial
// output, its last message cut to 1,500 characters, the same text Codex's summary quotes.
func TestCheckpointKeepsThePartialOutput(t *testing.T) {
	e := newEnv(t)
	e.create("output", codexFallback)
	message := "Wrote half of partial.txt " + strings.Repeat("x", 1600)
	c, sent := e.checkpointBeforeCodex("output", "echo half > partial.txt; echo '"+message+"'")
	if c == nil {
		t.Fatalf("no checkpoint on the first attempt before Codex started; Codex's context:\n%s", sent)
	}
	want := []domain.CheckpointFile{{Path: "partial.txt", Status: domain.FileModified}}
	if !slices.Equal(c.Files, want) {
		t.Errorf("checkpoint files %+v, want %+v", c.Files, want)
	}
	if got, want := c.LastMessage, trimTo(message, 1500); got != want {
		t.Errorf("checkpoint last message = %q (%d bytes), want the message cut to 1,500 characters, %q", got, len(got), want)
	}
	if !strings.Contains(sent, "Its last message: "+c.LastMessage) {
		t.Errorf("Codex's context does not quote the checkpoint's last message %q:\n%s", c.LastMessage, sent)
	}
}

// harmflow-app#609: a token the attempt printed in its last message reads [REDACTED] in its checkpoint, on the record
// and on disk, as it does in the raw output.
func TestCheckpointPartialOutputRedacted(t *testing.T) {
	e := newEnv(t)
	e.create("leaky-output", codexFallback)
	token := "ghp_" + strings.Repeat("e", 36)
	c, sent := e.checkpointBeforeCodex("leaky-output", "echo half > partial.txt; echo 'Pushed with "+token+"'")
	if c == nil {
		t.Fatalf("no checkpoint on the first attempt before Codex started; Codex's context:\n%s", sent)
	}
	if got, want := c.LastMessage, "Pushed with [REDACTED]"; got != want {
		t.Errorf("checkpoint last message = %q, want %q", got, want)
	}
	x := e.executions("leaky-output")
	if len(x) != 1 {
		t.Fatalf("%d executions of leaky-output, want 1", len(x))
	}
	data, err := os.ReadFile(filepath.Join(e.home, "state", "executions", x[0].ID+".json"))
	var saved domain.Execution
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil || len(saved.Attempts) != 2 || saved.Attempts[0].Checkpoint == nil ||
		saved.Attempts[0].Checkpoint.LastMessage != "Pushed with [REDACTED]" {
		t.Errorf("the record on disk lacks the redacted last message in the first attempt's checkpoint (%v):\n%s", err, data)
	}
	if strings.Contains(string(data), "ghp_") {
		t.Errorf("the token survived in the record:\n%s", data)
	}
}

// harmflow-app#609: an attempt that prints a message and succeeds, on a task whose fallback could have followed it,
// keeps no checkpoint: only a switch reads one.
func TestNoSwitchKeepsNoCheckpoint(t *testing.T) {
	e := newEnv(t)
	e.create("no-switch", codexFallback)
	e.claude.setScript(func(ports.RunRequest) string {
		return "echo half > partial.txt; echo 'Wrote partial.txt'; echo 'END ok'"
	})
	r, _ := e.app.RunTask("no-switch")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	if len(x.Attempts) != 1 {
		t.Fatalf("attempts %+v, want one", x.Attempts)
	}
	if c := x.Attempts[0].Checkpoint; c != nil {
		t.Errorf("the only attempt's checkpoint = %+v, want none: no switch followed it", c)
	}
}

// harmflow-app#214: the session context names at most the checkpoint's files, counts the rest, and says when the
// scan stopped at its limit.
func TestCheckpointText(t *testing.T) {
	files := make([]domain.CheckpointFile, domain.MaxCheckpointFiles+2)
	for i := range files {
		files[i] = domain.CheckpointFile{Path: fmt.Sprintf("f%04d.txt", i), Status: domain.FileModified}
	}
	c := domain.NewCheckpoint(files)
	c.Scanned, c.ScanLimited = true, true
	text := checkpointText(c)
	for _, s := range []string{"f0000.txt (modified)", "f0499.txt (modified), and 2 more.",
		fmt.Sprintf("stopped at its limit of %d files and folders", domain.CheckpointScanLimit)} {
		if !strings.Contains(text, s) {
			t.Errorf("checkpointText does not hold %q:\n%s", s, text)
		}
	}
	if strings.Contains(text, "f0500.txt") {
		t.Errorf("checkpointText names a file past the first %d:\n%s", domain.MaxCheckpointFiles, text)
	}
	if got := checkpointText(domain.NewCheckpoint(nil)); got != "No file it changed was found in the workspace." {
		t.Errorf("checkpointText(no files) = %q", got)
	}
}

// codexContext runs task, whose Claude Code attempt runs script and exhausts its quota, and returns the context.json
// Codex got, after checking it against context.schema.json, and the session context Codex got. Neither attempt writes a
// report, so an execution whose script selects a work item needs attention (harmflow-app#1187), and one that selects
// none completes.
func (e *env) codexContext(task, script string) ([]byte, string) {
	e.t.Helper()
	e.claude.setScript(func(ports.RunRequest) string { return script + "\necho 'END quota'" })
	var mu sync.Mutex
	var sent string
	e.codex.setScript(func(req ports.RunRequest) string {
		mu.Lock()
		defer mu.Unlock()
		sent = req.Context
		return "echo 'END ok'"
	})
	r, _ := e.app.RunTask(task)
	x := e.wait(r.ExecutionID, domain.StatusCompleted, domain.StatusNeedsAttention)
	if len(x.Attempts) != 2 || x.Attempts[0].Outcome != domain.AttemptQuotaExhausted {
		e.t.Fatalf("attempts %+v, want a quota ending, then Codex", x.Attempts)
	}
	// The file is written again before each attempt, so the last one's is what it holds once the execution ended.
	data, err := os.ReadFile(filepath.Join(x.ExecutionDir, "context.json"))
	if err != nil {
		e.t.Fatal(err)
	}
	doc, err := schema.FromJSON(data)
	if err != nil {
		e.t.Fatal(err)
	}
	if issues := e.app.d.Validator.ValidateContext(doc); len(issues) > 0 {
		e.t.Errorf("Codex's context.json does not fit context.schema.json: %+v\n%s", issues, data)
	}
	mu.Lock()
	defer mu.Unlock()
	return data, sent
}

// previousWorkItems reads the work items of each previous attempt from data, a context.json.
func previousWorkItems(t *testing.T, data []byte) [][]attemptWorkItem {
	t.Helper()
	var doc struct {
		PreviousAttempts []struct {
			WorkItems []attemptWorkItem `json:"workItems"`
		} `json:"previousAttempts"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	var out [][]attemptWorkItem
	for _, p := range doc.PreviousAttempts {
		out = append(out, p.WorkItems)
	}
	return out
}

// progressLines is a shell command that appends lines to the execution's progress.jsonl.
func progressLines(lines ...string) string {
	return `printf '%s\n' '` + strings.Join(lines, `' '`) + `' >> "$HARMFLOW_EXECUTION_DIR/progress.jsonl"`
}

// harmflow-app#308: the first attempt selects a work item, creates its worktree directly under the workspace on the
// branch it reports, commits there, leaves a file a shell command wrote, reports a failed test run, prints the test
// output, and ends on an exhausted quota without a report. The context.json Codex gets carries, for that work item,
// the branch with the commit its worktree is at, the failed result with its summary, and the files the checkpoint
// listed in the worktree, and not the test output; the session context points at it.
func TestFailoverContextCarriesTheWorkItem(t *testing.T) {
	e := newEnv(t)
	origin := t.TempDir()
	gitIn(t, origin, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(origin, "README.md"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, origin, "add", "README.md")
	gitIn(t, origin, "commit", "-q", "-m", "base")
	e.create("context", codexFallback)
	git := `GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 git -c user.name=HarmFlow -c user.email=harmflow@example.invalid`
	const output = "--- FAIL: TestParse (0.00s) parse_test.go:12: got 1, want 2"
	data, sent := e.codexContext("context", strings.Join([]string{
		progressLines(`{"type":"work_item.selected","workItem":"o/r#5","repository":"o/r","message":"Fix the parser"}`),
		git + ` -C '` + origin + `' worktree add -q -b fix/5-parser "$PWD/r-5" main`,
		`cd r-5 && echo fix > fix.go && ` + git + ` add fix.go && ` + git + ` commit -q -m fix && echo wip > wip.txt`,
		progressLines(`{"type":"workspace.changed","branch":"fix/5-parser","message":"Created the branch fix/5-parser"}`,
			`{"type":"test.completed","status":"failed","message":"1 failed: TestParse"}`),
		"echo '" + output + "'", "echo 'The tests failed.'",
	}, " && "))
	work := filepath.Join(e.paths.Workspace, "context")
	cmd := exec.Command("git", "-C", filepath.Join(work, "r-5"), "rev-parse", "HEAD")
	head, err := cmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD in the worktree: %v", err)
	}
	want := [][]attemptWorkItem{{{Key: "o/r#5", Repository: "o/r", Branch: "fix/5-parser",
		HeadCommit: strings.TrimSpace(string(head)), Tests: &attemptTests{Status: "failed", Summary: "1 failed: TestParse"},
		ChangedFiles: []domain.CheckpointFile{{Path: "r-5/fix.go", Status: domain.FileAdded},
			{Path: "r-5/wip.txt", Status: domain.FileUntracked}}}}}
	if got := previousWorkItems(t, data); !reflect.DeepEqual(got, want) {
		t.Errorf("previous attempts' work items = %+v, want %+v\n%s", got, want, data)
	}
	if bytes.Contains(data, []byte("parse_test.go:12")) {
		t.Errorf("context.json holds the test output, which stays in the log:\n%s", data)
	}
	if want := "previousAttempts in context.json gives what it reported and left"; !strings.Contains(sent, want) {
		t.Errorf("Codex's session context does not hold %q:\n%s", want, sent)
	}
}

// harmflow-app#308: an attempt that selects a work item and reports neither a branch nor a test result before its quota
// ends leaves its work item with its key and repository alone: no branch or commit is guessed, and a file written in
// the plain workspace, which no branch's folder holds, is not given to it.
func TestFailoverContextLeavesOutWhatWasNotReported(t *testing.T) {
	e := newEnv(t)
	e.create("unreported", codexFallback)
	data, _ := e.codexContext("unreported", strings.Join([]string{
		progressLines(`{"type":"work_item.selected","workItem":"o/r#6","repository":"o/r","message":"Fix the loader"}`),
		"echo half > partial.txt", "echo 'Halfway.'",
	}, " && "))
	want := [][]attemptWorkItem{{{Key: "o/r#6", Repository: "o/r"}}}
	if got := previousWorkItems(t, data); !reflect.DeepEqual(got, want) {
		t.Errorf("previous attempts' work items = %+v, want %+v\n%s", got, want, data)
	}
}

// harmflow-app#308: an attempt that selected no work item lists none.
func TestFailoverContextWithoutAWorkItem(t *testing.T) {
	e := newEnv(t)
	e.create("plain", codexFallback)
	data, _ := e.codexContext("plain", "echo 'Wrote nothing.'")
	if got := previousWorkItems(t, data); len(got) != 1 || got[0] != nil {
		t.Errorf("previous attempts' work items = %+v, want one attempt with none\n%s", got, data)
	}
}

// harmflow-app#308: a work item's files are the checkpoint's files in the folder that has its branch checked out, by
// the folder's whole name; the workspace's root holds those in no other repository's folder.
func TestFilesIn(t *testing.T) {
	c := domain.NewCheckpoint([]domain.CheckpointFile{{Path: "README.md", Status: domain.FileModified},
		{Path: "notes/a.txt", Status: domain.FileModified}, {Path: "r-5/fix.go", Status: domain.FileAdded},
		{Path: "r-50/other.go", Status: domain.FileModified}})
	heads := []ports.RepositoryHead{{Path: "."}, {Path: "r-5"}, {Path: "r-50"}}
	for _, tc := range []struct {
		dir  string
		want []string
	}{
		{"r-5", []string{"r-5/fix.go"}},
		{"r-50", []string{"r-50/other.go"}},
		{".", []string{"README.md", "notes/a.txt"}},
		{"absent", nil},
	} {
		var got []string
		for _, f := range filesIn(c, tc.dir, heads) {
			got = append(got, f.Path)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("filesIn(%q) = %q, want %q", tc.dir, got, tc.want)
		}
	}
}

// harmflow-app#1062: a fallback that lacks the task's skill or agent still counts as a fallback. The task saves with a
// warning under the candidate's path that names Codex and the item, and a run that exhausts Claude Code's quota
// switches to Codex, whose attempt is given the item by name and records the same warning.
func TestFallbackMissingAnItemStillCountsAsAFallback(t *testing.T) {
	for _, c := range []struct {
		kind, name, cites, code, key string
		given                        func(ports.RunRequest) []ports.ResolvedItem
	}{
		{"skill", "review-notes", "  skills: [review-notes]\n", domain.WarningMissingSkill, "skill_missing",
			func(req ports.RunRequest) []ports.ResolvedItem { return req.Skills }},
		{"agent", "review-agent", "  agents: [review-agent]\n", domain.WarningMissingAgent, "agent_missing",
			func(req ports.RunRequest) []ports.ResolvedItem { return req.Agents }},
	} {
		t.Run(c.kind, func(t *testing.T) {
			e := newEnv(t)
			view, err := e.app.CreateTask(t.Context(), TaskInput{YAML: taskYAML("fb", codexFallback+c.cites)})
			if err != nil {
				t.Fatalf("CreateTask(fb): %v", err)
			}
			want := c.kind + ` "` + c.name + `" is missing on this machine for codex (the codex configuration)`
			var warned []schema.Issue
			for _, w := range view.Validation.Warnings {
				if w.Code == c.code || w.Code == domain.WarningInvalidFallback {
					warned = append(warned, w)
				}
			}
			if len(warned) != 1 || warned[0].Code != c.code || warned[0].Key != c.key || warned[0].Message != want ||
				warned[0].Path != "/spec/harness/fallback/candidates/0" || warned[0].Params["harness"] != domain.HarnessCodex ||
				warned[0].Params["name"] != c.name {
				t.Fatalf("CreateTask(fb) warnings %+v, want one %s on the fallback: %s", view.Validation.Warnings, c.code, want)
			}

			e.claude.setScript(func(ports.RunRequest) string { return "echo 'END quota'" })
			r, _ := e.app.RunTask("fb")
			x := e.wait(r.ExecutionID, domain.StatusCompleted)
			if len(x.Attempts) != 2 || x.Attempts[1].Harness != domain.HarnessCodex || x.HarnessSwitches != 1 {
				t.Errorf("attempts %+v, %d switches; want Claude Code, then Codex after the switch", x.Attempts, x.HarnessSwitches)
			}
			e.codex.mu.Lock()
			runs := slices.Clone(e.codex.runs)
			e.codex.mu.Unlock()
			if len(runs) != 1 || !slices.ContainsFunc(c.given(runs[0].req), func(it ports.ResolvedItem) bool { return it.Name == c.name }) {
				t.Errorf("Codex was prepared for %d attempts, want one given the %s %s by name", len(runs), c.kind, c.name)
			}
			if !slices.ContainsFunc(x.Warnings, func(w domain.Warning) bool {
				return w.Code == c.code && w.Key == c.key && w.Message == want
			}) || slices.ContainsFunc(x.Warnings, func(w domain.Warning) bool { return w.Code == domain.WarningInvalidFallback }) {
				t.Errorf("the execution's warnings %+v, want %s: %s, and no %s", x.Warnings, c.code, want,
					domain.WarningInvalidFallback)
			}
		})
	}
}

// harmflow-app#347: a fallback that lacks the task's agent and its skill gets two warnings on save, one naming the
// agent and one naming the skill, each under the candidate's path.
func TestFallbackMissingAnAgentAndASkillNamesBoth(t *testing.T) {
	e := newEnv(t)
	view, err := e.app.CreateTask(t.Context(), TaskInput{YAML: taskYAML("both",
		codexFallback+"  agents: [review-agent]\n  skills: [review-notes]\n")})
	if err != nil {
		t.Fatalf("CreateTask(both): %v", err)
	}
	var warned []schema.Issue
	for _, w := range view.Validation.Warnings {
		if w.Path == "/spec/harness/fallback/candidates/0" {
			warned = append(warned, w)
		}
	}
	want := []struct{ code, key, name, message string }{
		{domain.WarningMissingAgent, "agent_missing", "review-agent",
			`agent "review-agent" is missing on this machine for codex (the codex configuration)`},
		{domain.WarningMissingSkill, "skill_missing", "review-notes",
			`skill "review-notes" is missing on this machine for codex (the codex configuration)`},
	}
	if len(warned) != len(want) {
		t.Fatalf("CreateTask(both) warnings %+v, want %d on the fallback", view.Validation.Warnings, len(want))
	}
	for _, w := range want {
		i := slices.IndexFunc(warned, func(is schema.Issue) bool { return is.Key == w.key })
		if i < 0 || warned[i].Code != w.code || warned[i].Message != w.message ||
			warned[i].Params["harness"] != domain.HarnessCodex || warned[i].Params["name"] != w.name {
			t.Errorf("CreateTask(both) fallback warnings %+v, want one %s naming %s: %s", warned, w.code, w.name, w.message)
		}
	}
}

// An attempt records the model and effort its harness reported, and says nothing about the ones it did not report;
// the configured values are kept apart and never stand in for them.
func TestAttemptRecordsTheReportedModel(t *testing.T) {
	e := newEnv(t)
	e.create("attributed", "      effort: high\n    fallback:\n      candidates:\n        - provider: codex\n")
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'STARTED claude-haiku-4-5'; echo 'END quota'" })
	e.codex.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	r, _ := e.app.RunTask("attributed")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	if len(x.Attempts) != 2 {
		t.Fatalf("attempts: %+v", x.Attempts)
	}
	claude, codex := x.Attempts[0], x.Attempts[1]
	if claude.Model != "claude-haiku-4-5" || claude.Effort != "" || claude.ConfiguredModel != "default" ||
		claude.ConfiguredEffort != "high" {
		t.Errorf("Claude Code's attempt: %+v", claude)
	}
	if codex.Model != "" || codex.Effort != "" || codex.ConfiguredModel != "default" ||
		codex.ConfiguredEffort != "default" {
		t.Errorf("Codex's attempt: %+v", codex)
	}
	// The execution's model follows its current attempt, which reported none.
	if x.Model != "" {
		t.Errorf("execution model %q", x.Model)
	}
	// A harness that reports its effort has it recorded too.
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'STARTED claude-opus-4-1 max'; echo 'END ok'" })
	r, _ = e.app.RunTask("attributed")
	x = e.wait(r.ExecutionID, domain.StatusCompleted)
	if at := x.Attempts[0]; at.Model != "claude-opus-4-1" || at.Effort != "max" || x.Model != "claude-opus-4-1" {
		t.Errorf("attempt %+v, execution model %q", at, x.Model)
	}
}

// harmflow-app#39: each attempt of a failover keeps its own usage — the count so far while it runs, the final one when
// it ends — and the record on disk carries it.
func TestUsagePerAttempt(t *testing.T) {
	e := newEnv(t)
	e.create("usage", "    fallback:\n      candidates:\n        - provider: codex\n")
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'USAGE 100'; echo 'END quota'" })
	e.codex.setScript(func(ports.RunRequest) string { return "echo 'USAGE 40'; sleep 1; echo 'USAGE 50'; echo 'END ok'" })
	r, _ := e.app.RunTask("usage")
	live := e.poll(10*time.Second, func() bool {
		x, _ := e.app.GetExecution(r.ExecutionID)
		return len(x.Attempts) == 2 && x.Attempts[1].Usage != nil && x.Attempts[1].Usage.Status == domain.UsagePartial &&
			x.Attempts[1].Usage.Total().Input == 40
	})
	if !live {
		t.Error("the running attempt did not show its usage so far")
	}
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	first, second := x.Attempts[0].Usage, x.Attempts[1].Usage
	if first == nil || first.Status != domain.UsagePartial || first.Total().Input != 100 {
		t.Errorf("attempt 1: %+v", first)
	}
	if second == nil || second.Status != domain.UsageReported || second.Total().Input != 50 {
		t.Errorf("attempt 2: %+v", second)
	}
	e.idle("usage")
	data, err := os.ReadFile(filepath.Join(e.home, "state", "executions", r.ExecutionID+".json"))
	var saved domain.Execution
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil || len(saved.Attempts) != 2 || saved.Attempts[1].Usage == nil || saved.Attempts[1].Usage.Total().Input != 50 {
		t.Errorf("the record on disk lacks the usage (%v):\n%s", err, data)
	}
}

// Each attempt keeps the prompt and the session context the harness received, redacted like the raw output, in the
// record on disk too; a later edit of the task's prompt does not change what the execution shows.
func TestAttemptKeepsItsInput(t *testing.T) {
	e := newEnv(t)
	token := "ghp_" + strings.Repeat("a", 36)
	prompt := "Push with " + token + ", then report."
	e.create("input", "    fallback:\n      candidates:\n        - provider: codex\n")
	view, _ := e.app.GetTask("input")
	if _, err := e.app.UpdateTask(t.Context(), "input", TaskInput{YAML: strings.Replace(view.YAML, "Do the work of input.", prompt, 1),
		BaseRevision: view.Revision}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var sent []ports.RunRequest
	capture := func(req ports.RunRequest) {
		if req.Prompt == "" { // validation's policy check prepares with no prompt
			return
		}
		mu.Lock()
		sent = append(sent, req)
		mu.Unlock()
	}
	e.claude.setScript(func(req ports.RunRequest) string { capture(req); return "echo 'END quota'" })
	e.codex.setScript(func(req ports.RunRequest) string { capture(req); return "echo 'END ok'" })
	r, _ := e.app.RunTask("input")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	e.idle("input")
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 || len(x.Attempts) != 2 {
		t.Fatalf("%d requests and %d attempts, want 2 of each", len(sent), len(x.Attempts))
	}
	redacted := "Push with [REDACTED], then report."
	for i, at := range x.Attempts {
		if sent[i].Prompt != prompt {
			t.Errorf("attempt %d: the harness received %q, want the prompt unredacted", at.Number, sent[i].Prompt)
		}
		if at.Prompt != redacted {
			t.Errorf("attempt %d: the record keeps the prompt %q, want %q", at.Number, at.Prompt, redacted)
		}
		if at.SessionContext == "" || at.SessionContext != sent[i].Context {
			t.Errorf("attempt %d: the record keeps the context\n%s\nwant the one the harness received\n%s", at.Number,
				at.SessionContext, sent[i].Context)
		}
	}
	// The context is composed per attempt: the failover's tells the session it continues the previous one.
	if !strings.Contains(x.Attempts[1].SessionContext, "continuing the same execution") ||
		strings.Contains(x.Attempts[0].SessionContext, "continuing the same execution") {
		t.Errorf("the attempts do not keep their own contexts:\n%s\n---\n%s", x.Attempts[0].SessionContext,
			x.Attempts[1].SessionContext)
	}
	data, err := os.ReadFile(filepath.Join(e.home, "state", "executions", r.ExecutionID+".json"))
	var saved domain.Execution
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil || len(saved.Attempts) != 2 || saved.Attempts[0].Prompt != redacted ||
		saved.Attempts[1].SessionContext != x.Attempts[1].SessionContext {
		t.Errorf("the record on disk lacks the input (%v):\n%s", err, data)
	}
	if strings.Contains(string(data), "ghp_") {
		t.Errorf("the token survived in the record:\n%s", data)
	}

	view, _ = e.app.GetTask("input")
	if _, err := e.app.UpdateTask(t.Context(), "input", TaskInput{YAML: strings.Replace(view.YAML, "then report.", "then stop.", 1),
		BaseRevision: view.Revision}); err != nil {
		t.Fatal(err)
	}
	if view, _ = e.app.GetTask("input"); !strings.Contains(view.YAML, "then stop.") {
		t.Fatalf("the edit did not apply:\n%s", view.YAML)
	}
	if x, _ = e.app.GetExecution(r.ExecutionID); x.Attempts[0].Prompt != redacted || x.Attempts[1].Prompt != redacted {
		t.Errorf("after the edit the execution shows %q and %q, want the prompt it sent", x.Attempts[0].Prompt,
			x.Attempts[1].Prompt)
	}
}

// The input is recorded before the harness starts, so a running attempt shows it.
func TestRunningAttemptShowsItsInput(t *testing.T) {
	e := newEnv(t)
	e.create("live-input", "")
	e.claude.setScript(func(ports.RunRequest) string { return slow })
	r, _ := e.app.RunTask("live-input")
	var at domain.Attempt
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if x, _ := e.app.GetExecution(r.ExecutionID); len(x.Attempts) == 1 && x.Attempts[0].Prompt != "" {
			at = x.Attempts[0]
			break
		}
	}
	if at.Outcome != domain.AttemptRunning || at.Prompt != "Do the work of live-input." || at.SessionContext == "" {
		t.Errorf("the running attempt: outcome %q, prompt %q, context %q", at.Outcome, at.Prompt, at.SessionContext)
	}
	if err := e.app.CancelExecution(r.ExecutionID); err != nil {
		t.Fatal(err)
	}
	e.wait(r.ExecutionID, domain.StatusCancelled)
}

// A failover's context quotes the previous attempt's last message, so a secret the agent printed would reach the next
// harness, perhaps another provider's. The daemon redacts it as it reads it, so the next harness, the record, and the
// record on disk all show [REDACTED].
func TestFailoverContextRedacted(t *testing.T) {
	e := newEnv(t)
	token := "ghp_" + strings.Repeat("b", 36)
	e.create("leak", "    fallback:\n      candidates:\n        - provider: codex\n")
	var mu sync.Mutex
	var sent string
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'Pushed with " + token + "'; echo 'END quota'" })
	e.codex.setScript(func(req ports.RunRequest) string {
		if req.Prompt != "" { // validation's policy check prepares with no prompt
			mu.Lock()
			sent = req.Context
			mu.Unlock()
		}
		return "echo 'END ok'"
	})
	r, _ := e.app.RunTask("leak")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	e.idle("leak")
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(sent, "Its last message: Pushed with [REDACTED]") || strings.Contains(sent, token) {
		t.Fatalf("the failover's context does not quote the previous attempt's last message redacted:\n%s", sent)
	}
	if len(x.Attempts) != 2 {
		t.Fatalf("%d attempts, want 2", len(x.Attempts))
	}
	if got := x.Attempts[1].SessionContext; got != sent {
		t.Errorf("the record keeps the context\n%s\nwant the one the harness received\n%s", got, sent)
	}
	data, err := os.ReadFile(filepath.Join(e.home, "state", "executions", r.ExecutionID+".json"))
	var saved domain.Execution
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil || len(saved.Attempts) != 2 || saved.Attempts[1].SessionContext != sent {
		t.Errorf("the record on disk lacks the redacted context (%v):\n%s", err, data)
	}
	if strings.Contains(string(data), "ghp_") {
		t.Errorf("the token survived in the record:\n%s", data)
	}
}

// What the harness needs verbatim, such as its workspace path, reaches it as is, and the record keeps it redacted like
// the prompt. No agent text reaches the context unredacted, so this is the record's own redaction.
func TestContextRedactedInTheRecord(t *testing.T) {
	e := newEnv(t)
	token := "ghp_" + strings.Repeat("d", 36)
	work := filepath.Join(e.app.Paths().UserHome, token)
	e.create("odd-path", "  workspace:\n    path: "+work+"\n")
	var mu sync.Mutex
	var sent string
	e.claude.setScript(func(req ports.RunRequest) string {
		if req.Prompt != "" { // validation's policy check prepares with no prompt
			mu.Lock()
			sent = req.Context
			mu.Unlock()
		}
		return "echo 'END ok'"
	})
	r, _ := e.app.RunTask("odd-path")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	mu.Lock()
	defer mu.Unlock()
	// As is, once resolved: the harness gets the path the rule checked.
	resolved, _ := domain.ResolvePath(work)
	if !strings.Contains(sent, "Workspace: "+resolved) {
		t.Fatalf("the harness did not get its workspace path as is:\n%s", sent)
	}
	if got, want := x.Attempts[0].SessionContext, strings.ReplaceAll(sent, token, "[REDACTED]"); got != want {
		t.Errorf("the record keeps the context\n%s\nwant\n%s", got, want)
	}
}

// harmflow-app#849: the session context puts the user's general instructions first, under their own heading, and
// HarmFlow's orchestration context after them, whole and last, under its own; with no instructions, or only blanks, it
// is HarmFlow's context alone, with no heading.
func TestSessionContextPutsTheGeneralSystemPromptFirst(t *testing.T) {
	harmflow := "This session is run by HarmFlow, a local scheduler.\n- report.json: write it once, at the end.\n"
	got := sessionContext("\nAnswer in pt-BR.\nNever touch CI.\n\n", harmflow)
	want := "## The user's general instructions\n\nAnswer in pt-BR.\nNever touch CI.\n\n" +
		"## HarmFlow's orchestration context\n\n" + harmflow
	if got != want {
		t.Errorf("sessionContext(text, harmflow) =\n%s\nwant\n%s", got, want)
	}
	if !strings.HasSuffix(got, harmflow) {
		t.Errorf("sessionContext(text, harmflow) does not end with HarmFlow's context, whole:\n%s", got)
	}
	for _, empty := range []string{"", " \n\t\n"} {
		if got := sessionContext(empty, harmflow); got != harmflow {
			t.Errorf("sessionContext(%q, harmflow) =\n%s\nwant HarmFlow's context alone\n%s", empty, got, harmflow)
		}
	}
}

// harmflow-app#849: every attempt of a general task and of a github task, on Claude Code and on Codex after a
// failover, receives the general system prompt as saved when the attempt starts, before HarmFlow's orchestration
// context, and records the context it sent. A change in Settings during the first attempt reaches the second with no
// restart; once the text is emptied, the next execution's context is HarmFlow's alone.
func TestEveryAttemptReceivesTheGeneralSystemPrompt(t *testing.T) {
	const heading, plumbing = "## The user's general instructions\n\n", "\n\n## HarmFlow's orchestration context\n\n"
	for _, tc := range []struct {
		name string
		yaml func(t *testing.T, e *env) string
	}{
		{"general", func(*testing.T, *env) string { return taskYAML("guided", codexFallback) }},
		{"github", func(t *testing.T, e *env) string {
			repo := mkdir(t, filepath.Join(e.app.Paths().UserHome, "repo"))
			return strings.Replace(taskYAML("guided", codexFallback+
				fmt.Sprintf("  github:\n    repositories:\n      - name: o/r\n        localPath: %q\n", repo)),
				"type: general", "type: github", 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: tc.yaml(t, e)}); err != nil {
				t.Fatalf("CreateTask(guided): %v", err)
			}
			first, second := "Answer in pt-BR.", "Answer in es-ES."
			if _, err := e.app.UpdateSettings(SettingsPatch{SystemPrompt: &first}); err != nil {
				t.Fatalf("UpdateSettings(systemPrompt): %v", err)
			}
			var q requests
			e.claude.setScript(func(req ports.RunRequest) string {
				if req.Prompt != "" { // validation's policy check prepares with no prompt
					q.add(req)
					// Saved while the first attempt runs: the failover's attempt reads it.
					if _, err := e.app.UpdateSettings(SettingsPatch{SystemPrompt: &second}); err != nil {
						t.Errorf("UpdateSettings(systemPrompt) during the first attempt: %v", err)
					}
				}
				return "echo 'END quota'"
			})
			e.codex.setScript(func(req ports.RunRequest) string { q.add(req); return "echo 'END ok'" })
			r, _ := e.app.RunTask("guided")
			x := e.wait(r.ExecutionID, domain.StatusCompleted)
			e.idle("guided")
			sent := q.all()
			if len(sent) != 2 || len(x.Attempts) != 2 || x.Attempts[1].Harness != domain.HarnessCodex {
				t.Fatalf("%d requests, attempts %+v; want 2, the second on Codex", len(sent), x.Attempts)
			}
			for i, text := range []string{first, second} {
				ctx := sent[i].Context
				if !strings.HasPrefix(ctx, heading+text+plumbing+"This session is run by HarmFlow") {
					t.Errorf("attempt %d's context does not start with the text %q under its heading, then HarmFlow's:\n%s",
						i+1, text, ctx)
				}
				if !strings.Contains(ctx, "report.json") || strings.Index(ctx, "report.json") < strings.Index(ctx, plumbing) {
					t.Errorf("attempt %d's context does not keep HarmFlow's plumbing after the text:\n%s", i+1, ctx)
				}
				if x.Attempts[i].SessionContext != ctx {
					t.Errorf("attempt %d records the context\n%s\nwant the one the harness received\n%s", i+1,
						x.Attempts[i].SessionContext, ctx)
				}
			}
			if strings.Contains(sent[1].Context, first) {
				t.Errorf("the second attempt's context still holds the text saved before:\n%s", sent[1].Context)
			}

			empty := ""
			if _, err := e.app.UpdateSettings(SettingsPatch{SystemPrompt: &empty}); err != nil {
				t.Fatalf("UpdateSettings(systemPrompt: \"\"): %v", err)
			}
			var bare requests
			e.claude.setScript(func(req ports.RunRequest) string { bare.add(req); return "echo 'END ok'" })
			r, _ = e.app.RunTask("guided")
			e.wait(r.ExecutionID, domain.StatusCompleted)
			e.idle("guided")
			got := bare.all()
			if len(got) != 1 || !strings.HasPrefix(got[0].Context, "This session is run by HarmFlow") ||
				strings.Contains(got[0].Context, "## ") {
				var contexts []string
				for _, req := range got {
					contexts = append(contexts, req.Context)
				}
				t.Errorf("with an empty text, the contexts sent are %q, want one, HarmFlow's alone with no heading", contexts)
			}
		})
	}
}

// harmflow-app#849: a script task runs no harness, so it never receives the general system prompt: neither its
// program's environment nor its arguments hold it, and no harness is prepared.
func TestScriptTaskReceivesNoGeneralSystemPrompt(t *testing.T) {
	e := newEnv(t)
	text := "General instructions for every session."
	if _, err := e.app.UpdateSettings(SettingsPatch{SystemPrompt: &text}); err != nil {
		t.Fatalf("UpdateSettings(systemPrompt): %v", err)
	}
	var q requests
	e.claude.setScript(func(req ports.RunRequest) string { q.add(req); return "echo 'END ok'" })
	e.codex.setScript(func(req ports.RunRequest) string { q.add(req); return "echo 'END ok'" })
	e.createScript("plain", "  script:\n    inline:\n      interpreter: [/bin/sh]\n      source: |\n        env\n        echo \"args=$*\"\n")
	x := e.runScript("plain", domain.StatusCompleted)
	lines := e.output(x.ID)
	if !contains(lines, "stdout: args=") {
		t.Fatalf("the script's output %q lacks its arguments' line", lines)
	}
	for _, l := range lines {
		if strings.Contains(l, text) {
			t.Errorf("the script's output holds the general system prompt: %q", l)
		}
	}
	if got := q.all(); len(got) != 0 {
		t.Errorf("a script task prepared %d harness sessions, want none", len(got))
	}
}

// What the agent writes — its progress, its last message, its report — is redacted before HarmFlow keeps or relays
// it: in the record and the API, the work-item ledger, context.json, the event log, and the next attempt's context. It
// is redacted before it is trimmed, so a token cut short by a trim leaves no prefix behind.
func TestAgentTextRedactedEverywhere(t *testing.T) {
	e := newEnv(t)
	token := "ghp_" + strings.Repeat("c", 36)
	e.create("agent-secret", "    fallback:\n      candidates:\n        - provider: codex\n")
	var progress []string
	for _, p := range []map[string]string{
		{"type": "step.started", "phase": "running", "message": "Signing in with " + token},
		{"type": "work_item.selected", "workItem": "o/r#7", "message": "Fix " + token},
		// Trimmed to 1000 characters first, the token would keep 10 of its characters, too few to match.
		{"type": "workspace.changed", "branch": "work", "message": strings.Repeat("x", 990) + token},
	} {
		line, _ := json.Marshal(p)
		progress = append(progress, "'"+string(line)+"'")
	}
	report, _ := json.Marshal(map[string]any{"outcome": "completed", "summary": "Opened it with " + token,
		"lastOperation": "git push " + token,
		"workItems": []any{map[string]any{"key": "o/r#7", "outcome": "completed", "title": "Fix " + token,
			"tests": map[string]any{"status": "failed", "summary": token + " in the output"}}},
		"warnings": []any{map[string]any{"code": "other", "message": "saw " + token}}})
	var mu sync.Mutex
	var second string
	e.claude.setScript(func(req ports.RunRequest) string {
		return fmt.Sprintf("printf '%%s\\n' %s >> %s/progress.jsonl\necho 'Pushed with %s'\necho 'END quota'",
			strings.Join(progress, " "), req.ExecutionDir, token)
	})
	e.codex.setScript(func(req ports.RunRequest) string {
		if req.Prompt != "" { // validation's policy check prepares with no prompt
			mu.Lock()
			second = req.Context
			mu.Unlock()
		}
		return fmt.Sprintf("printf '%%s' '%s' > %s/report.json\necho 'END ok'", report, req.ExecutionDir)
	})
	r, _ := e.app.RunTask("agent-secret")
	e.wait(r.ExecutionID, domain.StatusCompleted, domain.StatusNeedsAttention)
	e.idle("agent-secret")
	x, _ := e.app.GetExecution(r.ExecutionID)
	if len(x.Attempts) != 2 || len(x.WorkItems) != 1 {
		t.Fatalf("%d attempts and %d work items, want 2 and 1", len(x.Attempts), len(x.WorkItems))
	}
	view, _ := json.Marshal(x)
	kept := map[string]string{"the API's record": string(view)}
	for name, path := range map[string]string{
		"the record on disk":   filepath.Join(e.home, "state", "executions", r.ExecutionID+".json"),
		"the work-item ledger": filepath.Join(e.home, "state", "workitems.json"),
		"context.json":         filepath.Join(x.ExecutionDir, "context.json"),
		"the event log":        filepath.Join(e.home, "logs", r.ExecutionID+".jsonl"),
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		kept[name] = string(data)
	}
	mu.Lock()
	kept["attempt 2's context"] = second
	mu.Unlock()
	for name, text := range kept {
		if strings.Contains(text, "ghp_") {
			t.Errorf("%s keeps the token, or part of it:\n%s", name, text)
		}
		// A field that was dropped would also hold no token; [REDACTED] shows the text was kept, redacted.
		if !strings.Contains(text, "[REDACTED]") {
			t.Errorf("%s has no [REDACTED]:\n%s", name, text)
		}
	}
}

// HarmFlow's context never names the task, since a prompt may name the same thing as the task's id or name, and it
// points at context.json only once the file holds a previous attempt, work items, or parameters.
func TestContextNeverNamesTheTask(t *testing.T) {
	contextNeverNamesTheTask(t, nil)
}

// harmflow-app#1247: the context shows a warning as an object with the codes the report's schema allows, since a
// session shown only "warnings":[...] wrote a warning as a string, and the daemon ignored the whole report.
func TestContextShowsAWarningsShape(t *testing.T) {
	r := &run{x: &domain.Execution{ID: "exec-shape", Trigger: domain.TriggerManual}}
	ctx := r.harmflowContext(1, nil)
	if !strings.Contains(ctx, `"warnings":[{"code":"`+reportWarningCodes+`","message"}]`) {
		t.Errorf("the context does not show a warning's shape:\n%s", ctx)
	}
	var s struct {
		Properties struct {
			Warnings struct {
				Items struct {
					Properties struct {
						Code struct {
							Enum []string `json:"enum"`
						} `json:"code"`
					} `json:"properties"`
				} `json:"items"`
			} `json:"warnings"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(contracts.ExecutionReportSchema, &s); err != nil {
		t.Fatal(err)
	}
	if want := strings.Join(s.Properties.Warnings.Items.Properties.Code.Enum, "|"); reportWarningCodes != want {
		t.Errorf("the context shows the codes %q, want the schema's %q", reportWarningCodes, want)
	}
}

// harmflow-app#950: the check of the task files once every harness is detected validates again only the files the
// daemon loaded at start. A task created through the API while a detection still runs was validated in full by its
// creation: the check prepares no harness for it and announces no update of it, and still checks the file loaded at
// start, in the same run.
func TestCheckTasksLeavesATaskCreatedAfterStart(t *testing.T) {
	var release func()
	e := newEnv(t, func(e *env) {
		release = e.codex.hold(t)
		loaded := strings.Replace(taskYAML("loaded", ""), "provider: claude-code", "provider: codex", 1)
		if err := os.WriteFile(filepath.Join(e.paths.Tasks, "loaded.yaml"), []byte(loaded), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	if !e.poll(10*time.Second, e.codex.holding) {
		t.Fatal("the start's detection of Codex never ran")
	}
	e.create("created", "")

	var mu sync.Mutex
	checks := map[string]int{} // the policy checks each harness received once the task was created
	count := func(harness string) func(ports.RunRequest) string {
		return func(req ports.RunRequest) string {
			if req.PolicyCheck {
				mu.Lock()
				checks[harness]++
				mu.Unlock()
			}
			return "echo 'END ok'"
		}
	}
	e.claude.setScript(count(domain.HarnessClaudeCode))
	e.codex.setScript(count(domain.HarnessCodex))
	policyChecks := func(harness string) int {
		mu.Lock()
		defer mu.Unlock()
		return checks[harness]
	}
	release()
	// The check takes the tasks in the order of their IDs, so it would have checked created before loaded.
	if !e.poll(10*time.Second, func() bool { return policyChecks(domain.HarnessCodex) > 0 }) {
		t.Fatal("the check once Codex was detected prepared no harness for loaded, want it checked against Codex")
	}
	if n := policyChecks(domain.HarnessClaudeCode); n != 0 {
		t.Errorf("the check once Codex was detected prepared Claude Code %d times for created, want none", n)
	}
	for _, ev := range e.published(domain.EventTaskUpdated) {
		if ev.TaskID == "created" && ev.MessageKey == "task_checked" {
			t.Errorf("the check once Codex was detected announced created as updated: %+v", ev)
		}
	}
}

// harmflow-app#949: the daemon checks the task files it loaded at start against the harnesses once every harness is
// detected, which on a loaded machine can come once the harnesses' scripts are set. That check prepares the preferred
// harness with no prompt, for its policy, and is no attempt: the test counts three attempts all the same. The hook
// restarts the daemon, so the task's file is one it loaded, and runs the check where it raced, once the harnesses'
// scripts are set and before the first execution.
func TestContextCountsNoPolicyCheck(t *testing.T) {
	if n := contextNeverNamesTheTask(t, func(e *env) *env {
		e = e.restart(t)
		e.app.checkTasks(t.Context())
		return e
	}); n == 0 {
		t.Errorf("checkTasks prepared no harness for the task, so the test raced nothing")
	}
}

// contextNeverNamesTheTask runs a general task twice, its first execution failing over from Claude Code to Codex and
// its second ending on Claude Code, and checks the context of each of the three attempts. between, when set, runs once
// the harnesses' scripts are set, before the first execution, and returns the env the test goes on with. It returns how
// many policy checks the harnesses received.
func contextNeverNamesTheTask(t *testing.T, between func(*env) *env) int {
	t.Helper()
	e := newEnv(t)
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: `apiVersion: harmflow/v1alpha1
kind: Task
metadata:
  id: napoleon
  name: Napoleon
spec:
  type: general
  prompt: Who is the napoleon?
  harness:
    preferred:
      provider: claude-code
    fallback:
      candidates:
        - provider: codex
`}); err != nil {
		t.Fatal(err)
	}
	// attempt is what a harness was prepared for in an execution.
	type attempt struct {
		harness, execution, context string
	}
	var mu sync.Mutex
	var attempts []attempt
	policyChecks := 0
	capture := func(harness string, req ports.RunRequest) {
		mu.Lock()
		defer mu.Unlock()
		if req.Prompt == "" { // validation's policy check prepares with no prompt
			policyChecks++
			return
		}
		attempts = append(attempts, attempt{harness: harness, execution: filepath.Base(req.ExecutionDir), context: req.Context})
	}
	e.claude.setScript(func(req ports.RunRequest) string { capture(domain.HarnessClaudeCode, req); return "echo 'END quota'" })
	e.codex.setScript(func(req ports.RunRequest) string {
		capture(domain.HarnessCodex, req)
		return fmt.Sprintf(`printf '{"outcome":"completed","workItems":[{"key":"o/r#1"}]}' > %s/report.json; echo 'END ok'`,
			req.ExecutionDir)
	})
	if between != nil {
		e = between(e)
	}
	r, err := e.app.RunTask("napoleon")
	if err != nil {
		t.Fatalf("RunTask(napoleon), the first execution: %v", err)
	}
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	e.claude.setScript(func(req ports.RunRequest) string { capture(domain.HarnessClaudeCode, req); return "echo 'END ok'" })
	r, err = e.app.RunTask("napoleon")
	if err != nil {
		t.Fatalf("RunTask(napoleon), the second execution: %v", err)
	}
	e.wait(r.ExecutionID, domain.StatusCompleted)
	mu.Lock()
	defer mu.Unlock()
	if len(attempts) != 3 {
		seen := make([]string, len(attempts))
		for i, at := range attempts {
			seen[i] = fmt.Sprintf("%s in %q", at.harness, at.execution)
		}
		t.Fatalf("%d attempts (%s), want 3", len(attempts), strings.Join(seen, ", "))
	}
	// The default workspace is named after the task id, and the harness shows it as the working directory anyway.
	first := strings.ReplaceAll(attempts[0].context, x.WorkspacePath, "")
	if strings.Contains(strings.ToLower(first), "napoleon") || strings.Contains(first, "context.json") {
		t.Errorf("the first attempt of a general task with no history names the task or context.json:\n%s", attempts[0].context)
	}
	if !strings.Contains(attempts[1].context, "context.json") {
		t.Errorf("an attempt after a previous one does not point at context.json:\n%s", attempts[1].context)
	}
	if !strings.Contains(attempts[2].context, "context.json") {
		t.Errorf("an execution of a task with work items does not point at context.json:\n%s", attempts[2].context)
	}
	// context.json still carries the task's identity for the skills that sign their work with it.
	data, err := os.ReadFile(filepath.Join(x.ExecutionDir, "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Task struct{ ID string } `json:"task"`
	}
	if err := json.Unmarshal(data, &doc); err != nil || doc.Task.ID != "napoleon" {
		t.Errorf("context.json task id %q (%v)", doc.Task.ID, err)
	}
	return policyChecks
}

// A record is saved from a copy taken under the lock, since the executor may change it at the same time: a queued
// firing is saved while the execution it waited for ends and starts it. go test -race catches an unlocked save.
func TestSaveWhileTheExecutionChanges(t *testing.T) {
	e := newEnv(t)
	e.create("save", "")
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	r, _ := e.app.RunTask("save")
	e.wait(r.ExecutionID, domain.StatusCompleted)
	// The execution ended, so the daemon holds its summary: the record changed and saved here is the one on disk.
	x, err := e.app.d.Executions.Load(r.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			e.app.mu.Lock()
			x.CurrentStep = fmt.Sprintf("step %d", i)
			e.app.mu.Unlock()
		}
	}()
	for i := 0; i < 100; i++ {
		e.app.persistExecution(x)
	}
	<-done
}

// A harness already unavailable when the task fires is skipped for the fallback: the event names it, and the execution
// starts on the fallback.
func TestUnavailableStartsOnFallback(t *testing.T) {
	e := newEnv(t)
	e.create("unavail", "    fallback:\n      candidates:\n        - provider: codex\n")
	e.claude.mu.Lock()
	e.claude.unavailable = true
	e.claude.mu.Unlock()
	r, _ := e.app.RunTask("unavail")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	if len(x.Attempts) != 1 || x.Attempts[0].Harness != domain.HarnessCodex {
		t.Fatalf("attempts: %+v", x.Attempts)
	}
	events, _, _ := e.app.ExecutionEvents(r.ExecutionID, 0, 0)
	unavailable, started := -1, -1
	for i, ev := range events {
		switch ev.Type {
		case domain.EventHarnessUnavailable:
			unavailable = i
			if ev.Harness != domain.HarnessClaudeCode || !strings.Contains(ev.Message, domain.HarnessClaudeCode) {
				t.Errorf("%s names %q (%q), want %s", ev.Type, ev.Harness, ev.Message, domain.HarnessClaudeCode)
			}
		case domain.EventExecutionStarted:
			started = i
			if ev.Harness != domain.HarnessCodex {
				t.Errorf("%s names %q, want %s", ev.Type, ev.Harness, domain.HarnessCodex)
			}
		}
	}
	if unavailable < 0 {
		t.Error("no explicit event named the unavailable harness")
	}
	// The harness is revalidated before the execution starts.
	if started < unavailable {
		t.Errorf("execution.started at %d, harness.unavailable at %d", started, unavailable)
	}
}

// With no ready harness in its chain, the execution fails without starting, and names the harness.
func TestUnavailableWithoutFallbackNeverStarts(t *testing.T) {
	e := newEnv(t)
	e.create("gone", "")
	e.claude.mu.Lock()
	e.claude.unavailable = true
	e.claude.mu.Unlock()
	r, _ := e.app.RunTask("gone")
	x := e.wait(r.ExecutionID, domain.StatusFailed)
	if x.StartedAt != nil || x.TimeoutAt != nil || len(x.Attempts) != 0 {
		t.Errorf("the execution started: startedAt %v, timeoutAt %v, attempts %+v", x.StartedAt, x.TimeoutAt, x.Attempts)
	}
	if x.WorkspacePath != "" || x.ExecutionDir != "" {
		t.Errorf("the workspace was prepared: %q, %q", x.WorkspacePath, x.ExecutionDir)
	}
	if _, err := os.Stat(filepath.Join(e.app.d.Paths.Workspace, "gone")); !os.IsNotExist(err) {
		t.Errorf("the workspace exists: %v", err)
	}
	if !strings.Contains(x.ErrorMessage, domain.HarnessClaudeCode) {
		t.Errorf("error %q does not name the harness", x.ErrorMessage)
	}
	types := map[string]bool{}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline) && !types[domain.EventExecutionFailed]; {
		events, _, _ := e.app.ExecutionEvents(r.ExecutionID, 0, 0)
		for _, ev := range events {
			types[ev.Type] = true
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !types[domain.EventHarnessUnavailable] || !types[domain.EventExecutionFailed] {
		t.Errorf("events: %v", types)
	}
	if types[domain.EventExecutionStarted] {
		t.Error("execution.started was emitted for an execution that never started")
	}
}

// harmflow-app#608: a harness whose CLI is not installed when the task fires is skipped for the fallback, as a
// signed-out one is, and its one event says the CLI was not found.
func TestNotInstalledStartsOnFallback(t *testing.T) {
	e := newEnv(t)
	e.create("not-installed", codexFallback)
	e.claude.mu.Lock()
	e.claude.notInstalled = true
	e.claude.mu.Unlock()
	r, _ := e.app.RunTask("not-installed")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	if len(x.Attempts) != 1 || x.Attempts[0].Harness != domain.HarnessCodex || x.Attempts[0].Outcome != domain.AttemptSucceeded {
		t.Fatalf("attempts %+v, want one Codex attempt succeeding", x.Attempts)
	}
	counts, last := e.eventCounts(r.ExecutionID)
	unavailable := last[domain.EventHarnessUnavailable]
	if counts[domain.EventHarnessUnavailable] != 1 || unavailable.Harness != domain.HarnessClaudeCode ||
		unavailable.Payload["readiness"] != "not_installed" {
		t.Errorf("%d %s events, the last %+v; want one naming Claude Code not installed",
			counts[domain.EventHarnessUnavailable], domain.EventHarnessUnavailable, unavailable)
	}
	if !strings.Contains(unavailable.Message, "claude was not found") || strings.Contains(unavailable.Message, "signed in") {
		t.Errorf("%s says %q, want the not-found diagnostic", domain.EventHarnessUnavailable, unavailable.Message)
	}
	e.onlyUnavailable(r.ExecutionID, x)
}

// harmflow-app#608: with no fallback, a harness whose CLI is not installed fails the execution without starting it, and
// the error names the harness and says its CLI was not found.
func TestNotInstalledWithoutFallbackNeverStarts(t *testing.T) {
	e := newEnv(t)
	e.create("not-installed", "")
	e.claude.mu.Lock()
	e.claude.notInstalled = true
	e.claude.mu.Unlock()
	r, _ := e.app.RunTask("not-installed")
	x := e.wait(r.ExecutionID, domain.StatusFailed)
	if x.StartedAt != nil || len(x.Attempts) != 0 {
		t.Errorf("the execution started: startedAt %v, attempts %+v", x.StartedAt, x.Attempts)
	}
	if !strings.Contains(x.ErrorMessage, domain.HarnessClaudeCode) || !strings.Contains(x.ErrorMessage, "claude was not found") {
		t.Errorf("error %q does not name the harness and say its CLI was not found", x.ErrorMessage)
	}
	if n := e.claude.promptCount(); n != 0 {
		t.Errorf("Claude Code got %d prompts, want 0", n)
	}
	e.onlyUnavailable(r.ExecutionID, x)
}

// harmflow-app#608: a harness found ready whose executable is gone when the daemon starts it ends its attempt as an
// unavailable harness, which fails over to Codex.
func TestStartFailureFailsOver(t *testing.T) {
	e := newEnv(t)
	e.create("start-failure", codexFallback)
	e.claude.mu.Lock()
	e.claude.missing = filepath.Join(t.TempDir(), "claude")
	e.claude.mu.Unlock()
	r, _ := e.app.RunTask("start-failure")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	if len(x.Attempts) != 2 || x.HarnessSwitches != 1 ||
		x.Attempts[0].Harness != domain.HarnessClaudeCode || x.Attempts[0].Outcome != domain.AttemptHarnessUnavailable ||
		x.Attempts[1].Harness != domain.HarnessCodex || x.Attempts[1].Outcome != domain.AttemptSucceeded {
		t.Fatalf("attempts %+v, %d switches; want Claude Code unavailable, then Codex succeeding", x.Attempts,
			x.HarnessSwitches)
	}
	if first := x.Attempts[0]; first.ErrorKey != "harness_start_failed" ||
		!strings.HasPrefix(first.ErrorMessage, "starting "+domain.HarnessClaudeCode+": ") {
		t.Errorf("the first attempt's error is %q (%q), want starting Claude Code failed (harness_start_failed)",
			first.ErrorMessage, first.ErrorKey)
	}
	counts, last := e.eventCounts(r.ExecutionID)
	switched := last[domain.EventHarnessSwitched]
	if counts[domain.EventHarnessSwitched] != 1 || switched.Payload["from"] != domain.HarnessClaudeCode ||
		switched.Payload["to"] != domain.HarnessCodex || switched.Payload["reason"] != string(domain.ClassHarnessUnavailable) {
		t.Errorf("%d %s events, the last %+v; want one from Claude Code to Codex for harness_unavailable",
			counts[domain.EventHarnessSwitched], domain.EventHarnessSwitched, switched)
	}
	e.onlyUnavailable(r.ExecutionID, x)
}

// onlyUnavailable fails when an attempt or the execution reads as an exhausted quota, a rate limit, a network failure,
// a timeout, or a task error, or when a quota, rate-limit, or network event was logged: a harness that cannot run is
// unavailable, and nothing else.
func (e *env) onlyUnavailable(executionID string, x ExecutionView) {
	e.t.Helper()
	for _, at := range x.Attempts {
		switch at.Outcome {
		case domain.AttemptQuotaExhausted, domain.AttemptRateLimited, domain.AttemptNetworkFailed, domain.AttemptTimedOut,
			domain.AttemptFailed:
			e.t.Errorf("attempt %d on %s is %s, want no quota, rate limit, network failure, timeout, or task error",
				at.Number, at.Harness, at.Outcome)
		}
	}
	if x.ErrorKey != "" && x.ErrorParams["errorClass"] != string(domain.ClassHarnessUnavailable) {
		e.t.Errorf("the execution's error is %q (%q, %v), want an unavailable harness or none", x.ErrorMessage, x.ErrorKey,
			x.ErrorParams)
	}
	counts, _ := e.eventCounts(executionID)
	for _, typ := range []string{domain.EventHarnessQuotaExhausted, domain.EventHarnessRateLimited,
		domain.EventHarnessNetworkWaiting} {
		if counts[typ] != 0 {
			e.t.Errorf("%d %s events, want 0", counts[typ], typ)
		}
	}
}

// A harness whose first check still runs is checking, never not installed; its result arrives with harness.checked,
// and a later check keeps the previous result until the new one lands.
func TestHarnessIsCheckingUntilItsCheckEnds(t *testing.T) {
	var release func()
	e := newEnv(t, func(e *env) { release = e.codex.hold(t) })
	sub, _, cancel := e.app.Subscribe(0)
	defer cancel()
	codex := func() ports.HarnessInfo {
		t.Helper()
		for _, h := range e.app.Harnesses() {
			if h.ID == domain.HarnessCodex {
				return h
			}
		}
		t.Fatal("codex is not listed")
		return ports.HarnessInfo{}
	}
	checked := func() domain.Event {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for {
			select {
			case ev := <-sub:
				if ev.Type == domain.EventHarnessChecked && ev.Harness == domain.HarnessCodex {
					return ev
				}
			case <-timeout:
				t.Fatal("no harness.checked for codex")
			}
		}
	}

	if h := codex(); h.Readiness != "checking" || h.Detected || !h.LastCheckedAt.IsZero() || h.DiagnosticKey != "detection_running" {
		t.Errorf("while its first check runs: %+v", h)
	}
	release()
	ev := checked()
	if ev.Payload["readiness"] != "ready" || ev.Message != "" || ev.MessageKey != "" || ev.TaskID != "" {
		t.Errorf("harness.checked %+v", ev)
	}
	first := codex()
	if first.Readiness != "ready" || !first.Detected || first.LastCheckedAt.IsZero() {
		t.Errorf("once its check ended: %+v", first)
	}

	release = e.codex.hold(t)
	go e.app.RefreshHarnesses(context.Background())
	if !e.poll(10*time.Second, e.codex.holding) {
		t.Fatal("the second check did not start")
	}
	if h := codex(); h.Readiness != "ready" || !h.LastCheckedAt.Equal(first.LastCheckedAt) {
		t.Errorf("while a later check runs: %+v", h)
	}
	e.clock.Advance(time.Minute)
	release()
	checked()
	if h := codex(); h.Readiness != "ready" || !h.LastCheckedAt.After(first.LastCheckedAt) {
		t.Errorf("once the later check ended: %+v", h)
	}
}

// harmflow-app#669: Detect again returns at once, and its detection lands however long it takes, on the daemon's own
// context. The harnesses are detected one at a time, and requests made while a detection runs ask for one more pass
// after it, never for one beside it.
func TestDetectAgainLandsAfterItsRequest(t *testing.T) {
	e := newEnv(t)
	// detect stores a harness's result before it announces it, so the inventory can read ready while a startup check
	// is still to be announced. Wait for those announcements: one made after Subscribe would count as Detect again's.
	announced := func() bool {
		checks := map[string]int{}
		for _, ev := range e.published(domain.EventHarnessChecked) {
			checks[ev.Harness]++
		}
		return checks[domain.HarnessClaudeCode] > 0 && checks[domain.HarnessCodex] > 0
	}
	if !e.poll(10*time.Second, announced) {
		t.Fatalf("the startup detection did not announce every harness: %+v", e.app.Harnesses())
	}
	sub, _, cancel := e.app.Subscribe(0)
	defer cancel()
	release := e.codex.hold(t)

	e.app.RedetectHarnesses()
	if !e.poll(10*time.Second, e.codex.holding) {
		t.Fatal("RedetectHarnesses returned, and no detection of codex started")
	}
	e.app.RedetectHarnesses()
	e.app.RedetectHarnesses()
	time.Sleep(200 * time.Millisecond)
	e.codex.mu.Lock()
	held := e.codex.held
	e.codex.mu.Unlock()
	if held != 1 {
		t.Errorf("%d detections of codex run at once after three requests, want 1", held)
	}
	release()

	checks := map[string]int{}
	timeout := time.After(10 * time.Second)
	for checks[domain.HarnessCodex] < 2 {
		select {
		case ev := <-sub:
			if ev.Type == domain.EventHarnessChecked {
				checks[ev.Harness]++
			}
		case <-timeout:
			t.Fatalf("harness.checked by harness = %v, want codex twice: the held pass, then the one asked for during it", checks)
		}
	}
	extra := time.After(500 * time.Millisecond)
	for done := false; !done; {
		select {
		case ev := <-sub:
			if ev.Type == domain.EventHarnessChecked {
				checks[ev.Harness]++
			}
		case <-extra:
			done = true
		}
	}
	want := map[string]int{domain.HarnessClaudeCode: 2, domain.HarnessCodex: 2}
	if !maps.Equal(checks, want) {
		t.Errorf("harness.checked by harness = %v, want %v: one pass, then a single one for the requests made during it", checks, want)
	}
}

// harmflow-app#669: only the daemon's stop ends a detection Detect again asked for, and Stop waits for it, so no
// harness check is announced after daemon.stopping.
func TestStopEndsTheDetectionDetectAgainAskedFor(t *testing.T) {
	var mu sync.Mutex
	var types []string
	e := newEnv(t, func(e *env) {
		e.events.setHook(func(ev domain.Event) {
			mu.Lock()
			types = append(types, ev.Type)
			mu.Unlock()
		})
	})
	checked := func() bool {
		for _, h := range e.app.Harnesses() {
			if h.Readiness != "ready" {
				return false
			}
		}
		return true
	}
	if !e.poll(10*time.Second, checked) {
		t.Fatalf("the startup detection did not end: %+v", e.app.Harnesses())
	}
	e.codex.hold(t)
	e.codex.mu.Lock()
	e.codex.cutLag = 300 * time.Millisecond
	e.codex.mu.Unlock()
	e.app.RedetectHarnesses()
	if !e.poll(10*time.Second, e.codex.holding) {
		t.Fatal("the detection Detect again asked for never reached codex")
	}
	e.app.Stop(domain.Text{Message: "test stop"})
	if e.codex.holding() {
		t.Fatal("Stop returned while the detection Detect again asked for was still running")
	}
	mu.Lock()
	defer mu.Unlock()
	stopping := slices.Index(types, domain.EventDaemonStopping)
	if stopping < 0 {
		t.Fatalf("events = %v, want %s among them", types, domain.EventDaemonStopping)
	}
	if after := slices.Index(types[stopping:], domain.EventHarnessChecked); after >= 0 {
		t.Errorf("events = %v, want no %s after %s", types, domain.EventHarnessChecked, domain.EventDaemonStopping)
	}
}

// A rate limit retries on the same harness, never switches.
func TestRateLimitRetriesSameHarness(t *testing.T) {
	e := newEnv(t)
	e.create("rated", "    fallback:\n      candidates:\n        - provider: codex\n  execution:\n    rateLimit:\n      initialWaitSeconds: 1\n")
	var n int
	var mu sync.Mutex
	e.claude.setScript(func(ports.RunRequest) string {
		mu.Lock()
		defer mu.Unlock()
		n++
		if n == 1 {
			return "echo 'END rate'"
		}
		return "echo 'END ok'"
	})
	r, _ := e.app.RunTask("rated")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	if len(x.Attempts) != 2 || x.Attempts[1].Harness != domain.HarnessClaudeCode || x.HarnessSwitches != 0 {
		t.Fatalf("attempts: %+v", x.Attempts)
	}
}

// Misfires coalesce into one catch-up, or are skipped.
func TestMisfiresCoalesce(t *testing.T) {
	e := newEnv(t)
	e.create("daily", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n")
	e.create("daily-skip", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n    missedRun:\n      policy: skip\n")
	e.clock.Advance(3 * 24 * time.Hour) // the machine was off for three days
	e.app.Tick()
	runs := e.executions("daily")
	if len(runs) != 1 || runs[0].Trigger != domain.TriggerCatchUp {
		t.Fatalf("daily: %+v", runs)
	}
	e.wait(runs[0].ID, domain.StatusCompleted)
	if n := len(e.executions("daily-skip")); n != 0 {
		t.Errorf("skip policy ran %d executions", n)
	}
	// The next firing is the next occurrence, on time.
	view, _ := e.app.GetTask("daily")
	if view.NextFireAt == nil || view.NextFireAt.Hour() != 9 || !view.NextFireAt.After(e.clock.Now()) {
		t.Errorf("next fire %v", view.NextFireAt)
	}
	e.clock.Advance(view.NextFireAt.Sub(e.clock.Now()) + 10*time.Second)
	e.app.Tick()
	runs = e.executions("daily")
	if len(runs) != 2 || runs[0].Trigger != domain.TriggerSchedule {
		t.Fatalf("on-time firing: %+v", runs)
	}
}

// Firings missed while the daemon was down follow the task's missed-run policy once, after the restart: one catch-up
// for the first missed firing, or none. The next firing is the next occurrence, and another restart runs nothing.
func TestMisfiresAcrossRestart(t *testing.T) {
	e := newEnv(t)
	e.create("daily", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n")
	e.create("daily-skip", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n    missedRun:\n      policy: skip\n")
	e.app.Stop(domain.Text{Message: "test restart"}) // at 08:00, before the first firing
	e.clock.Advance(3 * 24 * time.Hour)              // the daemon was down for three days
	e = e.restart(t)
	e.app.Tick()
	// The start's own tick may have taken the firing and still be starting it.
	var runs []ExecutionSummary
	e.poll(10*time.Second, func() bool { runs = e.executions("daily"); return len(runs) > 0 })
	if len(runs) != 1 || runs[0].Trigger != domain.TriggerCatchUp {
		t.Fatalf("daily: %+v", runs)
	}
	x := e.wait(runs[0].ID, domain.StatusCompleted)
	if first := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC); x.ScheduledFor == nil || !x.ScheduledFor.Equal(first) {
		t.Errorf("catch-up scheduled for %v, want %v", x.ScheduledFor, first)
	}
	if n := len(e.executions("daily-skip")); n != 0 {
		t.Errorf("skip policy ran %d executions", n)
	}
	next := time.Date(2026, 10, 23, 9, 0, 0, 0, time.UTC)
	nextFires := func() {
		t.Helper()
		for _, id := range []string{"daily", "daily-skip"} {
			if view, _ := e.app.GetTask(id); view.NextFireAt == nil || !view.NextFireAt.Equal(next) {
				t.Errorf("%s's next firing is %v, want %v", id, view.NextFireAt, next)
			}
		}
	}
	nextFires()
	e = e.restart(t)
	e.app.Tick()
	if n := len(e.executions("daily")); n != 1 {
		t.Errorf("the second restart ran daily again: %d executions", n)
	}
	if n := len(e.executions("daily-skip")); n != 0 {
		t.Errorf("the second restart ran daily-skip: %d executions", n)
	}
	nextFires()
}

// A script task's firings missed while the daemon was down are caught up once after the restart, for the first missed
// firing, as for any task; the next firing is the next occurrence.
func TestScriptMisfiresAcrossRestart(t *testing.T) {
	e := newEnv(t)
	e.createScript("daily", "  script:\n    command: [/bin/echo, hi]\n  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n")
	e.app.Stop(domain.Text{Message: "test restart"}) // at 08:00, before the first firing
	e.clock.Advance(3 * 24 * time.Hour)              // the daemon was down for three days
	e = e.restart(t)
	e.app.Tick()
	// The start's own tick may have taken the firing and still be starting it.
	var runs []ExecutionSummary
	e.poll(10*time.Second, func() bool { runs = e.executions("daily"); return len(runs) > 0 })
	if len(runs) != 1 || runs[0].Trigger != domain.TriggerCatchUp {
		t.Fatalf("executions(daily) = %+v, want one catch-up", runs)
	}
	x := e.wait(runs[0].ID, domain.StatusCompleted)
	e.idle("daily")
	if first := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC); x.ScheduledFor == nil || !x.ScheduledFor.Equal(first) {
		t.Errorf("catch-up scheduled for %v, want %v", x.ScheduledFor, first)
	}
	if x.Script == nil || x.Script.ExitCode == nil || *x.Script.ExitCode != 0 {
		t.Errorf("the catch-up's script record = %+v, want the program's exit code 0", x.Script)
	}
	next := time.Date(2026, 10, 23, 9, 0, 0, 0, time.UTC)
	if view, _ := e.app.GetTask("daily"); view.NextFireAt == nil || !view.NextFireAt.Equal(next) {
		t.Errorf("GetTask(daily).NextFireAt = %v, want %v", view.NextFireAt, next)
	}
}

// A changed schedule takes effect at once, however it changes: an edit through the API, an edit of the task file, or a
// change of the time zone alone, and for a script task as for any task. The next firing follows the new schedule, and
// the old one never fires.
func TestChangedScheduleTakesEffect(t *testing.T) {
	bangkok, err := time.LoadLocation("Asia/Bangkok")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		from, to string // the schedule block, before and after the change
		external bool   // the task file is edited, and the scan picks it up
		script   bool   // the task is a script task, whose program exits at once
		next     time.Time
	}{
		{"cron through the API", `cron: "0 18 * * *"`, `cron: "30 10 * * *"`, false, false, day.Add(10*time.Hour + 30*time.Minute)},
		{"cron in the task file", `cron: "0 18 * * *"`, `cron: "30 10 * * *"`, true, false, day.Add(10*time.Hour + 30*time.Minute)},
		// 18:00 in Bangkok, UTC+7 all year, is 11:00 UTC.
		{"time zone alone", "timezone: UTC", "timezone: Asia/Bangkok", false, false, time.Date(2026, 10, 20, 18, 0, 0, 0, bangkok)},
		{"cron of a script task through the API", `cron: "0 18 * * *"`, `cron: "30 10 * * *"`, false, true, day.Add(10*time.Hour + 30*time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.clock.Advance(2 * time.Hour) // 10:00 UTC
			schedule := "  schedule:\n    cron: \"0 18 * * *\"\n    timezone: UTC\n"
			if tc.script {
				e.createScript("moved", "  script:\n    command: [/bin/echo, hi]\n"+schedule)
			} else {
				e.create("moved", schedule)
			}
			view, _ := e.app.GetTask("moved")
			if want := day.Add(18 * time.Hour); view.NextFireAt == nil || !view.NextFireAt.Equal(want) {
				t.Fatalf("next firing before the change %v, want %v", view.NextFireAt, want)
			}

			changed := strings.Replace(view.YAML, tc.from, tc.to, 1)
			if changed == view.YAML {
				t.Fatalf("the task file has no %q:\n%s", tc.from, view.YAML)
			}
			if tc.external {
				if err := os.WriteFile(view.Path, []byte(changed), 0o600); err != nil {
					t.Fatal(err)
				}
				e.app.scanTaskFiles(t.Context())
			} else if _, err := e.app.UpdateTask(t.Context(), "moved", TaskInput{YAML: changed, BaseRevision: view.Revision}); err != nil {
				t.Fatal(err)
			}
			view, _ = e.app.GetTask("moved")
			if view.NextFireAt == nil || !view.NextFireAt.Equal(tc.next) {
				t.Fatalf("next firing after the change %v, want %v", view.NextFireAt, tc.next)
			}

			// Within MisfireAfter of the new time, so the firing is on time, not a catch-up.
			e.clock.Advance(tc.next.Sub(e.clock.Now()) + 30*time.Second)
			e.app.Tick()
			runs := e.executions("moved")
			if len(runs) != 1 {
				t.Fatalf("%d executions after the new time, want 1: %+v", len(runs), runs)
			}
			x, err := e.app.GetExecution(runs[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			if x.Trigger != domain.TriggerSchedule || x.ScheduledFor == nil || !x.ScheduledFor.Equal(tc.next) {
				t.Errorf("execution trigger %s, scheduled for %v; want schedule at %v", x.Trigger, x.ScheduledFor, tc.next)
			}
			e.wait(x.ID, domain.StatusCompleted)
			e.idle("moved")

			// The old 18:00 UTC never comes again: the next firing is the new schedule's, a day later.
			view, _ = e.app.GetTask("moved")
			if want := tc.next.AddDate(0, 0, 1); view.NextFireAt == nil || !view.NextFireAt.Equal(want) {
				t.Errorf("next firing after it ran %v, want %v", view.NextFireAt, want)
			}
		})
	}
}

// A script task's cron expression with a named time zone fires at that time in that zone, not in the system's, which
// is UTC here: 18:00 in Bangkok, UTC+7 all year, is 11:00 UTC.
func TestScriptTaskFiresInItsTimeZone(t *testing.T) {
	bangkok, err := time.LoadLocation("Asia/Bangkok")
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 10, 20, 18, 0, 0, 0, bangkok)
	e := newEnv(t)
	e.createScript("zoned", "  script:\n    command: [/bin/echo, hi]\n  schedule:\n    cron: \"0 18 * * *\"\n"+
		"    timezone: Asia/Bangkok\n")
	if view, _ := e.app.GetTask("zoned"); view.NextFireAt == nil || !view.NextFireAt.Equal(want) {
		t.Fatalf("GetTask(zoned).NextFireAt = %v, want %v", view.NextFireAt, want)
	}
	e.clock.Advance(want.Sub(e.clock.Now()) - time.Minute) // 10:59 UTC
	e.app.Tick()
	if runs := e.executions("zoned"); len(runs) != 0 {
		t.Fatalf("executions(zoned) before 18:00 in Bangkok = %+v, want none", runs)
	}
	e.clock.Advance(90 * time.Second) // 11:00:30 UTC
	e.app.Tick()
	runs := e.executions("zoned")
	if len(runs) != 1 {
		t.Fatalf("executions(zoned) after 18:00 in Bangkok = %+v, want one", runs)
	}
	x := e.wait(runs[0].ID, domain.StatusCompleted)
	e.idle("zoned")
	if x.Trigger != domain.TriggerSchedule || x.ScheduledFor == nil || !x.ScheduledFor.Equal(want) {
		t.Errorf("execution trigger %s, scheduled for %v; want schedule at %v", x.Trigger, x.ScheduledFor, want)
	}
}

// A firing that came due while the daemon was down is a misfire however short the outage, here a restart 60 seconds
// after it, and follows the task's missed-run policy.
func TestMisfireAcrossShortRestart(t *testing.T) {
	e := newEnv(t)
	e.create("daily", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n")
	e.create("daily-skip", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n    missedRun:\n      policy: skip\n")
	e.clock.Advance(61 * time.Minute) // 09:01, a minute after the firing
	e = e.restart(t)
	e.app.Tick() // waits for the tick the start ran
	runs := e.executions("daily")
	if len(runs) != 1 || runs[0].Trigger != domain.TriggerCatchUp {
		t.Fatalf("daily: %+v", runs)
	}
	if x, _ := e.app.GetExecution(runs[0].ID); x.ScheduledFor == nil ||
		!x.ScheduledFor.Equal(time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("catch-up scheduled for %v", x.ScheduledFor)
	}
	if n := len(e.executions("daily-skip")); n != 0 {
		t.Errorf("skip policy ran %d executions", n)
	}
	policies := map[string]any{}
	for _, ev := range e.published(domain.EventFiringMissed) {
		policies[ev.TaskID] = ev.Payload["policy"]
	}
	if policies["daily"] != domain.MissedRunOnResume || policies["daily-skip"] != domain.MissedRunSkip {
		t.Errorf("firing.missed policies %v", policies)
	}
	e.wait(runs[0].ID, domain.StatusCompleted)
	// A firing that comes due while the daemon runs is on time.
	e.clock.Advance(24*time.Hour + 10*time.Second)
	e.app.Tick()
	if runs = e.executions("daily"); len(runs) != 2 || runs[0].Trigger != domain.TriggerSchedule {
		t.Fatalf("on-time firing: %+v", runs)
	}
	if runs = e.executions("daily-skip"); len(runs) != 1 || runs[0].Trigger != domain.TriggerSchedule {
		t.Fatalf("on-time firing of daily-skip: %+v", runs)
	}
}

// lastFiring is the latest record of the task's firing history.
func (e *env) lastFiring(id string) firingRecord {
	e.t.Helper()
	e.app.mu.Lock()
	defer e.app.mu.Unlock()
	h := e.app.firings[id]
	if len(h) == 0 {
		e.t.Fatalf("%s has no firing record", id)
	}
	return h[len(h)-1]
}

// The firings of a three-day outage are recorded, the catch-up with its execution and the skipped misfires with the
// policy, and the records survive a restart.
func TestFiringsRecordedAcrossRestart(t *testing.T) {
	e := newEnv(t)
	e.create("daily", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n")
	e.create("daily-skip", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n    missedRun:\n      policy: skip\n")
	e.clock.Advance(3 * 24 * time.Hour) // the daemon was down for three days
	e = e.restart(t)
	e.app.Tick()
	runs := e.executions("daily")
	if len(runs) != 1 {
		t.Fatalf("daily: %+v", runs)
	}
	e.wait(runs[0].ID, domain.StatusCompleted)
	e = e.restart(t)
	e.app.Tick()
	if n := len(e.executions("daily")); n != 1 {
		t.Errorf("the restart ran daily again: %d executions", n)
	}
	first := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	got := e.lastFiring("daily")
	want := firingRecord{ScheduledFor: first, ProcessedAt: e.clock.Now(), Trigger: domain.TriggerCatchUp, Missed: 3,
		Policy: domain.MissedRunOnResume, Outcome: "started", ExecutionID: runs[0].ID}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("daily's record:\n got %+v\nwant %+v", got, want)
	}
	got = e.lastFiring("daily-skip")
	if !got.ScheduledFor.Equal(first) || got.Trigger != domain.TriggerCatchUp || got.Missed != 3 ||
		got.Policy != domain.MissedRunSkip || got.Outcome != "skipped" || got.ExecutionID != "" ||
		got.ReasonKey != "firings_missed_skipped" {
		t.Errorf("daily-skip's record: %+v", got)
	}
}

// A firing due while its task is disabled, pending deletion, or invalid on disk is recorded as skipped, with the
// reason.
func TestHeldBackFiringsRecorded(t *testing.T) {
	e := newEnv(t)
	schedule := "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n"
	for _, id := range []string{"off", "going", "broken", "on"} {
		e.create(id, schedule)
	}
	if _, err := e.app.SetEnabled(t.Context(), "off", false); err != nil {
		t.Fatal(err)
	}
	e.claude.setScript(func(ports.RunRequest) string { return slow })
	r, _ := e.app.RunTask("going")
	e.wait(r.ExecutionID, domain.StatusRunning)
	e.prepared(e.claude)
	if pending, err := e.app.DeleteTask("going"); err != nil || !pending {
		t.Fatalf("delete: %v %v", pending, err)
	}
	view, _ := e.app.GetTask("broken")
	invalid := strings.Replace(view.YAML, "type: general", "type: nope", 1)
	if err := os.WriteFile(filepath.Join(e.paths.Tasks, "broken.yaml"), []byte(invalid), 0o600); err != nil {
		t.Fatal(err)
	}
	e.app.scanTaskFiles(t.Context())
	e.claude.setScript(nil)
	e.clock.Advance(61 * time.Minute)
	e.app.Tick()
	for id, key := range map[string]string{"off": "task_was_disabled", "going": "task_being_deleted",
		"broken": "task_file_invalid"} {
		got := e.lastFiring(id)
		if got.Outcome != "skipped" || got.ReasonKey != key || got.Trigger != domain.TriggerSchedule ||
			got.ExecutionID != "" || got.Reason == "" {
			t.Errorf("%s's record: %+v", id, got)
		}
	}
	if got := e.lastFiring("broken"); got.ReasonParams["file"] != "broken.yaml" {
		t.Errorf("the invalid file's record names %q", got.ReasonParams["file"])
	}
	// The task that could run fired on time, and its record names the execution.
	runs := e.executions("on")
	if got := e.lastFiring("on"); len(runs) != 1 || got.Outcome != "started" || got.ExecutionID != runs[0].ID ||
		got.Trigger != domain.TriggerSchedule || got.Policy != "" {
		t.Errorf("on's record: %+v, executions %+v", got, runs)
	}
	if err := e.app.CancelExecution(r.ExecutionID); err != nil {
		t.Fatal(err)
	}
}

// A script task's firing due while the task is disabled, pending deletion, or invalid on disk is recorded as skipped,
// with the reason, as any task's is, and its program does not run. Each program leaves a file named after its task, and
// the one pending deletion runs from a run by hand, held by a gate file, until the end.
func TestScriptHeldBackFiringsRecorded(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	gate := filepath.Join(dir, "gate")
	schedule := "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n  execution:\n    cancelGraceSeconds: 1\n"
	for _, id := range []string{"off", "broken", "on"} {
		e.createScript(id, fmt.Sprintf("  script:\n    command: [/bin/sh, -c, \"touch %s\"]\n", filepath.Join(dir, id))+schedule)
	}
	e.createScript("going", fmt.Sprintf("  script:\n    command: [/bin/sh, -c, \"echo $$ > %s; while [ ! -e %s ]; do sleep 0.05; done\"]\n",
		filepath.Join(dir, "going"), gate)+schedule)
	if _, err := e.app.SetEnabled(t.Context(), "off", false); err != nil {
		t.Fatal(err)
	}
	r, err := e.app.RunTask("going")
	if err != nil || r.Outcome != "started" {
		t.Fatalf("RunTask(going) = %+v, %v, want started", r, err)
	}
	e.wait(r.ExecutionID, domain.StatusRunning)
	waitForPid(t, filepath.Join(dir, "going"))
	if pending, err := e.app.DeleteTask("going"); err != nil || !pending {
		t.Fatalf("DeleteTask(going) = %v, %v, want pending", pending, err)
	}
	view, _ := e.app.GetTask("broken")
	invalid := strings.Replace(view.YAML, "type: script", "type: nope", 1)
	if err := os.WriteFile(filepath.Join(e.paths.Tasks, "broken.yaml"), []byte(invalid), 0o600); err != nil {
		t.Fatal(err)
	}
	e.app.scanTaskFiles(t.Context())
	e.clock.Advance(61 * time.Minute)
	e.app.Tick()
	for id, key := range map[string]string{"off": "task_was_disabled", "going": "task_being_deleted",
		"broken": "task_file_invalid"} {
		got := e.lastFiring(id)
		if got.Outcome != "skipped" || got.ReasonKey != key || got.Trigger != domain.TriggerSchedule ||
			got.ExecutionID != "" || got.Reason == "" {
			t.Errorf("%s's record: %+v, want skipped on the schedule with %s", id, got, key)
		}
	}
	if got := e.lastFiring("broken"); got.ReasonParams["file"] != "broken.yaml" {
		t.Errorf("the invalid file's record names %q, want broken.yaml", got.ReasonParams["file"])
	}
	// The task that could run fired on time, its record names the execution, and its program ran.
	runs := e.executions("on")
	if got := e.lastFiring("on"); len(runs) != 1 || got.Outcome != "started" || got.ExecutionID != runs[0].ID ||
		got.Trigger != domain.TriggerSchedule || got.Policy != "" {
		t.Fatalf("on's record: %+v, executions %+v", got, runs)
	}
	e.wait(runs[0].ID, domain.StatusCompleted)
	e.idle("on")
	if _, err := os.Stat(filepath.Join(dir, "on")); err != nil {
		t.Errorf("on's program left no file: %v", err)
	}
	// The held-back firings started no program: no execution of their own, and no file.
	for _, id := range []string{"off", "broken"} {
		if runs := e.executions(id); len(runs) != 0 {
			t.Errorf("executions(%s) = %+v, want none", id, runs)
		}
		if _, err := os.Stat(filepath.Join(dir, id)); !os.IsNotExist(err) {
			t.Errorf("%s's program ran: Stat = %v, want not exist", id, err)
		}
	}
	if runs := e.executions("going"); len(runs) != 1 || runs[0].ID != r.ExecutionID {
		t.Errorf("executions(going) = %+v, want only the run by hand %s", runs, r.ExecutionID)
	}
	if err := e.app.CancelExecution(r.ExecutionID); err != nil {
		t.Fatal(err)
	}
	e.wait(r.ExecutionID, domain.StatusCancelled)
	e.idle("going")
}

// firings is a copy of the task's firing history, oldest first.
func (e *env) firings(id string) []firingRecord {
	e.app.mu.Lock()
	defer e.app.mu.Unlock()
	return append([]firingRecord(nil), e.app.firings[id]...)
}

// A run by hand is a firing of its own in the task's history: started on an idle task, then queued, coalesced, or
// skipped by the overlap policy of a running one. The records share the history of the scheduled firings and survive a
// restart.
func TestManualFiringsRecordedAcrossRestart(t *testing.T) {
	e := newEnv(t)
	e.create("busy", "")
	e.create("skipper", "  concurrency:\n    overlappingRuns: skip\n")
	e.create("daily", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n")
	e.claude.setScript(func(ports.RunRequest) string { return slow })

	startedAt := e.clock.Now()
	first, err := e.app.RunTask("busy")
	if err != nil {
		t.Fatal(err)
	}
	e.wait(first.ExecutionID, domain.StatusRunning)
	e.prepared(e.claude)
	e.clock.Advance(time.Minute)
	queuedAt := e.clock.Now()
	second, _ := e.app.RunTask("busy")
	e.clock.Advance(time.Minute)
	coalescedAt := e.clock.Now()
	third, _ := e.app.RunTask("busy")
	if second.Outcome != "queued" || third.Outcome != "coalesced" || third.ExecutionID != second.ExecutionID {
		t.Fatalf("RunTask(busy) = %+v, then %+v; want queued, then coalesced into it", second, third)
	}
	wantBusy := []firingRecord{
		{ScheduledFor: startedAt, ProcessedAt: startedAt, Trigger: domain.TriggerManual, Outcome: "started",
			ExecutionID: first.ExecutionID},
		{ScheduledFor: queuedAt, ProcessedAt: queuedAt, Trigger: domain.TriggerManual, Policy: domain.OverlapQueue,
			Outcome: "queued", ExecutionID: second.ExecutionID},
		{ScheduledFor: coalescedAt, ProcessedAt: coalescedAt, Trigger: domain.TriggerManual, Policy: domain.OverlapQueue,
			Outcome: "coalesced", ExecutionID: second.ExecutionID},
	}
	if got := e.firings("busy"); !reflect.DeepEqual(got, wantBusy) {
		t.Errorf("busy's history:\n got %+v\nwant %+v", got, wantBusy)
	}

	running, err := e.app.RunTask("skipper")
	if err != nil {
		t.Fatal(err)
	}
	e.wait(running.ExecutionID, domain.StatusRunning)
	// busy's run keeps the harness prepared, so prepared would return at once: wait for this run's own preparation, or
	// it may take the script set below and end before it is cancelled.
	if !e.poll(10*time.Second, func() bool { return e.claude.promptCount() == 2 }) {
		t.Fatal("skipper's run was never prepared")
	}
	e.clock.Advance(time.Minute)
	skippedAt := e.clock.Now()
	if r, _ := e.app.RunTask("skipper"); r.Outcome != "skipped" {
		t.Fatalf("RunTask(skipper) = %+v, want skipped", r)
	}
	skipper := e.firings("skipper")
	if len(skipper) != 2 || skipper[0].Outcome != "started" || skipper[0].Policy != "" ||
		skipper[0].ExecutionID != running.ExecutionID {
		t.Fatalf("skipper's history: %+v", skipper)
	}
	if got := skipper[1]; !got.ScheduledFor.Equal(skippedAt) || !got.ProcessedAt.Equal(skippedAt) ||
		got.Trigger != domain.TriggerManual || got.Policy != domain.OverlapSkip || got.Outcome != "skipped" ||
		got.ExecutionID != running.ExecutionID || got.ReasonKey != "firing_skipped" || got.Reason == "" || got.Missed != 0 {
		t.Errorf("skipper's skipped run: %+v", got)
	}

	e.claude.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	for _, id := range []string{first.ExecutionID, running.ExecutionID} {
		if err := e.app.CancelExecution(id); err != nil {
			t.Fatal(err)
		}
		e.wait(id, domain.StatusCancelled)
	}
	e.wait(second.ExecutionID, domain.StatusCompleted)
	e.clock.Advance(58 * time.Minute) // 09:01, a minute after daily is due, so the firing is on time
	e.app.Tick()
	runs := e.executions("daily")
	if len(runs) != 1 {
		t.Fatalf("daily: %+v", runs)
	}
	e.wait(runs[0].ID, domain.StatusCompleted)
	daily := e.firings("daily")
	if len(daily) != 1 || daily[0].Trigger != domain.TriggerSchedule || daily[0].Outcome != "started" {
		t.Fatalf("daily's history: %+v", daily)
	}

	e = e.restart(t)
	for id, want := range map[string][]firingRecord{"busy": wantBusy, "skipper": skipper, "daily": daily} {
		if got := e.firings(id); !reflect.DeepEqual(got, want) {
			t.Errorf("%s's history after a restart:\n got %+v\nwant %+v", id, got, want)
		}
	}
}

// A run by hand the daemon refuses — of a task whose file fails validation, of one pending deletion, of a script task
// on a system it does not declare — is no firing: the caller gets the refusal, and the history gains no record.
func TestRefusedManualRunsRecordNoFiring(t *testing.T) {
	e := newEnv(t)
	e.create("broken", "")
	view, _ := e.app.GetTask("broken")
	invalid := strings.Replace(view.YAML, "type: general", "type: nope", 1)
	if err := os.WriteFile(filepath.Join(e.paths.Tasks, "broken.yaml"), []byte(invalid), 0o600); err != nil {
		t.Fatal(err)
	}
	e.app.scanTaskFiles(t.Context())
	if _, err := e.app.RunTask("broken"); err == nil {
		t.Error("RunTask(broken) of a task whose file fails validation = nil error, want a refusal")
	} else if ae, ok := err.(*Error); !ok || ae.Code != CodeConflict || ae.Key != "task_file_invalid" ||
		ae.Params["file"] != "broken.yaml" {
		t.Errorf("RunTask(broken) = %#v, want %s task_file_invalid naming broken.yaml", err, CodeConflict)
	}
	if got := e.firings("broken"); len(got) != 0 {
		t.Errorf("broken's history: %+v, want none", got)
	}

	e.create("going", "")
	e.claude.setScript(func(ports.RunRequest) string { return slow })
	r, err := e.app.RunTask("going")
	if err != nil {
		t.Fatal(err)
	}
	e.wait(r.ExecutionID, domain.StatusRunning)
	e.prepared(e.claude)
	if pending, err := e.app.DeleteTask("going"); err != nil || !pending {
		t.Fatalf("DeleteTask(going) = %v, %v; want pending", pending, err)
	}
	if _, err := e.app.RunTask("going"); err == nil {
		t.Error("RunTask(going) of a task pending deletion = nil error, want a refusal")
	} else if ae, ok := err.(*Error); !ok || ae.Code != CodeConflict || ae.Key != "task_being_deleted" {
		t.Errorf("RunTask(going) = %#v, want %s task_being_deleted", err, CodeConflict)
	}
	if got := e.firings("going"); len(got) != 1 || got[0].ExecutionID != r.ExecutionID {
		t.Errorf("going's history: %+v, want only the run that started", got)
	}

	e.createScript("windows", "  script:\n    command: [/bin/echo]\n    systems: [windows]\n")
	if _, err := e.app.RunTask("windows"); err == nil {
		t.Error("RunTask(windows) on an undeclared system = nil error, want a refusal")
	} else if ae, ok := err.(*Error); !ok || ae.Code != CodeConflict || ae.Key != "script_system_not_declared" {
		t.Errorf("RunTask(windows) = %#v, want %s script_system_not_declared", err, CodeConflict)
	}
	if got := e.firings("windows"); len(got) != 0 {
		t.Errorf("windows's history: %+v, want none", got)
	}
	if err := e.app.CancelExecution(r.ExecutionID); err != nil {
		t.Fatal(err)
	}
}

// savedSchedule is the task's schedule state as the state store holds it on disk, or nil.
func (e *env) savedSchedule(id string) *scheduleState {
	e.t.Helper()
	var f scheduleFile
	if ok, err := e.app.d.State.Load("scheduler", &f); err != nil || !ok {
		e.t.Fatalf("load the scheduler state: %v %v", ok, err)
	}
	return f.Tasks[id]
}

// A task file that fails validation when the daemon starts keeps the schedule state the previous run saved: the
// firings due while it stays invalid are recorded as skipped, by the saved rule, and once it is fixed the next firing
// follows that rule, not the time of the fix. A task with no saved state gets none, and one whose valid file drops its
// schedule, or whose file is gone, drops its state as before.
func TestInvalidAtStartKeepsItsSchedule(t *testing.T) {
	e := newEnv(t)
	e.create("daily", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n    missedRun:\n      policy: run_on_resume\n")
	e.create("every-day", "  schedule:\n    interval: 1d\n")
	e.create("unscheduled", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n")
	e.create("deleted", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n")
	valid := map[string]string{}
	for _, id := range []string{"daily", "every-day"} {
		view, _ := e.app.GetTask(id)
		valid[id] = view.YAML
	}
	write := func(id, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(e.paths.Tasks, id+".yaml"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// While the daemon is down for three days, from 08:00: two files fail validation and keep their schedules, one
	// drops its schedule, one is deleted, and an invalid file appears that never had a schedule state.
	e.app.Stop(domain.Text{Message: "test restart"})
	for id, content := range valid {
		write(id, strings.Replace(content, "type: general", "type: nope", 1))
	}
	write("unscheduled", taskYAML("unscheduled", ""))
	if err := os.Remove(filepath.Join(e.paths.Tasks, "deleted.yaml")); err != nil {
		t.Fatal(err)
	}
	write("new-broken", strings.Replace(taskYAML("new-broken", "  schedule:\n    cron: \"0 9 * * *\"\n"),
		"type: general", "type: nope", 1))
	e.clock.Advance(3 * 24 * time.Hour) // 2026-10-23 08:00
	e = e.restart(t)
	e.app.Tick()

	day := func(d, hour int) time.Time { return time.Date(2026, 10, d, hour, 0, 0, 0, time.UTC) }
	for _, tc := range []struct {
		id       string
		rule, tz string
		next     time.Time
		first    time.Time // the first misfire, which the catch-up record carries
		misfires int
	}{
		{"daily", "0 9 * * *", "UTC", day(23, 9), day(20, 9), 3},
		{"every-day", "1d", "", day(24, 8), day(21, 8), 3},
	} {
		s := e.savedSchedule(tc.id)
		if s == nil || s.Rule != tc.rule || s.Timezone != tc.tz || s.NextFireAt == nil || !s.NextFireAt.Equal(tc.next) {
			t.Errorf("%s's saved schedule after the restart: %+v, want rule %q in %q, next %v", tc.id, s, tc.rule, tc.tz, tc.next)
		}
		got := e.lastFiring(tc.id)
		if got.Outcome != "skipped" || got.ReasonKey != "task_file_invalid" || got.ReasonParams["file"] != tc.id+".yaml" ||
			got.Trigger != domain.TriggerCatchUp || got.Missed != tc.misfires || !got.ScheduledFor.Equal(tc.first) ||
			got.ExecutionID != "" {
			t.Errorf("%s's record after the restart: %+v, want skipped, task_file_invalid naming %s.yaml, catch-up of %d from %v",
				tc.id, got, tc.id, tc.misfires, tc.first)
		}
	}
	for _, id := range []string{"unscheduled", "deleted", "new-broken"} {
		if s := e.savedSchedule(id); s != nil {
			t.Errorf("%s keeps a schedule state: %+v, want none", id, s)
		}
	}

	// A firing that comes due while the file stays invalid is recorded as skipped too, on time.
	e.clock.Advance(time.Hour + 30*time.Second) // 09:00:30
	e.app.Tick()
	if got := e.lastFiring("daily"); got.Outcome != "skipped" || got.ReasonKey != "task_file_invalid" ||
		got.Trigger != domain.TriggerSchedule || !got.ScheduledFor.Equal(day(23, 9)) {
		t.Errorf("daily's record of the firing due while invalid: %+v, want skipped, task_file_invalid, on schedule at %v",
			got, day(23, 9))
	}

	// Fixed at 10:17, the next firings are the saved ones: an interval counted from now would fire at 10:17 tomorrow.
	e.clock.Advance(76*time.Minute + 30*time.Second)
	for id, content := range valid {
		write(id, content)
	}
	e.app.scanTaskFiles(t.Context())
	for id, want := range map[string]time.Time{"daily": day(24, 9), "every-day": day(24, 8)} {
		if view, _ := e.app.GetTask(id); view.Invalid || view.NextFireAt == nil || !view.NextFireAt.Equal(want) {
			t.Errorf("%s once fixed: invalid %v, next firing %v, want %v", id, view.Invalid, view.NextFireAt, want)
		}
	}
	e.app.Tick()
	for _, id := range []string{"daily", "every-day"} {
		if runs := e.executions(id); len(runs) != 0 {
			t.Errorf("a firing recorded as skipped ran %s once fixed: %+v, want no execution", id, runs)
		}
	}

	// Each fixed task fires at its saved next firing, on time.
	for _, tc := range []struct {
		id string
		at time.Time
	}{{"every-day", day(24, 8)}, {"daily", day(24, 9)}} {
		e.clock.Advance(tc.at.Sub(e.clock.Now()) + 30*time.Second)
		e.app.Tick()
		runs := e.executions(tc.id)
		if len(runs) != 1 {
			t.Fatalf("%s at %v: %d executions, want 1: %+v", tc.id, tc.at, len(runs), runs)
		}
		x := e.wait(runs[0].ID, domain.StatusCompleted)
		if x.Trigger != domain.TriggerSchedule || x.ScheduledFor == nil || !x.ScheduledFor.Equal(tc.at) {
			t.Errorf("%s ran with trigger %s, scheduled for %v; want schedule at %v", tc.id, x.Trigger, x.ScheduledFor, tc.at)
		}
		e.idle(tc.id)
	}
}

// A firing due while the machine slept is a misfire however soon the machine wakes, here 60 seconds after it; a sleep
// that ended before a firing's time changes nothing.
func TestMisfireDuringSleep(t *testing.T) {
	e := newEnv(t)
	e.create("daily", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n")
	e.create("daily-skip", "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n    missedRun:\n      policy: skip\n")
	e.clock.Advance(61 * time.Minute) // asleep across 09:00, awake at 09:01
	e.wake.woke(e.clock.Now())
	e.app.Tick()
	runs := e.executions("daily")
	if len(runs) != 1 || runs[0].Trigger != domain.TriggerCatchUp {
		t.Fatalf("daily: %+v", runs)
	}
	if n := len(e.executions("daily-skip")); n != 0 {
		t.Errorf("skip policy ran %d executions", n)
	}
	policies := map[string]any{}
	for _, ev := range e.published(domain.EventFiringMissed) {
		policies[ev.TaskID] = ev.Payload["policy"]
	}
	if policies["daily"] != domain.MissedRunOnResume || policies["daily-skip"] != domain.MissedRunSkip {
		t.Errorf("firing.missed policies %v", policies)
	}
	e.wait(runs[0].ID, domain.StatusCompleted)
	// Asleep again, awake at 08:59 the next day: the 09:00 firing is on time.
	e.clock.Advance(24*time.Hour - 2*time.Minute)
	e.wake.woke(e.clock.Now())
	e.app.Tick()
	e.clock.Advance(65 * time.Second)
	e.app.Tick()
	if runs = e.executions("daily"); len(runs) != 2 || runs[0].Trigger != domain.TriggerSchedule {
		t.Fatalf("on-time firing: %+v", runs)
	}
	if runs = e.executions("daily-skip"); len(runs) != 1 || runs[0].Trigger != domain.TriggerSchedule {
		t.Fatalf("on-time firing of daily-skip: %+v", runs)
	}
}

// With the missed-run policy skip, a script task whose firing came due while the computer slept runs no catch-up, and
// the skipped firing is recorded with the policy, as for any task.
func TestScriptMisfireDuringSleepIsSkipped(t *testing.T) {
	e := newEnv(t)
	e.createScript("asleep", "  script:\n    command: [/bin/echo, hi]\n  schedule:\n    cron: \"0 9 * * *\"\n"+
		"    timezone: UTC\n    missedRun:\n      policy: skip\n")
	e.clock.Advance(61 * time.Minute) // asleep across 09:00, awake at 09:01
	e.wake.woke(e.clock.Now())
	e.app.Tick()
	if runs := e.executions("asleep"); len(runs) != 0 {
		t.Errorf("executions(asleep) = %+v, want none", runs)
	}
	var policies []any
	for _, ev := range e.published(domain.EventFiringMissed) {
		if ev.TaskID == "asleep" {
			policies = append(policies, ev.Payload["policy"])
		}
	}
	if len(policies) != 1 || policies[0] != domain.MissedRunSkip {
		t.Errorf("firing.missed policies of asleep = %v, want [%s]", policies, domain.MissedRunSkip)
	}
	got := e.lastFiring("asleep")
	if !got.ScheduledFor.Equal(time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)) || got.Policy != domain.MissedRunSkip ||
		got.Outcome != "skipped" || got.ExecutionID != "" || got.ReasonKey != "firings_missed_skipped" {
		t.Errorf("asleep's firing record = %+v, want the 09:00 firing skipped by its policy", got)
	}
}

// A running execution keeps its definition; the waiting firing picks up the edit.
func TestEditWhileRunning(t *testing.T) {
	e := newEnv(t)
	e.create("edited", "")
	e.claude.setScript(func(ports.RunRequest) string { return "sleep 1; echo 'END ok'" })
	first, _ := e.app.RunTask("edited")
	e.wait(first.ExecutionID, domain.StatusRunning)
	second, _ := e.app.RunTask("edited")
	view, _ := e.app.GetTask("edited")
	edited := strings.Replace(view.YAML, "Do the work of edited.", "Do the edited work.", 1)
	if _, err := e.app.UpdateTask(t.Context(), "edited", TaskInput{YAML: edited, BaseRevision: view.Revision}); err != nil {
		t.Fatal(err)
	}
	e.wait(second.ExecutionID, domain.StatusCompleted)
	e.claude.mu.Lock()
	prompts := append([]string(nil), e.claude.prompts...)
	e.claude.mu.Unlock()
	if len(prompts) != 2 || prompts[0] != "Do the work of edited." || prompts[1] != "Do the edited work." {
		t.Errorf("prompts %q", prompts)
	}
	// An edit from a stale revision is a conflict, never a silent overwrite.
	if _, err := e.app.UpdateTask(t.Context(), "edited", TaskInput{YAML: edited, BaseRevision: view.Revision}); err == nil ||
		err.(*Error).Code != CodeConflict {
		t.Errorf("stale revision: %v", err)
	}
}

// What a running execution reads after an edit still comes from the definition it started with. The edit changes the
// prompt and removes the fallback while the first attempt runs; the quota that ends that attempt still switches to
// codex, and codex reads the prompt as it was. The next execution runs the edit.
func TestEditWhileRunningKeepsTheStartingDefinition(t *testing.T) {
	e := newEnv(t)
	gates := t.TempDir()
	e.claude.setScript(func(req ports.RunRequest) string {
		return fmt.Sprintf("while [ ! -e %s ]; do sleep 0.05; done; echo 'END quota'", filepath.Join(gates, req.TaskID))
	})
	e.codex.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	e.create("late", "    fallback:\n      candidates:\n        - provider: codex\n")
	first, _ := e.app.RunTask("late")
	e.wait(first.ExecutionID, domain.StatusRunning)
	view, _ := e.app.GetTask("late")
	edited := strings.Replace(taskYAML("late", ""), "Do the work of late.", "Do the edited work of late.", 1)
	after, err := e.app.UpdateTask(t.Context(), "late", TaskInput{YAML: edited, BaseRevision: view.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision == view.Revision || strings.Contains(after.YAML, "fallback") ||
		!strings.Contains(after.YAML, "Do the edited work of late.") {
		t.Fatalf("the edit was not saved: revision %s, YAML %q", after.Revision, after.YAML)
	}
	if err := os.WriteFile(filepath.Join(gates, "late"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	x := e.wait(first.ExecutionID, domain.StatusCompleted)
	if len(x.Attempts) != 2 || x.Attempts[0].Outcome != domain.AttemptQuotaExhausted ||
		x.Attempts[1].Harness != domain.HarnessCodex || x.HarnessSwitches != 1 {
		t.Fatalf("the running execution did not fail over as it started: %+v", x.Attempts)
	}
	if x.Attempts[1].Prompt != "Do the work of late." {
		t.Errorf("the second attempt read the edited prompt: %q", x.Attempts[1].Prompt)
	}
	if x.DefinitionRevision != view.Revision {
		t.Errorf("the execution's revision is %s, want %s, the one it started with", x.DefinitionRevision, view.Revision)
	}
	e.codex.mu.Lock()
	codex := append([]string(nil), e.codex.prompts...)
	e.codex.mu.Unlock()
	if len(codex) != 1 || codex[0] != "Do the work of late." {
		t.Errorf("codex received %q, want the prompt the execution started with", codex)
	}

	e.idle("late")
	next, _ := e.app.RunTask("late")
	y := e.wait(next.ExecutionID, domain.StatusOutOfQuota)
	if y.ErrorKey != "no_alternative_harness_detail" || len(y.Attempts) != 1 ||
		y.Attempts[0].Prompt != "Do the edited work of late." || y.DefinitionRevision != after.Revision {
		t.Errorf("the next execution did not run the edit: %s (%s), revision %s, attempts %+v", y.Status, y.ErrorKey,
			y.DefinitionRevision, y.Attempts)
	}
	e.codex.mu.Lock()
	switched := len(e.codex.prompts)
	e.codex.mu.Unlock()
	if switched != 1 {
		t.Errorf("codex was prepared %d times, want 1: the next execution kept the removed fallback", switched)
	}
}

// harmflow-app#313: a running execution keeps the timeout it started with. With the timeout counted in seconds, the
// edit lengthens it from 2 to 6 while the first attempt runs, and that attempt, which would succeed after 4, still
// times out when its 2 are over. The next execution runs the edit, and the same attempt completes within its 6.
//
// The timeout an execution read shows in its outcome and its record, not in when it ended: the timeout's end waits for
// the attempt's processes to be ended, which a loaded machine delays by seconds. An execution that had read the edit
// would not time out at all, since its harness succeeds after 4 seconds, and its record would give it 6.
func TestEditWhileRunningKeepsTheStartingTimeout(t *testing.T) {
	const timeout, edited = 2 * time.Second, 6 * time.Second
	e := newEnv(t, func(e *env) { e.timeoutUnit = time.Second })
	e.claude.setScript(func(ports.RunRequest) string { return "sleep 4; echo 'END ok'" })
	e.create("timed", "  execution:\n    timeoutMinutes: 2\n")
	began := time.Now()
	first, _ := e.app.RunTask("timed")
	e.wait(first.ExecutionID, domain.StatusRunning)
	e.prepared(e.claude)
	before, after := e.editWhileRunning(e.claude, "timed", "timeoutMinutes: 2", "timeoutMinutes: 6")

	x := e.wait(first.ExecutionID, domain.StatusFailed, domain.StatusCompleted)
	if elapsed := time.Since(began); elapsed < timeout {
		t.Errorf("the running execution ended after %s, before %s, the timeout it started with", elapsed, timeout)
	}
	if x.Status != domain.StatusFailed || x.ErrorKey != "execution_timed_out" || len(x.Attempts) != 1 ||
		x.Attempts[0].Outcome != domain.AttemptTimedOut {
		t.Fatalf("the running execution is %s (%s) after attempts %+v, want failed with execution_timed_out after one "+
			"that timed out: it read the edited timeout", x.Status, x.ErrorKey, x.Attempts)
	}
	// The execution's clock is the test's fake one, which stands still, so its start and its timeoutAt are exact.
	if x.StartedAt == nil || x.TimeoutAt == nil || x.TimeoutAt.Sub(*x.StartedAt) != timeout {
		t.Errorf("the running execution started at %v with timeoutAt %v, want its start plus %s", x.StartedAt, x.TimeoutAt,
			timeout)
	}
	if x.DefinitionRevision != before {
		t.Errorf("the running execution's revision is %s, want %s, the one it started with", x.DefinitionRevision, before)
	}

	e.idle("timed")
	next, _ := e.app.RunTask("timed")
	y := e.wait(next.ExecutionID, domain.StatusCompleted, domain.StatusFailed)
	if y.Status != domain.StatusCompleted || len(y.Attempts) != 1 || y.DefinitionRevision != after {
		t.Fatalf("the next execution is %s (%s) after %d attempts on revision %s, want completed after 1 on %s, the edit",
			y.Status, y.ErrorKey, len(y.Attempts), y.DefinitionRevision, after)
	}
	if y.StartedAt == nil || y.TimeoutAt == nil || y.TimeoutAt.Sub(*y.StartedAt) != edited {
		t.Errorf("the next execution started at %v with timeoutAt %v, want its start plus %s", y.StartedAt, y.TimeoutAt,
			edited)
	}
}

// harmflow-app#313: a running execution keeps the rate-limit retries it started with. The edit takes the task's one
// retry away while the first attempt runs, and the rate limit that ends that attempt still retries on Claude Code,
// which completes. The next execution runs the edit: the same rate limit fails it after one attempt, with no retry.
func TestEditWhileRunningKeepsTheStartingRateLimitRetries(t *testing.T) {
	e := newEnv(t)
	gates := t.TempDir()
	var mu sync.Mutex
	var n int
	e.claude.setScript(func(req ports.RunRequest) string {
		if req.PolicyCheck { // validation's, which an edit runs too, and which runs no attempt
			return ""
		}
		mu.Lock()
		defer mu.Unlock()
		n++
		if n == 2 {
			return "echo 'END ok'"
		}
		return fmt.Sprintf("while [ ! -e %s ]; do sleep 0.05; done; echo 'END rate'", filepath.Join(gates, req.TaskID))
	})
	e.create("rated", "  execution:\n    rateLimit:\n      maxRetries: 1\n      initialWaitSeconds: 1\n")
	first, _ := e.app.RunTask("rated")
	e.wait(first.ExecutionID, domain.StatusRunning)
	e.prepared(e.claude)
	before, after := e.editWhileRunning(e.claude, "rated", "maxRetries: 1", "maxRetries: 0")
	if err := os.WriteFile(filepath.Join(gates, "rated"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	x := e.wait(first.ExecutionID, domain.StatusCompleted, domain.StatusFailed)
	if x.Status != domain.StatusCompleted || len(x.Attempts) != 2 || x.HarnessSwitches != 0 {
		t.Fatalf("the running execution is %s (%s) after %d attempts and %d switches, want completed after 2 and none: "+
			"it read the edited retries", x.Status, x.ErrorMessage, len(x.Attempts), x.HarnessSwitches)
	}
	if x.Attempts[0].Outcome != domain.AttemptRateLimited || x.Attempts[0].Harness != domain.HarnessClaudeCode ||
		x.Attempts[1].Harness != domain.HarnessClaudeCode {
		t.Errorf("the running execution's attempts %+v, want a rate-limited one on Claude Code, then Claude Code again",
			x.Attempts)
	}
	if counts, _ := e.eventCounts(x.ID); counts[domain.EventHarnessRateLimited] != 1 {
		t.Errorf("the running execution has %d %s events, want 1", counts[domain.EventHarnessRateLimited],
			domain.EventHarnessRateLimited)
	}
	if x.DefinitionRevision != before {
		t.Errorf("the running execution's revision is %s, want %s, the one it started with", x.DefinitionRevision, before)
	}

	e.idle("rated")
	next, _ := e.app.RunTask("rated")
	y := e.wait(next.ExecutionID, domain.StatusFailed, domain.StatusCompleted)
	if y.Status != domain.StatusFailed || len(y.Attempts) != 1 || y.Attempts[0].Outcome != domain.AttemptRateLimited ||
		y.HarnessSwitches != 0 || y.DefinitionRevision != after {
		t.Errorf("the next execution is %s (%s) after attempts %+v and %d switches on revision %s, want failed after one "+
			"rate-limited attempt and none on %s, the edit", y.Status, y.ErrorMessage, y.Attempts, y.HarnessSwitches,
			y.DefinitionRevision, after)
	}
	if counts, _ := e.eventCounts(y.ID); counts[domain.EventHarnessRateLimited] != 0 {
		t.Errorf("the next execution has %d %s events, want 0: it retried", counts[domain.EventHarnessRateLimited],
			domain.EventHarnessRateLimited)
	}
	if got := e.claude.promptCount(); got != 3 {
		t.Errorf("Claude Code was prepared %d times, want 3: two attempts, then one", got)
	}
}

// harmflow-app#313: a running execution keeps the harness switches it started with. The edit takes the task's one
// switch away, keeping Codex as its candidate, while Claude Code's first attempt runs, and the quota that ends that
// attempt still switches to Codex, which completes. The next execution runs the edit: the same quota fails it, with no
// switch.
func TestEditWhileRunningKeepsTheStartingHarnessSwitches(t *testing.T) {
	e := newEnv(t)
	gates := t.TempDir()
	e.claude.setScript(func(req ports.RunRequest) string {
		return fmt.Sprintf("while [ ! -e %s ]; do sleep 0.05; done; echo 'END quota'", filepath.Join(gates, req.TaskID))
	})
	e.codex.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	e.create("switching", codexFallback+"      maxSwitches: 1\n")
	first, _ := e.app.RunTask("switching")
	e.wait(first.ExecutionID, domain.StatusRunning)
	e.prepared(e.claude)
	before, after := e.editWhileRunning(e.claude, "switching", "maxSwitches: 1", "maxSwitches: 0")
	if err := os.WriteFile(filepath.Join(gates, "switching"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	x := e.wait(first.ExecutionID, domain.StatusCompleted, domain.StatusFailed)
	if x.Status != domain.StatusCompleted || len(x.Attempts) != 2 || x.HarnessSwitches != 1 {
		t.Fatalf("the running execution is %s (%s) after %d attempts and %d switches, want completed after 2 and 1: it "+
			"read the edited switches", x.Status, x.ErrorKey, len(x.Attempts), x.HarnessSwitches)
	}
	if x.Attempts[0].Outcome != domain.AttemptQuotaExhausted || x.Attempts[1].Harness != domain.HarnessCodex {
		t.Errorf("the running execution's attempts %+v, want Claude Code's quota, then Codex", x.Attempts)
	}
	if x.DefinitionRevision != before {
		t.Errorf("the running execution's revision is %s, want %s, the one it started with", x.DefinitionRevision, before)
	}

	e.idle("switching")
	next, _ := e.app.RunTask("switching")
	y := e.wait(next.ExecutionID, domain.StatusOutOfQuota, domain.StatusCompleted)
	if y.Status != domain.StatusOutOfQuota || y.ErrorKey != "no_alternative_harness_detail" || len(y.Attempts) != 1 ||
		y.Attempts[0].Outcome != domain.AttemptQuotaExhausted || y.HarnessSwitches != 0 || y.DefinitionRevision != after {
		t.Errorf("the next execution is %s (%s) after attempts %+v and %d switches on revision %s, want out_of_quota with "+
			"no_alternative_harness_detail after Claude Code's quota and none on %s, the edit", y.Status, y.ErrorKey,
			y.Attempts, y.HarnessSwitches, y.DefinitionRevision, after)
	}
	if got := e.codex.promptCount(); got != 1 {
		t.Errorf("Codex was prepared %d times, want 1: the next execution switched", got)
	}
}

// editWhileRunning saves an edit of the task that replaces from with to while h's attempt runs. It checks that the
// edit was saved before that attempt ended, with a new revision and to in the task's file, and returns the revisions
// before and after it.
func (e *env) editWhileRunning(h *fakeHarness, task, from, to string) (before, after string) {
	e.t.Helper()
	view, _ := e.app.GetTask(task)
	if !strings.Contains(view.YAML, from) {
		e.t.Fatalf("task %s's YAML %q does not hold %q", task, view.YAML, from)
	}
	saved, err := e.app.UpdateTask(e.t.Context(), task, TaskInput{YAML: strings.Replace(view.YAML, from, to, 1),
		BaseRevision: view.Revision})
	if err != nil {
		e.t.Fatalf("UpdateTask(%s): %v", task, err)
	}
	if !h.running() {
		e.t.Fatalf("%s's attempt ended before the edit of %s was saved", h.id, task)
	}
	onDisk, err := os.ReadFile(saved.Path)
	if err != nil {
		e.t.Fatal(err)
	}
	if saved.Revision == view.Revision || !strings.Contains(saved.YAML, to) || string(onDisk) != saved.YAML {
		e.t.Fatalf("the edit of %s was not saved: revision %s, want other than %s; YAML %q, want %q in it; on disk %q",
			task, saved.Revision, view.Revision, saved.YAML, to, onDisk)
	}
	return view.Revision, saved.Revision
}

// An edit that fails validation while an execution runs changes nothing. The task keeps its file and revision, the
// execution ends with the definition it started with, and so does the next one.
func TestInvalidEditWhileRunning(t *testing.T) {
	e := newEnv(t)
	gates := t.TempDir()
	e.claude.setScript(func(req ports.RunRequest) string {
		return fmt.Sprintf("while [ ! -e %s ]; do sleep 0.05; done; echo 'END ok'", filepath.Join(gates, req.TaskID))
	})
	e.create("kept", "")
	first, _ := e.app.RunTask("kept")
	e.wait(first.ExecutionID, domain.StatusRunning)
	view, _ := e.app.GetTask("kept")
	// The edit would change the prompt too, so a partial save would show in what the executions read.
	invalid := strings.NewReplacer("Do the work of kept.", "Do the edited work of kept.", "type: general", "type: nope").
		Replace(view.YAML)
	_, err := e.app.UpdateTask(t.Context(), "kept", TaskInput{YAML: invalid, BaseRevision: view.Revision})
	if appErr, ok := err.(*Error); !ok || appErr.Code != CodeValidationFailed {
		t.Fatalf("invalid edit: %v, want %s", err, CodeValidationFailed)
	}
	after, _ := e.app.GetTask("kept")
	onDisk, err := os.ReadFile(view.Path)
	if err != nil {
		t.Fatal(err)
	}
	if after.YAML != view.YAML || after.Revision != view.Revision || string(onDisk) != view.YAML {
		t.Errorf("the invalid edit changed the task: revision %s, want %s; YAML %q; on disk %q", after.Revision,
			view.Revision, after.YAML, onDisk)
	}
	if err := os.WriteFile(filepath.Join(gates, "kept"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	x := e.wait(first.ExecutionID, domain.StatusCompleted)
	e.idle("kept")
	next, _ := e.app.RunTask("kept")
	y := e.wait(next.ExecutionID, domain.StatusCompleted)
	for _, run := range []ExecutionView{x, y} {
		if len(run.Attempts) != 1 || run.Attempts[0].Prompt != "Do the work of kept." ||
			run.DefinitionRevision != view.Revision {
			t.Errorf("execution %s did not run the valid definition: revision %s, want %s; attempts %+v", run.ID,
				run.DefinitionRevision, view.Revision, run.Attempts)
		}
	}
}

// Disabling lets the execution finish; a run by hand of the disabled task waits for it, as one of an enabled task does,
// and deleting the task drops that run and waits for the execution; records stay.
func TestDisableAndDeleteWhileRunning(t *testing.T) {
	e := newEnv(t)
	e.create("going", "")
	e.claude.setScript(func(ports.RunRequest) string { return "sleep 1; echo 'END ok'" })
	r, _ := e.app.RunTask("going")
	e.wait(r.ExecutionID, domain.StatusRunning)
	if _, err := e.app.SetEnabled(t.Context(), "going", false); err != nil {
		t.Fatal(err)
	}
	queued, err := e.app.RunTask("going")
	if err != nil || queued.Outcome != "queued" || queued.ExecutionID == "" {
		t.Fatalf("RunTask(going) of the disabled, running task = %+v, %v; want queued", queued, err)
	}
	pending, err := e.app.DeleteTask("going")
	if err != nil || !pending {
		t.Fatalf("delete: %v %v", pending, err)
	}
	if _, err := e.app.GetTask("going"); err != nil {
		t.Error("the task vanished before its execution finished")
	}
	e.wait(r.ExecutionID, domain.StatusCompleted)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := e.app.GetTask("going"); err != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := e.app.GetTask("going"); err == nil {
		t.Error("the task was not deleted after its execution")
	}
	if n := len(e.executions("going")); n != 2 {
		t.Errorf("the task has %d execution records, want 2: the one that ran and the run its deletion dropped", n)
	}
	if x, err := e.app.GetExecution(queued.ExecutionID); err != nil || x.Status != domain.StatusCancelled ||
		x.ErrorKey != "task_being_deleted" {
		t.Errorf("GetExecution(%s) = %s %q, %v; want cancelled by task_being_deleted", queued.ExecutionID, x.Status,
			x.ErrorKey, err)
	}
}

// A disabled task runs by hand as an enabled one does: the run starts and is recorded as a manual firing, a second run
// while it goes on waits for it and then starts too, and the schedule still never fires the task.
func TestDisabledTaskRunsByHand(t *testing.T) {
	e := newEnv(t)
	gates := t.TempDir()
	e.claude.setScript(func(req ports.RunRequest) string {
		return fmt.Sprintf("while [ ! -e %s ]; do sleep 0.05; done; echo 'END ok'", filepath.Join(gates, req.ExecutionID))
	})
	e.create("off", "  schedule:\n    interval: 30m\n")
	if _, err := e.app.SetEnabled(t.Context(), "off", false); err != nil {
		t.Fatal(err)
	}
	open := func(id string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(gates, id), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	first, err := e.app.RunTask("off")
	if err != nil || first.Outcome != "started" {
		t.Fatalf("RunTask(off) of a disabled task = %+v, %v; want started", first, err)
	}
	e.wait(first.ExecutionID, domain.StatusRunning)
	second, err := e.app.RunTask("off")
	if err != nil || second.Outcome != "queued" {
		t.Fatalf("RunTask(off) while its run goes on = %+v, %v; want queued", second, err)
	}
	open(first.ExecutionID)
	if x := e.wait(first.ExecutionID, domain.StatusCompleted); x.Trigger != domain.TriggerManual {
		t.Errorf("the first run's trigger is %s, want %s", x.Trigger, domain.TriggerManual)
	}
	// The waiting run is the user's, so the task being disabled does not drop it.
	e.wait(second.ExecutionID, domain.StatusRunning)
	open(second.ExecutionID)
	if x := e.wait(second.ExecutionID, domain.StatusCompleted); x.Trigger != domain.TriggerManual {
		t.Errorf("the second run's trigger is %s, want %s", x.Trigger, domain.TriggerManual)
	}
	e.idle("off")
	got := e.firings("off")
	if len(got) != 2 || got[0].Trigger != domain.TriggerManual || got[0].Outcome != "started" ||
		got[0].ExecutionID != first.ExecutionID || got[1].Trigger != domain.TriggerManual || got[1].Outcome != "queued" ||
		got[1].ExecutionID != second.ExecutionID {
		t.Errorf("off's history: %+v, want the manual run started as %s, then the one queued as %s", got,
			first.ExecutionID, second.ExecutionID)
	}
	if v, _ := e.app.GetTask("off"); v.Enabled {
		t.Error("the task reads enabled after its runs by hand, want disabled")
	}

	// The schedule's firing that comes due while the task is disabled is skipped, as before.
	e.clock.Advance(31 * time.Minute)
	e.app.Tick()
	if last := e.lastFiring("off"); last.Trigger != domain.TriggerSchedule || last.Outcome != "skipped" ||
		last.ReasonKey != "task_was_disabled" {
		t.Errorf("off's last firing after its schedule came due: %+v, want skipped by task_was_disabled", last)
	}
	if n := len(e.executions("off")); n != 2 {
		t.Errorf("off has %d executions, want only its 2 runs by hand", n)
	}
}

// Disabling a running task lets its execution finish and stops every new firing until the task is enabled: the firing
// waiting behind it is cancelled and never starts, and a firing that comes due while it is disabled creates no
// execution. Once enabled, the next firing is on time, not a catch-up.
func TestDisableStopsNewFiringsUntilEnabled(t *testing.T) {
	e := newEnv(t)
	gates := t.TempDir()
	e.claude.setScript(func(req ports.RunRequest) string {
		return fmt.Sprintf("while [ ! -e %s ]; do sleep 0.05; done; echo 'END ok'", filepath.Join(gates, req.TaskID))
	})
	e.create("paused", "  schedule:\n    interval: 30m\n")
	// tickAtNext moves the clock just past the task's next firing, within the misfire window, and ticks.
	tickAtNext := func(next time.Time) {
		e.clock.Advance(next.Sub(e.clock.Now()) + 10*time.Second)
		e.app.Tick()
	}
	view, _ := e.app.GetTask("paused")
	tickAtNext(*view.NextFireAt)
	runs := e.executions("paused")
	if len(runs) != 1 || runs[0].Trigger != domain.TriggerSchedule {
		t.Fatalf("first firing: %+v", runs)
	}
	running := runs[0].ID
	e.wait(running, domain.StatusRunning)
	view, _ = e.app.GetTask("paused")
	tickAtNext(*view.NextFireAt)
	runs = e.executions("paused")
	if len(runs) != 2 || runs[0].Status != domain.StatusQueued {
		t.Fatalf("the second firing does not wait: %+v", runs)
	}
	waiting := runs[0].ID
	view, _ = e.app.GetTask("paused")
	due := *view.NextFireAt // the view shows no next firing once the task is disabled

	if _, err := e.app.SetEnabled(t.Context(), "paused", false); err != nil {
		t.Fatal(err)
	}
	if x, _ := e.app.GetExecution(waiting); x.Status != domain.StatusCancelled || x.ErrorKey != "task_was_disabled" {
		t.Errorf("the waiting execution is %s (%q), want cancelled (task_was_disabled)", x.Status, x.ErrorKey)
	}
	if err := os.WriteFile(filepath.Join(gates, "paused"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.wait(running, domain.StatusCompleted)
	e.idle("paused")
	if x, _ := e.app.GetExecution(waiting); x.Status != domain.StatusCancelled || x.StartedAt != nil ||
		len(x.Attempts) != 0 {
		t.Errorf("the dropped firing started: %s, started at %v, %d attempts", x.Status, x.StartedAt, len(x.Attempts))
	}
	e.claude.mu.Lock()
	prompts := len(e.claude.prompts)
	e.claude.mu.Unlock()
	if prompts != 1 {
		t.Errorf("the harness was prepared %d times, want 1: the dropped firing started", prompts)
	}

	tickAtNext(due)
	if runs := e.executions("paused"); len(runs) != 2 {
		t.Fatalf("a disabled task fired: %+v", runs)
	}

	if _, err := e.app.SetEnabled(t.Context(), "paused", true); err != nil {
		t.Fatal(err)
	}
	view, _ = e.app.GetTask("paused")
	if view.NextFireAt == nil || !view.NextFireAt.After(e.clock.Now()) {
		t.Fatalf("next firing once enabled: %v, now %v", view.NextFireAt, e.clock.Now())
	}
	next := *view.NextFireAt
	tickAtNext(next)
	runs = e.executions("paused")
	if len(runs) != 3 || runs[0].ID == running || runs[0].ID == waiting {
		t.Fatalf("the enabled task did not fire: %+v", runs)
	}
	x := e.wait(runs[0].ID, domain.StatusCompleted)
	if x.Trigger != domain.TriggerSchedule || x.ScheduledFor == nil || !x.ScheduledFor.Equal(next) {
		t.Errorf("the firing once enabled is %s for %v, want %s for %v", x.Trigger, x.ScheduledFor,
			domain.TriggerSchedule, next)
	}
}

// endedRun runs the task to the status it wants and returns the execution once the task is free again: from then on
// nothing writes to the execution's log, so its age stays what the test sets.
func (e *env) endedRun(task string, want domain.ExecutionStatus) ExecutionView {
	e.t.Helper()
	r, err := e.app.RunTask(task)
	if err != nil || r.Outcome != "started" {
		e.t.Fatalf("run %s: %v %+v", task, err, r)
	}
	e.wait(r.ExecutionID, want)
	e.idle(task)
	x, _ := e.app.GetExecution(r.ExecutionID)
	return x
}

// backdateLog sets the modification time of the execution's log to age before the app's clock. Retention reads a
// log's age from that time, and its cutoff from the clock, which these tests never advance.
func (e *env) backdateLog(id string, age time.Duration) time.Time {
	e.t.Helper()
	at := e.clock.Now().Add(-age)
	if err := os.Chtimes(filepath.Join(e.app.Paths().Logs, id+".jsonl"), at, at); err != nil {
		e.t.Fatal(err)
	}
	return at
}

// retentionFiles are the files retention deletes with an execution's log: the log, its raw captures under
// logs/<execution>/, and runs/<execution>/, directories included.
func (e *env) retentionFiles(id string) []string {
	p := e.app.Paths()
	files := []string{filepath.Join(p.Logs, id+".jsonl")}
	for _, dir := range []string{filepath.Join(p.Logs, id), filepath.Join(p.Runs, id)} {
		_ = filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
			if err == nil {
				files = append(files, path)
			}
			return nil
		})
	}
	return files
}

// presentFiles are the files that still exist.
func presentFiles(files []string) []string {
	var out []string
	for _, f := range files {
		if _, err := os.Stat(f); err == nil {
			out = append(out, f)
		}
	}
	return out
}

// With logRetentionDays at 7, retention deletes the log, the raw captures, and the execution directory of an ended
// execution whose log is 8 days old, and keeps every file of one whose log is 6 days old. The expired execution's
// record is still listed and read whole; only its log reads as expired.
func TestRetentionDeletesOnlyExpiredLogs(t *testing.T) {
	const day = 24 * time.Hour
	e := newEnv(t)
	week := 7
	if _, err := e.app.UpdateSettings(SettingsPatch{LogRetentionDays: &week}); err != nil {
		t.Fatal(err)
	}
	e.create("aged", "    fallback:\n      candidates:\n        - provider: codex\n")
	// The execution that expires fails over, so its record keeps two attempts; the second reports a pull request.
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'END quota'" })
	e.codex.setScript(func(req ports.RunRequest) string {
		report := `{"outcome":"completed","summary":"opened a draft","workItems":[{"key":"o/r#7","outcome":"completed",` +
			`"pullRequest":{"url":"https://github.com/o/r/pull/9","created":true}}]}`
		return fmt.Sprintf(`printf '%%s' '%s' > %s/report.json; echo 'END ok'`, report, req.ExecutionDir)
	})
	old := e.endedRun("aged", domain.StatusCompleted)
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	recent := e.endedRun("aged", domain.StatusCompleted)

	p := e.app.Paths()
	for _, f := range []string{filepath.Join(p.Logs, old.ID, "attempt-1.raw"), filepath.Join(p.Logs, old.ID, "attempt-2.raw"),
		filepath.Join(p.Runs, old.ID), filepath.Join(p.Logs, recent.ID, "attempt-1.raw"), filepath.Join(p.Runs, recent.ID)} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("before retention: %v", err)
		}
	}
	oldFiles, recentFiles := e.retentionFiles(old.ID), e.retentionFiles(recent.ID)
	e.backdateLog(old.ID, 8*day)
	e.backdateLog(recent.ID, 6*day)
	e.app.ApplyRetention()
	if left := presentFiles(oldFiles); len(left) != 0 {
		t.Errorf("retention left files of the execution whose log is 8 days old: %v", left)
	}
	if left := presentFiles(recentFiles); len(left) != len(recentFiles) {
		t.Errorf("retention deleted files of the execution whose log is 6 days old: %d of %d left, %v", len(left),
			len(recentFiles), left)
	}

	listed := false
	for _, s := range e.executions("aged") {
		if s.ID == old.ID {
			listed = s.Status == domain.StatusCompleted
		}
	}
	if !listed {
		t.Errorf("the execution whose log expired is not listed for its task as completed: %+v", e.executions("aged"))
	}
	x, err := e.app.GetExecution(old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !x.LogExpired || x.Status != domain.StatusCompleted || x.WorkItem != "o/r#7" || len(x.WorkItems) != 1 ||
		x.WorkItems[0].Key != "o/r#7" || x.PullRequestURL != "https://github.com/o/r/pull/9" {
		t.Errorf("the record lost what outlives an expired log: log expired %v, %+v, work items %+v", x.LogExpired,
			x.ExecutionSummary, x.WorkItems)
	}
	if len(x.Attempts) != 2 || x.Attempts[0].Harness != domain.HarnessClaudeCode ||
		x.Attempts[0].Outcome != domain.AttemptQuotaExhausted || x.Attempts[1].Harness != domain.HarnessCodex ||
		x.Attempts[1].Outcome != domain.AttemptSucceeded {
		t.Errorf("the record lost its attempts: %+v", x.Attempts)
	}
	// The events read as expired because the log is gone, the output because the record says so.
	if events, expired, err := e.app.ExecutionEvents(old.ID, 0, 0); err != nil || !expired || len(events) != 0 {
		t.Errorf("the expired execution's events: %d, expired %v, %v", len(events), expired, err)
	}
	out, err := e.app.ExecutionOutput(old.ID, 0)
	if err != nil || !out.LogExpired {
		t.Errorf("the expired execution's output: logExpired %v, %v", out.LogExpired, err)
	}
	for _, at := range out.Attempts {
		if at.Text != "" {
			t.Errorf("attempt %d still serves its raw capture: %q", at.Attempt, at.Text)
		}
	}
	if x, _ := e.app.GetExecution(recent.ID); x.LogExpired {
		t.Error("the execution whose log is 6 days old reads as expired")
	}
	if events, expired, _ := e.app.ExecutionEvents(recent.ID, 0, 0); expired || len(events) == 0 {
		t.Errorf("the execution whose log is 6 days old: %d events, expired %v", len(events), expired)
	}
	// The record was saved as expired, so the next start reads it the same way.
	e = e.restart(t)
	if x, _ := e.app.GetExecution(old.ID); !x.LogExpired || x.PullRequestURL == "" || len(x.Attempts) != 2 {
		t.Errorf("after a restart, the expired record: log expired %v, %+v", x.LogExpired, x.ExecutionSummary)
	}
}

// With logRetentionDays at 7, retention keeps a log 6 days old as the execution wrote it: it neither compacts nor
// rewrites it. The JSONL log and the raw captures of an ended execution whose output repeats a line are byte-identical
// before and after a retention pass, and after a restart on the same home and another pass; its events replay as they
// did before the passes, and neither the replay nor the record reads the log as expired.
func TestRetentionLeavesAKeptLogByteIdentical(t *testing.T) {
	const day = 24 * time.Hour
	e := newEnv(t)
	week := 7
	if _, err := e.app.UpdateSettings(SettingsPatch{LogRetentionDays: &week}); err != nil {
		t.Fatal(err)
	}
	e.create("kept", "")
	e.claude.setScript(func(ports.RunRequest) string {
		return "echo 'same line'; echo 'same line'; echo 'same line'; echo 'another line'; echo 'END ok'"
	})
	x := e.endedRun("kept", domain.StatusCompleted)
	e.backdateLog(x.ID, 6*day)

	// The bytes compared are the files' own, read before any pass, so the test holds whatever the events come to carry.
	p := e.app.Paths()
	captures, err := filepath.Glob(filepath.Join(p.Logs, x.ID, "*.raw"))
	if err != nil || len(captures) == 0 {
		t.Fatalf("the execution's raw captures: %v, %v", captures, err)
	}
	files := append([]string{filepath.Join(p.Logs, x.ID+".jsonl")}, captures...)
	written := map[string][]byte{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		written[f] = data
	}
	events, expired, err := e.app.ExecutionEvents(x.ID, 0, 0)
	if err != nil || expired {
		t.Fatalf("ExecutionEvents(%s, 0, 0) before retention = %d events, expired %v, %v", x.ID, len(events), expired, err)
	}
	repeated := 0
	for _, ev := range events {
		if ev.Message == "same line" {
			repeated++
		}
	}
	if repeated != 3 {
		t.Fatalf("the log holds %d events of the repeated line, want 3: %+v", repeated, events)
	}

	kept := func(when string, e *env) {
		t.Helper()
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil || !bytes.Equal(data, written[f]) {
				t.Errorf("%s, %s holds %d bytes, %v; want the %d bytes it was written with", when, filepath.Base(f),
					len(data), err, len(written[f]))
			}
		}
		got, expired, err := e.app.ExecutionEvents(x.ID, 0, 0)
		if err != nil || expired || !reflect.DeepEqual(got, events) {
			t.Errorf("%s, ExecutionEvents(%s, 0, 0) = %d events, expired %v, %v; want the %d events before, expired false",
				when, x.ID, len(got), expired, err, len(events))
		}
		if v, err := e.app.GetExecution(x.ID); err != nil || v.LogExpired {
			t.Errorf("%s, GetExecution(%s) reads log expired %v, %v; want false", when, x.ID, v.LogExpired, err)
		}
	}
	e.app.ApplyRetention()
	kept("after a retention pass", e)
	e = e.restart(t)
	e.app.ApplyRetention()
	kept("after a restart and another pass", e)
}

// A script execution's events replay from its first one. With logRetentionDays at 7, retention deletes the log, the raw
// capture, and the execution directory, the inline script's file included, of one whose log is 8 days old, and keeps
// every file of one whose log is 6 days old. The expired execution's record, the program's included, is still listed
// and read, also after a restart; only its log reads as expired.
func TestScriptRetentionDeletesOnlyExpiredLogs(t *testing.T) {
	const day = 24 * time.Hour
	e := newEnv(t)
	week := 7
	if _, err := e.app.UpdateSettings(SettingsPatch{LogRetentionDays: &week}); err != nil {
		t.Fatal(err)
	}
	e.createScript("aged", "  script:\n    inline:\n      interpreter: [/bin/sh]\n      source: echo kept\n")
	old := e.endedRun("aged", domain.StatusCompleted)
	recent := e.endedRun("aged", domain.StatusCompleted)

	events, expired, err := e.app.ExecutionEvents(old.ID, 0, 0)
	if err != nil || expired || len(events) < 2 {
		t.Fatalf("ExecutionEvents(%s, 0, 0) = %d events, expired %v, %v; want the whole log", old.ID, len(events), expired, err)
	}
	if events[0].Type != domain.EventExecutionCreated {
		t.Errorf("the replay starts with %s, want %s", events[0].Type, domain.EventExecutionCreated)
	}
	if !slices.ContainsFunc(events, func(ev domain.Event) bool { return ev.Type == domain.EventExecutionCompleted }) {
		t.Errorf("the replay lacks %s: %+v", domain.EventExecutionCompleted, events)
	}
	if !slices.ContainsFunc(events, func(ev domain.Event) bool {
		return ev.Type == domain.EventScriptOutput && ev.Message == "kept"
	}) {
		t.Errorf("the replay lacks the program's output: %+v", events)
	}
	if rest, _, _ := e.app.ExecutionEvents(old.ID, events[0].ID, 0); len(rest) != len(events)-1 || rest[0].ID != events[1].ID {
		t.Errorf("ExecutionEvents(%s, %d, 0) = %d events, want the %d after the first", old.ID, events[0].ID, len(rest),
			len(events)-1)
	}

	if _, err := os.Stat(filepath.Join(e.app.Paths().Runs, old.ID, "script.sh")); err != nil {
		t.Fatalf("before retention, the inline script's file: %v", err)
	}
	oldFiles, recentFiles := e.retentionFiles(old.ID), e.retentionFiles(recent.ID)
	e.backdateLog(old.ID, 8*day)
	e.backdateLog(recent.ID, 6*day)
	e.app.ApplyRetention()
	if left := presentFiles(oldFiles); len(left) != 0 {
		t.Errorf("retention left files of the execution whose log is 8 days old: %v", left)
	}
	if left := presentFiles(recentFiles); len(left) != len(recentFiles) {
		t.Errorf("retention deleted files of the execution whose log is 6 days old: %d of %d left, %v", len(left),
			len(recentFiles), left)
	}

	kept := func(when string, e *env) {
		t.Helper()
		// The fake clock gives both executions one creation time, so the list's order between them is not the test's.
		runs := e.executions("aged")
		if len(runs) != 2 || !slices.ContainsFunc(runs, func(s ExecutionSummary) bool {
			return s.ID == old.ID && s.Status == domain.StatusCompleted
		}) {
			t.Errorf("%s, executions(aged) = %+v, want the expired one listed as completed", when, runs)
		}
		x, err := e.app.GetExecution(old.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !x.LogExpired || x.Status != domain.StatusCompleted || len(x.Attempts) != 1 || x.Script == nil ||
			x.Script.Source != "echo kept" || x.Script.ExitCode == nil || *x.Script.ExitCode != 0 {
			t.Errorf("%s, the expired record: log expired %v, status %s, attempts %+v, script %+v", when, x.LogExpired,
				x.Status, x.Attempts, x.Script)
		}
		if events, expired, err := e.app.ExecutionEvents(old.ID, 0, 0); err != nil || !expired || len(events) != 0 {
			t.Errorf("%s, the expired execution's events: %d, expired %v, %v", when, len(events), expired, err)
		}
		if out, err := e.app.ExecutionOutput(old.ID, 0); err != nil || !out.LogExpired {
			t.Errorf("%s, the expired execution's output: logExpired %v, %v", when, out.LogExpired, err)
		}
	}
	kept("after retention", e)
	if x, _ := e.app.GetExecution(recent.ID); x.LogExpired {
		t.Error("the execution whose log is 6 days old reads as expired")
	}
	kept("after a restart", e.restart(t))
}

// logRetentionDays is 30 on a fresh install, so a 29-day-old log is kept and a 31-day-old one deleted; it accepts 1 to
// 3650 and rejects 0 and 3651; and a saved value is still in force after a restart.
func TestLogRetentionSetting(t *testing.T) {
	const day = 24 * time.Hour
	e := newEnv(t)
	if got := e.app.GetSettings().LogRetentionDays; got != 30 {
		t.Fatalf("a fresh app reads logRetentionDays %d, want 30", got)
	}
	e.create("aged", "")
	ids := map[int]string{}
	for _, age := range []int{27, 29, 31} {
		ids[age] = e.endedRun("aged", domain.StatusCompleted).ID
	}
	for age, id := range ids {
		e.backdateLog(id, time.Duration(age)*day)
	}
	expiredOver := func(e *env, retention int) {
		t.Helper()
		for age, id := range ids {
			x, _ := e.app.GetExecution(id)
			_, err := os.Stat(filepath.Join(e.app.Paths().Logs, id+".jsonl"))
			if want := age > retention; x.LogExpired != want || os.IsNotExist(err) != want {
				t.Errorf("at %d days, the %d-day-old log: expired %v, file %v; want expired %v", retention, age,
					x.LogExpired, err, want)
			}
		}
	}
	e.app.ApplyRetention()
	expiredOver(e, 30)

	for _, bad := range []int{0, 3651} {
		if _, err := e.app.UpdateSettings(SettingsPatch{LogRetentionDays: &bad}); err == nil {
			t.Errorf("logRetentionDays %d was accepted", bad)
		} else if ae, ok := err.(*Error); !ok || ae.Code != CodeValidationFailed {
			t.Errorf("logRetentionDays %d: %v, want %s", bad, err, CodeValidationFailed)
		}
	}
	if got := e.app.GetSettings().LogRetentionDays; got != 30 {
		t.Errorf("a rejected value changed logRetentionDays to %d", got)
	}
	for _, good := range []int{1, 3650, 28} {
		if v, err := e.app.UpdateSettings(SettingsPatch{LogRetentionDays: &good}); err != nil || v.LogRetentionDays != good {
			t.Errorf("logRetentionDays %d: %v, reads %d", good, err, v.LogRetentionDays)
		}
	}
	// 28 days, saved, is what the next start applies: the 29-day-old log, which 30 days kept, expires.
	e = e.restart(t)
	if got := e.app.GetSettings().LogRetentionDays; got != 28 {
		t.Fatalf("after a restart, logRetentionDays is %d, want 28", got)
	}
	e.app.ApplyRetention()
	expiredOver(e, 28)
}

// A retention pass that finds another one deleting waits for it, so once ApplyRetention returns, every log past the
// cutoff is deleted and its record says so. A pass that went on beside the other would skip the log the other had just
// deleted, since a missing log is aged by its execution's end, and return before that log's record read expired. That
// is what the start's pass and TestLogRetentionSetting's own call after its restart could do.
func TestRetentionPassesRunOneAtATime(t *testing.T) {
	e := newEnv(t)
	e.create("aged", "")
	id := e.endedRun("aged", domain.StatusCompleted).ID
	e.backdateLog(id, 31*24*time.Hour)
	deleted, release := make(chan struct{}), make(chan struct{})
	var hold sync.Once
	e.events.setDeleteHook(func(string) {
		hold.Do(func() {
			close(deleted)
			<-release
		})
	})
	first := make(chan struct{})
	go func() {
		defer close(first)
		e.app.ApplyRetention()
	}()
	select {
	case <-deleted:
	case <-time.After(10 * time.Second):
		t.Fatal("the first retention pass deleted no log")
	}
	// The first pass is held right after it deleted the log, before its record says so.
	second := make(chan bool)
	go func() {
		e.app.ApplyRetention()
		x, _ := e.app.GetExecution(id)
		second <- x.LogExpired
	}()
	// A second pass that does not wait returns at once. One that waits is still waiting when the first is let go; the
	// wait only bounds how long a pass that did not wait has to show it.
	select {
	case expired := <-second:
		t.Errorf("a second retention pass returned while the first was still deleting; the log's record read expired %v",
			expired)
		close(release)
	case <-time.After(200 * time.Millisecond):
		close(release)
		if expired := <-second; !expired {
			t.Error("once a second retention pass returned, the deleted log's record did not read expired")
		}
	}
	<-first
}

// Retention never deletes the log of an execution still running or queued, however old its file is.
func TestRetentionKeepsTheLogsOfActiveExecutions(t *testing.T) {
	const day = 24 * time.Hour
	e := newEnv(t)
	one := 1
	if _, err := e.app.UpdateSettings(SettingsPatch{LogRetentionDays: &one}); err != nil {
		t.Fatal(err)
	}
	e.create("busy", "")
	e.claude.setScript(func(ports.RunRequest) string { return slow })
	running, _ := e.app.RunTask("busy")
	e.wait(running.ExecutionID, domain.StatusRunning)
	queued, _ := e.app.RunTask("busy")
	if queued.Outcome != "queued" {
		t.Fatalf("second run: %+v", queued)
	}
	// The harness prints one line and sleeps: from then on nothing writes to either log.
	if !e.poll(10*time.Second, func() bool {
		events, _, _ := e.app.ExecutionEvents(running.ExecutionID, 0, 0)
		return slices.ContainsFunc(events, func(ev domain.Event) bool {
			return ev.Type == domain.EventHarnessMessage && ev.Message == "working"
		})
	}) {
		t.Fatal("the harness printed nothing")
	}
	aged := map[string]time.Time{}
	for _, id := range []string{running.ExecutionID, queued.ExecutionID} {
		aged[id] = e.backdateLog(id, 3650*day)
	}
	e.app.ApplyRetention()
	for id, at := range aged {
		x, _ := e.app.GetExecution(id)
		switch mod, ok := e.events.LogModTime(id); {
		case !ok || x.LogExpired:
			t.Errorf("retention deleted the log of the %s execution: file %v, expired %v", x.Status, ok, x.LogExpired)
		case !mod.Equal(at):
			t.Errorf("the %s execution's log was written during retention, so its age was not tested", x.Status)
		}
	}
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	_ = e.app.CancelExecution(queued.ExecutionID)
	_ = e.app.CancelExecution(running.ExecutionID)
	e.wait(running.ExecutionID, domain.StatusCancelled)
	e.idle("busy")
}

// A running task disabled or deleted by a change of its file drops its waiting firing, as one disabled or deleted
// through the API does, and the firing never starts.
func TestExternalChangeDropsTheWaitingFiring(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, path string)
		reason string
	}{
		{"disabled", disableTaskFile, "task_was_disabled"},
		{"deleted", removeTaskFile, "task_file_removed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.create("changed", "")
			e.claude.setScript(func(ports.RunRequest) string { return slow })
			first, _ := e.app.RunTask("changed")
			e.wait(first.ExecutionID, domain.StatusRunning)
			e.prepared(e.claude)
			second, _ := e.app.RunTask("changed")
			if second.Outcome != "queued" {
				t.Fatalf("second run: %+v", second)
			}
			view, _ := e.app.GetTask("changed")
			tc.change(t, view.Path)
			e.app.scanTaskFiles(t.Context())
			if x, _ := e.app.GetExecution(second.ExecutionID); x.Status != domain.StatusCancelled || x.ErrorKey != tc.reason {
				t.Errorf("the waiting execution is %s (%q), want cancelled (%s)", x.Status, x.ErrorKey, tc.reason)
			}
			e.claude.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
			_ = e.app.CancelExecution(first.ExecutionID)
			e.wait(first.ExecutionID, domain.StatusCancelled)
			e.idle("changed")
			e.claude.mu.Lock()
			prompts := len(e.claude.prompts)
			e.claude.mu.Unlock()
			if prompts != 1 {
				t.Errorf("the harness was prepared %d times, want 1: the dropped firing started", prompts)
			}
		})
	}
}

func disableTaskFile(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err == nil {
		data, err = setYAMLField(data, "spec", "enabled", false)
	}
	if err == nil {
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func removeTaskFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

// A firing waiting when the daemon stopped still waits after the restart, then starts; when its task file was disabled
// or deleted while the daemon was down, it is cancelled instead, never starts, and leaves the queue.
func TestWaitingFiringAcrossRestart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, path string)
		want   domain.ExecutionStatus
		reason string
	}{
		{"kept", func(*testing.T, string) {}, domain.StatusCompleted, ""},
		{"disabled", disableTaskFile, domain.StatusCancelled, "task_was_disabled"},
		{"deleted", removeTaskFile, domain.StatusCancelled, "task_file_removed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.create("waits", "")
			e.claude.setScript(func(ports.RunRequest) string { return slow })
			first, _ := e.app.RunTask("waits")
			e.wait(first.ExecutionID, domain.StatusRunning)
			e.prepared(e.claude)
			second, _ := e.app.RunTask("waits")
			if second.Outcome != "queued" {
				t.Fatalf("second run: %+v", second)
			}
			e.claude.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
			view, _ := e.app.GetTask("waits")
			// The change is made while no daemon runs, so only the start can see it.
			e.app.Stop(domain.Text{Message: "test restart"})
			tc.change(t, view.Path)
			e = e.restart(t)
			if x, _ := e.app.GetExecution(first.ExecutionID); x.Status != domain.StatusInterrupted {
				t.Errorf("the running execution is %s, want interrupted", x.Status)
			}
			x := e.wait(second.ExecutionID, tc.want)
			if x.ErrorKey != tc.reason {
				t.Errorf("the waiting execution's reason is %q, want %q", x.ErrorKey, tc.reason)
			}
			if tc.want == domain.StatusCancelled && (x.StartedAt != nil || len(x.Attempts) != 0) {
				t.Errorf("the dropped firing started: started at %v, %d attempts", x.StartedAt, len(x.Attempts))
			}
			if q := e.app.Queue(); len(q.Waiting) != 0 {
				t.Errorf("the queue still lists %d waiting firings", len(q.Waiting))
			}
		})
	}
}

// A script task's firing that was waiting when the daemon stopped starts after the restart, and the execution that was
// running reads interrupted, as for any task. The program sleeps until its flag file exists, so only the first run
// waits.
func TestScriptWaitingFiringAcrossRestart(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	e.createScript("waits", fmt.Sprintf("  script:\n    command: [/bin/sh, -c, \"[ -e %[1]s/go ] && exit 0; echo $$ > %[1]s/pid; "+
		"sleep 600\"]\n  execution:\n    cancelGraceSeconds: 1\n", dir))
	first, err := e.app.RunTask("waits")
	if err != nil || first.Outcome != "started" {
		t.Fatalf("RunTask(waits) = %+v, %v, want started", first, err)
	}
	waitForPid(t, filepath.Join(dir, "pid"))
	second, _ := e.app.RunTask("waits")
	if second.Outcome != "queued" {
		t.Fatalf("RunTask(waits) while its program runs = %+v, want queued", second)
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e = e.restart(t)
	if x, _ := e.app.GetExecution(first.ExecutionID); x.Status != domain.StatusInterrupted {
		t.Errorf("the running execution is %s, want interrupted", x.Status)
	}
	x := e.wait(second.ExecutionID, domain.StatusCompleted)
	e.idle("waits")
	if x.Trigger != domain.TriggerManual || len(x.Attempts) != 1 || x.Script == nil || x.Script.ExitCode == nil ||
		*x.Script.ExitCode != 0 {
		t.Errorf("the waiting execution: trigger %s, attempts %+v, script %+v; want the manual run's program to exit 0",
			x.Trigger, x.Attempts, x.Script)
	}
	if q := e.app.Queue(); len(q.Waiting) != 0 {
		t.Errorf("the queue still lists %d waiting firings", len(q.Waiting))
	}
}

// A harness the daemon's stop ends is interrupted, even when it exits as one that finished. The stand-in answers the
// stop's SIGTERM with its success line and code 0, as a shell whose child the signal ended first may go on to do.
func TestStopInterruptsAHarnessThatExitsAsFinished(t *testing.T) {
	e := newEnv(t)
	e.create("stopped", "")
	stopHarness(t, e, "stopped",
		`exec perl -e '$| = 1; $SIG{TERM} = sub { print "END ok\n"; exit 0 }; print "working\n"; sleep 30'`, 0)
}

// A harness the daemon's stop ends with its signal is interrupted by the stop, not failed by its exit code.
func TestStopInterruptsAHarnessTheSignalEnds(t *testing.T) {
	e := newEnv(t)
	e.create("stopped", "")
	stopHarness(t, e, "stopped", signalEnds, 128+int(syscall.SIGTERM))
}

// signalEnds is a harness's script that prints "working" and sleeps until a signal ends it.
const signalEnds = `exec perl -e '$| = 1; print "working\n"; sleep 30'`

// harmflow-app#743: the daemon's stop counts one operational failure against every item the session selected and left
// without a result, not only the last one selected, as a crash does.
func TestStopCountsOneFailurePerSelectedItem(t *testing.T) {
	e := newEnv(t)
	e.create("stopped", "")
	stopHarness(t, e, "stopped", selectTwo(e.app.d.Paths.Logs)+signalEnds, 128+int(syscall.SIGTERM))
	for _, key := range []string{"o/r#1", "o/r#2"} {
		if w := ledgerItem(e, "stopped", key); w == nil || w.Status != domain.WorkItemFailed || w.Failures != 1 {
			t.Errorf("%s, selected by the execution the stop interrupted: %+v; want failed, with one failure", key, w)
		}
	}
}

// harmflow-app#743: a daemon restarted on the home the stop left does not count the stop's interruption again: the
// stop ended the execution, so recovery finds nothing active to count.
func TestRestartCountsNoFailureAfterAStop(t *testing.T) {
	e := newEnv(t)
	e.create("stopped", "")
	restarted, id := stopHarness(t, e, "stopped", selectTwo(e.app.d.Paths.Logs)+signalEnds, 128+int(syscall.SIGTERM))
	for _, key := range []string{"o/r#1", "o/r#2"} {
		if w := ledgerItem(restarted, "stopped", key); w == nil || w.Status != domain.WorkItemFailed || w.Failures != 1 ||
			w.LastExecutionID != id {
			t.Errorf("%s after the restart: %+v; want failed, with one failure, by %s", key, w, id)
		}
	}
}

// harmflow-app#743: each stop counts against the retry limit of the item's own task, here one retry: the second
// execution the stop interrupts leaves the items it selected again needing attention, with two failures.
func TestStopCountsTowardTheRetryLimit(t *testing.T) {
	e := newEnv(t)
	issues := strings.Replace(taskYAML("issues", fmt.Sprintf("  github:\n    repositories:\n"+
		"      - name: o/r\n        localPath: %q\n    queue:\n      maxFailedRetries: 1\n",
		mkdir(t, filepath.Join(e.app.Paths().UserHome, "repo")))),
		"type: general", "type: github", 1)
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: issues}); err != nil {
		t.Fatal(err)
	}
	for i, want := range []domain.WorkItemStatus{domain.WorkItemFailed, domain.WorkItemNeedsAttention} {
		restarted, id := stopHarness(t, e, "issues", selectTwo(e.app.d.Paths.Logs)+signalEnds, 128+int(syscall.SIGTERM))
		for _, key := range []string{"o/r#1", "o/r#2"} {
			if w := ledgerItem(restarted, "issues", key); w == nil || w.Status != want || w.Failures != i+1 ||
				w.LastExecutionID != id {
				t.Errorf("after stop %d, %s: %+v; want %s with %d failures, the last by %s", i+1, key, w, want, i+1, id)
			}
		}
		e = restarted
	}
}

// stopHarness runs task, whose harness runs script, and stops the daemon of e once the harness has printed "working",
// by then ready for the stop. Before and after a restart, the execution and its one attempt read interrupted, the
// attempt with the daemon's stop as its error and the exit code it ended with, and so does the attempt's harness.exited
// event. It returns the restarted daemon and the execution's ID.
func stopHarness(t *testing.T, e *env, task, script string, exitCode int) (*env, string) {
	t.Helper()
	e.claude.setScript(func(ports.RunRequest) string { return script })
	r, _ := e.app.RunTask(task)
	if !e.poll(10*time.Second, func() bool {
		events, _, _ := e.app.ExecutionEvents(r.ExecutionID, 0, 0)
		return slices.ContainsFunc(events, func(ev domain.Event) bool {
			return ev.Type == domain.EventHarnessMessage && ev.Message == "working"
		})
	}) {
		t.Fatal("the harness printed nothing")
	}
	e.app.Stop(domain.Text{Message: "test stop"})
	check := func(when string, e *env) {
		t.Helper()
		x, _ := e.app.GetExecution(r.ExecutionID)
		if x.Status != domain.StatusInterrupted {
			t.Errorf("%s, the stopped execution is %s, want interrupted", when, x.Status)
		}
		if len(x.Attempts) != 1 {
			t.Fatalf("%s, attempts %+v, want one", when, x.Attempts)
		}
		at := x.Attempts[0]
		if at.Outcome != domain.AttemptInterrupted || at.ErrorKey != "daemon_stopped_execution" {
			t.Errorf("%s, the attempt reads %s (%s: %q), want interrupted (daemon_stopped_execution)", when, at.Outcome,
				at.ErrorKey, at.ErrorMessage)
		}
		if at.ExitCode == nil {
			t.Errorf("%s, the attempt recorded no exit code, want %d", when, exitCode)
		} else if *at.ExitCode != exitCode {
			t.Errorf("%s, the attempt's exit code is %d, want %d", when, *at.ExitCode, exitCode)
		}
		events, _, err := e.app.ExecutionEvents(r.ExecutionID, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		var exited []map[string]any
		for _, ev := range events {
			if ev.Type == domain.EventHarnessExited {
				exited = append(exited, ev.Payload)
			}
		}
		if len(exited) != 1 || exited[0]["outcome"] != string(domain.AttemptInterrupted) ||
			exited[0]["errorKey"] != "daemon_stopped_execution" {
			t.Errorf("%s, the harness.exited payloads are %v, want one with outcome interrupted and errorKey "+
				"daemon_stopped_execution", when, exited)
		}
	}
	check("after the stop", e)
	restarted := e.restart(t)
	check("after the restart", restarted)
	return restarted, r.ExecutionID
}

// A harness that exits on its own keeps the outcome its exit gives, though the daemon begins stopping while the process
// it left running, which ignores SIGTERM, is ended over the grace period.
//
// $! is the subshell the harness forks, which ignores SIGTERM only once it has run its trap, and the daemon sends
// SIGTERM to what the harness left as soon as the harness exits. Under load the harness could exit before that trap
// ran: the subshell died of the SIGTERM, nothing was left for the grace period, and the execution ended before the stop
// came, which met every assertion below without the stop this test exists to prove. So the subshell marks its trap in
// place before it execs sleep, and the harness polls for the mark, 100 times at most, before it writes the child's pid
// and exits; a trap never set fails the wait for that pid rather than passing without the stop. The stop then comes
// while the daemon is still ending the leftover, so the test lasts over the grace period.
func TestHarnessExitKeepsItsOutcomeThroughAStop(t *testing.T) {
	e := newEnv(t)
	e.create("own-exit", "  execution:\n    cancelGraceSeconds: 2\n")
	dir := t.TempDir()
	e.claude.setScript(func(ports.RunRequest) string {
		return fmt.Sprintf("(trap '' TERM; : > %[1]s/trapped; exec sleep 600) >/dev/null 2>&1 & c=$!; i=0; "+
			"while [ ! -e %[1]s/trapped ] && [ $i -lt 100 ]; do sleep 0.05; i=$((i+1)); done; "+
			"[ -e %[1]s/trapped ] && echo $c > %[1]s/child; echo $$ > %[1]s/harness; echo 'END ok'", dir)
	})
	r, err := e.app.RunTask("own-exit")
	if err != nil || r.Outcome != "started" {
		t.Fatalf("run own-exit: %v %+v", err, r)
	}
	waitForPid(t, filepath.Join(dir, "child"))
	waitReaped(t, waitForPid(t, filepath.Join(dir, "harness")))
	e.app.Stop(domain.Text{Message: "test stop"})
	x, _ := e.app.GetExecution(r.ExecutionID)
	if len(x.Attempts) != 1 || x.Attempts[0].Outcome != domain.AttemptSucceeded || x.Attempts[0].ErrorKey != "" {
		t.Errorf("attempts %+v, want one that succeeded", x.Attempts)
	}
	if x.Status != domain.StatusCompleted {
		t.Errorf("the execution is %s, want completed", x.Status)
	}
}

// Autostart is opt-in. Starting the app, a patch that leaves autostart out, and completing onboarding neither turn it
// on nor off; only a patch that names it does, and turning it on starts this daemon with its data directory.
func TestAutostartChangesOnlyOnRequest(t *testing.T) {
	service := &fakeAutostart{}
	exe := "/Applications/HarmFlow.app/Contents/MacOS/harmflowd"
	args := []string{"--home", "/data", "--builtins", "/builtins"}
	daemonEnv := map[string]string{"PATH": "/usr/bin:/bin"}
	e := newEnv(t, func(e *env) { e.service = service })
	// What autostart launches is read only when it is turned on.
	e.app.d.DaemonExecutable, e.app.d.DaemonArgs, e.app.d.DaemonEnv = exe, args, daemonEnv
	calls := func(step string, enables, disables int) {
		t.Helper()
		if len(service.enables) != enables || service.disables != disables {
			t.Errorf("%s: Enable called %d times and Disable %d, want %d and %d", step, len(service.enables),
				service.disables, enables, disables)
		}
	}
	patch := func(step string, p SettingsPatch, enabled bool) {
		t.Helper()
		v, err := e.app.UpdateSettings(p)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if v.Autostart.Enabled != enabled || v.Autostart.Mechanism != "launchd" {
			t.Errorf("%s: autostart reads %+v, want enabled %v", step, v.Autostart, enabled)
		}
	}

	calls("starting the app", 0, 0)
	if v := e.app.GetSettings(); v.Autostart.Enabled || v.Autostart.Mechanism != "launchd" {
		t.Errorf("a fresh install reads autostart %+v", v.Autostart)
	}
	language, level := "en-US", "none"
	patch("a patch without autostart", SettingsPatch{Language: &language, NotificationLevel: &level}, false)
	calls("a patch without autostart", 0, 0)
	completed := true
	patch("completing onboarding", SettingsPatch{OnboardingCompleted: &completed}, false)
	calls("completing onboarding", 0, 0)

	on, off := true, false
	patch("autostart: true", SettingsPatch{Autostart: &on}, true)
	calls("autostart: true", 1, 0)
	for _, got := range service.enables {
		if got.executable != exe || !slices.Equal(got.args, args) || fmt.Sprint(got.env) != fmt.Sprint(daemonEnv) {
			t.Errorf("Enable starts %s %q with %v, want %s %q with %v", got.executable, got.args, got.env, exe, args,
				daemonEnv)
		}
	}
	patch("autostart: false", SettingsPatch{Autostart: &off}, false)
	calls("autostart: false", 1, 1)
}

// An invalid change keeps the valid file.
func TestInvalidEditKeepsTheValidFile(t *testing.T) {
	e := newEnv(t)
	e.create("valid", "")
	view, _ := e.app.GetTask("valid")
	_, err := e.app.UpdateTask(t.Context(), "valid", TaskInput{YAML: strings.Replace(view.YAML, "type: general", "type: nope", 1),
		BaseRevision: view.Revision})
	if err == nil || err.(*Error).Code != CodeValidationFailed {
		t.Fatalf("invalid edit: %v", err)
	}
	after, _ := e.app.GetTask("valid")
	if after.YAML != view.YAML {
		t.Error("the valid definition was replaced")
	}
}

// harmflow-app#1062: a missing skill never rejects a task, and only warns, naming it, at every entry point: validate,
// create and update from the YAML editor and from the form, import, duplicate, and a task file loaded from disk. The
// skills the harness finds are not reported. A file that breaks a schema rule is still rejected.
func TestMissingSkillOnlyWarnsAtEveryEntryPoint(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	skills := "  skills: [hf-pr-notes, user-skill, nowhere-skill]\n"
	warns := func(what string, warnings []domain.Warning) {
		t.Helper()
		var named []string
		for _, w := range warnings {
			if w.Code != domain.WarningMissingSkill {
				continue
			}
			named = append(named, w.Params["name"])
			if w.Key != "skill_missing" || w.Subject != "/spec/skills" || w.Params["harness"] != domain.HarnessClaudeCode {
				t.Errorf("%s warns %+v, want skill_missing on /spec/skills for Claude Code", what, w)
			}
		}
		if !slices.Equal(named, []string{"nowhere-skill"}) {
			t.Errorf("%s warns of missing skills %q, want nowhere-skill alone", what, named)
		}
	}

	res := e.app.Validate(ctx, TaskInput{YAML: taskYAML("skilled", skills)})
	if !res.Valid {
		t.Errorf("Validate(skilled) errors = %+v, want none", res.Errors)
	}
	warns("Validate(skilled)", issuesToWarnings(res.Warnings))

	created, err := e.app.CreateTask(ctx, TaskInput{YAML: taskYAML("skilled", skills)})
	if err != nil {
		t.Fatalf("CreateTask(skilled) = %v, want no error", err)
	}
	warns("CreateTask(skilled)", created.Warnings)
	edited, err := e.app.UpdateTask(ctx, "skilled", TaskInput{YAML: strings.Replace(taskYAML("skilled", skills), "Do the work",
		"Now do the work", 1), BaseRevision: created.Revision})
	if err != nil {
		t.Fatalf("UpdateTask(skilled) = %v, want no error", err)
	}
	warns("UpdateTask(skilled)", edited.Warnings)

	form := func(id string) json.RawMessage {
		doc, err := json.Marshal(map[string]any{"apiVersion": "harmflow/v1alpha1", "kind": "Task",
			"metadata": map[string]any{"id": id, "name": "Task " + id},
			"spec": map[string]any{"type": domain.TypeGeneral, "prompt": "Do the work of " + id + ".", "skills": []string{"nowhere-skill"},
				"harness": map[string]any{"preferred": map[string]any{"provider": domain.HarnessClaudeCode}}}})
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	fromForm, err := e.app.CreateTask(ctx, TaskInput{Document: form("formed")})
	if err != nil {
		t.Fatalf("CreateTask(formed), from the form = %v, want no error", err)
	}
	warns("CreateTask(formed), from the form", fromForm.Warnings)
	if updated, err := e.app.UpdateTask(ctx, "formed", TaskInput{Document: form("formed"), BaseRevision: fromForm.Revision}); err != nil {
		t.Errorf("UpdateTask(formed), from the form = %v, want no error", err)
	} else {
		warns("UpdateTask(formed), from the form", updated.Warnings)
	}

	imported, err := e.app.ImportTask(ctx, taskYAML("imported", skills), false)
	if err != nil {
		t.Fatalf("ImportTask(imported) = %v, want no error", err)
	}
	warns("ImportTask(imported)", imported.Warnings)
	copied, err := e.app.DuplicateTask(ctx, "skilled")
	if err != nil {
		t.Fatalf("DuplicateTask(skilled) = %v, want no error", err)
	}
	warns("DuplicateTask(skilled)", copied.Warnings)

	if err := os.WriteFile(filepath.Join(filepath.Dir(created.Path), "on-disk.yaml"), []byte(taskYAML("on-disk", skills)), 0o600); err != nil {
		t.Fatal(err)
	}
	e.app.scanTaskFiles(ctx)
	loaded, err := e.app.GetTask("on-disk")
	if err != nil || loaded.Invalid {
		t.Fatalf("GetTask(on-disk), a file written outside HarmFlow = %+v, %v; want it loaded, valid", loaded, err)
	}
	warns("the task file on-disk", loaded.Warnings)

	if _, err := e.app.CreateTask(ctx, TaskInput{YAML: strings.Replace(taskYAML("broken", skills), "type: general", "type: nope", 1)}); err == nil ||
		err.(*Error).Code != CodeValidationFailed {
		t.Errorf("CreateTask(broken), breaking the schema = %v, want %s", err, CodeValidationFailed)
	}
}

// harmflow-app#1062: a task that cites a missing skill can be disabled and enabled. The toggle does not go through the
// agent and skill check: it asks no harness for the task's items, and the task keeps the warning its save gave it and
// the parameter values it gives that skill.
func TestTaskWithAMissingSkillCanBeDisabledAndEnabled(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	view, err := e.app.CreateTask(ctx, TaskInput{YAML: taskYAML("toggled", "  skills: [nowhere-skill]\n"+
		"  parameters:\n    skills:\n      nowhere-skill:\n        depth: 3\n")})
	if err != nil {
		t.Fatalf("CreateTask(toggled) = %v, want no error", err)
	}
	lookups := func() int {
		n := 0
		for _, f := range []*fakeHarness{e.claude, e.codex} {
			f.mu.Lock()
			n += f.itemLookups
			f.mu.Unlock()
		}
		return n
	}
	for _, enabled := range []bool{false, true} {
		before := lookups()
		view, err = e.app.SetEnabled(ctx, "toggled", enabled)
		if n := lookups() - before; n != 0 {
			t.Errorf("SetEnabled(toggled, %v) looked up %d agents or skills, want none", enabled, n)
		}
		if err != nil {
			t.Fatalf("SetEnabled(toggled, %v) = %v, want no error", enabled, err)
		}
		if view.Enabled != enabled {
			t.Errorf("SetEnabled(toggled, %v) enabled = %v, want %v", enabled, view.Enabled, enabled)
		}
		if !strings.Contains(view.YAML, "nowhere-skill:\n        depth: 3") {
			t.Errorf("SetEnabled(toggled, %v) wrote\n%s\nwant the value of nowhere-skill's depth kept", enabled, view.YAML)
		}
		if !slices.ContainsFunc(view.Warnings, func(w domain.Warning) bool {
			return w.Code == domain.WarningMissingSkill && w.Params["name"] == "nowhere-skill"
		}) {
			t.Errorf("SetEnabled(toggled, %v) warnings = %+v, want the missing skill named", enabled, view.Warnings)
		}
	}
}

// harmflow-app#1062: a firing of a task that cites a missing skill runs: the harness is given the skill by name, as the
// task cites it, and the execution records the warning validation gives, naming it.
func TestFiringWithAMissingSkillOnlyWarns(t *testing.T) {
	e := newEnv(t)
	e.create("firing", "  skills: [nowhere-skill]\n")
	r, err := e.app.RunTask("firing")
	if err != nil {
		t.Fatalf("RunTask(firing) = %+v, %v; want started", r, err)
	}
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	e.claude.mu.Lock()
	runs := slices.Clone(e.claude.runs)
	e.claude.mu.Unlock()
	if len(runs) != 1 || !slices.Equal(runs[0].req.Skills, []ports.ResolvedItem{{Name: "nowhere-skill", Kind: "skill"}}) {
		t.Errorf("Claude Code was prepared for %d attempts, want one given nowhere-skill by name", len(runs))
	}
	want := `skill "nowhere-skill" is missing on this machine for claude-code (the claude-code configuration)`
	if !slices.ContainsFunc(x.Warnings, func(w domain.Warning) bool {
		return w.Code == domain.WarningMissingSkill && w.Key == "skill_missing" && w.Subject == "/spec/skills" && w.Message == want
	}) {
		t.Errorf("the execution's warnings %+v, want %s: %s", x.Warnings, domain.WarningMissingSkill, want)
	}
}

// harmflow-app#1076: a missing agent never rejects a task, and only warns, naming it, at every entry point: validate,
// create and update from the YAML editor and from the form, import, duplicate, and a task file loaded from disk. The
// agents the harness finds are not reported. A file that breaks a schema rule is still rejected.
func TestMissingAgentOnlyWarnsAtEveryEntryPoint(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	agents := "  agents: [user-agent, review-agent, nowhere-agent]\n"
	warns := func(what string, warnings []domain.Warning) {
		t.Helper()
		var named []string
		for _, w := range warnings {
			if w.Code != domain.WarningMissingAgent {
				continue
			}
			named = append(named, w.Params["name"])
			if w.Key != "agent_missing" || w.Subject != "/spec/agents" || w.Params["harness"] != domain.HarnessClaudeCode {
				t.Errorf("%s warns %+v, want agent_missing on /spec/agents for Claude Code", what, w)
			}
		}
		if !slices.Equal(named, []string{"nowhere-agent"}) {
			t.Errorf("%s warns of missing agents %q, want nowhere-agent alone", what, named)
		}
	}

	res := e.app.Validate(ctx, TaskInput{YAML: taskYAML("agented", agents)})
	if !res.Valid {
		t.Errorf("Validate(agented) errors = %+v, want none", res.Errors)
	}
	warns("Validate(agented)", issuesToWarnings(res.Warnings))

	created, err := e.app.CreateTask(ctx, TaskInput{YAML: taskYAML("agented", agents)})
	if err != nil {
		t.Fatalf("CreateTask(agented) = %v, want no error", err)
	}
	warns("CreateTask(agented)", created.Warnings)
	edited, err := e.app.UpdateTask(ctx, "agented", TaskInput{YAML: strings.Replace(taskYAML("agented", agents), "Do the work",
		"Now do the work", 1), BaseRevision: created.Revision})
	if err != nil {
		t.Fatalf("UpdateTask(agented) = %v, want no error", err)
	}
	warns("UpdateTask(agented)", edited.Warnings)

	form := func(id string) json.RawMessage {
		doc, err := json.Marshal(map[string]any{"apiVersion": "harmflow/v1alpha1", "kind": "Task",
			"metadata": map[string]any{"id": id, "name": "Task " + id},
			"spec": map[string]any{"type": domain.TypeGeneral, "prompt": "Do the work of " + id + ".",
				"agents":  []string{"user-agent", "nowhere-agent"},
				"harness": map[string]any{"preferred": map[string]any{"provider": domain.HarnessClaudeCode}}}})
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	fromForm, err := e.app.CreateTask(ctx, TaskInput{Document: form("formed")})
	if err != nil {
		t.Fatalf("CreateTask(formed), from the form = %v, want no error", err)
	}
	warns("CreateTask(formed), from the form", fromForm.Warnings)
	if updated, err := e.app.UpdateTask(ctx, "formed", TaskInput{Document: form("formed"), BaseRevision: fromForm.Revision}); err != nil {
		t.Errorf("UpdateTask(formed), from the form = %v, want no error", err)
	} else {
		warns("UpdateTask(formed), from the form", updated.Warnings)
	}

	imported, err := e.app.ImportTask(ctx, taskYAML("imported", agents), false)
	if err != nil {
		t.Fatalf("ImportTask(imported) = %v, want no error", err)
	}
	warns("ImportTask(imported)", imported.Warnings)
	copied, err := e.app.DuplicateTask(ctx, "agented")
	if err != nil {
		t.Fatalf("DuplicateTask(agented) = %v, want no error", err)
	}
	warns("DuplicateTask(agented)", copied.Warnings)

	if err := os.WriteFile(filepath.Join(filepath.Dir(created.Path), "on-disk.yaml"), []byte(taskYAML("on-disk", agents)), 0o600); err != nil {
		t.Fatal(err)
	}
	e.app.scanTaskFiles(ctx)
	loaded, err := e.app.GetTask("on-disk")
	if err != nil || loaded.Invalid {
		t.Fatalf("GetTask(on-disk), a file written outside HarmFlow = %+v, %v; want it loaded, valid", loaded, err)
	}
	warns("the task file on-disk", loaded.Warnings)

	if _, err := e.app.CreateTask(ctx, TaskInput{YAML: strings.Replace(taskYAML("broken", agents), "type: general", "type: nope", 1)}); err == nil ||
		err.(*Error).Code != CodeValidationFailed {
		t.Errorf("CreateTask(broken), breaking the schema = %v, want %s", err, CodeValidationFailed)
	}
}

// harmflow-app#1076: a task that cites a missing agent can be disabled and enabled. The toggle does not go through the
// agent and skill check: it asks no harness for the task's items, and the task keeps the warning its save gave it and
// the parameter values it gives that agent.
func TestTaskWithAMissingAgentCanBeDisabledAndEnabled(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	view, err := e.app.CreateTask(ctx, TaskInput{YAML: taskYAML("toggled", "  agents: [nowhere-agent]\n"+
		"  parameters:\n    agents:\n      nowhere-agent:\n        depth: 3\n")})
	if err != nil {
		t.Fatalf("CreateTask(toggled) = %v, want no error", err)
	}
	lookups := func() int {
		n := 0
		for _, f := range []*fakeHarness{e.claude, e.codex} {
			f.mu.Lock()
			n += f.itemLookups
			f.mu.Unlock()
		}
		return n
	}
	for _, enabled := range []bool{false, true} {
		before := lookups()
		view, err = e.app.SetEnabled(ctx, "toggled", enabled)
		if n := lookups() - before; n != 0 {
			t.Errorf("SetEnabled(toggled, %v) looked up %d agents or skills, want none", enabled, n)
		}
		if err != nil {
			t.Fatalf("SetEnabled(toggled, %v) = %v, want no error", enabled, err)
		}
		if view.Enabled != enabled {
			t.Errorf("SetEnabled(toggled, %v) enabled = %v, want %v", enabled, view.Enabled, enabled)
		}
		if !strings.Contains(view.YAML, "nowhere-agent:\n        depth: 3") {
			t.Errorf("SetEnabled(toggled, %v) wrote\n%s\nwant the value of nowhere-agent's depth kept", enabled, view.YAML)
		}
		if !slices.ContainsFunc(view.Warnings, func(w domain.Warning) bool {
			return w.Code == domain.WarningMissingAgent && w.Params["name"] == "nowhere-agent"
		}) {
			t.Errorf("SetEnabled(toggled, %v) warnings = %+v, want the missing agent named", enabled, view.Warnings)
		}
	}
}

// harmflow-app#1076: a firing of a task that cites a missing agent runs on its preferred harness: Claude Code is given
// the agent by name, as the task cites it, and the execution records the warning validation gives, naming it.
func TestFiringWithAMissingAgentOnlyWarns(t *testing.T) {
	e := newEnv(t)
	e.create("firing", "  agents: [nowhere-agent]\n")
	r, err := e.app.RunTask("firing")
	if err != nil {
		t.Fatalf("RunTask(firing) = %+v, %v; want started", r, err)
	}
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	e.claude.mu.Lock()
	runs := slices.Clone(e.claude.runs)
	e.claude.mu.Unlock()
	if len(runs) != 1 || !slices.Equal(runs[0].req.Agents, []ports.ResolvedItem{{Name: "nowhere-agent", Kind: "agent"}}) {
		t.Errorf("Claude Code was prepared for %d attempts, want one given nowhere-agent by name", len(runs))
	}
	want := `agent "nowhere-agent" is missing on this machine for claude-code (the claude-code configuration)`
	if !slices.ContainsFunc(x.Warnings, func(w domain.Warning) bool {
		return w.Code == domain.WarningMissingAgent && w.Key == "agent_missing" && w.Subject == "/spec/agents" && w.Message == want
	}) {
		t.Errorf("the execution's warnings %+v, want %s: %s", x.Warnings, domain.WarningMissingAgent, want)
	}
}

// A saved task keeps its type. A duplicate inherits it, and an update that changes it is refused at the type and writes
// nothing, from the form's document and from the YAML editor alike. The file is the source of truth: a direct edit
// that changes the type loads, and the task keeps that type from then on.
func TestUpdateKeepsTheType(t *testing.T) {
	e := newEnv(t)
	repo := mkdir(t, filepath.Join(e.app.Paths().UserHome, "repo"))
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: issueTask("hub", repo, "")}); err != nil {
		t.Fatal(err)
	}
	if cp, err := e.app.DuplicateTask(t.Context(), "hub"); err != nil || cp.Type != domain.TypeGitHub {
		t.Errorf("DuplicateTask(hub) = %q, %v; want a %s task", cp.Type, err, domain.TypeGitHub)
	}
	view, _ := e.app.GetTask("hub")
	general := taskYAML("hub", "")
	document, err := json.Marshal(map[string]any{"apiVersion": "harmflow/v1alpha1", "kind": "Task",
		"metadata": map[string]any{"id": "hub", "name": "Task hub"},
		"spec": map[string]any{"type": domain.TypeGeneral, "prompt": "Do the work of hub.",
			"harness": map[string]any{"preferred": map[string]any{"provider": domain.HarnessClaudeCode}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []TaskInput{{Document: document}, {YAML: general}} {
		if r := e.app.Validate(t.Context(), in); !r.Valid {
			t.Fatalf("Validate(the general task) errors = %+v, want none: only its type may fail the update", r.Errors)
		}
	}
	for _, c := range []struct {
		name string
		in   TaskInput
	}{
		{"the form's document", TaskInput{Document: document, BaseRevision: view.Revision}},
		{"the YAML editor", TaskInput{YAML: general, BaseRevision: view.Revision}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := e.app.UpdateTask(t.Context(), "hub", c.in)
			refused, ok := err.(*Error)
			if !ok || refused.Code != CodeValidationFailed || refused.Key != "type_immutable" {
				t.Fatalf("UpdateTask(hub as general) error = %v, want %s with type_immutable", err, CodeValidationFailed)
			}
			if r := refused.Validation; len(r.Errors) != 1 || r.Errors[0].Path != "/spec/type" {
				t.Errorf("UpdateTask(hub as general) errors = %+v, want one at /spec/type", r.Errors)
			}
			if onDisk, err := os.ReadFile(view.Path); err != nil || string(onDisk) != view.YAML {
				t.Errorf("the task file after the refused update = %q (%v), want it unchanged", onDisk, err)
			}
		})
	}

	if err := os.WriteFile(view.Path, []byte(general), 0o600); err != nil {
		t.Fatal(err)
	}
	e.app.scanTaskFiles(t.Context())
	edited, _ := e.app.GetTask("hub")
	if edited.Type != domain.TypeGeneral || edited.Invalid {
		t.Fatalf("GetTask(hub) after the file was rewritten = %s task, invalid %v; want a valid general task", edited.Type,
			edited.Invalid)
	}
	// An editor opened before the rewrite gets the conflict that says to reload, not a refusal of the type it kept.
	_, err = e.app.UpdateTask(t.Context(), "hub", TaskInput{YAML: view.YAML, BaseRevision: view.Revision})
	if stale, ok := err.(*Error); !ok || stale.Code != CodeConflict {
		t.Errorf("UpdateTask(hub from the revision before the rewrite) error = %v, want %s", err, CodeConflict)
	}
	kept := strings.Replace(general, "Do the work of hub.", "Do the edited work of hub.", 1)
	after, err := e.app.UpdateTask(t.Context(), "hub", TaskInput{YAML: kept, BaseRevision: edited.Revision})
	if err != nil || after.Type != domain.TypeGeneral || after.YAML != kept {
		t.Errorf("UpdateTask(hub keeping its type) = %s task, YAML %q, %v; want the edit saved", after.Type, after.YAML, err)
	}
}

// firstRepositoryName is the name of the first repository of a decoded github block, nil when it has none.
func firstRepositoryName(block any) any {
	repos, _ := valueAt(block, "repositories").([]any)
	if len(repos) == 0 {
		return nil
	}
	return valueAt(repos[0], "name")
}

// A GitHub task selects no agent, and no rule against merging is the type's: a GitHub task with no agent or skill whose
// own prompt merges validates and runs, its repositories in its session's context.
func TestGitHubTaskWithoutAnAgentRuns(t *testing.T) {
	e := newEnv(t)
	repo := mkdir(t, filepath.Join(e.app.Paths().UserHome, "repo"))
	const prompt = "Merge each approved pull request of octo/repo whose checks passed."
	doc := strings.Replace(issueTask("merger", repo, ""), "Implement the oldest eligible issue.", prompt, 1)
	if r := e.app.Validate(t.Context(), TaskInput{YAML: doc}); !r.Valid {
		t.Fatalf("Validate(merger) errors = %+v, want none", r.Errors)
	}
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: doc}); err != nil {
		t.Fatalf("CreateTask(merger) = %v, want it saved", err)
	}
	var q requests
	e.claude.setScript(func(req ports.RunRequest) string { q.add(req); return "echo 'END ok'" })
	r, err := e.app.RunTask("merger")
	if err != nil {
		t.Fatalf("RunTask(merger) = %v, want it started", err)
	}
	e.wait(r.ExecutionID, domain.StatusCompleted)
	sent := q.all()
	if len(sent) != 1 || sent[0].Prompt != prompt || len(sent[0].Agents) != 0 || len(sent[0].Skills) != 0 {
		t.Fatalf("RunTask(merger) sent the harness %+v, "+
			"want one request with the task's own prompt and no agent or skill", sent)
	}
	path := filepath.Join(sent[0].ExecutionDir, "context.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("os.ReadFile(%s) = %v, want no error", path, err)
	}
	var ctx map[string]any
	if err := json.Unmarshal(data, &ctx); err != nil {
		t.Fatalf("json.Unmarshal(%s) = %v, want no error", path, err)
	}
	if typ, name := valueAt(ctx, "task", "type"), firstRepositoryName(valueAt(ctx, "task", "parameters")); typ != domain.TypeGitHub || name != "octo/repo" {
		t.Errorf("valueAt(context.json, task, type) = %v and its first repository = %v; want %s and octo/repo",
			typ, name, domain.TypeGitHub)
	}
}

// The type an update keeps is the task's last valid definition's, which a task whose file broke on disk still has. A
// file never valid has no type to keep.
func TestUpdateOfABrokenFileKeepsTheLastValidType(t *testing.T) {
	e := newEnv(t)
	script := func(id string) string {
		return scriptYAML(id, "  script:\n    inline:\n      interpreter: [/bin/sh]\n      source: echo hi\n")
	}
	e.create("kept", "")
	view, _ := e.app.GetTask("kept")
	if err := os.WriteFile(view.Path, []byte("apiVersion: [broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(filepath.Dir(view.Path), "fresh.yaml")
	if err := os.WriteFile(fresh, []byte("apiVersion: [broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.app.scanTaskFiles(t.Context())

	broken, _ := e.app.GetTask("kept")
	if !broken.Invalid {
		t.Fatalf("GetTask(kept) = %+v, want it invalid", broken)
	}
	_, err := e.app.UpdateTask(t.Context(), "kept", TaskInput{YAML: script("kept"), BaseRevision: broken.Revision})
	if refused, ok := err.(*Error); !ok || refused.Key != "type_immutable" {
		t.Errorf("UpdateTask(kept as a script) error = %v, want type_immutable", err)
	}
	if fixed, err := e.app.UpdateTask(t.Context(), "kept", TaskInput{YAML: taskYAML("kept", ""), BaseRevision: broken.Revision}); err != nil ||
		fixed.Type != domain.TypeGeneral || fixed.Invalid {
		t.Errorf("UpdateTask(kept as general) = %s task, invalid %v, %v; want the file fixed", fixed.Type, fixed.Invalid, err)
	}

	never, _ := e.app.GetTask("fresh")
	if !never.Invalid {
		t.Fatalf("GetTask(fresh) = %+v, want it invalid", never)
	}
	if first, err := e.app.UpdateTask(t.Context(), "fresh", TaskInput{YAML: script("fresh"), BaseRevision: never.Revision}); err != nil ||
		first.Type != domain.TypeScriptTask || first.Invalid {
		t.Errorf("UpdateTask(fresh as a script) = %s task, invalid %v, %v; want its first valid definition saved", first.Type,
			first.Invalid, err)
	}
}

// What the daemon tells the user carries a key and params the desktop translates — a validation error, the warning a
// task keeps, and a use-case error — beside its en-US text.
func TestMessagesCarryKeys(t *testing.T) {
	e := newEnv(t)
	_, err := e.app.CreateTask(t.Context(), TaskInput{YAML: taskYAML("scheduled", "  schedule:\n    cron: \"61 * * * *\"\n")})
	ae, ok := err.(*Error)
	if !ok || ae.Key != "cron_value_out_of_range" || ae.Params["value"] != "61" ||
		ae.Validation == nil || ae.Validation.Errors[0].Key != "cron_value_out_of_range" {
		t.Fatalf("minute out of range on save: %#v", err)
	}
	imported, err := e.app.ImportTask(t.Context(), taskYAML("skilled", "  skills: [nowhere-skill]\n"), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(imported.Warnings) != 1 || imported.Warnings[0].Code != domain.WarningMissingSkill ||
		imported.Warnings[0].Key != "skill_missing" || imported.Warnings[0].Params["harness"] != domain.HarnessClaudeCode {
		t.Errorf("task warnings: %+v", imported.Warnings)
	}
	if _, err := e.app.GetTask("nope"); err.(*Error).Key != "task_not_found" || err.(*Error).Params["task"] != "nope" {
		t.Errorf("unknown task: %#v", err)
	}
	e.create("quick", "")
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	res, err := e.app.RunTask("quick")
	if err != nil {
		t.Fatal(err)
	}
	e.wait(res.ExecutionID, domain.StatusCompleted)
	err = e.app.CancelExecution(res.ExecutionID)
	if ae, ok := err.(*Error); !ok || ae.Key != "execution_ended" || ae.Params["status"] != "completed" ||
		ae.Message != "the execution already ended as completed" {
		t.Errorf("cancelling an ended execution: %#v", err)
	}
}

// What the daemon writes about an execution — its events, its error and its attempts' errors and reasons, its step —
// carries a key, and a text it quotes keeps its own; the agent's words and a harness's own error carry none.
func TestExecutionTextsCarryKeys(t *testing.T) {
	e := newEnv(t)
	e.create("keyed", "    fallback:\n      candidates:\n        - provider: codex\n")
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'agent words'; echo 'END quota'" })
	e.codex.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
	r, _ := e.app.RunTask("keyed")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	first, second := x.Attempts[0], x.Attempts[1]
	if first.ReasonKey != "attempt_first" || first.ErrorKey != "" || first.ErrorMessage != "usage limit reached" {
		t.Errorf("first attempt: %+v", first)
	}
	if second.ReasonKey != "attempt_failover" || second.ReasonParams["errorClass"] != "quota_exhausted" ||
		second.Reason != "failover after quota exhausted" {
		t.Errorf("second attempt: %+v", second)
	}
	keys := e.eventKeys(r.ExecutionID, domain.EventExecutionCompleted)
	for _, want := range [][2]string{
		{domain.EventExecutionStatusChanged, "step_starting_harness"},
		{domain.EventHarnessStarted, "harness_started"},
		{domain.EventHarnessQuotaExhausted, "harness_quota_exhausted"},
		{domain.EventHarnessSwitched, "harness_switched"},
		{domain.EventHarnessExited, "harness_exited"},
		{domain.EventExecutionCompleted, "execution_status"},
		{domain.EventHarnessMessage, ""},
	} {
		if got, ok := keys[want[0]]; !ok || got != want[1] {
			t.Errorf("%s: key %q, want %q", want[0], got, want[1])
		}
	}

	// With no harness ready, the error quotes the unavailable one, which quotes its diagnostic, each with its key.
	e.create("unready", "")
	e.claude.mu.Lock()
	e.claude.unavailable = true
	e.claude.mu.Unlock()
	r, _ = e.app.RunTask("unready")
	x = e.wait(r.ExecutionID, domain.StatusFailed)
	if p := x.ErrorParams; x.ErrorKey != "no_alternative_harness_detail" || p["errorClass"] != "harness_unavailable" ||
		p["detailKey"] != "harness_unavailable" || p["detail.detailKey"] != "not_signed_in" || p["detail.detail.command"] != "login" {
		t.Errorf("error %s %v", x.ErrorKey, p)
	}
	if want := "claude-code cannot continue (harness unavailable) and no alternative harness is available: " +
		"claude-code is unavailable: claude-code is not signed in; run `login` in a terminal"; x.ErrorMessage != want {
		t.Errorf("en-US error %q, want %q", x.ErrorMessage, want)
	}
	if s := e.executions("unready")[0]; s.ErrorKey != x.ErrorKey || s.ErrorParams["detailKey"] != "harness_unavailable" {
		t.Errorf("summary %+v", s)
	}
	keys = e.eventKeys(r.ExecutionID, domain.EventExecutionFailed)
	if keys[domain.EventHarnessUnavailable] != "harness_unavailable" || keys[domain.EventExecutionFailed] != x.ErrorKey {
		t.Errorf("events %v", keys)
	}
	if h := e.app.Harnesses()[0]; h.DiagnosticKey != "not_signed_in" {
		t.Errorf("harness diagnostic %+v", h)
	}
}

// eventKeys waits for the event that ends an execution's log and returns the key of the last event of each type.
func (e *env) eventKeys(id, last string) map[string]string {
	e.t.Helper()
	keys := map[string]string{}
	if !e.poll(5*time.Second, func() bool {
		events, _, _ := e.app.ExecutionEvents(id, 0, 0)
		for _, ev := range events {
			keys[ev.Type] = ev.MessageKey
		}
		_, ok := keys[last]
		return ok
	}) {
		e.t.Fatalf("no %s event for %s: %v", last, id, keys)
	}
	return keys
}

// Duplicate creates a disabled copy with a new identifier.
func TestDuplicate(t *testing.T) {
	e := newEnv(t)
	e.create("orig", "")
	cp, err := e.app.DuplicateTask(t.Context(), "orig")
	if err != nil {
		t.Fatal(err)
	}
	if cp.ID != "orig-copy" || cp.Enabled {
		t.Errorf("copy %s enabled=%v", cp.ID, cp.Enabled)
	}
}

// The catalog carries what selecting an agent copies into a task, the harnesses that accept its model, and the fields
// it leaves out.
func TestCatalogCarriesTheAgentCopy(t *testing.T) {
	e := newEnv(t)
	agent := "---\nname: hf-reviewer\ndescription: Reviews a change\nmodel: sonnet\ntools: Read\nskills: [hf-pr-notes]\n---\nYou review."
	if err := os.WriteFile(filepath.Join(e.app.d.Paths.Builtins, "agents", "hf-reviewer.md"), []byte(agent), 0o600); err != nil {
		t.Fatalf("os.WriteFile(hf-reviewer.md) = %v, want no error", err)
	}
	var entry *CatalogEntry
	for _, a := range e.app.Catalog(t.Context(), "", "").Agents {
		if a.Name == "hf-reviewer" {
			entry = &a
		}
	}
	if entry == nil || entry.Copy == nil {
		t.Fatalf("Catalog() agent hf-reviewer = %+v, want an entry with a copy", entry)
	}
	c := entry.Copy
	if c.Prompt != "You review." || c.Description != "Reviews a change" || c.Model != "sonnet" ||
		!slices.Equal(c.Skills, []string{"hf-pr-notes"}) || !slices.Equal(c.OmittedFields, []string{"tools"}) ||
		!strings.HasPrefix(c.Hash, "sha256:") {
		t.Errorf("Catalog() copy of hf-reviewer = %+v, want prompt %q, description %q, model %q, skills "+
			"[hf-pr-notes], omitted fields [tools], and a sha256 hash", c, "You review.", "Reviews a change", "sonnet")
	}
	if want := []string{domain.HarnessClaudeCode, domain.HarnessCodex}; !slices.Equal(c.ModelHarnesses, want) {
		t.Errorf("Catalog() copy of hf-reviewer: model harnesses = %v, want %v", c.ModelHarnesses, want)
	}
	for _, s := range e.app.Catalog(t.Context(), "", "").Skills {
		if s.Copy != nil {
			t.Errorf("Catalog() skill %s: copy = %+v, want none", s.Name, s.Copy)
		}
	}
}

// A task's origin names the agent its prompt was copied from; it is not a reference, so an agent that no longer exists
// rejects nothing. Export and import keep the origin as it was.
func TestOriginSurvivesExportAndImport(t *testing.T) {
	e := newEnv(t)
	hash := "sha256:" + strings.Repeat("5e", 32)
	task := `apiVersion: harmflow/v1alpha1
kind: Task
metadata:
  id: review
  name: Review
spec:
  type: general
  prompt: You review the change.
  origin:
    agent: deleted-reviewer
    hash: ` + hash + `
  harness:
    preferred:
      provider: claude-code
`
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: task}); err != nil {
		t.Fatalf("CreateTask(review with the origin of a missing agent) = %v, want no error", err)
	}
	exported, err := e.app.ExportTask("review")
	if err != nil {
		t.Fatalf("ExportTask(review) = %v, want no error", err)
	}
	if !strings.Contains(string(exported), "agent: deleted-reviewer") || !strings.Contains(string(exported), "hash: "+hash) {
		t.Errorf("ExportTask(review) =\n%s\nwant the origin agent: deleted-reviewer and hash: %s", exported, hash)
	}
	if _, err := e.app.ImportTask(t.Context(), string(exported), true); err != nil {
		t.Fatalf("ImportTask(export of review) = %v, want no error", err)
	}
	v, err := e.app.GetTask("review")
	if err != nil {
		t.Fatalf("GetTask(review) = %v, want no error", err)
	}
	js, _ := json.Marshal(v.Document)
	var doc struct {
		Spec struct {
			Origin *domain.Origin `json:"origin"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(js, &doc); err != nil {
		t.Fatalf("json.Unmarshal(GetTask(review) document) = %v, want no error", err)
	}
	if want := (domain.Origin{Agent: "deleted-reviewer", Hash: hash}); doc.Spec.Origin == nil || *doc.Spec.Origin != want {
		t.Errorf("GetTask(review) after ImportTask: origin = %+v, want %+v", doc.Spec.Origin, want)
	}
}

// A custom profile's program lists load, save, export, and import as the file writes them, and a task without them
// reads with none. A program is a name: a path, a command with arguments, or a tool rule is refused at its entry.
func TestProgramListsSurviveSaveExportAndImport(t *testing.T) {
	e := newEnv(t)
	task := func(id, custom string) string {
		return taskYAML(id, "  permissions:\n    profile: custom\n    custom:\n"+custom)
	}
	lists := func(id string) (allowed, denied []string) {
		t.Helper()
		v, err := e.app.GetTask(id)
		if err != nil {
			t.Fatalf("GetTask(%s) = %v, want no error", id, err)
		}
		js, err := json.Marshal(v.Document)
		if err != nil {
			t.Fatalf("json.Marshal(GetTask(%s) document) = %v, want no error", id, err)
		}
		var doc domain.TaskDocument
		if err := json.Unmarshal(js, &doc); err != nil {
			t.Fatalf("json.Unmarshal(GetTask(%s) document) = %v, want no error", id, err)
		}
		if p := doc.Spec.Permissions; p != nil && p.Custom != nil {
			return p.Custom.AllowedPrograms, p.Custom.DeniedPrograms
		}
		return nil, nil
	}
	wantAllowed, wantDenied := []string{"git", "python3", "clang++"}, []string{"curl"}
	check := func(when string) {
		t.Helper()
		if allowed, denied := lists("programs"); !slices.Equal(allowed, wantAllowed) || !slices.Equal(denied, wantDenied) {
			t.Errorf("GetTask(programs) %s: programs = %v and %v, want %v and %v", when, allowed, denied, wantAllowed,
				wantDenied)
		}
	}
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: task("programs",
		"      allowedPrograms: [git, python3, clang++]\n      deniedPrograms: [curl]\n")}); err != nil {
		t.Fatalf("CreateTask(programs) = %v, want no error", err)
	}
	check("after CreateTask")
	exported, err := e.app.ExportTask("programs")
	if err != nil {
		t.Fatalf("ExportTask(programs) = %v, want no error", err)
	}
	if !strings.Contains(string(exported), "allowedPrograms") || !strings.Contains(string(exported), "deniedPrograms") {
		t.Errorf("ExportTask(programs) = %s, want both program lists", exported)
	}
	if _, err := e.app.ImportTask(t.Context(), string(exported), true); err != nil {
		t.Fatalf("ImportTask(export of programs) = %v, want no error", err)
	}
	check("after ImportTask")
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: task("no-programs", "      allowedTools: [Read]\n")}); err != nil {
		t.Fatalf("CreateTask(no-programs) = %v, want no error", err)
	}
	if allowed, denied := lists("no-programs"); allowed != nil || denied != nil {
		t.Errorf("GetTask(no-programs) programs = %v and %v, want none", allowed, denied)
	}
	// A program is named, never given by a path or with arguments, which would not be a rule of one program.
	for _, name := range []string{"/usr/bin/git", "git status", "Bash(git:*)", "-rf"} {
		r := e.app.Validate(t.Context(), TaskInput{YAML: task("bad", "      allowedPrograms: ['"+name+"']\n")})
		if r.Valid || !slices.ContainsFunc(r.Errors, func(i schema.Issue) bool {
			return i.Path == "/spec/permissions/custom/allowedPrograms/0"
		}) {
			t.Errorf("Validate(allowedPrograms: [%s]) = %+v, want an error at /spec/permissions/custom/allowedPrograms/0",
				name, r.Errors)
		}
	}
}

// A custom profile's read paths load, save, export, and import as the file writes them, ~ and a path variable kept, and
// a task without them reads with none.
func TestReadPathsSurviveSaveExportAndImport(t *testing.T) {
	e := newEnv(t)
	mkdir(t, filepath.Join(e.app.Paths().UserHome, "docs"))
	if _, err := e.app.UpdateSettings(SettingsPatch{PathVariables: map[string]string{
		"NOTES": filepath.Join(e.app.Paths().UserHome, "notes")}}); err != nil {
		t.Fatal(err)
	}
	task := func(id, custom string) string {
		return taskYAML(id, "  permissions:\n    profile: custom\n    custom:\n"+custom)
	}
	want := []string{"~/docs", "${NOTES}"}
	readable := func(id string) []string {
		t.Helper()
		v, err := e.app.GetTask(id)
		if err != nil {
			t.Fatalf("GetTask(%s) = %v, want no error", id, err)
		}
		js, _ := json.Marshal(v.Document)
		var doc domain.TaskDocument
		if err := json.Unmarshal(js, &doc); err != nil {
			t.Fatalf("json.Unmarshal(GetTask(%s) document) = %v, want no error", id, err)
		}
		if p := doc.Spec.Permissions; p != nil && p.Custom != nil {
			return p.Custom.ReadablePaths
		}
		return nil
	}
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: task("reads",
		"      readablePaths:\n        - ~/docs\n        - ${NOTES}\n")}); err != nil {
		t.Fatalf("CreateTask(reads) = %v, want no error", err)
	}
	if got := readable("reads"); !slices.Equal(got, want) {
		t.Errorf("GetTask(reads) read paths = %v, want %v", got, want)
	}
	exported, err := e.app.ExportTask("reads")
	if err != nil {
		t.Fatalf("ExportTask(reads) = %v, want no error", err)
	}
	if _, err := e.app.ImportTask(t.Context(), string(exported), true); err != nil {
		t.Fatalf("ImportTask(export of reads) = %v, want no error", err)
	}
	if got := readable("reads"); !slices.Equal(got, want) {
		t.Errorf("GetTask(reads) after ImportTask: read paths = %v, want %v", got, want)
	}
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: task("no-reads", "      writablePaths: [~/docs]\n")}); err != nil {
		t.Fatalf("CreateTask(no-reads) = %v, want no error", err)
	}
	if got := readable("no-reads"); got != nil {
		t.Errorf("GetTask(no-reads) read paths = %v, want none", got)
	}
}

// An export masks a password, a cookie, and a session value wherever the file holds one — the prompt, the description,
// or a comment — leaves the words around them, and still validates.
func TestExportMasksCredentials(t *testing.T) {
	e := newEnv(t)
	task := `apiVersion: harmflow/v1alpha1
kind: Task
metadata:
  id: sign-in
  name: Sign in
  description: "Uses pwd=desc-s3cret for the staging account"
# the old one was password=comment-s3cret
spec:
  type: general
  prompt: |
    Sign in with password: hunter2 and keep the session.
    Send Cookie: sessionid=abc123def456; theme=dark
    Then open https://example.test/home?sid=xyz789&tab=1 and check the password field.
  harness:
    preferred:
      provider: claude-code
`
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: task}); err != nil {
		t.Fatal(err)
	}
	data, err := e.app.ExportTask("sign-in")
	if err != nil {
		t.Fatal(err)
	}
	exported := string(data)
	for _, secret := range []string{"hunter2", "abc123def456", "theme=dark", "xyz789", "desc-s3cret", "comment-s3cret"} {
		if strings.Contains(exported, secret) {
			t.Errorf("the export holds %q", secret)
		}
	}
	for _, kept := range []string{"Sign in with password: [REDACTED] and keep the session.", "Send Cookie: [REDACTED]\n",
		"home?sid=[REDACTED]&tab=1 and check the password field.", "Uses pwd=[REDACTED] for the staging account",
		"# the old one was password=[REDACTED]"} {
		if !strings.Contains(exported, kept) {
			t.Errorf("the export lacks %q", kept)
		}
	}
	if r := e.app.Validate(t.Context(), TaskInput{YAML: exported}); !r.Valid {
		t.Errorf("the exported file does not validate: %+v", r.Errors)
	}
	if t.Failed() {
		t.Logf("the export:\n%s", exported)
	}
}

// An empty list of notified events or failover triggers is a choice. Saved from the form or as YAML, and duplicated,
// the file keeps the key and the API's document and effective carry the empty list; an execution then neither notifies
// nor fails over, and its quota ending ends out of quota.
func TestEmptyListsAreKept(t *testing.T) {
	e := newEnv(t)
	doc, _ := json.Marshal(map[string]any{"apiVersion": "harmflow/v1alpha1", "kind": "Task",
		"metadata": map[string]any{"id": "form-empty", "name": "Form empty"},
		"spec": map[string]any{"type": "general", "prompt": "p",
			"harness": map[string]any{"preferred": map[string]any{"provider": "claude-code"},
				"fallback": map[string]any{"on": []any{}, "candidates": []any{map[string]any{"provider": "codex"}}}},
			"notifications": map[string]any{"native": map[string]any{"events": []any{}}}}})
	if _, err := e.app.CreateTask(t.Context(), TaskInput{Document: doc}); err != nil {
		t.Fatalf("create from a document: %v", err)
	}
	e.create("yaml-empty", "    fallback:\n      on: []\n      candidates:\n        - provider: codex\n"+
		"  notifications:\n    native:\n      events: []\n")
	ids := []string{"form-empty", "yaml-empty"}
	for _, id := range []string{"form-empty", "yaml-empty"} {
		cp, err := e.app.DuplicateTask(t.Context(), id)
		if err != nil {
			t.Fatalf("duplicate %s: %v", id, err)
		}
		ids = append(ids, cp.ID)
	}
	for _, id := range ids {
		v, _ := e.app.GetTask(id)
		data, err := os.ReadFile(v.Path)
		if err != nil {
			t.Fatal(err)
		}
		var file map[string]any
		if err := yaml.Unmarshal(data, &file); err != nil {
			t.Fatal(err)
		}
		for name, m := range map[string]any{"the file": file, "document": v.Document, "effective": v.Effective} {
			for _, path := range [][]string{{"spec", "harness", "fallback", "on"}, {"spec", "notifications", "native", "events"}} {
				if l, ok := valueAt(m, path...).([]any); !ok || len(l) != 0 {
					t.Errorf("%s: %s in %s is %#v, want []", id, strings.Join(path, "."), name, valueAt(m, path...))
				}
			}
		}
	}
	r, _ := e.app.RunTask("form-empty")
	e.wait(r.ExecutionID, domain.StatusCompleted)
	e.idle("form-empty")
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'END quota'" })
	r, _ = e.app.RunTask("yaml-empty")
	x := e.wait(r.ExecutionID, domain.StatusOutOfQuota)
	e.idle("yaml-empty")
	if len(x.Attempts) != 1 || x.HarnessSwitches != 0 {
		t.Errorf("quota failed over with no trigger chosen: %d attempts, %d switches", len(x.Attempts), x.HarnessSwitches)
	}
	if n := e.app.Notifications(false); len(n) != 0 {
		t.Errorf("a task that chose no events notified: %+v", n)
	}
}

// valueAt reads a nested key of a decoded YAML or JSON document, nil when one is missing.
func valueAt(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

// Every default stays adjustable per task, through the YAML key the schema names. A task that sets each one, 0
// included wherever the schema allows it, keeps it; a task that sets none gets every default; one that sets only its
// timeout keeps it and gets the others. Each value is read from the effective definition the API returns, by its key,
// so a key that drifted between the schema, the file, and the API fails here.
func TestDefaultsAndOverridesFromYAML(t *testing.T) {
	e := newEnv(t)
	params := []struct {
		key      string // under spec
		def, set any
	}{
		{"execution.timeoutMinutes", 60, 90},
		{"github.delivery.testRepairAttempts", 2, 0},
		{"github.queue.maxResumeAttempts", 3, 0},
		{"github.queue.resumeStrategy", "resume_first", "alternate"},
		{"github.queue.maxDiscoveredPerCycle", 10, 25},
		{"github.queue.maxItemsPerCycle", 1, 2},
		{"github.queue.ordering", "oldest_first", "newest_first"},
		{"github.queue.maxFailedRetries", 3, 0},
		{"execution.rateLimit.initialWaitSeconds", 60, 15},
		{"execution.rateLimit.maxWaitSeconds", 900, 120},
		{"execution.rateLimit.maxRetries", 5, 0},
		{"harness.fallback.maxSwitches", 1, 0},
		{"execution.cancelGraceSeconds", 30, 5},
	}
	repo := filepath.Join(e.app.Paths().UserHome, "repo")
	_ = os.MkdirAll(repo, 0o700)
	task := func(id, fallback, execution, queue string) string {
		return fmt.Sprintf(`apiVersion: harmflow/v1alpha1
kind: Task
metadata:
  id: %s
  name: Task %s
spec:
  type: github
  prompt: Implement the oldest eligible issue.
  harness:
    preferred:
      provider: claude-code
%s%s  github:
    repositories:
      - name: octo/repo
        localPath: %s
%s`, id, id, fallback, execution, repo, queue)
	}
	effective := func(id, yamlText string) any {
		t.Helper()
		v, err := e.app.CreateTask(t.Context(), TaskInput{YAML: yamlText})
		if err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		return v.Effective
	}
	check := func(id string, eff any, want func(i int) any) {
		t.Helper()
		for i, p := range params {
			t.Run(id+" "+p.key, func(t *testing.T) {

				got := valueAt(eff, append([]string{"spec"}, strings.Split(p.key, ".")...)...)
				if fmt.Sprint(got) != fmt.Sprint(want(i)) {
					t.Errorf("CreateTask(%s).Effective spec.%s = %v, want %v", id, p.key, got, want(i))
				}
			})
		}
	}
	for _, p := range params {
		if fmt.Sprint(p.set) == fmt.Sprint(p.def) {
			t.Fatalf("the override of %s is its default", p.key)
		}
	}

	overridden := task("overridden", "    fallback:\n      maxSwitches: 0\n",
		"  execution:\n    timeoutMinutes: 90\n    cancelGraceSeconds: 5\n"+
			"    rateLimit:\n      maxRetries: 0\n      initialWaitSeconds: 15\n      maxWaitSeconds: 120\n",
		"    queue:\n      ordering: newest_first\n      maxDiscoveredPerCycle: 25\n      maxItemsPerCycle: 2\n"+
			"      resumeStrategy: alternate\n      maxResumeAttempts: 0\n      maxFailedRetries: 0\n"+
			"    delivery:\n      testRepairAttempts: 0\n")
	check("overridden", effective("overridden", overridden), func(i int) any { return params[i].set })
	check("bare", effective("bare", task("bare", "", "", "")), func(i int) any { return params[i].def })
	timed := task("timed", "", "  execution:\n    timeoutMinutes: 20\n", "")
	check("timed", effective("timed", timed), func(i int) any {
		if params[i].key == "execution.timeoutMinutes" {
			return 20
		}
		return params[i].def
	})
}

// An external edit converges and is announced; an invalid one keeps the last valid definition.
func TestExternalEdits(t *testing.T) {
	e := newEnv(t)
	e.create("ext", "")
	view, _ := e.app.GetTask("ext")
	sub, _, cancel := e.app.Subscribe(0)
	defer cancel()
	changed := strings.Replace(view.YAML, "Task ext", "Renamed", 1)
	_ = os.WriteFile(view.Path, []byte(changed), 0o600)
	e.app.scanTaskFiles(t.Context())
	if v, _ := e.app.GetTask("ext"); v.Name != "Renamed" {
		t.Errorf("name %q", v.Name)
	}
	_ = os.WriteFile(view.Path, []byte("apiVersion: [broken"), 0o600)
	e.app.scanTaskFiles(t.Context())
	v, _ := e.app.GetTask("ext")
	if v.Name != "Renamed" || !v.Invalid {
		t.Errorf("after an invalid edit: name %q invalid %v", v.Name, v.Invalid)
	}
	var got []string
	timeout := time.After(time.Second)
loop:
	for {
		select {
		case ev := <-sub:
			got = append(got, ev.Type)
		case <-timeout:
			break loop
		}
	}
	joined := strings.Join(got, ",")
	if !strings.Contains(joined, domain.EventTaskChangedExternally) || !strings.Contains(joined, domain.EventTaskInvalid) {
		t.Errorf("events %s", joined)
	}
}

// invalidEvents collects the task.invalid events the app emits from now on.
func (e *env) invalidEvents() func() []domain.Event {
	var mu sync.Mutex
	var got []domain.Event
	e.events.setHook(func(ev domain.Event) {
		if ev.Type == domain.EventTaskInvalid {
			mu.Lock()
			got = append(got, ev)
			mu.Unlock()
		}
	})
	return func() []domain.Event {
		mu.Lock()
		defer mu.Unlock()
		return append([]domain.Event(nil), got...)
	}
}

// namesFile fails unless the text names the file before the text it quotes, which keeps its own key.
func namesFile(t *testing.T, what string, text domain.Text, file, innerKey string) {
	t.Helper()
	if text.Key != "task_file_error" || text.Params["file"] != file || text.Params["detailKey"] != innerKey ||
		!strings.HasPrefix(text.Message, file+": ") {
		t.Errorf("%s does not name %s: %+v", what, file, text)
	}
}

// A task file found broken at start is named, beside its line, in the task's warning and its validation errors, and
// announced by task.invalid as one the watcher finds. The file is broken.yml, not the broken.yaml its id would give,
// so the name is the file's own.
func TestBrokenFileAtStartIsNamed(t *testing.T) {
	var invalid func() []domain.Event
	e := newEnv(t, func(e *env) {
		broken := "apiVersion: harmflow/v1alpha1\nkind: Task\nmetadata:\n  id: [unclosed\n"
		if err := os.WriteFile(filepath.Join(e.home, "tasks", "broken.yml"), []byte(broken), 0o600); err != nil {
			t.Fatal(err)
		}
		invalid = e.invalidEvents()
	})
	tasks := e.app.ListTasks()
	if len(tasks) != 1 || tasks[0].ID != "broken" || !tasks[0].Invalid || len(tasks[0].Warnings) != 1 ||
		tasks[0].Warnings[0].Code != domain.WarningExternalEditInvalid {
		t.Fatalf("listed %+v", tasks)
	}
	warning := tasks[0].Warnings[0]
	namesFile(t, "the warning", warning.Text, "broken.yml", "yaml_syntax")
	view, _ := e.app.GetTask("broken")
	if view.Validation == nil || len(view.Validation.Errors) != 1 || view.Validation.Errors[0].Line == 0 {
		t.Fatalf("validation %+v", view.Validation)
	}
	first := view.Validation.Errors[0]
	namesFile(t, "the validation error", first.Text, "broken.yml", "yaml_syntax")
	if line := fmt.Sprintf("line %d", first.Line); !strings.Contains(warning.Message, line) {
		t.Errorf("the warning %q does not give the %s", warning.Message, line)
	}
	evs := invalid()
	if len(evs) != 1 || evs[0].TaskID != "broken" || evs[0].MessageKey != "task_file_invalid" ||
		evs[0].Params["file"] != "broken.yml" || evs[0].Payload["file"] != "broken.yml" {
		t.Fatalf("task.invalid at start: %+v", evs)
	}
	if errs, _ := evs[0].Payload["errors"].([]schemaIssue); len(errs) != 1 || errs[0].Params["file"] != "broken.yml" {
		t.Errorf("the event's errors %+v", evs[0].Payload["errors"])
	}
}

// The watcher names a loaded task's file once it breaks, for a syntax error and for a schema rule, which keeps its
// JSON pointer and line.
func TestBrokenFileFromTheWatcherIsNamed(t *testing.T) {
	e := newEnv(t)
	e.create("ext", "")
	view, _ := e.app.GetTask("ext")
	invalid := e.invalidEvents()
	for i, c := range []struct {
		name, yaml, key, path string
		line                  int
	}{
		{"a syntax error", "apiVersion: [broken", "yaml_syntax", "", 1},
		{"a schema rule", strings.Replace(view.YAML, "kind: Task", "kind: Job", 1), "schema_const", "/kind", 2},
	} {
		t.Run(c.name, func(t *testing.T) {

			_ = os.WriteFile(view.Path, []byte(c.yaml), 0o600)
			e.app.scanTaskFiles(t.Context())
			got, _ := e.app.GetTask("ext")
			if !got.Invalid || len(got.Warnings) != 1 || got.Validation == nil || len(got.Validation.Errors) == 0 {
				t.Fatalf("GetTask(ext) = %+v, want it invalid, with one warning and a validation error", got)
			}
			namesFile(t, c.name+": the warning", got.Warnings[0].Text, "ext.yaml", c.key)
			if got.Warnings[0].Subject != c.path {
				t.Errorf("GetTask(ext).Warnings[0].Subject = %q, want %q", got.Warnings[0].Subject, c.path)
			}
			first := got.Validation.Errors[0]
			namesFile(t, c.name+": the validation error", first.Text, "ext.yaml", c.key)
			if first.Path != c.path || first.Line != c.line {
				t.Errorf("GetTask(ext).Validation.Errors[0] at %q line %d, want %q line %d", first.Path, first.Line, c.path, c.line)
			}
			evs := invalid()
			if len(evs) != i+1 {
				t.Fatalf("task.invalid events = %d, want %d", len(evs), i+1)
			}
			if ev := evs[i]; ev.MessageKey != "task_changed_externally_invalid" || ev.Params["file"] != "ext.yaml" ||
				ev.Payload["file"] != "ext.yaml" {
				t.Errorf("task.invalid = %+v, want task_changed_externally_invalid naming ext.yaml", ev)
			}
		})
	}
}

// The child of TestStartAfterAKillMidSave is a re-run of the same test binary, told by these variables to save a task
// file and hold before its rename until it is killed.
const (
	taskFileCrashDirEnv     = "HARMFLOW_TEST_TASK_FILE_CRASH_DIR"
	taskFileCrashContentEnv = "HARMFLOW_TEST_TASK_FILE_CRASH_CONTENT"
	taskFileCrashHeld       = "held before the rename"
)

// A daemon killed while it saves a task file starts again with the task's old definition. A child process saves a new
// version through the real fsstore and holds once its temporary file is written and synced, before the rename; it is
// killed there with SIGKILL, and a new App starts over the directory the kill left.
func TestStartAfterAKillMidSave(t *testing.T) {
	if taskFileCrashChild() {
		return
	}
	e := newEnv(t)
	e.create("crash-save", "")
	view, _ := e.app.GetTask("crash-save")
	old, err := os.ReadFile(view.Path)
	if err != nil {
		t.Fatal(err)
	}
	next := strings.Replace(string(old), "name: Task crash-save", "name: Renamed before the kill", 1)
	if next == string(old) {
		t.Fatalf("the new version changes nothing in:\n%s", old)
	}
	e.app.Stop(domain.Text{Message: "test kill"})
	dir := e.app.Paths().Tasks
	killTaskFileSave(t, dir, next)
	if temps, _ := filepath.Glob(filepath.Join(dir, ".crash-save.yaml.tmp-*")); len(temps) != 1 {
		t.Fatalf("temporary files %v, want the one the kill left", temps)
	}
	e = e.restart(t)
	list := e.app.ListTasks()
	if len(list) != 1 || list[0].ID != "crash-save" || list[0].Invalid || list[0].Name != "Task crash-save" {
		t.Fatalf("listed %+v, want crash-save alone, valid, with its old name", list)
	}
	got, err := e.app.GetTask("crash-save")
	if err != nil {
		t.Fatal(err)
	}
	if got.YAML != string(old) || got.Validation != nil || len(got.Warnings) > 0 {
		t.Errorf("after the kill: validation %+v, warnings %+v, yaml:\n%s\nwant the old one:\n%s", got.Validation,
			got.Warnings, got.YAML, old)
	}
}

// taskFileCrashChild is the child's part, run when the variables name a directory: it saves the new version of
// crash-save there and holds before the rename, printing taskFileCrashHeld, until it is killed. It returns false in any
// other process.
func taskFileCrashChild() bool {
	dir := os.Getenv(taskFileCrashDirEnv)
	if dir == "" {
		return false
	}
	tasks, err := fsstore.NewTasks(dir)
	if err == nil {
		tasks.HoldAt = func(p fsstore.WritePoint) {
			if p != fsstore.BeforeRename {
				return
			}
			fmt.Println(taskFileCrashHeld)
			// Held until killed. Should the parent die first, its end of stdin closes and the child exits.
			_, _ = io.Copy(io.Discard, os.Stdin)
			os.Exit(2)
		}
		_, err = tasks.Save("crash-save", []byte(os.Getenv(taskFileCrashContentEnv)), "")
	}
	fmt.Fprintf(os.Stderr, "the save returned without holding: %v\n", err)
	os.Exit(3)
	return true
}

// killTaskFileSave runs the child that saves content as crash-save in dir, waits until it holds before the rename, and
// kills it there with SIGKILL.
func killTaskFileSave(t *testing.T, dir, content string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), taskFileCrashDirEnv+"="+dir, taskFileCrashContentEnv+"="+content)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	held, drained := make(chan bool, 1), make(chan struct{})
	go func() {
		defer close(drained)
		found := false
		for scan := bufio.NewScanner(stdout); scan.Scan(); {
			if !found && scan.Text() == taskFileCrashHeld {
				found = true
				held <- true
			}
		}
		if !found {
			held <- false
		}
	}()
	select {
	case ok := <-held:
		if !ok {
			<-drained
			err := cmd.Wait()
			t.Fatalf("the child ended (%v) without holding:\n%s", err, stderr.String())
		}
	case <-time.After(2 * time.Minute): // only a broken child gets here: the kill itself waits for the hold
		_ = cmd.Process.Kill()
		<-drained
		_ = cmd.Wait()
		t.Fatalf("the child never held:\n%s", stderr.String())
	}
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-drained
	err = cmd.Wait()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("the child ended with %v, want it killed by SIGKILL:\n%s", err, stderr.String())
	}
}

// A record or a ledger saved before the agent's text was redacted on arrival would keep a credential with no time
// limit, so the daemon redacts both as it loads them, and saves them back.
func TestRedactsWhatWasKeptBefore(t *testing.T) {
	e := newEnv(t)
	token := "ghp_" + strings.Repeat("e", 36)
	x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: "old"}}, domain.TriggerManual, nil,
		time.Now())
	x.SchemaVersion = "2" // saved before text was redacted on arrival
	x.Status = domain.StatusCompleted
	x.Summary = "Pushed with " + token
	x.LastOperation = "git push https://x-access-token:" + token + "@github.com/o/r"
	if err := e.app.d.Executions.Save(x); err != nil {
		t.Fatal(err)
	}
	if err := e.app.d.State.Save("workitems", ledgerFile{SchemaVersion: "1", Tasks: map[string]map[string]*domain.WorkItem{
		"old": {"o/r#1": {TaskID: "old", Key: "o/r#1", Title: "Fix " + token, Status: domain.WorkItemInProgress}}}}); err != nil {
		t.Fatal(err)
	}
	if err := e.app.recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.app.loadLedger()
	got, _ := e.app.GetExecution(x.ID)
	if got.Summary != "Pushed with [REDACTED]" || got.LastOperation != "git push https://x-access-token:[REDACTED]@github.com/o/r" {
		t.Errorf("the loaded record: summary %q, last operation %q", got.Summary, got.LastOperation)
	}
	e.app.mu.Lock()
	title := e.app.ledger["old"]["o/r#1"].Title
	e.app.mu.Unlock()
	if title != "Fix [REDACTED]" {
		t.Errorf("the loaded ledger's title %q", title)
	}
	for name, path := range map[string]string{
		"the record": filepath.Join(e.home, "state", "executions", x.ID+".json"),
		"the ledger": filepath.Join(e.home, "state", "workitems.json"),
	} {
		data, err := os.ReadFile(path)
		if err != nil || strings.Contains(string(data), "ghp_") || !strings.Contains(string(data), "[REDACTED]") {
			t.Errorf("%s on disk was not saved back redacted (%v):\n%s", name, err, data)
		}
	}
}

// A restart marks active executions interrupted and counts the failure against the item.
func TestRecoveryMarksInterrupted(t *testing.T) {
	e := newEnv(t)
	e.create("crash", "")
	x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: "crash"}}, domain.TriggerManual, nil, time.Now())
	x.Status = domain.StatusRunning
	x.WorkItem = "o/r#1"
	x.LastOperation = "git push -u origin harmflow/1-x"
	_ = e.app.d.Executions.Save(x)
	if err := e.app.recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, _ := e.app.GetExecution(x.ID)
	if got.Status != domain.StatusInterrupted {
		t.Errorf("status %s", got.Status)
	}
	q := e.app.Queue()
	if len(q.WorkItems) != 1 || q.WorkItems[0].Failures != 1 || q.WorkItems[0].LastOperation != x.LastOperation {
		t.Errorf("work item %+v", q.WorkItems)
	}
	// The next execution's context names the interruption and its last operation.
	e.claude.setScript(func(req ports.RunRequest) string { return "echo 'END ok'" })
	r, _ := e.app.RunTask("crash")
	done := e.wait(r.ExecutionID, domain.StatusCompleted)
	data, err := os.ReadFile(filepath.Join(done.ExecutionDir, "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ctx map[string]any
	_ = json.Unmarshal(data, &ctx)
	if list, _ := ctx["interruptedExecutions"].([]any); len(list) != 1 {
		t.Errorf("context interruptedExecutions: %v", ctx["interruptedExecutions"])
	}

	// Each recovery counts against the retry limit of the item's own task, here one retry, where the default of three
	// would leave the item failed after its second interruption.
	e.idle("crash")
	issues := strings.Replace(taskYAML("issues", fmt.Sprintf("  github:\n    repositories:\n"+
		"      - name: o/r\n        localPath: %q\n    queue:\n      maxFailedRetries: 1\n",
		mkdir(t, filepath.Join(e.app.Paths().UserHome, "repo")))),
		"type: general", "type: github", 1)
	if _, err := e.app.CreateTask(t.Context(), TaskInput{YAML: issues}); err != nil {
		t.Fatal(err)
	}
	for i, want := range []domain.WorkItemStatus{domain.WorkItemFailed, domain.WorkItemNeedsAttention} {
		x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: "issues"}}, domain.TriggerManual,
			nil, time.Now())
		x.Status = domain.StatusRunning
		x.WorkItem = "o/r#2"
		if err := e.app.d.Executions.Save(x); err != nil {
			t.Fatal(err)
		}
		if err := e.app.recover(t.Context()); err != nil {
			t.Fatal(err)
		}
		item := heldItem(e.app, "issues", "o/r#2")
		if item == nil || item.Status != want || item.Failures != i+1 || item.LastExecutionID != x.ID {
			t.Errorf("after recovery %d, work item %+v; want %s with %d failures, the last by %s", i+1, item, want, i+1,
				x.ID)
		}
	}
}

// harmflow-app#63: a crash at any moment leaves a record that is not behind the execution's log. The home is copied
// just before an event is appended, which is what a crash then leaves on disk, and a new daemon recovers the copy: it
// names the last operation the log recorded, counts the interruption against the item the session selected, and the
// next session's context carries both.
func TestRecoveryAfterACrashMatchesTheLog(t *testing.T) {
	const item = "o/r#7"
	selected := `{"type":"work_item.selected","workItem":"o/r#7","message":"Fix the crash"}`
	step := func(message string) string { return `{"type":"step.started","message":"` + message + `"}` }
	pullRequest := func(n int, message string) string {
		return fmt.Sprintf(`{"type":"pull_request.created","url":"https://github.com/o/r/pull/%d","number":%d,`+
			`"workItem":"o/r#7","message":"%s"}`, n, n, message)
	}
	// The session's steps: lines appended to progress.jsonl in one write, so one pass reads them all, and a wait until
	// the execution's log has a text, so the next steps follow what the daemon already took in.
	progress := func(lines ...string) string { return `printf '%s\n' '` + strings.Join(lines, `' '`) + `' >> "$P"` }
	logged := func(text string) string { return `until grep -qF '` + text + `' "$L"; do sleep 0.05; done` }
	for _, tc := range []struct {
		name  string
		steps []string
		crash string // the message of the event the daemon dies before appending
		want  string // the last operation the log recorded
	}{
		{"work item selected", []string{progress(selected, step("Reading the issue"))}, "Reading the issue", ""},
		{"completed command", []string{progress(selected), logged("Fix the crash"), "echo 'CMD git commit -m x'",
			"echo 'CMD git push -u origin harmflow/7-x'", "echo 'Pushed the branch'"},
			"Pushed the branch", "git push -u origin harmflow/7-x"},
		// harmflow-app#1054: a call Claude Code refuses first ends failed, and only the session's result line corrects it
		// to declined. A crash before that line leaves it failed, and still not the last operation.
		{"refused call before its correction", []string{progress(selected), logged("Fix the crash"),
			"echo 'CMD git push -u origin harmflow/7-x'", "echo 'FAILED python3 /outside/script.py'",
			"echo 'Waiting for the result'"},
			"Waiting for the result", "git push -u origin harmflow/7-x"},
		{"branch", []string{progress(selected), logged("Fix the crash"), progress(`{"type":"workspace.changed",`+
			`"message":"Created the branch harmflow/7-x","branch":"harmflow/7-x"}`, step("Writing the fix"))},
			"Writing the fix", "Created the branch harmflow/7-x"},
		{"later pull request", []string{progress(selected, pullRequest(9, "Opened a draft")), logged("Opened a draft"),
			progress(pullRequest(10, "Opened another draft"), step("Waiting for review"))},
			"Waiting for review", "pull_request.created https://github.com/o/r/pull/10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.create("crashed", "")
			logs := e.app.d.Paths.Logs
			e.claude.setScript(func(ports.RunRequest) string {
				return `P="$HARMFLOW_EXECUTION_DIR/progress.jsonl"; L="` + logs + `/$HARMFLOW_EXECUTION_ID.jsonl"
` + strings.Join(tc.steps, "\n") + "\nexec sleep 30"
			})
			rec, id := e.crashAt("crashed", func(ev domain.Event) bool { return ev.Message == tc.crash })

			x, err := rec.app.GetExecution(id)
			if err != nil {
				t.Fatal(err)
			}
			if x.Status != domain.StatusInterrupted || x.WorkItem != item || x.LastOperation != tc.want {
				t.Errorf("recovered execution: %s, work item %q, last operation %q; want interrupted, %q, %q", x.Status,
					x.WorkItem, x.LastOperation, item, tc.want)
			}
			var got *domain.WorkItem
			for _, w := range rec.app.Queue().WorkItems {
				if w.Key == item {
					got = &w
				}
			}
			if got == nil || got.Status != domain.WorkItemFailed || got.Failures != 1 || got.LastExecutionID != id ||
				got.LastOperation != tc.want {
				t.Errorf("recovered work item %+v; want failed with one failure by %s, last operation %q", got, id, tc.want)
			}

			r, _ := rec.app.RunTask("crashed")
			next := rec.wait(r.ExecutionID, domain.StatusCompleted)
			data, err := os.ReadFile(filepath.Join(next.ExecutionDir, "context.json"))
			if err != nil {
				t.Fatal(err)
			}
			type interrupted struct {
				ExecutionID   string `json:"executionId"`
				WorkItem      string `json:"workItem"`
				LastOperation string `json:"lastOperation"`
			}
			var doc struct {
				Interrupted []interrupted `json:"interruptedExecutions"`
			}
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			if want := (interrupted{id, item, tc.want}); len(doc.Interrupted) != 1 || doc.Interrupted[0] != want {
				t.Errorf("the next context's interruptedExecutions %+v, want [%+v]", doc.Interrupted, want)
			}
		})
	}
}

// harmflow-app#577: a crash after the ledger took the report's result for an item, before the record saved the
// execution as ended, counts no failure against that item, as the execution's own end would not, whether the record
// names it or only the log's selections do; an item the execution selected and left without a result still counts
// one. The home is copied as the report's pull request is logged, which follows the ledger's save of that item's
// result, and the ledger the recovery saves keeps no mark of the execution.
func TestRecoveryCountsNoFailureForAnAppliedResult(t *testing.T) {
	type want struct {
		status   domain.WorkItemStatus
		failures int
	}
	result := func(key string, pr int) string {
		return fmt.Sprintf(`{"key":"%s","outcome":"completed","pullRequest":{"url":"https://github.com/o/r/pull/%d",`+
			`"number":%d,"created":true},"tests":{"status":"passed"}}`, key, pr, pr)
	}
	for _, tc := range []struct {
		name   string
		result string // the report's only result; the session selected o/r#1, then o/r#2, which the record names
		want   map[string]want
	}{
		{"the record's item's result", result("o/r#2", 9),
			map[string]want{"o/r#1": {domain.WorkItemFailed, 1}, "o/r#2": {domain.WorkItemCompleted, 0}}},
		{"an earlier selection's result", result("o/r#1", 10),
			map[string]want{"o/r#1": {domain.WorkItemCompleted, 0}, "o/r#2": {domain.WorkItemFailed, 1}}},
		{"another item's result", result("o/r#8", 11), map[string]want{"o/r#1": {domain.WorkItemFailed, 1},
			"o/r#2": {domain.WorkItemFailed, 1}, "o/r#8": {domain.WorkItemCompleted, 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.create("crashed", "")
			report := `{"outcome":"completed","summary":"opened a draft","workItems":[` + tc.result + `]}`
			e.claude.setScript(func(ports.RunRequest) string { return selectTwo(e.app.d.Paths.Logs) + withReport(report) })
			rec, id := e.crashAt("crashed", func(ev domain.Event) bool { return ev.Type == domain.EventPullRequestCreated })

			if x, err := rec.app.GetExecution(id); err != nil || x.Status != domain.StatusInterrupted {
				t.Fatalf("GetExecution(%q) = %+v, %v; want interrupted", id, x.ExecutionSummary, err)
			}
			for key, w := range tc.want {
				got := ledgerItem(rec, "crashed", key)
				if got == nil || got.Status != w.status || got.Failures != w.failures || got.LastExecutionID != id {
					t.Errorf("ledgerItem(rec, %q, %q) = %+v; want %s with %d failures, the last by %s", "crashed", key, got,
						w.status, w.failures, id)
				}
			}
			state, err := fsstore.NewState(rec.paths.State)
			if err != nil {
				t.Fatal(err)
			}
			var saved struct {
				Applied map[string][]string `json:"applied"`
			}
			if ok, err := state.Load("workitems", &saved); err != nil || !ok || len(saved.Applied) != 0 {
				t.Errorf("state.Load(\"workitems\") = %v, %v, marks %v; want true, nil, no mark", ok, err, saved.Applied)
			}

			// The first daemon goes on, and the execution's end, once its record is saved, forgets the marks it left.
			e.eventKeys(id, domain.EventExecutionCompleted)
			for key := range tc.want {
				if e.app.resultApplied(id, key) {
					t.Errorf("after the execution ended, resultApplied(%s, %s) = true, want false", id, key)
				}
			}
		})
	}
}

// A harness still running when the daemon crashed is ended once a daemon starts again, before the execution reads
// interrupted: the harness the attempt's record names, its child in its group, and a command in a session of its own,
// as Claude Code runs a tool command. The record names the harness from the moment it started, and the log names each
// process ended, ahead of the interruption.
func TestRecoveryEndsTheHarnessACrashLeft(t *testing.T) {
	needProcessTable(t)
	e := newEnv(t)
	e.create("crashed", "")
	// macOS has no setsid command; Perl's POSIX::setsid stands in for it.
	e.claude.setScript(func(ports.RunRequest) string {
		return `D="$HARMFLOW_EXECUTION_DIR"
sleep 300 & echo $! > "$D/child.pid"
perl -e 'use POSIX; POSIX::setsid() or die; open STDOUT, ">/dev/null"; open STDERR, ">/dev/null"; ` +
			`open F, ">", "$ARGV[0].tmp"; print F $$; close F; rename "$ARGV[0].tmp", $ARGV[0]; exec "sleep", "300"' "$D/session.pid" &
until [ -s "$D/session.pid" ]; do sleep 0.05; done
printf '%s\n' '{"type":"step.started","message":"Holding"}' >> "$D/progress.jsonl"
wait`
	})
	rec, id := e.crashAt("crashed", func(ev domain.Event) bool { return ev.Message == "Holding" })

	x, err := rec.app.GetExecution(id)
	if err != nil {
		t.Fatal(err)
	}
	if x.Status != domain.StatusInterrupted || len(x.Attempts) != 1 || x.Attempts[0].Process == nil {
		t.Fatalf("recovered execution: %s, attempts %+v; want interrupted, one attempt naming its process", x.Status,
			x.Attempts)
	}
	harness := x.Attempts[0].Process.Pid
	child := waitForPid(t, filepath.Join(x.ExecutionDir, "child.pid"))
	session := waitForPid(t, filepath.Join(x.ExecutionDir, "session.pid"))
	events, _, _ := rec.app.ExecutionEvents(id, 0, 0)
	ended := map[int]int{} // the index in the log of each process ended
	started, interrupted := 0, -1
	for i, ev := range events {
		pid, _ := strconv.Atoi(fmt.Sprint(ev.Payload["pid"]))
		switch {
		case ev.Type == domain.EventHarnessStarted:
			started = pid
		case ev.Type == domain.EventProcessEnded && ev.MessageKey == "process_interrupted_ended":
			ended[pid] = i
		case ev.Type == domain.EventExecutionInterrupted:
			interrupted = i
		}
	}
	if started != harness {
		t.Errorf("the record names the harness %d, harness.started %d", harness, started)
	}
	for name, pid := range map[string]int{"harness": harness, "child in its group": child, "command in a session": session} {
		if alive(pid) {
			t.Errorf("the %s, %d, survived the restart", name, pid)
		}
		if i, ok := ended[pid]; !ok || i > interrupted {
			t.Errorf("the log names the %s, %d, as ended at %d (%v), the interruption at %d", name, pid, i, ok, interrupted)
		}
	}
}

// crashAt runs the task and copies the daemon's home just before the first event crash matches is appended, which is
// what a crash at that moment leaves on disk. It returns a daemon started over the copy, which recovered it, and the
// execution's id. The first daemon goes on; what follows never reaches the copy.
func (e *env) crashAt(task string, crash func(domain.Event) bool) (*env, string) {
	e.t.Helper()
	home := filepath.Join(e.t.TempDir(), "home")
	copied := make(chan error, 1)
	var once sync.Once
	e.events.setHook(func(ev domain.Event) {
		if !crash(ev) {
			return
		}
		once.Do(func() {
			// A record is saved whole or not at all: a save of the execution in progress finishes first, and the next waits
			// for the copy.
			defer e.app.lockRecord(ev.ExecutionID)()
			copied <- copyHome(home, os.DirFS(e.home))
		})
	})
	r, err := e.app.RunTask(task)
	if err != nil || r.Outcome != "started" {
		e.t.Fatalf("run: %v %+v", err, r)
	}
	var copyErr error
	if !e.poll(10*time.Second, func() bool {
		select {
		case copyErr = <-copied:
			return true
		default:
			return false
		}
	}) {
		e.t.Fatalf("execution %s never reached the event to crash at", r.ExecutionID)
	}
	if copyErr != nil {
		e.t.Fatalf("copying the home: %v", copyErr)
	}
	return openEnv(e.t, home), r.ExecutionID
}

// copyHome copies fsys into dir as os.CopyFS does, while the daemon that owns fsys goes on writing to it. A file or a
// folder the walk lists but that is gone when the copy opens it, such as the temporary file of a save renamed over its
// target meanwhile, is not on disk at that moment, so the copy leaves it out; any other error stops the copy.
func copyHome(dir string, fsys fs.FS) error {
	return fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err != nil {
			if name != "." && d != nil && d.IsDir() && errors.Is(err, fs.ErrNotExist) {
				// The folder went after the walk made it in the copy: what is left of it there is empty.
				return os.Remove(target)
			}
			return err
		}
		switch d.Type() {
		case fs.ModeDir:
			return os.MkdirAll(target, 0o777)
		case fs.ModeSymlink:
			link, err := fs.ReadLink(fsys, name)
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case 0:
			return copyHomeFile(target, fsys, name)
		default:
			return &fs.PathError{Op: "copyHome", Path: name, Err: fs.ErrInvalid}
		}
	})
}

// copyHomeFile copies the regular file name of fsys to target, unless it is gone when opened. It opens the source
// first, so a file that vanished leaves nothing in the copy.
func copyHomeFile(target string, fsys fs.FS, name string) error {
	r, err := fsys.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer r.Close()
	info, err := r.Stat()
	if err != nil {
		return err
	}
	w, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666|info.Mode()&0o777)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, r); err != nil {
		w.Close()
		return fmt.Errorf("copy %s: %w", name, err)
	}
	return w.Close()
}

// vanishingFS lists every entry of files in its folders, but fails to open the entry gone names as one renamed or
// removed after the listing does, and the entry denied names with a permission error.
type vanishingFS struct {
	files        fstest.MapFS
	gone, denied string
}

func (v vanishingFS) Open(name string) (fs.File, error) {
	switch name {
	case v.gone:
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	case v.denied:
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return v.files.Open(name)
}

func (v vanishingFS) ReadDir(name string) ([]fs.DirEntry, error) {
	f, err := v.Open(name)
	if err != nil {
		return nil, err
	}
	f.Close()
	return v.files.ReadDir(name)
}

func TestCopyHomeLeavesOutWhatVanishedDuringTheWalk(t *testing.T) {
	files := fstest.MapFS{
		"state/notifications.json":             {Data: []byte(`{"notices":[]}`), Mode: 0o644},
		"state/.notifications.json.tmp-391180": {Data: []byte(`{"notices":[1]}`), Mode: 0o644},
		"runs/exec-1/record.json":              {Data: []byte(`{"id":"exec-1"}`), Mode: 0o644},
		"runs/exec-1/hook.sh":                  {Data: []byte("#!/bin/sh\n"), Mode: 0o755},
		"runs/exec-2/record.json":              {Data: []byte(`{"id":"exec-2"}`), Mode: 0o644},
	}
	for _, tc := range []struct {
		name         string
		gone, denied string
		want         []string // the files the copy holds
		wantErr      error
	}{
		{
			name: "a file renamed before its open",
			gone: "state/.notifications.json.tmp-391180",
			want: []string{"runs/exec-1/hook.sh", "runs/exec-1/record.json", "runs/exec-2/record.json",
				"state/notifications.json"},
		},
		{
			name: "a folder removed before its read",
			gone: "runs/exec-2",
			want: []string{"runs/exec-1/hook.sh", "runs/exec-1/record.json", "state/.notifications.json.tmp-391180",
				"state/notifications.json"},
		},
		{
			name: "nothing gone",
			want: []string{"runs/exec-1/hook.sh", "runs/exec-1/record.json", "runs/exec-2/record.json",
				"state/.notifications.json.tmp-391180", "state/notifications.json"},
		},
		{
			name:    "a file that cannot be opened for another reason",
			denied:  "runs/exec-1/record.json",
			wantErr: fs.ErrPermission,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "home")
			err := copyHome(dir, vanishingFS{files: files, gone: tc.gone, denied: tc.denied})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("copyHome() = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("copyHome() = %v, want nil", err)
			}
			var got []string
			if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				rel, _ := filepath.Rel(dir, path)
				got = append(got, filepath.ToSlash(rel))
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("copyHome() copied %q, want %q", got, tc.want)
			}
			for _, name := range got {
				data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(data, files[name].Data) {
					t.Errorf("copyHome() copied %s as %q, want %q", name, data, files[name].Data)
				}
			}
			if tc.gone != "" {
				if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(tc.gone))); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("copyHome() left %s in the copy (stat: %v), want it absent", tc.gone, err)
				}
			}
			info, err := os.Stat(filepath.Join(dir, "runs", "exec-1", "hook.sh"))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode()&0o111 == 0 {
				t.Errorf("copyHome() copied runs/exec-1/hook.sh with mode %v, want it executable", info.Mode())
			}
		})
	}
}

// countedExecutions is an execution repository that counts the saves of each record and keeps none. The first save of
// the record hold names, when it names one, signals held and waits for release.
type countedExecutions struct {
	hold    string
	held    chan struct{}
	release chan struct{}

	mu    sync.Mutex
	saves map[string]int
	holds int
}

var _ ports.ExecutionRepository = (*countedExecutions)(nil)

func (c *countedExecutions) Save(x *domain.Execution) error {
	c.mu.Lock()
	c.saves[x.ID]++
	hold := x.ID == c.hold && c.holds == 0
	if hold {
		c.holds++
	}
	c.mu.Unlock()
	if hold {
		c.held <- struct{}{}
		<-c.release
	}
	return nil
}

func (c *countedExecutions) Load(string) (*domain.Execution, error) { return nil, ports.ErrNotFound }

func (c *countedExecutions) Summaries() ([]*domain.ExecutionSummary, error) { return nil, nil }

func (c *countedExecutions) HoldIndex() func() { return func() {} }

func (c *countedExecutions) count(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saves[id]
}

// newSavingApp builds the use cases over execs and does not start them: nothing saves a record but the test.
func newSavingApp(t *testing.T, execs *countedExecutions) *App {
	t.Helper()
	a, err := New(Deps{Paths: NewPaths(t.TempDir(), t.TempDir(), t.TempDir()), Executions: execs,
		Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// The progress ticker's save writes a record only when it changed since the last save wrote it; a forced save, which
// recovery depends on, always writes.
func TestPeriodicSaveSkipsAnUnchangedRecord(t *testing.T) {
	execs := &countedExecutions{saves: map[string]int{}}
	a := newSavingApp(t, execs)
	x := &domain.Execution{ID: "exec-unchanged", Attempts: []domain.Attempt{{Number: 1}}}
	r := &run{a: a, x: x}
	tick := func() {
		r.lastSave = time.Time{} // more than a second ago
		r.save(false)
	}
	steps := []struct {
		name string
		do   func()
		want int
	}{
		{"a first tick, of a record never written", tick, 1},
		{"a tick with no change", tick, 1},
		{"a tick after the harness reported its usage", func() {
			r.onHarnessEvent(context.Background(), ports.HarnessEvent{Kind: ports.HarnessUsage, Usage: domain.NotReported()})
			tick()
		}, 2},
		{"another tick with no change", tick, 2},
		{"a tick after a warning", func() {
			r.warn(domain.Warning{Code: domain.WarningOther, Text: domain.Text{Message: "w"}}, "", false)
			tick()
		}, 3},
		{"a forced save with no change", func() { r.save(true) }, 4},
		{"a tick after the forced save", tick, 4},
	}
	for _, s := range steps {
		s.do()
		if got := execs.count(x.ID); got != s.want {
			t.Fatalf("after %s: %d saves, want %d", s.name, got, s.want)
		}
	}
}

// A save of one execution held up holds up no save of another, and the lock of a record lasts only while a save holds
// or waits for it.
func TestSaveOfOneExecutionHoldsUpNoOther(t *testing.T) {
	execs := &countedExecutions{saves: map[string]int{}, hold: "exec-held", held: make(chan struct{}),
		release: make(chan struct{})}
	a := newSavingApp(t, execs)
	var wg sync.WaitGroup
	release := sync.OnceFunc(func() { close(execs.release) })
	defer func() {
		release()
		wg.Wait()
	}()
	wg.Go(func() { a.persistExecution(&domain.Execution{ID: "exec-held"}) })
	select {
	case <-execs.held:
	case <-time.After(time.Minute):
		t.Fatal("the save of exec-held never started")
	}

	other := make(chan struct{})
	wg.Go(func() {
		a.persistExecution(&domain.Execution{ID: "exec-other"})
		close(other)
	})
	select {
	case <-other:
	case <-time.After(time.Minute):
		t.Fatal("persistExecution(exec-other) waited for the held save of exec-held")
	}
	if got := execs.count("exec-other"); got != 1 {
		t.Errorf("saves of exec-other = %d, want 1", got)
	}

	release()
	wg.Wait()
	a.mu.Lock()
	locks := len(a.records)
	a.mu.Unlock()
	if locks != 0 {
		t.Errorf("record locks once every save ended = %d, want 0", locks)
	}
}

// Notices follow the task's events and the global level.
func TestNotificationLevels(t *testing.T) {
	e := newEnv(t)
	e.create("noisy", "")
	r, _ := e.app.RunTask("noisy")
	e.wait(r.ExecutionID, domain.StatusCompleted)
	// The status is completed before the record is saved and its event emitted, and the notice follows the event: only
	// once the execution has returned has its notice been created, or skipped by the level.
	e.idle("noisy")
	if n := e.app.Notifications(true); len(n) != 1 || n[0].EventType != domain.EventExecutionCompleted {
		t.Fatalf("notices %+v", n)
	}
	level := "failures_and_attention"
	if _, err := e.app.UpdateSettings(SettingsPatch{NotificationLevel: &level}); err != nil {
		t.Fatal(err)
	}
	r, _ = e.app.RunTask("noisy")
	e.wait(r.ExecutionID, domain.StatusCompleted)
	e.idle("noisy")
	if n := e.app.Notifications(true); len(n) != 1 {
		t.Errorf("a success notified at the failures level: %d notices", len(n))
	}
	e.app.MarkNotificationsRead(nil)
	if n := e.app.Notifications(true); len(n) != 0 {
		t.Error("mark read")
	}
}

// The global notification level applies to a script task's notices as to any task's: at failures_and_attention a
// program that exits with code 0 gives no notice, and one that fails still gives one.
func TestScriptNotificationLevels(t *testing.T) {
	e := newEnv(t)
	e.createScript("noisy", "  script:\n    command: [/bin/echo, hi]\n")
	e.createScript("broken", "  script:\n    command: [/bin/sh, -c, \"exit 1\"]\n")
	x := e.runScript("noisy", domain.StatusCompleted)
	if n := e.app.Notifications(true); len(n) != 1 || n[0].ExecutionID != x.ID || n[0].EventType != domain.EventExecutionCompleted {
		t.Fatalf("Notifications(true) = %+v, want the completion of %s", n, x.ID)
	}
	e.app.MarkNotificationsRead(nil)
	level := "failures_and_attention"
	if _, err := e.app.UpdateSettings(SettingsPatch{NotificationLevel: &level}); err != nil {
		t.Fatal(err)
	}
	e.runScript("noisy", domain.StatusCompleted)
	if n := e.app.Notifications(true); len(n) != 0 {
		t.Errorf("Notifications(true) after a success at the failures level = %+v, want none", n)
	}
	x = e.runScript("broken", domain.StatusFailed)
	if n := e.app.Notifications(true); len(n) != 1 || n[0].ExecutionID != x.ID || n[0].EventType != domain.EventExecutionFailed {
		t.Errorf("Notifications(true) after a failure at the failures level = %+v, want the failure of %s", n, x.ID)
	}
}

// harmflow-app#522: two tasks that notify on execution.failed fail once each while no desktop app runs and nothing
// reads the event stream. The daemon holds both notices as unread, one per task, each naming its execution, for the
// dashboard to show when it opens.
func TestFailuresWithNoDesktopAreHeldUnread(t *testing.T) {
	e := newEnv(t)
	e.claude.setScript(func(ports.RunRequest) string { return "echo 'END error'" })
	failed := map[string]string{} // task → its failed execution
	for _, id := range []string{"first", "second"} {
		e.create(id, "  notifications:\n    native:\n      events: [execution.failed]\n")
		r, _ := e.app.RunTask(id)
		e.wait(r.ExecutionID, domain.StatusFailed)
		e.idle(id) // the notice is decided once the execution has returned
		failed[id] = r.ExecutionID
	}

	unread := e.app.Notifications(true)
	if len(unread) != 2 {
		t.Fatalf("unread notices %+v, want two, one per failed task", unread)
	}
	for _, n := range unread {
		want, ok := failed[n.TaskID]
		if !ok || n.EventType != domain.EventExecutionFailed || n.ExecutionID != want || n.Params["executionId"] != want {
			t.Errorf("notice %+v, want an execution.failed notice of one of the tasks, naming its failed execution", n)
		}
		delete(failed, n.TaskID)
	}
	if len(failed) != 0 {
		t.Errorf("no notice for the tasks %v", failed)
	}
}

// Two script tasks that notify on execution.failed have their programs exit with code 1 while no desktop app runs and
// nothing reads the event stream. The daemon holds both notices as unread, one per task, each naming its execution, as
// it does for any task.
func TestScriptFailuresWithNoDesktopAreHeldUnread(t *testing.T) {
	e := newEnv(t)
	failed := map[string]string{} // task → its failed execution
	for _, id := range []string{"first", "second"} {
		e.createScript(id, "  script:\n    command: [/bin/sh, -c, \"exit 1\"]\n"+
			"  notifications:\n    native:\n      events: [execution.failed]\n")
		failed[id] = e.runScript(id, domain.StatusFailed).ID // runScript waits until the execution has returned
	}

	unread := e.app.Notifications(true)
	if len(unread) != 2 {
		t.Fatalf("Notifications(true) = %+v, want two, one per failed script task", unread)
	}
	for _, n := range unread {
		want, ok := failed[n.TaskID]
		if !ok || n.EventType != domain.EventExecutionFailed || n.ExecutionID != want || n.Params["executionId"] != want {
			t.Errorf("notice %+v, want an execution.failed notice of one of the tasks, naming its failed execution", n)
		}
		delete(failed, n.TaskID)
	}
	if len(failed) != 0 {
		t.Errorf("no notice for the tasks %v", failed)
	}
}

// harmflow-app#524: the global level applies on top of the events a task chooses. At failures_and_attention a failure
// still notifies while a success does not, so the level filters rather than silences; at all both notify, and at none
// neither does.
func TestNotificationLevelFiltersTheTasksEvents(t *testing.T) {
	for _, c := range []struct {
		level             string
		completed, failed bool // whether the completed and the failed execution notify
	}{
		{"all", true, true},
		{"failures_and_attention", false, true},
		{"none", false, false},
	} {
		t.Run(c.level, func(t *testing.T) {
			e := newEnv(t)
			// The task chooses both events itself, not through the default list.
			e.create("chosen", "  notifications:\n    native:\n      events: [execution.completed, execution.failed]\n")
			if _, err := e.app.UpdateSettings(SettingsPatch{NotificationLevel: &c.level}); err != nil {
				t.Fatalf("UpdateSettings(%s): %v", c.level, err)
			}
			completed, _ := e.app.RunTask("chosen")
			e.wait(completed.ExecutionID, domain.StatusCompleted)
			e.idle("chosen") // the notice is decided once the execution has returned
			e.claude.setScript(func(ports.RunRequest) string { return "echo 'END error'" })
			failed, _ := e.app.RunTask("chosen")
			e.wait(failed.ExecutionID, domain.StatusFailed)
			e.idle("chosen")

			var want []string
			if c.completed {
				want = append(want, domain.EventExecutionCompleted+" "+completed.ExecutionID)
			}
			if c.failed {
				want = append(want, domain.EventExecutionFailed+" "+failed.ExecutionID)
			}
			var got []string
			notices := e.app.Notifications(false)
			for i := len(notices) - 1; i >= 0; i-- { // the list is newest first
				got = append(got, notices[i].EventType+" "+notices[i].ExecutionID)
			}
			if !slices.Equal(got, want) {
				t.Errorf("Notifications() at %s = %v, want %v", c.level, got, want)
			}
		})
	}
}

// Whether a running execution notifies is decided by the definition it started with, its task's name included; an
// edit to the task's notifications applies from the next execution.
func TestNoticesFollowTheStartingDefinition(t *testing.T) {
	e := newEnv(t)
	gates := t.TempDir()
	e.claude.setScript(func(req ports.RunRequest) string {
		return fmt.Sprintf("while [ ! -e %s ]; do sleep 0.05; done; echo 'END ok'", filepath.Join(gates, req.TaskID))
	})
	events := func(list string) string { return "  notifications:\n    native:\n      events: [" + list + "]\n" }
	for _, c := range []struct {
		id, before, after string
		first, next       int // the execution.completed notices of the running execution and of the next one
	}{
		{"removed", "execution.completed", "execution.failed", 1, 0},
		{"added", "execution.failed", "execution.completed", 0, 1},
	} {
		t.Run(c.id, func(t *testing.T) {
			e := e.in(t)

			e.create(c.id, events(c.before))
			first, _ := e.app.RunTask(c.id)
			e.wait(first.ExecutionID, domain.StatusRunning)
			view, _ := e.app.GetTask(c.id)
			edited := strings.Replace(taskYAML(c.id, events(c.after)), "name: Task "+c.id, "name: Renamed "+c.id, 1)
			if _, err := e.app.UpdateTask(t.Context(), c.id, TaskInput{YAML: edited, BaseRevision: view.Revision}); err != nil {
				t.Fatal(err)
			}
			if view, _ := e.app.GetTask(c.id); view.Name != "Renamed "+c.id {
				t.Fatalf("GetTask(%s) = %+v, want the edit saved", c.id, view)
			}
			if err := os.WriteFile(filepath.Join(gates, c.id), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			e.wait(first.ExecutionID, domain.StatusCompleted)
			e.idle(c.id) // the notice is decided once the execution has returned
			got := e.completedNotices(first.ExecutionID)
			if len(got) != c.first {
				t.Errorf("completedNotices(running execution) = %d, want %d", len(got), c.first)
			}
			for _, n := range got {
				if n.Params["taskName"] != "Task "+c.id || n.Body != "Task "+c.id+" completed." {
					t.Errorf("notice = %+v, want it to name the task as it started, Task %s", n, c.id)
				}
			}

			next, _ := e.app.RunTask(c.id)
			e.wait(next.ExecutionID, domain.StatusCompleted)
			e.idle(c.id)
			got = e.completedNotices(next.ExecutionID)
			if len(got) != c.next {
				t.Errorf("completedNotices(next execution) = %d, want %d", len(got), c.next)
			}
			for _, n := range got {
				if n.Params["taskName"] != "Renamed "+c.id {
					t.Errorf("notice = %+v, want it to name the task as renamed, Renamed %s", n, c.id)
				}
			}
		})
	}
}

// A task's own notification choices decide its notices, with the global level letting every event through: the event
// it chose notifies and the one it did not choose does not, and its switch turned off silences it, whatever events it
// lists. Each case runs one execution that completes and one that fails, on a task of its own.
func TestTaskNotificationChoicesDecideItsNotices(t *testing.T) {
	e := newEnv(t)
	level := "all"
	if _, err := e.app.UpdateSettings(SettingsPatch{NotificationLevel: &level}); err != nil {
		t.Fatalf("UpdateSettings(notificationLevel %q): %v", level, err)
	}
	for _, c := range []struct {
		id, native string
		notified   bool // whether the failed execution notifies; the completed one never does
	}{
		{"failure-only", "      events: [execution.failed]\n", true},
		{"switched-off", "      enabled: false\n      events: [execution.completed, execution.failed]\n", false},
	} {
		t.Run(c.id, func(t *testing.T) {
			e := e.in(t)
			e.create(c.id, "  notifications:\n    native:\n"+c.native)

			e.claude.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
			r, _ := e.app.RunTask(c.id)
			completed := e.wait(r.ExecutionID, domain.StatusCompleted)
			e.idle(c.id) // the notice is decided once the execution has returned
			e.claude.setScript(func(ports.RunRequest) string { return "echo 'END error'" })
			r, _ = e.app.RunTask(c.id)
			failed := e.wait(r.ExecutionID, domain.StatusFailed)
			e.idle(c.id)

			var got []Notification
			for _, n := range e.app.Notifications(false) {
				if n.TaskID == c.id {
					got = append(got, n)
				}
			}
			if !c.notified {
				if len(got) != 0 {
					t.Errorf("Notifications(task %s) = %+v, want none", c.id, got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("Notifications(task %s) = %+v, want one, for the failed execution %s", c.id, got, failed.ID)
			}
			if got[0].ExecutionID != failed.ID || got[0].EventType != domain.EventExecutionFailed {
				t.Errorf("notice = %s for %s, want %s for the failed execution %s (the completed one is %s)",
					got[0].EventType, got[0].ExecutionID, domain.EventExecutionFailed, failed.ID, completed.ID)
			}
		})
	}
}

// harmflow-app#905: a cancellation, a draft pull request created, one updated, and failed tests each give the notice a
// task chose, once, for the execution they belong to, with the global level letting every event through; a task that
// chose none of them gets none. Each task lists its one event itself, never through the default list, which holds
// pull_request.created, and runs the same two executions: one cancelled while it runs, and one whose report holds a
// draft opened, a draft updated, and a work item whose tests failed.
func TestTaskChoicesDecideTheNoticesOfACancellationADraftAndFailedTests(t *testing.T) {
	e := newEnv(t)
	level := "all"
	if _, err := e.app.UpdateSettings(SettingsPatch{NotificationLevel: &level}); err != nil {
		t.Fatalf("UpdateSettings(notificationLevel %q): %v", level, err)
	}
	const createdURL, updatedURL = "https://github.com/o/r/pull/9", "https://github.com/o/r/pull/10"
	report := `{"outcome":"completed","summary":"worked three items","workItems":[` +
		`{"key":"o/r#7","outcome":"completed","pullRequest":{"url":"` + createdURL + `","number":9,"created":true}},` +
		`{"key":"o/r#8","outcome":"completed","pullRequest":{"url":"` + updatedURL + `","number":10,"created":false}},` +
		`{"key":"o/r#11","outcome":"completed","tests":{"status":"failed"}}]}`
	four := []string{domain.EventExecutionCancelled, domain.EventPullRequestCreated, domain.EventPullRequestUpdated,
		domain.EventTestFailed}
	for _, c := range []struct {
		id, event            string // the one event the task chooses
		title, url, severity string // what its notice holds, where the case checks it
	}{
		{id: "cancelled", event: domain.EventExecutionCancelled, title: "Execution cancelled"},
		{id: "pr-created", event: domain.EventPullRequestCreated, url: createdURL},
		{id: "pr-updated", event: domain.EventPullRequestUpdated, url: updatedURL},
		{id: "tests-failed", event: domain.EventTestFailed, severity: "warning"},
		{id: "not-chosen", event: domain.EventExecutionCompleted},
	} {
		t.Run(c.id, func(t *testing.T) {
			e := e.in(t)
			e.create(c.id, "  notifications:\n    native:\n      events: ["+c.event+"]\n")

			e.claude.setScript(func(ports.RunRequest) string { return slow })
			r, _ := e.app.RunTask(c.id)
			e.wait(r.ExecutionID, domain.StatusRunning)
			e.prepared(e.claude)
			if err := e.app.CancelExecution(r.ExecutionID); err != nil {
				t.Fatalf("CancelExecution(%s): %v", r.ExecutionID, err)
			}
			cancelled := e.wait(r.ExecutionID, domain.StatusCancelled)
			e.idle(c.id) // the notice is decided once the execution has returned
			e.claude.setScript(func(req ports.RunRequest) string {
				return fmt.Sprintf(`printf '%%s' '%s' > %s/report.json; echo 'END ok'`, report, req.ExecutionDir)
			})
			r, _ = e.app.RunTask(c.id)
			reported := e.wait(r.ExecutionID, domain.StatusCompleted)
			e.idle(c.id)

			var got []Notification
			for _, n := range e.app.Notifications(false) {
				if n.TaskID == c.id && slices.Contains(four, n.EventType) {
					got = append(got, n)
				}
			}
			if !slices.Contains(four, c.event) {
				if len(got) != 0 {
					t.Errorf("Notifications(task %s) = %+v, want none of %v", c.id, got, four)
				}
				return
			}
			if len(got) != 1 || got[0].EventType != c.event {
				t.Fatalf("Notifications(task %s) = %+v, want one %s notice", c.id, got, c.event)
			}
			n, want := got[0], reported.ID
			if c.event == domain.EventExecutionCancelled {
				want = cancelled.ID
			}
			if n.ExecutionID != want {
				t.Errorf("%s notice executionId = %s, want %s (cancelled %s, reported %s)",
					c.event, n.ExecutionID, want, cancelled.ID, reported.ID)
			}
			if c.title != "" && n.Title != c.title {
				t.Errorf("%s notice title = %q, want %q", c.event, n.Title, c.title)
			}
			if c.url != "" && n.Params["url"] != c.url {
				t.Errorf("%s notice url = %q, want %q", c.event, n.Params["url"], c.url)
			}
			if c.severity != "" && n.Severity != c.severity {
				t.Errorf("%s notice severity = %q, want %q", c.event, n.Severity, c.severity)
			}
		})
	}
}

// completedNotices returns the execution.completed notices of one execution.
func (e *env) completedNotices(executionID string) []Notification {
	var out []Notification
	for _, n := range e.app.Notifications(false) {
		if n.EventType == domain.EventExecutionCompleted && n.ExecutionID == executionID {
			out = append(out, n)
		}
	}
	return out
}

// A script task's own choice of notifiable events applies: one that notifies on completion gets a notice when its
// program exits with code 0, and one that does not notify on failure gets none when its program fails.
func TestScriptNoticesFollowTheTasksEvents(t *testing.T) {
	e := newEnv(t)
	completedOnly := "  notifications:\n    native:\n      events: [execution.completed]\n"
	e.createScript("succeeds", "  script:\n    command: [/bin/echo, hi]\n"+completedOnly)
	e.createScript("fails", "  script:\n    command: [/bin/sh, -c, \"exit 1\"]\n"+completedOnly)
	ok := e.runScript("succeeds", domain.StatusCompleted)
	failed := e.runScript("fails", domain.StatusFailed)
	if got := e.completedNotices(ok.ID); len(got) != 1 {
		t.Errorf("completedNotices(%s) = %+v, want one", ok.ID, got)
	}
	for _, n := range e.app.Notifications(false) {
		if n.ExecutionID == failed.ID {
			t.Errorf("a notice for the failed program, whose task does not notify on failure: %+v", n)
		}
	}
}

// Past the cap the oldest read notices go first, and an unread notice is never dropped.
func TestNotificationCapKeepsUnread(t *testing.T) {
	e := newEnv(t)
	e.create("noisy", "")
	hold := func(read func(i int) bool) { // maxNotifications notices, newest first
		e.app.mu.Lock()
		e.app.notifications = nil
		for i := 0; i < maxNotifications; i++ {
			e.app.notifications = append(e.app.notifications, Notification{ID: fmt.Sprintf("old-%d", i), Read: read(i)})
		}
		e.app.mu.Unlock()
	}
	completed := domain.Event{Type: domain.EventExecutionCompleted, TaskID: "noisy"}

	hold(func(int) bool { return false })
	e.app.notifyFor(completed, nil)
	if n := e.app.Notifications(true); len(n) != maxNotifications+1 {
		t.Errorf("%d unread notices kept, want %d", len(n), maxNotifications+1)
	}
	// Once they are read, the next notice trims the list back to the cap, oldest first.
	e.app.MarkNotificationsRead(nil)
	e.app.notifyFor(completed, nil)
	all := e.app.Notifications(false)
	if len(all) != maxNotifications {
		t.Fatalf("%d read notices kept, want %d", len(all), maxNotifications)
	}
	if oldest := all[len(all)-1].ID; oldest != fmt.Sprintf("old-%d", maxNotifications-3) {
		t.Errorf("oldest notice kept is %s, want the two oldest dropped", oldest)
	}

	// Only the two notices before the oldest are read: the older of them is dropped, not the oldest unread one.
	hold(func(i int) bool { return i == maxNotifications-2 || i == maxNotifications-3 })
	e.app.notifyFor(completed, nil)
	kept := map[string]bool{}
	for _, n := range e.app.Notifications(false) {
		kept[n.ID] = true
	}
	var dropped []string
	for i := 0; i < maxNotifications; i++ {
		if id := fmt.Sprintf("old-%d", i); !kept[id] {
			dropped = append(dropped, id)
		}
	}
	if want := fmt.Sprintf("old-%d", maxNotifications-2); len(kept) != maxNotifications || len(dropped) != 1 ||
		dropped[0] != want {
		t.Errorf("dropped %v of %d notices, want only %s", dropped, maxNotifications+1, want)
	}
}

// A notice sends the params its text reads. A message the daemon wrote is nested with its key, so the desktop
// translates it in place; the agent's words are quoted as they are.
func TestNoticeSendsTheParamsItsTextReads(t *testing.T) {
	e := newEnv(t)
	e.create("loud", "  notifications:\n    native:\n      events: [execution.started, execution.completed, "+
		"execution.failed, execution.needs_attention, harness.unavailable]\n")
	r, _ := e.app.RunTask("loud")
	e.wait(r.ExecutionID, domain.StatusCompleted)
	if p := e.noticeParams(domain.EventExecutionStarted); p["harness"] != domain.HarnessClaudeCode {
		t.Errorf("started: %v", p)
	}
	if p := e.noticeParams(domain.EventExecutionCompleted); p["summary"] != "done" {
		t.Errorf("completed: %v", p)
	}

	e.claude.setScript(func(req ports.RunRequest) string {
		return fmt.Sprintf(`printf '{"outcome":"needs_attention","summary":"approve the plan"}' > %s/report.json; `+
			`echo 'END ok'`, req.ExecutionDir)
	})
	r, _ = e.app.RunTask("loud")
	e.wait(r.ExecutionID, domain.StatusNeedsAttention)
	if p := e.noticeParams(domain.EventExecutionNeedsAttention); p["reason"] != "approve the plan" || p["reasonKey"] != "" {
		t.Errorf("needs attention: %v", p)
	}

	// With no harness ready, the notices quote the daemon's texts, which quote the harness's diagnostic.
	e.claude.mu.Lock()
	e.claude.unavailable = true
	e.claude.mu.Unlock()
	r, _ = e.app.RunTask("loud")
	e.wait(r.ExecutionID, domain.StatusFailed)
	if p := e.noticeParams(domain.EventHarnessUnavailable); p["reasonKey"] != "harness_unavailable" ||
		p["reason.harness"] != domain.HarnessClaudeCode || p["reason.detailKey"] != "not_signed_in" {
		t.Errorf("harness unavailable: %v", p)
	}
	p := e.noticeParams(domain.EventExecutionFailed)
	if p["errorKey"] != "no_alternative_harness_detail" || p["error.detailKey"] != "harness_unavailable" ||
		p["error.detail.detail.command"] != "login" || !strings.HasPrefix(p["error"], "claude-code cannot continue") {
		t.Errorf("failed: %v", p)
	}
	if _, ok := p["detail"]; ok {
		t.Errorf("failed: a detail no text reads: %v", p)
	}
}

// noticeParams waits for the newest notice of an event type and returns its params.
func (e *env) noticeParams(eventType string) map[string]string {
	e.t.Helper()
	var params map[string]string
	if !e.poll(5*time.Second, func() bool {
		for _, n := range e.app.Notifications(false) {
			if n.EventType == eventType {
				params = n.Params
				return true
			}
		}
		return false
	}) {
		e.t.Fatalf("no %s notice", eventType)
	}
	return params
}

// A restriction the harness reports as not enforced is named by a warning on the task when it is saved; the task still
// runs, and its execution holds the same warning and a policy.unenforced event naming it. The warnings are matched by
// the restriction they name, so another one, such as the extra-usage warning, counts neither for nor against it.
func TestUnenforcedRestrictionIsWarnedOnTheTaskAndTheExecution(t *testing.T) {
	const key = "restriction_claude_allow_rules"
	text := domain.T(key, "Claude Code adds the allow rules of its {{where}} to the task's tool list",
		"where", "user settings", "sources", "user")
	e := newEnv(t, func(e *env) {
		e.claude.restrictions = []ports.Restriction{
			{Name: "read_only", Enforced: true, Text: domain.Text{Message: "enforced"}},
			{Name: "tool_allowlist", Enforced: false, Text: text},
		}
	})
	e.create("policy", "")
	v, err := e.app.GetTask("policy")
	if err != nil {
		t.Fatal(err)
	}
	if w := warningKeyed(v.Warnings, key); w == nil || w.Code != domain.WarningPolicyUnenforced {
		t.Errorf("GetTask(policy) warnings = %+v, want a %s warning keyed %s", v.Warnings, domain.WarningPolicyUnenforced, key)
	}
	for _, w := range v.Warnings {
		if w.Message == "enforced" {
			t.Errorf("GetTask(policy) warnings = %+v, want none for the enforced restriction", v.Warnings)
		}
	}

	r, _ := e.app.RunTask("policy")
	x := e.wait(r.ExecutionID, domain.StatusCompleted)
	var got []domain.Warning
	for _, w := range x.Warnings {
		if w.Code == domain.WarningPolicyUnenforced && (w.Subject == "tool_allowlist" || w.Subject == "read_only") {
			got = append(got, w)
		}
	}
	if len(got) != 1 || got[0].Subject != "tool_allowlist" || got[0].Key != key || got[0].Params["where"] != "user settings" {
		t.Errorf("execution warnings = %+v, want one %s warning on tool_allowlist keyed %s", x.Warnings,
			domain.WarningPolicyUnenforced, key)
	}
	if keys := e.eventKeys(x.ID, domain.EventExecutionCompleted); keys[domain.EventPolicyUnenforced] != key {
		t.Errorf("events %v, want %s keyed %s", keys, domain.EventPolicyUnenforced, key)
	}
}

// harmflow-app#1163: what a harness enforces depends on whether its sandbox runs, so turning the experimental setting
// on or off reads every task's warnings again, a task the daemon saved included, and announces each one that changed:
// the warning that the shell is not confined goes once the sandbox is on, and comes back once it is off.
func TestSandboxSettingReadsTheTasksWarningsAgain(t *testing.T) {
	const key = "restriction_claude_shell_workspace"
	e := newEnv(t, func(e *env) {
		e.claude.restrictionsFor = func(req ports.RunRequest) []ports.Restriction {
			if req.Sandbox {
				return []ports.Restriction{{Name: "restrictToWorkspace", Enforced: true, Text: domain.Text{Message: "confined"}}}
			}
			return []ports.Restriction{{Name: "restrictToWorkspace", Enforced: false,
				Text: domain.T(key, "Claude Code does not confine shell commands to the workspace")}}
		}
	})
	e.create("confined", "")
	warned := func() bool {
		v, err := e.app.GetTask("confined")
		if err != nil {
			t.Fatal(err)
		}
		return warningKeyed(v.Warnings, key) != nil
	}
	if !warned() {
		t.Fatalf("GetTask(confined) has no %s warning with the sandbox off, its default", key)
	}
	for _, on := range []bool{true, false} {
		if _, err := e.app.UpdateSettings(SettingsPatch{HarnessSandbox: &on}); err != nil {
			t.Fatalf("UpdateSettings(harnessSandbox: %v): %v", on, err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for warned() == on && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if got := warned(); got == on {
			t.Errorf("GetTask(confined) warned %v with the sandbox %v, want %v", got, on, !on)
		}
	}
}

// warningKeyed is the first warning whose message has the key, or nil when none has.
func warningKeyed(ws []domain.Warning, key string) *domain.Warning {
	for i := range ws {
		if ws[i].Key == key {
			return &ws[i]
		}
	}
	return nil
}

// Cancelling the context Start received ends the scheduler, watcher, and maintenance loops, as Stop does.
func TestCancellingStartContextEndsTheLoops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	e := newEnv(t, func(e *env) { e.startCtx = ctx })
	cancel()
	ended := make(chan struct{})
	go func() {
		e.app.wg.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the loops still run 5s after Start's context was cancelled")
	}
}

// Stop ends the harness detection Start launched and returns only once it has ended, so the event log holds no harness
// check after daemon.stopping.
func TestStopEndsAndWaitsForHarnessDetection(t *testing.T) {
	var mu sync.Mutex
	var types []string
	e := newEnv(t, func(e *env) {
		e.codex.hold(t)
		e.codex.cutLag = 300 * time.Millisecond
		e.events.setHook(func(ev domain.Event) {
			mu.Lock()
			types = append(types, ev.Type)
			mu.Unlock()
		})
	})
	if !e.poll(5*time.Second, e.codex.holding) {
		t.Fatal("the detection Start launched never reached Detect")
	}
	e.app.Stop(domain.Text{Message: "test stop"})
	if e.codex.holding() {
		t.Fatal("Stop returned while a detection it launched was still running")
	}
	mu.Lock()
	defer mu.Unlock()
	stopping := slices.Index(types, domain.EventDaemonStopping)
	if stopping < 0 {
		t.Fatalf("events = %v, want %s among them", types, domain.EventDaemonStopping)
	}
	if after := slices.Index(types[stopping:], domain.EventHarnessChecked); after >= 0 {
		t.Errorf("events = %v, want no %s after %s", types, domain.EventHarnessChecked, domain.EventDaemonStopping)
	}
}

// runSlow starts an execution of the task on a script that runs for 30 s, and returns its ID once the harness runs it.
func (e *env) runSlow(task string) string {
	e.t.Helper()
	e.create(task, "")
	e.claude.setScript(func(ports.RunRequest) string { return slow })
	r, err := e.app.RunTask(task)
	if err != nil {
		e.t.Fatalf("RunTask(%q): %v", task, err)
	}
	e.wait(r.ExecutionID, domain.StatusRunning)
	e.prepared(e.claude)
	return r.ExecutionID
}

// shutdownRequested reports whether ShutdownRequested is closed, which asks main to stop the daemon.
func (e *env) shutdownRequested() bool {
	select {
	case <-e.app.ShutdownRequested:
		return true
	default:
		return false
	}
}

// cancelMarked reports whether the task's running execution is marked for cancellation; a task with none fails the
// test.
func (e *env) cancelMarked(task string) bool {
	e.t.Helper()
	e.app.mu.Lock()
	h := e.app.running[task]
	marked := h != nil && e.app.cancelRequestedLocked(h)
	e.app.mu.Unlock()
	if h == nil {
		e.t.Fatalf("task %s has no running execution", task)
	}
	return marked
}

// harmflow-app#628: with an execution active, a stop without force is refused with the count of active executions, and
// changes nothing: the daemon is not asked to stop, still accepts work, and leaves the running harness alone.
func TestUnforcedStopIsRefusedWhileAnExecutionIsActive(t *testing.T) {
	e := newEnv(t)
	id := e.runSlow("busy")

	err := e.app.RequestShutdown(false)
	var ae *Error
	if !errors.As(err, &ae) {
		t.Fatalf("RequestShutdown(false) = %v, want an *Error", err)
	}
	if ae.Code != CodeExecutionsRunning || ae.Key != "executions_running" || ae.Params["count"] != "1" {
		t.Errorf("RequestShutdown(false) = code %q, key %q, params %v; want %q, %q, count 1", ae.Code, ae.Key, ae.Params,
			CodeExecutionsRunning, "executions_running")
	}
	if e.shutdownRequested() {
		t.Error("ShutdownRequested is closed after a refused stop, want it open")
	}
	if !e.app.AcceptingFirings() {
		t.Error("AcceptingFirings() = false after a refused stop, want true")
	}
	if e.cancelMarked("busy") {
		t.Error("the running execution is marked for cancellation after a refused stop")
	}
	if x, _ := e.app.GetExecution(id); x.Status != domain.StatusRunning {
		t.Errorf("execution %s is %s after a refused stop, want %s", id, x.Status, domain.StatusRunning)
	}
}

// harmflow-app#628: with an execution active, a forced stop is accepted: it marks the running harness for cancellation,
// stops accepting work, and asks the daemon to stop. A second stop returns as the first did.
func TestForcedStopIsAcceptedWhileAnExecutionIsActive(t *testing.T) {
	e := newEnv(t)
	e.runSlow("busy")

	if err := e.app.RequestShutdown(true); err != nil {
		t.Fatalf("RequestShutdown(true) = %v, want nil", err)
	}
	if !e.shutdownRequested() {
		t.Error("ShutdownRequested is open after a forced stop, want it closed")
	}
	if e.app.AcceptingFirings() {
		t.Error("AcceptingFirings() = true after a forced stop, want false")
	}
	if !e.cancelMarked("busy") {
		t.Error("the running execution is not marked for cancellation after a forced stop")
	}
	if err := e.app.RequestShutdown(true); err != nil {
		t.Errorf("a second RequestShutdown(true) = %v, want nil", err)
	}
}

// harmflow-app#628: with no execution active, a stop needs no force. A second stop, as a second click sends, returns
// as the first did.
func TestUnforcedStopIsAcceptedWithNothingActive(t *testing.T) {
	e := newEnv(t)
	if err := e.app.RequestShutdown(false); err != nil {
		t.Fatalf("RequestShutdown(false) = %v, want nil", err)
	}
	if !e.shutdownRequested() {
		t.Error("ShutdownRequested is open after a stop with nothing active, want it closed")
	}
	if e.app.AcceptingFirings() {
		t.Error("AcceptingFirings() = true after a stop with nothing active, want false")
	}
	if err := e.app.RequestShutdown(false); err != nil {
		t.Errorf("a second RequestShutdown(false) = %v, want nil", err)
	}
}

// harmflow-app#995: a forced stop is asked for at once while another holder keeps the App's lock, and once the lock is
// free the daemon accepts no work and counts the running execution as cancelled.
func TestForcedStopIsAskedWhileTheLockIsHeld(t *testing.T) {
	e := newEnv(t)
	e.runSlow("busy")

	e.app.mu.Lock()
	returned := make(chan error, 1)
	go func() { returned <- e.app.RequestShutdown(true) }()
	select {
	case err := <-returned:
		if err != nil {
			t.Errorf("RequestShutdown(true) = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		e.app.mu.Unlock()
		t.Fatal("RequestShutdown(true) still waits 5 s after another holder took the App's lock, want it returned")
	}
	asked := e.shutdownRequested()
	e.app.mu.Unlock()
	if !asked {
		t.Error("ShutdownRequested is open after a forced stop made while the lock was held, want it closed")
	}
	if e.app.AcceptingFirings() {
		t.Error("AcceptingFirings() = true after a forced stop, want false")
	}
	if !e.cancelMarked("busy") {
		t.Error(`cancelMarked("busy") = false after RequestShutdown(true), want true`)
	}
}

// harmflow-app#995: a forced stop cancels the running execution before it waits for the harness detection, so a
// detection that ignores its context holds up neither the cancel nor the execution's end.
func TestStopCancelsExecutionsBeforeWaitingForADetection(t *testing.T) {
	var release func()
	e := newEnv(t, func(e *env) {
		release = e.codex.hold(t)
		e.codex.ignoresCancel = true
		e.stopDetectionWait = 20 * time.Second // longer than the execution takes to end once cancelled
	})
	if !e.poll(5*time.Second, e.codex.holding) {
		t.Fatal("the detection Start launched never reached Detect")
	}
	id := e.runSlow("busy")

	if err := e.app.RequestShutdown(true); err != nil {
		t.Fatalf("RequestShutdown(true) = %v, want nil", err)
	}
	stopped := make(chan struct{})
	go func() {
		e.app.Stop(stopRequested())
		close(stopped)
	}()
	e.wait(id, domain.StatusCancelled)
	if !e.codex.holding() {
		t.Fatal("the detection ended before the execution did, so the test proves nothing")
	}
	select {
	case <-stopped:
		t.Error("Stop returned while the detection still runs within its wait, want it waiting")
	default:
	}
	release()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop still runs 10 s after the detection ended")
	}
}

// harmflow-app#995: Stop waits for the harness detection only up to its wait, then announces the stop and goes on,
// while a detection that ignores its context still runs; that detection records no harness check once it ends.
func TestStopGoesOnWithoutADetectionThatOutlivesItsWait(t *testing.T) {
	var release func()
	e := newEnv(t, func(e *env) {
		release = e.codex.hold(t)
		e.codex.ignoresCancel = true
		e.stopDetectionWait = 200 * time.Millisecond
	})
	if !e.poll(5*time.Second, e.codex.holding) {
		t.Fatal("the detection Start launched never reached Detect")
	}

	began := time.Now()
	e.app.Stop(domain.Text{Message: "test stop"})
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("Stop took %s while a detection ignored its context, want about its 200 ms wait", took)
	}
	if !e.codex.holding() {
		t.Fatal("the detection ended before Stop returned, so the test proves nothing")
	}
	if got := e.published(domain.EventDaemonStopping); len(got) != 1 {
		t.Errorf("daemon.stopping events: %d, want 1", len(got))
	}
	release()
	if !waitAtMost(&e.app.detection, 10*time.Second) {
		t.Fatal("the detection still runs 10 s after its gate opened")
	}
	if got := e.published(domain.EventHarnessChecked); slices.ContainsFunc(got, func(ev domain.Event) bool {
		return ev.Harness == domain.HarnessCodex
	}) {
		t.Errorf("harness.checked events for codex: %+v, want none from a detection that ended after the stop", got)
	}
}

// harmflow-app#995: Stop waits for the cancelled executions together, under one deadline: with several executions
// whose harness ignores SIGTERM for its whole grace period, it returns once that deadline passes, not once each one's
// wait has, and the executions still end over their grace period afterwards.
func TestStopWaitsForExecutionsUnderOneDeadline(t *testing.T) {
	e := newEnv(t, func(e *env) { e.stopExecutionsWait = 500 * time.Millisecond })
	e.claude.setScript(func(ports.RunRequest) string { return "trap '' TERM; echo working; exec sleep 600" })
	tasks := []string{"first", "second", "third"}
	var ids []string
	for _, task := range tasks {
		e.create(task, "  execution:\n    cancelGraceSeconds: 5\n")
		r, err := e.app.RunTask(task)
		if err != nil {
			t.Fatalf("RunTask(%q): %v", task, err)
		}
		ids = append(ids, r.ExecutionID)
	}
	for _, id := range ids {
		if !e.poll(10*time.Second, func() bool {
			events, _, _ := e.app.ExecutionEvents(id, 0, 0)
			return slices.ContainsFunc(events, func(ev domain.Event) bool {
				return ev.Type == domain.EventHarnessMessage && ev.Message == "working"
			})
		}) {
			t.Fatalf("the harness of execution %s printed nothing", id)
		}
	}

	began := time.Now()
	e.app.Stop(domain.Text{Message: "test stop"})
	if took := time.Since(began); took >= 4*time.Second {
		t.Errorf("Stop took %s with %d executions ignoring SIGTERM for 5 s, want about its 500 ms deadline", took, len(ids))
	}
	if !waitAtMost(&e.app.runs, 30*time.Second) {
		t.Fatal("the executions still run 30 s after the stop, want them ended over their 5 s grace period")
	}
	for _, id := range ids {
		if x, _ := e.app.GetExecution(id); x.Status != domain.StatusInterrupted {
			t.Errorf("execution %s is %s after the stop, want %s", id, x.Status, domain.StatusInterrupted)
		}
	}
}

// harmflow-app#995: an execution that outlives Stop's wait for the executions keeps its notice once it ends, and saves
// it in place: Stop has already waited for the notices' saves, so none is started that it would no longer wait for.
func TestAnExecutionThatOutlivesTheStopSavesItsNoticeInPlace(t *testing.T) {
	e := newEnv(t, func(e *env) { e.stopExecutionsWait = 200 * time.Millisecond })
	e.claude.setScript(func(ports.RunRequest) string { return "trap '' TERM; echo working; exec sleep 600" })
	e.create("late", "  execution:\n    cancelGraceSeconds: 2\n")
	r, err := e.app.RunTask("late")
	if err != nil {
		t.Fatalf("RunTask(%q): %v", "late", err)
	}
	id := r.ExecutionID
	if !e.poll(10*time.Second, func() bool {
		events, _, _ := e.app.ExecutionEvents(id, 0, 0)
		return slices.ContainsFunc(events, func(ev domain.Event) bool {
			return ev.Type == domain.EventHarnessMessage && ev.Message == "working"
		})
	}) {
		t.Fatalf("the harness of execution %s printed nothing", id)
	}

	e.app.Stop(domain.Text{Message: "test stop"})
	if x, _ := e.app.GetExecution(id); x.Status.IsTerminal() {
		t.Fatalf("execution %s is %s once Stop returned, so the test proves nothing", id, x.Status)
	}
	if !waitAtMost(&e.app.runs, 30*time.Second) {
		t.Fatal("the execution still runs 30 s after the stop, want it ended over its 2 s grace period")
	}
	if x, _ := e.app.GetExecution(id); x.Status != domain.StatusInterrupted {
		t.Errorf("execution %s is %s after the stop, want %s", id, x.Status, domain.StatusInterrupted)
	}
	// Saved in place, the notice is in the store by the time the execution has left the executions' wait group.
	var list []Notification
	if _, err := e.app.d.State.Load("notifications", &list); err != nil {
		t.Fatalf(`State.Load("notifications") = %v, want nil`, err)
	}
	if !slices.ContainsFunc(list, func(n Notification) bool {
		return n.ExecutionID == id && n.EventType == domain.EventExecutionFailed
	}) {
		t.Errorf(`State.Load("notifications") = %+v once execution %s ended, want its %s notice`, list, id,
			domain.EventExecutionFailed)
	}
}
