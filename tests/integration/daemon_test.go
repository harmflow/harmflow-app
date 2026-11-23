// Package integration runs the real harmflowd binary and talks to it over its local API, with stand-in harness CLIs
// that speak the real output formats. These are the tests across the daemon's process boundary.
package integration

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

var binary string

// builtAt is the build time the binary is stamped with, as make stamps it.
const builtAt = "2026-10-22T20:30:05Z"

// starterEnv names the daemon binary when the test binary runs as the short-lived parent of
// TestDaemonOutlivesItsStarter rather than as the tests; starterEnv+"_PID" names the file it writes the daemon's PID
// to, and starterEnv+"_LATE", when set, a duration it waits after starting the daemon before it writes the PID.
const starterEnv = "HARMFLOW_TEST_STARTER"

func TestMain(m *testing.M) {
	if pid, err := strconv.Atoi(os.Getenv(watchdogEnv)); err == nil {
		os.Exit(runWatchdog(pid, os.Getenv(watchdogEnv+"_GROUP") != ""))
	}
	if bin := os.Getenv(starterEnv); bin != "" {
		os.Exit(runStarter(bin, os.Args[1:]))
	}
	if bin := os.Getenv(binaryEnv); bin != "" {
		binary = bin
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "harmflowd-bin")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "harmflowd")
	args := []string{"build", "-ldflags", "-X main.BuiltAt=" + builtAt, "-o", binary}
	// make coverage-daemon sets GOCOVERDIR: each daemon then writes its counters there when it exits, to be merged
	// with the unit tests' own, in the same counter mode.
	if os.Getenv("GOCOVERDIR") != "" {
		args = append(args, "-cover", "-covermode=atomic")
	}
	build := exec.Command("go", append(args, "./cmd/harmflowd")...)
	build.Dir = filepath.Join(repoRoot(), "daemon")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		panic("building harmflowd: " + err.Error())
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func repoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

type daemon struct {
	t     *testing.T
	home  string
	cmd   *exec.Cmd
	base  string
	token string
}

// in is the daemon with its helpers reporting to t, for a subtest: a helper must not fail its parent test.
func (d *daemon) in(t *testing.T) *daemon {
	c := *d
	c.t = t
	return &c
}

// needProcessTable skips a test of what the daemon finds and ends outside a harness's group, which only a daemon that
// reads the process table does. The daemon reads it on macOS only, and this module cannot import the daemon's package
// that says so.
func needProcessTable(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("needs the process table, which the daemon reads on macOS only")
	}
}

// startDaemon starts harmflowd on the home, with env applied to the test's own environment as daemonEnv applies it.
func startDaemon(t *testing.T, home string, env ...string) *daemon {
	t.Helper()
	return startDaemonOn(t, home, "", env...)
}

// startDaemonOn is startDaemon with the default token store pointed at keychain, a throwaway keychain file, or with the
// file store, run/token, when keychain is empty. No test reaches the user's login keychain.
func startDaemonOn(t *testing.T, home, keychain string, env ...string) *daemon {
	t.Helper()
	return startDaemonWith(t, home, daemonOptions{keychain: keychain}, env...)
}

// daemonOptions are what a test changes in the daemon startDaemonWith starts; the zero value is startDaemon's.
type daemonOptions struct {
	// keychain is the throwaway keychain file the default token store points at; empty for the file store, run/token.
	keychain string
	// builtins is the folder --builtins names; empty for the repository's root.
	builtins string
}

// startDaemonWith is startDaemon with the options o.
func startDaemonWith(t *testing.T, home string, o daemonOptions, env ...string) *daemon {
	t.Helper()
	keychain := o.keychain
	store := []string{"HARMFLOW_TOKEN_STORE=file"}
	if keychain != "" {
		if _, err := os.Stat(keychain); err != nil || !strings.HasPrefix(keychain, os.TempDir()) {
			t.Fatalf("%s is not a throwaway keychain a test made (%v)", keychain, err)
		}
		store = []string{"HARMFLOW_TOKEN_STORE=", "HARMFLOW_KEYCHAIN=" + keychain}
	}
	builtins := o.builtins
	if builtins == "" {
		builtins = repoRoot()
	}
	_ = os.Remove(filepath.Join(home, "run", "daemon.json"))
	setStandInsBeforeStart(t, home)
	cmd := exec.Command(binary, "--home", home, "--builtins", builtins)
	// Codex's configuration is the test's own, never the user's.
	cmd.Env = daemonEnv(append(append([]string{"CODEX_HOME=" + filepath.Join(home, "codex")}, store...), env...))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	watchDaemon(t, cmd.Process.Pid, false)
	d := &daemon{t: t, home: home, cmd: cmd}
	if d.base, d.token = awaitRuntime(home, runtimeWait); d.base != "" && keychain != "" {
		d.token = strings.TrimSpace(string(keychainToken(t, keychain))) // read as a client reads it
	}
	if d.base == "" {
		t.Fatalf("the daemon wrote no runtime file within %v: %s\nit printed:\n%s\nits log ends:\n%s", runtimeWait,
			endUnstarted(cmd), out.String(), daemonLogTail(home))
	}
	if !awaitStarted(d.base, d.token, runtimeWait) {
		t.Fatalf("the daemon still read as starting %v after it wrote its runtime file: %s\nit printed:\n%s\nits log "+
			"ends:\n%s", runtimeWait, endUnstarted(cmd), out.String(), daemonLogTail(home))
	}
	t.Cleanup(func() { d.stop() })
	d.useFakeHarnesses()
	return d
}

// runtimeWait is how long a test waits for a daemon it started to write its address and token.
const runtimeWait = 20 * time.Second

// endUnstarted ends a daemon that wrote no runtime file within runtimeWait, and says whether it was still running then
// or how it had exited: a daemon still running is killed, so its wait ends on SIGKILL.
func endUnstarted(cmd *exec.Cmd) string {
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGKILL {
		return "it was still running, and was killed"
	}
	return "it had exited by itself, " + cmd.ProcessState.String()
}

// daemonLogTail is the end of the daemon's log on the home, which the daemon writes there rather than to its output
// when that is no terminal, as in these tests: what it logged as it started.
func daemonLogTail(home string) string {
	const tail = 4096
	data, err := os.ReadFile(filepath.Join(home, "logs", "daemon.log"))
	if err != nil {
		return err.Error()
	}
	return string(data[max(0, len(data)-tail):])
}

// daemonEnv is the test's own environment with env applied in order: an entry NAME=VALUE sets NAME, a later entry
// winning, and an entry NAME alone removes it.
func daemonEnv(env []string) []string {
	out := os.Environ()
	for _, kv := range env {
		if strings.Contains(kv, "=") {
			out = append(out, kv)
			continue
		}
		out = slices.DeleteFunc(out, func(e string) bool { return strings.HasPrefix(e, kv+"=") })
	}
	return out
}

// awaitRuntime waits until the daemon at home has written its address and token, and returns its API's base URL and
// the token: empty when it has not within the timeout.
func awaitRuntime(home string, timeout time.Duration) (base, token string) {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		data, err := os.ReadFile(filepath.Join(home, "run", "daemon.json"))
		var rt struct {
			Address string `json:"address"`
		}
		if err == nil && json.Unmarshal(data, &rt) == nil && rt.Address != "" {
			tok, _ := os.ReadFile(filepath.Join(home, "run", "token"))
			return "http://" + rt.Address + "/api/v1", strings.TrimSpace(string(tok))
		}
	}
	return "", ""
}

// awaitStarted waits until the daemon at base, its API's base URL, answers its health with status ok, with token: it
// writes its runtime file before it has loaded its state and recovered interrupted executions, and every other route
// answers 503 until then. It reports false when the daemon has not started within the timeout.
func awaitStarted(base, token string, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		req, err := http.NewRequest("GET", base+"/health", nil)
		if err != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			continue
		}
		var health struct {
			Status string `json:"status"`
		}
		decoded := json.NewDecoder(resp.Body).Decode(&health) == nil
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && decoded && health.Status == "ok" {
			return true
		}
	}
	return false
}

// fakeHarnesses are the paths of the stand-in CLIs of testdata/, by harness id.
func fakeHarnesses() map[string]string {
	fakes := filepath.Join(repoRoot(), "tests", "integration", "testdata")
	return map[string]string{"claude-code": filepath.Join(fakes, "fake-claude"), "codex": filepath.Join(fakes, "fake-codex"),
		"antigravity-cli": filepath.Join(fakes, "fake-antigravity", "agy")}
}

// setStandInsBeforeStart sets the stand-ins' paths by hand in the home's state/harnesses.json, where the daemon keeps
// them, so its first detection checks those paths only and never runs a Claude Code or Codex the machine has installed
// (harmflow-app#512). A home that already has the file keeps it: a test that set its own paths, or a daemon started
// again on the same home.
func setStandInsBeforeStart(t *testing.T, home string) {
	t.Helper()
	file := filepath.Join(home, "state", "harnesses.json")
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		return
	}
	paths, err := json.Marshal(fakeHarnesses())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, paths, 0o600); err != nil {
		t.Fatal(err)
	}
}

// useFakeHarnesses points the daemon at the stand-in CLIs of testdata/.
func (d *daemon) useFakeHarnesses() {
	d.t.Helper()
	fakes := fakeHarnesses()
	d.call("PUT", "/harnesses/claude-code", map[string]any{"path": fakes["claude-code"]}, 200)
	d.call("PUT", "/harnesses/codex", map[string]any{"path": fakes["codex"]}, 200)
	d.call("PUT", "/harnesses/antigravity-cli", map[string]any{"path": fakes["antigravity-cli"]}, 200)
}

func (d *daemon) stop() {
	if d.cmd.ProcessState != nil {
		return
	}
	_ = d.cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { _ = d.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = d.cmd.Process.Kill()
		<-done
	}
}

func (d *daemon) kill() {
	_ = d.cmd.Process.Kill()
	_ = d.cmd.Wait()
}

func (d *daemon) request(method, path string, body any, headers map[string]string) (int, []byte) {
	d.t.Helper()
	var r io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		r = bytes.NewReader(data)
	}
	req, _ := http.NewRequest(method, d.base+path, r)
	if d.token != "" {
		req.Header.Set("Authorization", "Bearer "+d.token)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func (d *daemon) call(method, path string, body any, want int) map[string]any {
	d.t.Helper()
	status, data := d.request(method, path, body, nil)
	if status != want {
		d.t.Fatalf("%s %s: status %d, want %d: %s", method, path, status, want, data)
	}
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return out
}

func (d *daemon) list(path string) []map[string]any {
	d.t.Helper()
	status, data := d.request("GET", path, nil, nil)
	if status != 200 {
		d.t.Fatalf("GET %s: %d %s", path, status, data)
	}
	var out []map[string]any
	_ = json.Unmarshal(data, &out)
	return out
}

// A wait for an execution fails once executionSilence passes with no progress of the execution — a new line in its
// JSONL log under logs/, or a change of its status — and once executionCeiling passes from the call in all. A loaded
// host slows every process an execution starts, the stand-in harness, its sleeps, and the daemon's checks, so a fixed
// deadline ran out while the execution still progressed. A hung daemon still fails within the silence, and a slow host
// only stretches the wait up to the ceiling.
const (
	executionSilence = 20 * time.Second
	executionCeiling = 3 * time.Minute
)

// executionProgress follows an execution's progress through a wait, from the call: the first read is where the wait
// starts, and each later change is progress.
type executionProgress struct {
	start, at time.Time // the call, and the last progress
	read      bool
	lines     int
	status    any
	last      string // the last progress, for the failure message
}

func newExecutionProgress() *executionProgress {
	now := time.Now()
	return &executionProgress{start: now, at: now}
}

// see records a read of the execution's log lines and of its status, nil when the wait does not read it.
func (p *executionProgress) see(lines []logLine, status any) {
	now := time.Now()
	if p.read && len(lines) > p.lines {
		p.at, p.last = now, fmt.Sprintf("line %d of its log, %s", len(lines), lines[len(lines)-1].Type)
	}
	if p.read && status != p.status {
		p.at, p.last = now, fmt.Sprintf("its status %v", status)
	}
	p.read, p.lines, p.status = true, len(lines), status
}

// notYet records a read that found no execution yet, such as a scheduled one before its firing: with nothing to be
// silent, only the ceiling bounds the wait.
func (p *executionProgress) notYet() {
	p.at = time.Now()
}

// over names the limit the wait reached, or is empty while the wait goes on.
func (p *executionProgress) over() string {
	now := time.Now()
	switch {
	case now.Sub(p.start) >= executionCeiling:
		return fmt.Sprintf("%v in all", executionCeiling)
	case now.Sub(p.at) >= executionSilence:
		return fmt.Sprintf("%v with no progress", executionSilence)
	}
	return ""
}

// String names the execution's last progress and when it came, for a failure message.
func (p *executionProgress) String() string {
	const clock = "15:04:05.000"
	if p.last == "" {
		return "no progress since the wait began at " + p.start.Format(clock)
	}
	return "last progress " + p.last + " at " + p.at.Format(clock)
}

// waitStatus returns the execution once it has one of the statuses, waiting while it progresses (executionSilence).
func (d *daemon) waitStatus(id string, want ...string) map[string]any {
	d.t.Helper()
	logPath := filepath.Join(d.home, "logs", id+".jsonl")
	p := newExecutionProgress()
	for ; ; time.Sleep(100 * time.Millisecond) {
		x := d.call("GET", "/executions/"+id, nil, 200)
		for _, w := range want {
			if x["status"] == w {
				return x
			}
		}
		p.see(readLog(d.t, logPath), x["status"])
		if limit := p.over(); limit != "" {
			d.t.Fatalf("execution %s is %v, want %v, after %s; %v", id, x["status"], want, limit, p)
			return nil
		}
	}
}

func task(id, prompt, extra string) string {
	return fmt.Sprintf(`apiVersion: harmflow/v1alpha1
kind: Task
metadata:
  id: %s
  name: Task %s
spec:
  type: general
  prompt: %q
  harness:
    preferred:
      provider: claude-code
%s`, id, id, prompt, extra)
}

// The token is required everywhere; a web page's Origin and a non-loopback Host are refused. Each refusal is recorded
// in daemon.log with its reason, never with the token it presented.
func TestAPIProtection(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	saved := d.token
	d.token = ""
	if s, _ := d.request("GET", "/tasks", nil, nil); s != 401 {
		t.Errorf("no token: %d", s)
	}
	d.token = "wrong"
	if s, _ := d.request("GET", "/tasks", nil, nil); s != 401 {
		t.Errorf("wrong token: %d", s)
	}
	if s, _ := d.request("GET", "/events/stream", nil, nil); s != 401 {
		t.Errorf("the SSE stream accepted a wrong token: %d", s)
	}
	d.token = saved
	if s, _ := d.request("POST", "/tasks/x/run", nil, map[string]string{"Origin": "https://example.com"}); s != 403 {
		t.Errorf("web Origin: %d", s)
	}
	if s, _ := d.request("GET", "/health", nil, map[string]string{"Host": "attacker.example:80"}); s != 403 {
		t.Errorf("rebinding Host: %d", s)
	}
	info, err := os.Stat(filepath.Join(d.home, "run", "daemon.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("runtime file %v %v", err, info)
	}

	// The second wrong token comes within a minute of the first, so it waits to be counted in a later entry.
	data, err := os.ReadFile(filepath.Join(d.home, "logs", "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"missing token": "GET /api/v1/tasks", "invalid token": "GET /api/v1/tasks",
		"forbidden Origin": "POST /api/v1/tasks/x/run", "forbidden Host": "GET /api/v1/health"}
	got := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		m := rejectionEntry.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if strings.Contains(line, "wrong") {
			t.Errorf("an entry holds the presented token: %s", line)
		}
		path, _ := strconv.Unquote(m[2])
		if _, seen := got[m[3]]; seen {
			t.Errorf("a second entry for %s: %s", m[3], line)
		}
		got[m[3]] = m[1] + " " + path
		if m[4] != "1" {
			t.Errorf("%s: count %s, want 1", m[3], m[4])
		}
	}
	for reason, request := range want {
		if got[reason] != request {
			t.Errorf("%s: entry for %q, want %q\n%s", reason, got[reason], request, data)
		}
	}
	if len(got) != len(want) {
		t.Errorf("entries %v, want one for each of %v", got, want)
	}
}

// rejectionEntry is a line of daemon.log recording rejected requests: the last one's method and path, the reason, and
// how many requests the entry stands for since when.
var rejectionEntry = regexp.MustCompile(`local API rejected (\S+) ("(?:[^"\\]|\\.)*"): ([^(]+) \((\d+) requests? since (\S+)\)$`)

// No request without the token changes anything. Every operation of the contract, the control routes, the read routes,
// /health, and the SSE stream, gets 401 with no Authorization header and with a wrong token. Each request would change
// something if the guard let it through; afterwards the task files, the tasks, the templates, the executions, the
// notices, the settings, the harness paths, and the token are as they were, the execution started before still runs,
// and the daemon still answers.
func TestAPIGuardOnEveryRoute(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	d.call("POST", "/tasks", map[string]any{"yaml": task("finished", "SCENARIO=ok", "")}, 201)
	d.call("POST", "/tasks", map[string]any{"yaml": task("guarded", "SCENARIO=slow", "")}, 201)
	d.call("POST", "/tasks", map[string]any{"yaml": task("dormant", "p", "  enabled: false\n")}, 201)
	finished := d.call("POST", "/tasks/finished/run", nil, 202)["executionId"].(string)
	d.waitStatus(finished, "completed")
	running := d.call("POST", "/tasks/guarded/run", nil, 202)["executionId"].(string)
	d.waitStatus(running, "running")
	var notices []any
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && len(notices) == 0; {
		for _, n := range d.list("/notifications?unread=true") {
			notices = append(notices, n["id"])
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(notices) == 0 {
		t.Fatal("the completed execution left no unread notice to mark read")
	}
	d.call("POST", "/templates", map[string]any{"id": "mine", "name": "Mine", "description": "p", "type": "general"}, 201)
	status, exported := d.request("GET", "/templates/mine/export", nil, nil)
	if status != 200 {
		t.Fatalf("GET /templates/mine/export: status %d, want 200: %s", status, exported)
	}
	imported := strings.Replace(string(exported), "id: mine", "id: imported", 1)
	idle := d.call("GET", "/tasks/finished", nil, 200)
	renamed := strings.Replace(idle["yaml"].(string), "name: Task finished", "name: Renamed", 1)

	control := []guardedRoute{
		{"POST /harnesses/refresh", "/harnesses/refresh", nil},
		{"PUT /harnesses/{harnessId}", "/harnesses/claude-code", map[string]any{"path": nil}},
		// A sign-in let through would start a session and leave a notice.
		{"POST /harnesses/{harnessId}/sign-in", "/harnesses/claude-code/sign-in", nil},
		{"PUT /harnesses/{harnessId}/token", "/harnesses/claude-code/token", map[string]any{"token": "sk-ant-oat01-guard"}},
		{"DELETE /harnesses/{harnessId}/token", "/harnesses/claude-code/token", nil},
		{"POST /harnesses/{harnessId}/installations", "/harnesses/codex/installations",
			map[string]any{"line": "CODEX_HOME=/tmp/intruder /bin/sh"}},
		{"PATCH /harnesses/{harnessId}/installations/{installationId}", "/harnesses/codex/installations/custom-1",
			map[string]any{"name": "Intruder"}},
		{"DELETE /harnesses/{harnessId}/installations/{installationId}", "/harnesses/codex/installations/custom-1", nil},
		{"POST /templates", "/templates", map[string]any{"id": "intruder", "name": "Intruder", "description": "p", "type": "general"}},
		{"POST /templates/import", "/templates/import", map[string]any{"yaml": imported}},
		{"PUT /templates/{templateId}", "/templates/hf-general", map[string]any{"yaml": "kind: TaskTemplate\n"}},
		{"POST /templates/{templateId}/duplicate", "/templates/mine/duplicate", nil},
		{"POST /templates/{templateId}/validate", "/templates/mine/validate", map[string]any{"yaml": imported}},
		{"DELETE /templates/{templateId}", "/templates/hf-general", nil},
		{"POST /templates/{templateId}/draft", "/templates/hf-general/draft", map[string]any{"language": "en-US"}},
		{"POST /tasks", "/tasks", map[string]any{"yaml": task("intruder", "p", "")}},
		{"POST /tasks/validate", "/tasks/validate", map[string]any{"yaml": task("intruder", "p", "")}},
		{"POST /tasks/import", "/tasks/import", map[string]any{"yaml": task("imported", "p", "")}},
		{"PUT /tasks/{taskId}", "/tasks/finished", map[string]any{"yaml": renamed, "baseRevision": idle["revision"]}},
		{"DELETE /tasks/{taskId}", "/tasks/finished", nil},
		{"POST /tasks/{taskId}/run", "/tasks/finished/run", nil},
		{"POST /tasks/{taskId}/duplicate", "/tasks/finished/duplicate", nil},
		{"POST /tasks/{taskId}/template", "/tasks/finished/template",
			map[string]any{"id": "intruder", "name": "Intruder", "description": "p"}},
		{"POST /tasks/{taskId}/enable", "/tasks/dormant/enable", nil},
		{"POST /tasks/{taskId}/disable", "/tasks/finished/disable", nil},
		{"POST /schedules/preview", "/schedules/preview",
			map[string]any{"schedule": map[string]any{"cron": "0 9 * * *", "timezone": "UTC"}, "count": 3}},
		// Before the cancel, while the execution still runs: no request of it waits, so a write the guard let through
		// would change nothing, and the guard alone answers.
		{"POST /executions/{executionId}/approvals/{requestId}", "/executions/" + running + "/approvals/1",
			map[string]any{"decision": "decline"}},
		{"POST /executions/{executionId}/cancel", "/executions/" + running + "/cancel", nil},
		{"PATCH /settings", "/settings", map[string]any{"language": "pt-BR", "trayEnabled": false, "logRetentionDays": 7}},
		{"POST /settings/token/rotate", "/settings/token/rotate", nil},
		{"POST /workspaces/clean", "/workspaces/clean", nil},
		{"POST /notifications/read", "/notifications/read", map[string]any{"ids": notices}},
		// Last: a stop the guard let through would leave no daemon to send the other requests to.
		{"POST /daemon/stop", "/daemon/stop", map[string]any{"force": true}},
	}
	read := []guardedRoute{
		{"GET /health", "/health", nil},
		{"GET /diagnostics", "/diagnostics", nil},
		{"GET /stats", "/stats", nil},
		{"GET /spend", "/spend", nil},
		{"GET /system", "/system", nil},
		{"GET /system-schedules", "/system-schedules", nil},
		{"GET /github/rate-limit", "/github/rate-limit", nil},
		{"GET /harnesses", "/harnesses", nil},
		{"GET /tools", "/tools", nil},
		{"GET /catalog", "/catalog", nil},
		{"GET /templates", "/templates", nil},
		{"GET /templates/{templateId}", "/templates/mine", nil},
		{"GET /templates/{templateId}/export", "/templates/mine/export", nil},
		{"GET /tasks", "/tasks", nil},
		{"GET /tasks/{taskId}", "/tasks/finished", nil},
		{"GET /tasks/{taskId}/export", "/tasks/finished/export", nil},
		{"GET /executions", "/executions", nil},
		{"GET /executions/{executionId}", "/executions/" + finished, nil},
		{"GET /executions/{executionId}/events", "/executions/" + finished + "/events", nil},
		{"GET /executions/{executionId}/output", "/executions/" + finished + "/output", nil},
		{"GET /events/stream", "/events/stream", nil},
		{"GET /queue", "/queue", nil},
		{"GET /settings", "/settings", nil},
		{"GET /notifications", "/notifications", nil},
	}
	// The tables are checked against the contract both ways, so an operation added to it cannot be left out.
	listed := map[string]bool{}
	for _, r := range control {
		listed[r.op] = true
		if r.method() == "GET" {
			t.Errorf("%s is a read route in the control table", r.op)
		}
	}
	for _, r := range read {
		listed[r.op] = true
		if r.method() != "GET" {
			t.Errorf("%s is a control route in the read table", r.op)
		}
	}
	inContract := map[string]bool{}
	for _, op := range contractOperations(t) {
		inContract[op] = true
		if !listed[op] {
			t.Errorf("%s of contracts/api/openapi.yaml is not tested", op)
		}
	}
	for op := range listed {
		if !inContract[op] {
			t.Errorf("%s is not an operation of contracts/api/openapi.yaml", op)
		}
	}

	pid := d.call("GET", "/health", nil, 200)["pid"]
	before := d.guardState()
	wrong := []byte(d.token)
	wrong[len(wrong)-1] ^= 1 // the token with its last character changed
	for _, r := range append(read, control...) {
		for _, c := range []struct{ name, token string }{{"no Authorization header", ""}, {"a wrong token", string(wrong)}} {
			t.Run(r.op+" with "+c.name, func(t *testing.T) {
				d := d.in(t)

				if status, kind, body := d.requestAs(c.token, r.method(), r.path, r.body); !unauthorized(status, kind, body) {
					t.Errorf("%s %s with %s = %d %s %s, want 401 unauthorized", r.method(), r.path, c.name, status, kind, body)
				}
			})
		}
	}
	after := d.guardState()
	for _, key := range sortedUnion(before, after) {
		if before[key] != after[key] {
			t.Errorf("%s changed:\n%s\nwas:\n%s", key, after[key], before[key])
		}
	}
	x := d.call("GET", "/executions/"+running, nil, 200)
	if x["status"] != "running" || x["cancelRequestedAt"] != nil {
		t.Errorf("the execution started before is %v, cancel requested at %v", x["status"], x["cancelRequestedAt"])
	}
	if got := d.call("GET", "/health", nil, 200)["pid"]; got != pid {
		t.Errorf("the daemon answering is pid %v, want %v", got, pid)
	}
}

// guardedRoute is one operation of the contract, named as contracts/api/openapi.yaml names it, and a request to it
// that would change something if the guard let it through.
type guardedRoute struct {
	op, path string
	body     any
}

func (r guardedRoute) method() string { return strings.Fields(r.op)[0] }

var (
	contractPath   = regexp.MustCompile(`^  (/\S*):$`)
	contractMethod = regexp.MustCompile(`^    (get|put|post|patch|delete):$`)
)

// contractOperations are the operations under paths: in contracts/api/openapi.yaml, as "METHOD /path/{param}".
func contractOperations(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), "contracts", "api", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var ops []string
	var path string
	inPaths := false
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case line == "paths:":
			inPaths = true
		case !inPaths:
		case line != "" && !strings.HasPrefix(line, " "):
			inPaths = false
		case contractPath.MatchString(line):
			path = contractPath.FindStringSubmatch(line)[1]
		case contractMethod.MatchString(line):
			ops = append(ops, strings.ToUpper(contractMethod.FindStringSubmatch(line)[1])+" "+path)
		}
	}
	if len(ops) == 0 {
		t.Fatal("no operation found in contracts/api/openapi.yaml")
	}
	return ops
}

// guardClient's timeout ends a request the guard let through to the SSE stream, which would otherwise never end.
var guardClient = &http.Client{Timeout: 5 * time.Second}

// requestAs sends a request with token as its bearer token, or with no Authorization header when token is empty, and
// returns its status, Content-Type, and body. A request that fails is an error of the test, not its end, so every
// route is reported.
func (d *daemon) requestAs(token, method, path string, body any) (int, string, string) {
	d.t.Helper()
	var r io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		r = bytes.NewReader(data)
	}
	req, _ := http.NewRequest(method, d.base+path, r)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := guardClient.Do(req)
	if err != nil {
		d.t.Errorf("%s %s: %v", method, path, err)
		return 0, "", ""
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		d.t.Errorf("%s %s: status %d, reading the body: %v", method, path, resp.StatusCode, err)
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), string(data)
}

// unauthorized says whether a response is the guard's 401: its JSON error, never a stream.
func unauthorized(status int, kind, body string) bool {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	return status == 401 && strings.HasPrefix(kind, "application/json") && json.Unmarshal([]byte(body), &e) == nil &&
		e.Error.Code == "unauthorized"
}

// guardState is what a request the guard let through would change: the task files and the harness paths byte for
// byte, the token, the settings, and the fields of the tasks, templates, executions, and notices any change sets. A
// running execution's record and the harness inventory change on their own, so they are left out.
func (d *daemon) guardState() map[string]string {
	d.t.Helper()
	state := map[string]string{}
	entries, err := os.ReadDir(filepath.Join(d.home, "tasks"))
	if err != nil {
		d.t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(d.home, "tasks", e.Name()))
		if err != nil {
			d.t.Fatal(err)
		}
		state["tasks/"+e.Name()] = string(data)
	}
	for _, name := range []string{"state/harnesses.json", "run/token"} {
		data, err := os.ReadFile(filepath.Join(d.home, name))
		if err != nil {
			d.t.Fatal(err)
		}
		state[name] = string(data)
	}
	// A read that fails is part of the state, so a token that no longer works is reported with every other change.
	for _, read := range []struct {
		path string
		keys []string // nil keeps the whole body
	}{
		{"/settings", nil},
		{"/tasks", []string{"id", "revision", "enabled", "running", "queued", "deletePending"}},
		{"/templates", []string{"id", "source"}},
		{"/executions", []string{"id", "taskId", "status"}},
		{"/notifications", []string{"id", "read"}},
	} {
		status, body := d.request("GET", read.path, nil, nil)
		switch {
		case status != 200:
			state["GET "+read.path] = fmt.Sprintf("status %d: %s", status, body)
		case read.keys == nil:
			state["GET "+read.path] = string(body)
		default:
			var items []map[string]any
			_ = json.Unmarshal(body, &items)
			state["GET "+read.path] = fieldsOf(items, read.keys...)
		}
	}
	return state
}

// fieldsOf is one line per item, with the values of its keys.
func fieldsOf(items []map[string]any, keys ...string) string {
	lines := make([]string, 0, len(items))
	for _, it := range items {
		fields := make([]string, 0, len(keys))
		for _, k := range keys {
			fields = append(fields, fmt.Sprintf("%s=%v", k, it[k]))
		}
		lines = append(lines, strings.Join(fields, " "))
	}
	return strings.Join(lines, "\n")
}

func sortedUnion(a, b map[string]string) []string {
	keys := make([]string, 0, len(a)+len(b))
	for k := range a {
		keys = append(keys, k)
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// The API listens on loopback only, and the SSE stream refuses a request with no Authorization header like any other
// route.
func TestAPILoopbackOnly(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	if status, kind, body := d.requestAs("", "GET", "/events/stream", nil); !unauthorized(status, kind, body) ||
		strings.HasPrefix(body, "retry:") {
		t.Errorf("the stream with no Authorization header: %d %s %s", status, kind, body)
	}
	data, err := os.ReadFile(filepath.Join(d.home, "run", "daemon.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rt struct {
		Address string `json:"address"`
		Port    int    `json:"port"`
	}
	if err := json.Unmarshal(data, &rt); err != nil || rt.Port == 0 || rt.Address != fmt.Sprintf("127.0.0.1:%d", rt.Port) {
		t.Fatalf("the runtime file's address %q and port %d (%v)", rt.Address, rt.Port, err)
	}
	if conn, err := net.DialTimeout("tcp", rt.Address, 2*time.Second); err != nil {
		t.Fatalf("the API's own address refused a connection: %v", err)
	} else {
		conn.Close()
	}
	// Each non-loopback address of the machine's interfaces must refuse the port. The kernel answers for an address it
	// delivers locally, so a listener on every interface would accept there; an address it does not deliver locally,
	// such as a tunnel's link-local one, times out, which cannot tell a listener from none, so it is left out.
	addrs := nonLoopbackAddresses(t)
	errs := make([]error, len(addrs))
	var wg sync.WaitGroup
	for i, addr := range addrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := net.DialTimeout("tcp", net.JoinHostPort(addr, strconv.Itoa(rt.Port)), 2*time.Second)
			if conn != nil {
				conn.Close()
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	var refused, unanswered []string
	for i, err := range errs {
		switch {
		case err == nil:
			t.Errorf("%s accepted a connection on the API's port", addrs[i])
		case errors.Is(err, syscall.ECONNREFUSED):
			refused = append(refused, addrs[i])
		default:
			unanswered = append(unanswered, addrs[i])
		}
	}
	if len(unanswered) > 0 {
		t.Logf("left out %v, which this host does not answer for", unanswered)
	}
	if len(refused) == 0 {
		t.Skipf("no non-loopback address this host answers for, of %v", addrs)
	}
	t.Logf("refused on %v", refused)
}

// nonLoopbackAddresses are the addresses of the machine's interfaces but the loopback one, link-local ones with their
// zone.
func nonLoopbackAddresses(t *testing.T) []string {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range addrs {
			ip, ok := a.(*net.IPNet)
			if !ok || ip.IP.IsLoopback() {
				continue
			}
			host := ip.IP.String()
			if ip.IP.IsLinkLocalUnicast() {
				host += "%" + ifc.Name
			}
			out = append(out, host)
		}
	}
	return out
}

// A restart keeps the token, and only a rotation replaces it. A client holds the token it read from run/token, as a
// script does: it keeps working across a restart, and fails on a REST route and on the stream once the token is
// rotated, while the token read again works, also after another restart. The rotation's response never holds the new
// token.
func TestAPITokenAcrossRestartAndRotation(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	tokenFile := filepath.Join(home, "run", "token")
	d := startDaemon(t, home)
	stored, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	held := strings.TrimSpace(string(stored))
	d.stop()

	d = startDaemon(t, home)
	d.token = held // the client's own token, not the one startDaemon read again
	if again, err := os.ReadFile(tokenFile); err != nil || !bytes.Equal(again, stored) {
		t.Fatalf("the restart changed run/token (%v)", err)
	}
	d.call("GET", "/tasks", nil, 200)
	_, closeStream := d.stream(t, 0)
	closeStream()

	status, answer := d.request("POST", "/settings/token/rotate", nil, nil)
	if status != 200 {
		t.Fatalf("rotation: %d %s", status, answer)
	}
	rotated, err := os.ReadFile(tokenFile)
	fresh := strings.TrimSpace(string(rotated))
	if err != nil || fresh == "" || fresh == held {
		t.Fatalf("run/token after the rotation is empty or unchanged (%v)", err)
	}
	if strings.Contains(string(answer), fresh) {
		t.Errorf("the rotation's response holds the new token: %s", answer)
	}
	for _, path := range []string{"/tasks", "/events/stream"} {
		if status, kind, body := d.requestAs(held, "GET", path, nil); !unauthorized(status, kind, body) {
			t.Errorf("GET %s with the rotated token: %d %s %s", path, status, kind, body)
		}
	}
	d.token = fresh
	d.call("GET", "/tasks", nil, 200)
	_, closeStream = d.stream(t, 0)
	closeStream()
	d.stop()

	d = startDaemon(t, home)
	if again, err := os.ReadFile(tokenFile); err != nil || !bytes.Equal(again, rotated) {
		t.Fatalf("the restart after the rotation changed run/token (%v)", err)
	}
	d.token = fresh
	d.call("GET", "/tasks", nil, 200)
	if status, kind, body := d.requestAs(held, "GET", "/tasks", nil); !unauthorized(status, kind, body) {
		t.Errorf("the rotated token after a restart: %d %s %s", status, kind, body)
	}
}

// GET /health names the commit go build stamped in the binary, and leaves it out when go build stamped none: outside
// a checkout, or in a git worktree.
func TestHealthNamesTheCommit(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "version", "-m", binary).Output()
	if err != nil {
		t.Fatal(err)
	}
	var revision string
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "build" && strings.HasPrefix(f[1], "vcs.revision=") {
			revision = strings.TrimPrefix(f[1], "vcs.revision=")
		}
	}
	d := startDaemon(t, t.TempDir())
	health := d.call("GET", "/health", nil, 200)
	commit, present := health["commit"].(string)
	switch {
	case revision == "" && present:
		t.Errorf("commit %q, but go build stamped none", commit)
	case revision != "" && commit != revision[:7] && commit != revision[:7]+"-dirty":
		t.Errorf("commit %q, want %s with or without -dirty", commit, revision[:7])
	}
}

// GET /health names the build time stamped with -X main.BuiltAt, as make stamps it.
func TestHealthNamesTheBuildTime(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	if got := d.call("GET", "/health", nil, 200)["builtAt"]; got != builtAt {
		t.Errorf("builtAt %v, want %s", got, builtAt)
	}
}

// A fresh install keeps autostart off and writes no user agent. A daemon started by hand, not by launchd, fires its
// scheduled task while autostart reads off, so "running now" and "starts at login" are two states. HOME is a throwaway
// directory: the daemon's user agent would lie under it, never in the developer's own LaunchAgents.
func TestHandStartedDaemonFiresWithAutostartOff(t *testing.T) {
	t.Parallel()
	userHome := t.TempDir()
	// The daemon's HOME alone: a parallel test cannot set the test process's environment.
	d := startDaemon(t, t.TempDir(), "HOME="+userHome)
	plist := filepath.Join(userHome, "Library", "LaunchAgents", "com.harmflow.daemon.plist")
	autostartOff := func(step string) {
		t.Helper()
		a, _ := d.call("GET", "/settings", nil, 200)["autostart"].(map[string]any)
		if a["enabled"] != false || a["mechanism"] != "launchd" || a["plistPath"] != plist {
			t.Fatalf("%s: autostart reads %v, want off, through launchd, at %s", step, a, plist)
		}
		if _, err := os.Stat(plist); !os.IsNotExist(err) {
			t.Fatalf("%s: a user agent exists: %v", step, err)
		}
	}
	autostartOff("a fresh install")

	created := d.call("POST", "/tasks", map[string]any{"yaml": task("minutely", "Say hi.",
		"  schedule:\n    cron: \"* * * * *\"\n    timezone: UTC\n")}, 201)
	next, err := time.Parse(time.RFC3339, fmt.Sprint(created["nextFireAt"]))
	if err != nil {
		t.Fatalf("next firing %v: %v", created["nextFireAt"], err)
	}
	// Schedules have no seconds field, so the firing comes at the next minute boundary, at most 60 s away; the
	// run then has as long again to complete on a loaded host.
	deadline := next.Add(60 * time.Second)
	var x map[string]any
	for x == nil || x["status"] != "completed" {
		if time.Now().After(deadline) {
			t.Fatalf("by %s the task due at %s has not completed a scheduled run: %v", deadline.Format(time.TimeOnly),
				next.Format(time.TimeOnly), x)
		}
		time.Sleep(500 * time.Millisecond)
		d.call("GET", "/health", nil, 200)
		autostartOff("while the task fires")
		for _, e := range d.list("/executions?taskId=minutely") {
			if e["trigger"] == "schedule" && (x == nil || e["id"] == x["id"]) {
				x = e
			}
		}
		if x != nil {
			switch x["status"] {
			case "no_work", "failed", "cancelled", "interrupted", "needs_attention":
				t.Fatalf("the scheduled run ended %v", x["status"])
			}
		}
	}
	// The next minute's firing must not run while the test checks.
	d.call("POST", "/tasks/minutely/disable", nil, 200)
	got := d.call("GET", "/executions/"+x["id"].(string), nil, 200)
	if got["trigger"] != "schedule" || got["status"] != "completed" {
		t.Errorf("the run reads trigger %v, status %v", got["trigger"], got["status"])
	}
	autostartOff("after the run")
}

// The daemon runs in the user's context, without elevated privileges. A daemon started by hand, as the desktop starts
// it while autostart is off, keeps the real, effective, and saved user IDs and the real and effective group IDs of the
// user who started it, and its binary has neither set-ID bit, which would run it as the file's owner instead.
func TestDaemonRunsAsTheUser(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Fatal("the test process runs as root, so a daemon that keeps its user still runs with elevated privileges: " +
			"run the tests as a user that is not root")
	}
	info, err := os.Stat(binary)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode(); mode&(os.ModeSetuid|os.ModeSetgid) != 0 {
		t.Errorf("%s has the mode %v, want neither the set-user-ID nor the set-group-ID bit", binary, mode)
	}

	d := startDaemon(t, t.TempDir())
	pid, ok := d.call("GET", "/health", nil, 200)["pid"].(float64)
	if !ok || pid <= 0 {
		t.Fatalf("GET /health names the pid %v", pid)
	}
	wantUserIDs(t, int(pid))
}

// wantUserIDs checks with ps that the daemon's process pid has the real, effective, and saved user IDs and the real and
// effective group IDs of the test process.
func wantUserIDs(t *testing.T, pid int) {
	t.Helper()
	uid, gid := os.Getuid(), os.Getgid()
	ps := exec.Command("ps", "-o", "ruid=,uid=,svuid=,rgid=,gid=", "-p", strconv.Itoa(pid))
	out, err := ps.Output()
	if err != nil {
		t.Fatalf("%s: %v", ps, err)
	}
	ids := strings.Fields(string(out))
	if len(ids) != 5 {
		t.Fatalf("%s printed %q, want five IDs", ps, out)
	}
	for i, id := range []struct {
		name string
		want int
	}{
		{"real user ID", uid}, {"effective user ID", uid}, {"saved user ID", uid},
		{"real group ID", gid}, {"effective group ID", gid},
	} {
		if got, err := strconv.Atoi(ids[i]); err != nil || got != id.want {
			t.Errorf("the daemon's %s is %s, want %d, the test's own", id.name, ids[i], id.want)
		}
	}
}

// The daemon is the only writer; form and YAML go through one validation; files and dashboard converge; conflicts are
// reported.
func TestTaskLifecycle(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	doc := map[string]any{"apiVersion": "harmflow/v1alpha1", "kind": "Task",
		"metadata": map[string]any{"id": "notes", "name": "Notes"},
		"spec": map[string]any{"type": "general", "prompt": "Write notes.",
			"harness":  map[string]any{"preferred": map[string]any{"provider": "claude-code"}},
			"schedule": map[string]any{"cron": "0 9 * * 1-5", "timezone": "America/Sao_Paulo"}}}
	created := d.call("POST", "/tasks", map[string]any{"document": doc}, 201)
	file := filepath.Join(d.home, "tasks", "notes.yaml")
	onDisk, err := os.ReadFile(file)
	if err != nil || string(onDisk) != created["yaml"] {
		t.Fatalf("file and API differ: %v", err)
	}
	if created["nextFireAt"] == nil {
		t.Error("no next firing")
	}
	// An empty list the form sends is a choice the file keeps, not a key dropped for its default.
	empty := map[string]any{"apiVersion": "harmflow/v1alpha1", "kind": "Task",
		"metadata": map[string]any{"id": "form-empty", "name": "Form empty"},
		"spec": map[string]any{"type": "general", "prompt": "p",
			"harness": map[string]any{"preferred": map[string]any{"provider": "claude-code"},
				"fallback": map[string]any{"on": []any{}}},
			"notifications": map[string]any{"native": map[string]any{"events": []any{}}}}}
	d.call("POST", "/tasks", map[string]any{"document": empty}, 201)
	if data, err := os.ReadFile(filepath.Join(d.home, "tasks", "form-empty.yaml")); err != nil ||
		!strings.Contains(string(data), "events: []") {
		t.Errorf("the file dropped the empty events list (%v):\n%s", err, data)
	}
	// The same schema error from the form and from the editor.
	bad := map[string]any{"document": map[string]any{"apiVersion": "harmflow/v1alpha1", "kind": "Task",
		"metadata": map[string]any{"id": "Bad ID", "name": "x"}, "spec": doc["spec"]}}
	v1 := d.call("POST", "/tasks/validate", bad, 200)
	v2 := d.call("POST", "/tasks/validate", map[string]any{"yaml": strings.Replace(string(onDisk), "id: notes", "id: Bad ID", 1)}, 200)
	e1 := v1["errors"].([]any)[0].(map[string]any)
	e2 := v2["errors"].([]any)[0].(map[string]any)
	if v1["valid"] != false || e1["path"] != e2["path"] || e1["message"] != e2["message"] || e2["line"] == nil {
		t.Errorf("form and editor disagree: %v / %v", e1, e2)
	}
	// The desktop translates the error from its key and params.
	if e1["messageKey"] != "schema_pattern" || e2["messageKey"] != e1["messageKey"] || e1["params"] == nil {
		t.Errorf("no translatable key: %v / %v", e1, e2)
	}
	// An invalid save keeps the valid file.
	rev := created["revision"].(string)
	invalid := d.call("PUT", "/tasks/notes",
		map[string]any{"yaml": "apiVersion: harmflow/v1alpha1\nkind: Task\n", "baseRevision": rev}, 422)
	if e, _ := invalid["error"].(map[string]any); e["messageKey"] == nil || e["message"] == nil {
		t.Errorf("an invalid save's error has no translatable key: %v", invalid)
	}
	if again, _ := os.ReadFile(file); !bytes.Equal(again, onDisk) {
		t.Error("an invalid edit changed the file")
	}
	// An external edit converges and makes the old revision a conflict.
	_ = os.WriteFile(file, bytes.Replace(onDisk, []byte("name: Notes"), []byte("name: Edited outside"), 1), 0o600)
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if got := d.call("GET", "/tasks/notes", nil, 200); got["name"] == "Edited outside" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if got := d.call("GET", "/tasks/notes", nil, 200); got["name"] != "Edited outside" {
		t.Fatalf("the external edit did not converge: %v", got["name"])
	}
	conflict := d.call("PUT", "/tasks/notes", map[string]any{"yaml": string(onDisk), "baseRevision": rev}, 409)
	if conflict["error"].(map[string]any)["code"] != "conflict" {
		t.Errorf("conflict body %v", conflict)
	}
	// Export carries the definition only; import makes an editable task.
	status, exported := d.request("GET", "/tasks/notes/export", nil, nil)
	if status != 200 || strings.Contains(string(exported), "state") || !strings.Contains(string(exported), "Edited outside") {
		t.Errorf("export %d %s", status, exported)
	}
	d.call("POST", "/tasks/import", map[string]any{"yaml": strings.Replace(string(exported), "id: notes", "id: imported", 1)}, 201)
	dup := d.call("POST", "/tasks/notes/duplicate", nil, 201)
	if dup["id"] != "notes-copy" || dup["enabled"] != false {
		t.Errorf("duplicate %v %v", dup["id"], dup["enabled"])
	}
	if s, _ := d.request("DELETE", "/tasks/notes", nil, nil); s != 204 {
		t.Errorf("delete %d", s)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Error("the file survived deletion")
	}
	preview := d.call("POST", "/schedules/preview", map[string]any{"schedule": map[string]any{"cron": "0 9 * * *",
		"timezone": "America/Sao_Paulo"}, "count": 3}, 200)
	occ := preview["occurrences"].([]any)
	if len(occ) != 3 || !strings.Contains(occ[0].(string), "T09:00:00-03:00") {
		t.Errorf("preview %v", preview)
	}
}

// A task that has run exports as its file and nothing else: none of the values its run left — the execution, the
// harness's session, the pull request, a path into the daemon's folders, the API's token — and none of the task view's
// runtime keys. The export validates and imports as a task the API lists and updates, and a later run leaves it as it
// was.
func TestExportAfterARunIsTheFile(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	// The schedule gives the task's view a next firing, and comes once a year, on a day and at an hour no test waits
	// for.
	d.call("POST", "/tasks", map[string]any{"yaml": `apiVersion: harmflow/v1alpha1
kind: Task
metadata:
  id: ran
  name: Ran
  description: Opens a pull request and reports it.
spec:
  type: general
  prompt: SCENARIO=report
  harness:
    preferred:
      provider: claude-code
  schedule:
    cron: "0 9 1 1 *"
    timezone: UTC
`}, 201)
	id := d.call("POST", "/tasks/ran/run", nil, 202)["executionId"].(string)
	x := d.waitStatus(id, "completed")
	attempts, _ := x["attempts"].([]any)
	if len(attempts) != 1 {
		t.Fatalf("execution %s has attempts %v, want one", id, x["attempts"])
	}
	attempt, _ := attempts[0].(map[string]any)
	session, _ := attempt["sessionId"].(string)
	pullRequest, _ := x["pullRequestUrl"].(string)
	executionDir, _ := x["executionDir"].(string)
	if attempt["usage"] == nil || session == "" || pullRequest == "" || executionDir == "" {
		t.Fatalf("execution %s has usage %v, session %q, pull request %q, folder %q; want each", id, attempt["usage"],
			session, pullRequest, executionDir)
	}
	logFile := filepath.Join(d.home, "logs", id+".jsonl")
	for _, path := range []string{executionDir, logFile} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("what the run left: %v", err)
		}
	}
	if d.token == "" {
		t.Fatal("the daemon wrote no API token")
	}
	view := d.call("GET", "/tasks/ran", nil, 200)
	last, _ := view["lastExecution"].(map[string]any)
	revision, _ := view["revision"].(string)
	next, _ := view["nextFireAt"].(string)
	if last["id"] != id || revision == "" || next == "" {
		t.Fatalf("GET /tasks/ran reads last execution %v, revision %q, next firing %q; want %s, a revision, and a next "+
			"firing", last, revision, next, id)
	}

	file, err := os.ReadFile(filepath.Join(d.home, "tasks", "ran.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	status, exported := d.request("GET", "/tasks/ran/export", nil, nil)
	if status != 200 {
		t.Fatalf("GET /tasks/ran/export: status %d, want 200: %s", status, exported)
	}
	if !bytes.Equal(exported, file) {
		t.Errorf("GET /tasks/ran/export =\n%s\nwant the task's file:\n%s", exported, file)
	}
	for what, value := range map[string]string{
		"the execution's identifier": id,
		"the harness's session":      session,
		"the pull request's URL":     pullRequest,
		"the execution's folder":     executionDir,
		"the execution's log":        logFile,
		"the daemon's home folder":   d.home,
		"the local API's token":      d.token,
		"the task's revision":        revision,
		"the task's next firing":     next,
	} {
		if strings.Contains(string(exported), value) {
			t.Errorf("the export holds %s:\n%s", what, exported)
		}
	}
	if keys := runtimeKeys(yamlAsJSON(t, exported), ""); len(keys) > 0 {
		t.Errorf("the export holds the task view's runtime keys %v:\n%s", keys, exported)
	}

	if v := d.call("POST", "/tasks/validate", map[string]any{"yaml": string(exported)}, 200); v["valid"] != true {
		t.Errorf("POST /tasks/validate of the export = %v, want valid", v)
	}
	copied := strings.Replace(string(exported), "\n  id: ran\n", "\n  id: ran-imported\n", 1)
	imported := d.call("POST", "/tasks/import", map[string]any{"yaml": copied}, 201)
	if imported["id"] != "ran-imported" || d.listedTask("ran-imported") == nil {
		t.Fatalf("the imported export reads %v, and GET /tasks lists it as %v; want ran-imported, listed", imported["id"],
			d.listedTask("ran-imported"))
	}
	renamed := strings.Replace(copied, "\n  name: Ran\n", "\n  name: Ran imported\n", 1)
	updated := d.call("PUT", "/tasks/ran-imported", map[string]any{"yaml": renamed, "baseRevision": imported["revision"]}, 200)
	if updated["name"] != "Ran imported" {
		t.Errorf("PUT /tasks/ran-imported answers name %v, want Ran imported", updated["name"])
	}

	second := d.call("POST", "/tasks/ran/run", nil, 202)["executionId"].(string)
	d.waitStatus(second, "completed")
	if status, again := d.request("GET", "/tasks/ran/export", nil, nil); status != 200 || !bytes.Equal(again, exported) {
		t.Errorf("GET /tasks/ran/export after a second run: status %d,\n%s\nwant 200 and the first export:\n%s", status,
			again, exported)
	}
}

// runtimeKeys lists the keys of a decoded JSON value, at any depth, that a task's view holds its state in and a task
// document never has.
func runtimeKeys(v any, path string) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			switch k {
			case "revision", "nextFireAt", "running", "queued", "deletePending", "lastExecution", "invalid", "warnings":
				out = append(out, path+"/"+k)
			}
			out = append(out, runtimeKeys(x, path+"/"+k)...)
		}
	case []any:
		for i, x := range t {
			out = append(out, runtimeKeys(x, path+"/"+strconv.Itoa(i))...)
		}
	}
	return out
}

// saveToggledTask saves on d the task "toggled", which fires every minute, for a test that disables it next. It returns
// the save's answer and inFile, which checks that the task's file reads spec.enabled as want and is the saved file in
// every other key.
func saveToggledTask(t *testing.T, d *daemon) (created map[string]any, inFile func(step string, want bool)) {
	t.Helper()
	// The task is disabled before the minute boundary its save announces, so a save in the last seconds of a minute
	// waits for the next one: that boundary must not fire the task before the disable reaches it.
	if left := time.Until(time.Now().Truncate(time.Minute).Add(time.Minute)); left < 10*time.Second {
		time.Sleep(left + time.Second)
	}
	// Its notices are off, so no notification follows the scheduled run.
	created = d.call("POST", "/tasks", map[string]any{"yaml": task("toggled", "SCENARIO=ok",
		"  schedule:\n    cron: \"* * * * *\"\n    timezone: UTC\n  notifications:\n    native:\n      enabled: false\n")}, 201)
	if created["enabled"] != true || created["nextFireAt"] == nil {
		t.Fatalf("the saved task reads enabled %v, next firing %v; want enabled, with a next firing", created["enabled"],
			created["nextFireAt"])
	}
	file := filepath.Join(d.home, "tasks", "toggled.yaml")
	saved, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	original, _ := yamlAsJSON(t, saved).(map[string]any)
	if spec, _ := original["spec"].(map[string]any); spec != nil {
		delete(spec, "enabled")
	}
	return created, func(step string, want bool) {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		doc, _ := yamlAsJSON(t, data).(map[string]any)
		spec, _ := doc["spec"].(map[string]any)
		if spec["enabled"] != want {
			t.Errorf("%s: the file reads spec.enabled %v, want %v:\n%s", step, spec["enabled"], want, data)
		}
		delete(spec, "enabled")
		if !reflect.DeepEqual(doc, original) {
			t.Errorf("%s: the file differs from the saved one in a key other than spec.enabled:\n%s\nwant\n%s", step, data,
				saved)
		}
	}
}

// Disabling a task over the API rewrites spec.enabled in its file and no other key, and takes away its next firing: the
// minute boundary that comes while it is disabled starts no execution.
func TestDisablingChangesTheFileAndSkipsTheFiring(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	created, inFile := saveToggledTask(t, d)

	disabled := d.call("POST", "/tasks/toggled/disable", nil, 200)
	got := d.call("GET", "/tasks/toggled", nil, 200)
	for source, v := range map[string]map[string]any{"the disable's answer": disabled, "GET /tasks/toggled": got} {
		if _, next := v["nextFireAt"]; v["enabled"] != false || next {
			t.Errorf("%s reads enabled %v, next firing %v; want disabled, with no next firing", source, v["enabled"],
				v["nextFireAt"])
		}
	}
	if disabled["revision"] == nil || disabled["revision"] == created["revision"] || got["revision"] != disabled["revision"] {
		t.Errorf("revisions: saved %v, the disable's answer %v, GET %v; want a new one, read back by GET",
			created["revision"], disabled["revision"], got["revision"])
	}
	if listed := d.listedTask("toggled"); listed == nil || listed["enabled"] != false {
		t.Errorf("GET /tasks lists %v, want toggled disabled", listed)
	}
	inFile("after the disable", false)

	// Schedules have no seconds field, so the firing comes at the next minute boundary, at most 60 s away, and the
	// scheduler records it within a tick; the record has as long again on a loaded host.
	deadline := time.Now().Truncate(time.Minute).Add(2 * time.Minute)
	var skipped map[string]any
	for skipped == nil {
		if time.Now().After(deadline) {
			t.Fatalf("by %s the disabled task has no skipped firing: %v", deadline.Format(time.TimeOnly),
				firings(t, d.home, "toggled"))
		}
		time.Sleep(500 * time.Millisecond)
		for _, r := range firings(t, d.home, "toggled") {
			if r["outcome"] == "skipped" {
				skipped = r
			}
		}
	}
	if skipped["reasonKey"] != "task_was_disabled" || skipped["trigger"] != "schedule" || skipped["executionId"] != nil {
		t.Errorf("the firing while disabled is recorded as %v, want skipped because the task was disabled", skipped)
	}
	if runs := d.list("/executions?taskId=toggled"); len(runs) != 0 {
		t.Errorf("the disabled task has executions %v across the minute boundary %v, want none", runs,
			skipped["scheduledFor"])
	}
}

// Enabling a disabled task over the API rewrites spec.enabled in its file and no other key, and gives it a next firing
// again, which starts a scheduled execution. The daemon's unit tests enable a task after a firing it skipped; this one
// enables it before the next boundary, so that it waits for the same boundary as the disabling test.
func TestEnablingChangesTheFileAndRunsTheNextFiring(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	_, inFile := saveToggledTask(t, d)
	d.call("POST", "/tasks/toggled/disable", nil, 200)

	enabled := d.call("POST", "/tasks/toggled/enable", nil, 200)
	next, err := time.Parse(time.RFC3339, fmt.Sprint(enabled["nextFireAt"]))
	if enabled["enabled"] != true || err != nil {
		t.Fatalf("the enable's answer reads enabled %v, next firing %v (%v); want enabled, with a next firing",
			enabled["enabled"], enabled["nextFireAt"], err)
	}
	inFile("after the enable", true)
	deadline := next.Add(60 * time.Second)
	var runs []map[string]any
	for len(runs) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("by %s the task enabled for %s has no execution", deadline.Format(time.TimeOnly),
				next.Format(time.TimeOnly))
		}
		time.Sleep(500 * time.Millisecond)
		runs = d.list("/executions?taskId=toggled")
	}
	id := runs[0]["id"].(string)
	x := d.waitStatus(id, "completed")
	// The next minute's firing must not run while the test ends.
	d.call("POST", "/tasks/toggled/disable", nil, 200)
	scheduledFor, err := time.Parse(time.RFC3339Nano, fmt.Sprint(x["scheduledFor"]))
	if len(runs) != 1 || x["trigger"] != "schedule" || err != nil || !scheduledFor.Equal(next) {
		t.Errorf("after the enable: %d executions; %s has trigger %v, scheduled for %v (%v); want one, from the schedule, "+
			"for %v, the firing the enable announced", len(runs), id, x["trigger"], x["scheduledFor"], err,
			enabled["nextFireAt"])
	}
}

// Disabling a task over the API while its execution runs lets that execution finish normally: it ends completed, its
// session runs through its last message, and nothing cancels it. The task stays disabled, and a run by hand still
// starts it, as it does an enabled one, and ends completed. The run is started by hand, so the test waits for no
// minute boundary.
func TestDisablingLetsTheRunningExecutionFinish(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	// The stand-in sends a message every half second for five seconds. With no notice, the log ends at
	// execution.completed.
	d.call("POST", "/tasks", map[string]any{"yaml": task("midway", "SCENARIO=ticks",
		"  notifications:\n    native:\n      events: []\n")}, 201)
	id := d.call("POST", "/tasks/midway/run", nil, 202)["executionId"].(string)
	d.waitStatus(id, "running")
	d.waitHarnessMessage(id)
	logPath := filepath.Join(d.home, "logs", id+".jsonl")

	disabled := d.call("POST", "/tasks/midway/disable", nil, 200)
	if disabled["enabled"] != false {
		t.Errorf("POST /tasks/midway/disable answered enabled %v, want false", disabled["enabled"])
	}
	// The disable must reach the execution while it runs, or the rest proves nothing.
	if x := d.call("GET", "/executions/"+id, nil, 200); x["status"] != "running" {
		t.Fatalf("after the disable, execution %s is %v, want running", id, x["status"])
	}
	for _, l := range readLog(t, logPath) {
		if terminalTypes[l.Type] {
			t.Fatalf("execution %s had ended (%s) when the disable answered", id, l.Type)
		}
	}
	data, err := os.ReadFile(filepath.Join(d.home, "tasks", "midway.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := yamlAsJSON(t, data).(map[string]any)
	if spec, _ := doc["spec"].(map[string]any); spec["enabled"] != false {
		t.Errorf("after the disable, the file reads spec.enabled %v, want false:\n%s", spec["enabled"], data)
	}

	d.waitStatus(id, "completed", "cancelled", "failed", "interrupted")
	if x := d.call("GET", "/executions/"+id, nil, 200); x["status"] != "completed" {
		t.Errorf("execution %s ended %v, want completed", id, x["status"])
	}
	var replay struct {
		Events []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"events"`
	}
	// The status can read completed a moment before the log holds execution.completed.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		status, body := d.request("GET", "/executions/"+id+"/events", nil, nil)
		if err := json.Unmarshal(body, &replay); status != 200 || err != nil {
			t.Fatalf("GET /executions/%s/events: %d %v %s", id, status, err, body)
		}
		if bytes.Contains(body, []byte(`"type":"execution.completed"`)) || time.Now().After(deadline) {
			break
		}
	}
	var messages, types []string
	for _, e := range replay.Events {
		types = append(types, e.Type)
		switch e.Type {
		case "harness.message":
			messages = append(messages, e.Message)
		case "execution.cancel_requested", "execution.cancelled", "execution.failed", "execution.interrupted":
			t.Errorf("the execution's events hold %s: %v", e.Type, types)
		}
	}
	var ticks []string
	for i := 1; i <= 10; i++ {
		ticks = append(ticks, fmt.Sprintf("Tick %d", i))
	}
	if !slices.Equal(messages, ticks) {
		t.Errorf("the execution's messages are %q, want %q", messages, ticks)
	}
	// The last message is the session's, so execution.completed, the last event, comes after it.
	if end := slices.Index(types, "execution.completed"); end < 0 || end != len(types)-1 {
		t.Errorf("the execution's events are %v, want them to end at execution.completed, after its last message", types)
	}

	byHand := d.call("POST", "/tasks/midway/run", nil, 202)
	again, _ := byHand["executionId"].(string)
	if byHand["outcome"] != "started" || again == "" {
		t.Fatalf("POST /tasks/midway/run of the disabled task answered %v, want started with an execution", byHand)
	}
	if x := d.waitStatus(again, "completed", "cancelled", "failed", "interrupted"); x["status"] != "completed" ||
		x["trigger"] != "manual" {
		t.Errorf("the run by hand of the disabled task, %s, ended %v with trigger %v; want completed, manual", again,
			x["status"], x["trigger"])
	}
	if got := d.call("GET", "/tasks/midway", nil, 200); got["enabled"] != false {
		t.Errorf("GET /tasks/midway reads enabled %v, want false", got["enabled"])
	}
	if runs := d.list("/executions?taskId=midway"); len(runs) != 2 {
		t.Errorf("the disabled task's executions are %v, want %s and %s", runs, id, again)
	}
}

// A real SIGQUIT, sent to the daemon's process while one execution runs, starts a draining stop with the default
// deadline: the daemon keeps answering and refuses a manual run, the execution goes on to its own outcome, and the
// daemon then exits by itself, with status 0, leaving no runtime file. A SIGQUIT the daemon did not take would reach
// the Go runtime's default action instead, a goroutine dump and an exit with status 2. The signal goes to the
// daemon's process alone, never to the test's own, which go test dumps on SIGQUIT.
func TestSIGQUITDrainsTheRunningExecution(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := startDaemon(t, home)
	// The stand-in sends a message every half second for five seconds, then succeeds.
	d.call("POST", "/tasks", map[string]any{"yaml": task("drained", "SCENARIO=ticks",
		"  notifications:\n    native:\n      events: []\n")}, 201)
	id := d.call("POST", "/tasks/drained/run", nil, 202)["executionId"].(string)
	d.waitStatus(id, "running")
	d.waitHarnessMessage(id)

	sent := time.Now()
	if err := d.cmd.Process.Signal(syscall.SIGQUIT); err != nil {
		t.Fatalf("sending SIGQUIT to the daemon: %v", err)
	}
	// The daemon takes the signal on a channel of its own, so the drain shows a moment after the signal was sent.
	var health map[string]any
	for deadline := time.Now().Add(executionSilence); ; time.Sleep(100 * time.Millisecond) {
		if health = d.call("GET", "/health", nil, 200); health["draining"] != nil || time.Now().After(deadline) {
			break
		}
	}
	answered := time.Now()
	drain, _ := health["draining"].(map[string]any)
	if drain == nil {
		t.Fatalf("GET /health after SIGQUIT = %v, want a draining stop under way", health)
	}
	// The default deadline is 30 minutes from when the daemon took the signal; a minute either way covers the clocks.
	deadlineAt, err := time.Parse(time.RFC3339Nano, fmt.Sprint(drain["deadlineAt"]))
	if err != nil || deadlineAt.Before(sent.Add(29*time.Minute)) || deadlineAt.After(answered.Add(31*time.Minute)) {
		t.Errorf("GET /health after SIGQUIT has the drain's deadline %v (%v), want 30 minutes after %v",
			drain["deadlineAt"], err, sent)
	}
	if drain["executions"] != float64(1) || health["acceptingFirings"] != false {
		t.Errorf("GET /health after SIGQUIT = %v, want a drain waiting for 1 execution and no firing accepted", health)
	}
	refused := d.call("POST", "/tasks/drained/run", nil, 409)
	if e, _ := refused["error"].(map[string]any); e["code"] != "conflict" || e["messageKey"] != "daemon_stopping" {
		t.Errorf("POST /tasks/drained/run during the drain answered %v, want the error conflict with daemon_stopping",
			refused)
	}

	state := d.waitExit()
	if !state.Success() {
		t.Errorf("the daemon exited %v after the drain, want status 0; its log ends:\n%s", state, daemonLogTail(home))
	}
	if _, err := os.Stat(filepath.Join(home, "run", "daemon.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after the drain, stat run/daemon.json = %v, want it gone", err)
	}
	d2 := startDaemon(t, home)
	if x := d2.call("GET", "/executions/"+id, nil, 200); x["status"] != "completed" {
		t.Errorf("after the drain, execution %s is %v (%v), want completed", id, x["status"], x["errorKey"])
	}
}

// A real SIGTERM, sent to the daemon's process while one execution runs, stops the daemon at once: it exits, with
// status 0, and the execution it cancelled reads interrupted once a daemon is started again on the same home. The
// stand-in waits five minutes, so only the stop can end the execution while the test runs.
func TestSIGTERMInterruptsTheRunningExecution(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := startDaemon(t, home)
	d.call("POST", "/tasks", map[string]any{"yaml": task("stopped", "SCENARIO=slow",
		"  execution:\n    cancelGraceSeconds: 1\n")}, 201)
	id := d.call("POST", "/tasks/stopped/run", nil, 202)["executionId"].(string)
	dir := d.waitStatus(id, "running")["executionDir"].(string)
	// The stand-in has started once its child runs; whatever the stop leaves, no stand-in outlives the test.
	killHarnessGroup(t, dir)

	if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("sending SIGTERM to the daemon: %v", err)
	}
	if state := d.waitExit(); !state.Success() {
		t.Errorf("the daemon exited %v on SIGTERM, want status 0; its log ends:\n%s", state, daemonLogTail(home))
	}
	d2 := startDaemon(t, home)
	if x := d2.call("GET", "/executions/"+id, nil, 200); x["status"] != "interrupted" {
		t.Errorf("after SIGTERM, execution %s is %v (%v), want interrupted", id, x["status"], x["errorKey"])
	}
}

// waitHarnessMessage waits until the execution's log holds a harness.message, while the execution progresses
// (executionSilence).
func (d *daemon) waitHarnessMessage(id string) {
	d.t.Helper()
	logPath := filepath.Join(d.home, "logs", id+".jsonl")
	for p := newExecutionProgress(); ; time.Sleep(100 * time.Millisecond) {
		lines := readLog(d.t, logPath)
		if slices.ContainsFunc(lines, func(l logLine) bool { return l.Type == "harness.message" }) {
			return
		}
		p.see(lines, nil)
		if limit := p.over(); limit != "" {
			d.t.Fatalf("execution %s logged no harness.message after %s; %v", id, limit, p)
		}
	}
}

// waitExit waits for the daemon's process to exit by itself, and returns how it exited. A daemon still running after
// executionCeiling is killed, and fails the test.
func (d *daemon) waitExit() *os.ProcessState {
	d.t.Helper()
	done := make(chan struct{})
	go func() { _ = d.cmd.Wait(); close(done) }()
	select {
	case <-done:
		return d.cmd.ProcessState
	case <-time.After(executionCeiling):
		_ = d.cmd.Process.Kill()
		<-done
		d.t.Fatalf("the daemon still ran %v after the signal, and was killed; its log ends:\n%s", executionCeiling,
			daemonLogTail(d.home))
		return nil
	}
}

// A task duplicated over the API, its copy disabled, and the original removed: the copy stays under a new identifier,
// disabled in the API's answers, in the list, and in its file, and the original is gone from the disk and the API.
func TestDuplicateDisableTheCopyRemoveTheOriginal(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	// With no schedule, the original never fires, so nothing runs that would hold its removal back.
	d.call("POST", "/tasks", map[string]any{"yaml": task("original", "Say hi.", "")}, 201)
	dup := d.call("POST", "/tasks/original/duplicate", nil, 201)
	id, _ := dup["id"].(string)
	if id == "" || id == "original" {
		t.Fatalf("the duplicate's identifier is %q, want a new one", id)
	}
	// A duplicate is saved disabled; the dashboard's toggle still sends the call, which keeps it so.
	disabled := d.call("POST", "/tasks/"+id+"/disable", nil, 200)
	if status, body := d.request("DELETE", "/tasks/original", nil, nil); status != 204 {
		t.Fatalf("DELETE /tasks/original: status %d, want 204: %s", status, body)
	}

	for source, v := range map[string]map[string]any{
		"the duplicate's answer": dup,
		"the disable's answer":   disabled,
		"GET /tasks/" + id:       d.call("GET", "/tasks/"+id, nil, 200),
		"GET /tasks":             d.listedTask(id),
	} {
		if v == nil || v["id"] != id || v["enabled"] != false {
			t.Errorf("%s reads %v, want %s disabled", source, v, id)
		}
	}
	data, err := os.ReadFile(filepath.Join(d.home, "tasks", id+".yaml"))
	if err != nil {
		t.Fatalf("the copy's file: %v", err)
	}
	doc, _ := yamlAsJSON(t, data).(map[string]any)
	meta, _ := doc["metadata"].(map[string]any)
	spec, _ := doc["spec"].(map[string]any)
	if meta["id"] != id || spec["enabled"] != false {
		t.Errorf("the copy's file reads metadata.id %v, spec.enabled %v; want %s, false:\n%s", meta["id"], spec["enabled"],
			id, data)
	}
	if _, err := os.Stat(filepath.Join(d.home, "tasks", "original.yaml")); !os.IsNotExist(err) {
		t.Errorf("the original's file after its removal: %v, want it gone", err)
	}
	if status, body := d.request("GET", "/tasks/original", nil, nil); status != 404 {
		t.Errorf("GET /tasks/original: status %d, want 404: %s", status, body)
	}
	if listed := d.listedTask("original"); listed != nil {
		t.Errorf("GET /tasks lists the removed original: %v", listed)
	}
}

// listedTask is the task GET /tasks lists under the id, or nil when it lists none.
func (d *daemon) listedTask(id string) map[string]any {
	d.t.Helper()
	for _, x := range d.list("/tasks") {
		if x["id"] == id {
			return x
		}
	}
	return nil
}

// A form document that sets every section is written as a file equal to it, which passes validation and is listed;
// after an edit outside the daemon, the task the API returns is the file. The document is the one the dashboard's task
// form sends once every section is filled through its controls, which desktop › TaskForm.test.tsx holds.
func TestFormDocumentIsTheFile(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	// Codex's models cache, read when the harness is detected, makes the preferred harness's model and effort ones the
	// daemon checks rather than only declares.
	codexHome := filepath.Join(home, "codex")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "models_cache.json"), []byte(`{"models":[
		{"slug":"gpt-5.6-terra","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// The task's subagent is the user's, in the test's own configuration of each harness, so the form covers a user's
	// agent beside the built-in skills.
	claudeConfig := filepath.Join(home, "claude")
	for _, dir := range []string{claudeConfig, codexHome} {
		if err := os.MkdirAll(filepath.Join(dir, "agents"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "agents", "issue-reviewer.md"),
			[]byte("---\nname: issue-reviewer\ndescription: Reviews an issue.\n---\nReview the issue.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d := startDaemon(t, home, "CLAUDE_CONFIG_DIR="+claudeConfig)
	repo := t.TempDir()
	// Outside the home folder, so an allowed folder. The document names it by a path variable, which the file keeps as
	// written: a path variable left undefined would skip the path's check.
	d.call("PATCH", "/settings", map[string]any{"allowedFolders": []any{repo},
		"pathVariables": map[string]any{"FORM_REPO": repo}}, 200)
	complete := formDocument(t, "task-form-document.json", "complete")
	// An empty list of failover triggers or notified events is a choice the file keeps (harmflow/harmflow-app#83).
	empty := formDocument(t, "task-form-document.json", "empty-lists")
	spec := empty["spec"].(map[string]any)
	spec["harness"].(map[string]any)["fallback"].(map[string]any)["on"] = []any{}
	spec["notifications"].(map[string]any)["native"].(map[string]any)["events"] = []any{}
	for _, doc := range []map[string]any{complete, empty} {
		id := doc["metadata"].(map[string]any)["id"].(string)
		created := d.call("POST", "/tasks", map[string]any{"document": doc}, 201)
		data, err := os.ReadFile(filepath.Join(home, "tasks", id+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != created["yaml"] {
			t.Errorf("%s: the file is not the yaml the API returned:\n%s", id, data)
		}
		if file, sent := yamlAsJSON(t, data), jsonShape(t, doc); !reflect.DeepEqual(file, sent) {
			t.Errorf("%s: the file is not the document sent:\nfile     %s\ndocument %s", id, mustJSON(file), mustJSON(sent))
		}
		if v := d.call("POST", "/tasks/validate", map[string]any{"yaml": string(data)}, 200); v["valid"] != true {
			t.Errorf("%s: the file fails validation: %v", id, v["errors"])
		}
	}
	listed := map[string]bool{}
	for _, x := range d.list("/tasks") {
		listed[fmt.Sprint(x["id"])] = true
	}
	if !listed["complete"] || !listed["empty-lists"] {
		t.Errorf("GET /tasks lists %v", listed)
	}

	// An editor adds a comment and moves apiVersion from the top of the file to its end.
	file := filepath.Join(home, "tasks", "complete.yaml")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	const top = "apiVersion: harmflow/v1alpha1\n"
	if !bytes.HasPrefix(data, []byte(top)) {
		t.Fatalf("the file does not start with apiVersion:\n%s", data)
	}
	edited := "# Edited outside HarmFlow: this comment, and apiVersion moved to the end.\n" + string(data[len(top):]) + top
	if err := os.WriteFile(file, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if got = d.call("GET", "/tasks/complete", nil, 200); got["yaml"] == edited {
			break
		}
	}
	if got["yaml"] != edited {
		t.Fatalf("GET /tasks/complete did not converge on the edited file; its yaml:\n%v", got["yaml"])
	}
	if doc, file := jsonShape(t, got["document"]), yamlAsJSON(t, []byte(edited)); !reflect.DeepEqual(doc, file) {
		t.Errorf("the document is not the edited file:\ndocument %s\nfile     %s", mustJSON(doc), mustJSON(file))
	}
}

// formDocument is the document of the task form the fixture testdata/<name> holds, under the id, read anew on each call
// so that no two documents share a value. Each fixture sets every section of its form to a value other than its
// default, with a non-empty list wherever the field is a list, and its paths are the path variable FORM_REPO.
// task-form-document.json is a GitHub task's, with agents, skills, models, and efforts that resolve on the stand-in
// harnesses; script-task-form-document.json is a script task's.
func formDocument(t *testing.T, name, id string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), "tests", "integration", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parsing the form's document %s: %v", name, err)
	}
	doc["metadata"].(map[string]any)["id"] = id
	return doc
}

// Claude Code adds the allow rules of the user's settings to a task's permissions, so a rule there that allows more
// lifts a restriction the task declares. A custom task that allows only Read and a workspace_write task are saved and
// then run on the stand-in Claude Code, each case on a daemon whose configuration folder (CLAUDE_CONFIG_DIR) is its
// own, never the machine's. With rules that allow Bash(*) and Write(/tmp/**), each task gets a warning naming the
// user's settings, on the task and on its execution, with a policy.unenforced event: the tool allowlist on the first,
// the edit directories on the second. A settings file that is not valid JSON cannot be checked, so both remain; with
// no file neither shows; and a Write rule inside the second task's workspace leaves its edits limited. Warnings are
// matched by the restriction they name, never counted, so the shell and extra-usage warnings count for no case.
func TestClaudeCodeUserSettingsThatLiftARestrictionAreWarned(t *testing.T) {
	t.Parallel()
	type restricted struct {
		id, subject, key string
		extra            func(work string) string
	}
	allowlist := restricted{id: "custom-read", subject: "tool_allowlist", key: "restriction_claude_allow_rules",
		extra: func(string) string {
			return "  permissions:\n    profile: custom\n    custom:\n      allowedTools: [Read]\n"
		}}
	edits := restricted{id: "workspace-write", subject: "edit_directories", key: "restriction_claude_edit_rules",
		extra: func(work string) string {
			return "  workspace:\n    path: " + strconv.Quote(work) + "\n  permissions:\n    profile: workspace_write\n"
		}}
	allows := func(rules ...string) string {
		return mustJSON(map[string]any{"permissions": map[string]any{"allow": rules}})
	}
	cases := []struct {
		name string
		// settings is the user's settings.json, given the second task's workspace; nil writes no file.
		settings func(work string) string
		// warned says, for each task the case checks, whether its restriction is warned.
		warned map[string]bool
	}{
		{name: "rules that allow more",
			settings: func(string) string { return allows("Bash(*)", "Write(/tmp/**)") },
			warned:   map[string]bool{allowlist.id: true, edits.id: true}},
		{name: "not valid JSON",
			settings: func(string) string { return `{"permissions": {"allow": ["Bash(*)"` },
			warned:   map[string]bool{allowlist.id: true, edits.id: true}},
		{name: "no settings file",
			warned: map[string]bool{allowlist.id: false, edits.id: false}},
		{name: "a write rule inside the workspace",
			settings: func(work string) string { return allows("Write(/" + work + "/**)") },
			warned:   map[string]bool{edits.id: false}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			config := filepath.Join(home, "claude")
			if err := os.MkdirAll(config, 0o700); err != nil {
				t.Fatal(err)
			}
			// Resolved, as the adapter compares an editing rule's path with the workspace.
			work, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if c.settings != nil {
				if err := os.WriteFile(filepath.Join(config, "settings.json"), []byte(c.settings(work)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			d := startDaemon(t, home, "CLAUDE_CONFIG_DIR="+config)
			// Outside the home folder, so an allowed folder.
			d.call("PATCH", "/settings", map[string]any{"allowedFolders": []any{work}}, 200)
			for _, r := range []restricted{allowlist, edits} {
				want, checked := c.warned[r.id]
				if !checked {
					continue
				}
				saved := d.call("POST", "/tasks", map[string]any{"yaml": task(r.id, "Say hi.", r.extra(work))}, 201)
				// A task's warning names the field it is about, so the restriction is told by the warning's text.
				w := policyWarning(saved["warnings"], "messageKey", r.key)
				if got := w != nil; got != want {
					t.Errorf("POST /tasks %s warnings = %v, want a %s warning: %v", r.id, saved["warnings"], r.key, want)
				}
				if params, _ := w["params"].(map[string]any); w != nil && params["sources"] != "user" {
					t.Errorf("POST /tasks %s warning %v names %v, want the user's settings", r.id, w, params["sources"])
				}

				x := d.completedRun(r.id)
				w = policyWarning(x["warnings"], "subject", r.subject)
				if got := w != nil; got != want {
					t.Errorf("completedRun(%s) warnings = %v, want a %s warning: %v", r.id, x["warnings"], r.subject, want)
				}
				if params, _ := w["params"].(map[string]any); w != nil && (w["messageKey"] != r.key || params["sources"] != "user") {
					t.Errorf("completedRun(%s) warning %v, want %s naming the user's settings", r.id, w, r.key)
				}
				var event map[string]any
				for _, e := range d.events(x["id"].(string)) {
					if p, _ := e["payload"].(map[string]any); e["type"] == "policy.unenforced" && p["subject"] == r.subject {
						event = e
					}
				}
				if got := event != nil; got != want {
					t.Errorf("completedRun(%s) events hold a policy.unenforced event on %s: %v, want %v", r.id, r.subject, got, want)
				}
				if event != nil && event["messageKey"] != r.key {
					t.Errorf("completedRun(%s) policy.unenforced event %v, want the key %s", r.id, event, r.key)
				}
			}
		})
	}
}

// policyWarning is the policy_unenforced warning among warnings, as the API serves them, whose field has the value, or
// nil when none has.
func policyWarning(warnings any, field, value string) map[string]any {
	list, _ := warnings.([]any)
	for _, raw := range list {
		if w, _ := raw.(map[string]any); w["code"] == "policy_unenforced" && w[field] == value {
			return w
		}
	}
	return nil
}

// A new GitHub task, from the built-in template of the GitHub type, selects the built-in issue implementer of this
// checkout, an agent and not a skill: it is copied whole, with no field left out, it brings the built-in skills it
// uses, and the task the template builds, with the implementer's copy as its prompt and the agent as its origin, is
// valid once its repository is set.
func TestGitHubTypeSelectsTheBuiltinImplementer(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := startDaemon(t, home)
	var selected, template string
	for _, tp := range d.list("/templates") {
		if tp["type"] == "github" {
			selected, _ = tp["selectedAgent"].(string)
			template, _ = tp["id"].(string)
		}
	}
	if selected != "hf-github-issue-implementer" {
		t.Fatalf("GET /templates: the GitHub type's template selects %q, want hf-github-issue-implementer", selected)
	}
	catalog := d.call("GET", "/catalog", nil, 200)
	copied := d.builtinAgentCopy(selected)
	builtinSkills := map[string]bool{}
	for _, x := range catalog["skills"].([]any) {
		if s := x.(map[string]any); s["source"] == "builtin" {
			builtinSkills[s["name"].(string)] = true
		}
	}
	if builtinSkills[selected] {
		t.Errorf("GET /catalog lists %s as a built-in skill too", selected)
	}
	skills, _ := copied["skills"].([]any)
	if want := []any{"hf-github-issue-queue", "hf-github-worktree", "hf-github-draft-pr"}; !reflect.DeepEqual(skills, want) {
		t.Errorf("the copy of %s brings the skills %v, want %v", selected, skills, want)
	}
	for _, s := range skills {
		if !builtinSkills[s.(string)] {
			t.Errorf("the copy of %s brings %v, which is no built-in skill", selected, s)
		}
	}
	if omitted, _ := copied["omittedFields"].([]any); len(omitted) != 0 {
		t.Errorf("the copy of %s leaves out %v, want nothing", selected, omitted)
	}
	prompt, _ := copied["prompt"].(string)
	if !strings.Contains(prompt, "\n## This task\n") {
		t.Errorf("the copy of %s has no This task section to customize:\n%s", selected, prompt)
	}

	repo := t.TempDir()
	d.call("PATCH", "/settings", map[string]any{"allowedFolders": []any{repo}}, 200)
	doc := d.call("POST", "/templates/"+template+"/draft", map[string]any{"language": "en-US"}, 200)["document"].(map[string]any)
	spec := doc["spec"].(map[string]any)
	if spec["prompt"] != prompt || !reflect.DeepEqual(spec["origin"], map[string]any{"agent": selected, "hash": copied["hash"]}) ||
		!reflect.DeepEqual(spec["skills"], skills) || doc["metadata"].(map[string]any)["description"] != copied["description"] {
		t.Errorf("POST /templates/%s/draft = %v, want the copy of %s, with the agent as its origin", template, doc, selected)
	}
	spec["github"].(map[string]any)["repositories"].([]any)[0].(map[string]any)["name"] = "harmflow/example"
	spec["github"].(map[string]any)["repositories"].([]any)[0].(map[string]any)["localPath"] = repo
	if v := d.call("POST", "/tasks/validate", map[string]any{"document": doc}, 200); v["valid"] != true {
		t.Errorf("a task made of the copy of %s fails validation: %v", selected, v["errors"])
	}
}

// builtinAgentCopy is what selecting the built-in agent copies into a task, as GET /catalog gives it.
func (d *daemon) builtinAgentCopy(name string) map[string]any {
	d.t.Helper()
	for _, x := range d.call("GET", "/catalog", nil, 200)["agents"].([]any) {
		if a := x.(map[string]any); a["name"] == name && a["source"] == "builtin" {
			if c, ok := a["copy"].(map[string]any); ok {
				return c
			}
		}
	}
	d.t.Fatalf("GET /catalog lists no built-in agent %s with a copy", name)
	return nil
}

// One file that breaks a schema rule is refused the same way by the form, the YAML editor's create and save, and
// import, and nothing is written; the file with the rule fixed is accepted by each.
func TestOneSchemaForEveryEntryPoint(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := startDaemon(t, home)
	rev := d.call("POST", "/tasks", map[string]any{"yaml": task("shared", "p", "")}, 201)["revision"].(string)
	invalid := task("shared", "Write notes.", "  execution:\n    timeoutMinutes: 0\n")
	line := 1 + strings.Count(invalid[:strings.Index(invalid, "timeoutMinutes: 0")], "\n")
	before := taskFiles(t, home)
	var form map[string]any
	if err := yaml.Unmarshal([]byte(invalid), &form); err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	for _, tc := range []struct {
		name, method, path string
		body               map[string]any
	}{
		{"form", "POST", "/tasks", map[string]any{"document": form}},
		{"editor create", "POST", "/tasks", map[string]any{"yaml": invalid}},
		{"editor save", "PUT", "/tasks/shared", map[string]any{"yaml": invalid, "baseRevision": rev}},
		{"import", "POST", "/tasks/import", map[string]any{"yaml": invalid}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := d.in(t)

			e, _ := d.call(tc.method, tc.path, tc.body, 422)["error"].(map[string]any)
			validation, _ := e["validation"].(map[string]any)
			errs, _ := validation["errors"].([]any)
			if e["code"] != "validation_failed" || len(errs) == 0 {
				t.Errorf("%s %s error = %v, want validation_failed with errors", tc.method, tc.path, e)
				return
			}
			first := errs[0].(map[string]any)
			if first["path"] != "/spec/execution/timeoutMinutes" || first["messageKey"] != "schema_minimum" || first["message"] == "" {
				t.Errorf("%s %s first error = %v, want schema_minimum at /spec/execution/timeoutMinutes", tc.method, tc.path, first)
			}
			if want == nil {
				want = first
			} else if first["path"] != want["path"] || first["messageKey"] != want["messageKey"] || first["message"] != want["message"] {
				t.Errorf("%s %s first error = %v, want the form's %v", tc.method, tc.path, first, want)
			}
			if _, fromYAML := tc.body["yaml"]; fromYAML && first["line"] != float64(line) {
				t.Errorf("%s %s first error line = %v, want %d", tc.method, tc.path, first["line"], line)
			}
		})
	}
	if after := taskFiles(t, home); !reflect.DeepEqual(after, before) {
		t.Errorf("a refused task changed the task files: %v, was %v", after, before)
	}

	valid := strings.Replace(invalid, "timeoutMinutes: 0", "timeoutMinutes: 45", 1)
	withID := func(id string) string { return strings.Replace(valid, "id: shared", "id: "+id, 1) }
	var fixed map[string]any
	if err := yaml.Unmarshal([]byte(withID("form")), &fixed); err != nil {
		t.Fatal(err)
	}
	d.call("POST", "/tasks", map[string]any{"document": fixed}, 201)
	d.call("POST", "/tasks", map[string]any{"yaml": withID("editor")}, 201)
	d.call("PUT", "/tasks/shared", map[string]any{"yaml": valid, "baseRevision": rev}, 200)
	d.call("POST", "/tasks/import", map[string]any{"yaml": withID("imported")}, 201)
	for _, id := range []string{"form", "editor", "shared", "imported"} {
		eff, _ := d.call("GET", "/tasks/"+id, nil, 200)["effective"].(map[string]any)
		spec, _ := eff["spec"].(map[string]any)
		if x, _ := spec["execution"].(map[string]any); x["timeoutMinutes"] != float64(45) {
			t.Errorf("%s: the saved task's execution is %v", id, x)
		}
	}
}

// yamlAsJSON is a task file parsed as YAML, in the shape JSON gives it, so it compares with a document.
func yamlAsJSON(t *testing.T, data []byte) any {
	t.Helper()
	var v any
	if err := yaml.Unmarshal(data, &v); err != nil {
		t.Fatalf("parsing %s: %v", data, err)
	}
	return jsonShape(t, v)
}

// jsonShape is the value as it reads after a round trip through JSON: numbers are float64, objects map[string]any.
func jsonShape(t *testing.T, v any) any {
	t.Helper()
	var out any
	if err := json.Unmarshal([]byte(mustJSON(v)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// taskFiles maps each file of the tasks directory to its content.
func taskFiles(t *testing.T, home string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(home, "tasks"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(home, "tasks", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = string(data)
	}
	return out
}

// A task file broken while the daemon is down is named, beside its line, once it restarts.
func TestRestartNamesTheBrokenFile(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	startDaemon(t, home).stop()
	broken := "apiVersion: harmflow/v1alpha1\nkind: Task\nmetadata:\n  id: [unclosed\n"
	if err := os.WriteFile(filepath.Join(home, "tasks", "broken.yaml"), []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	d := startDaemon(t, home)
	var listed map[string]any
	for _, task := range d.list("/tasks") {
		if task["id"] == "broken" {
			listed = task
		}
	}
	warnings, _ := listed["warnings"].([]any)
	if listed["invalid"] != true || len(warnings) != 1 {
		t.Fatalf("listed %v", listed)
	}
	w := warnings[0].(map[string]any)
	params, _ := w["params"].(map[string]any)
	message, _ := w["message"].(string)
	if w["messageKey"] != "task_file_error" || params["file"] != "broken.yaml" || params["detailKey"] != "yaml_syntax" ||
		!strings.HasPrefix(message, "broken.yaml: ") || !strings.Contains(message, "line ") {
		t.Errorf("the warning does not name the file and its line: %v", w)
	}
	view := d.call("GET", "/tasks/broken", nil, 200)
	errs, _ := view["validation"].(map[string]any)["errors"].([]any)
	if len(errs) != 1 {
		t.Fatalf("validation %v", view["validation"])
	}
	first := errs[0].(map[string]any)
	if p, _ := first["params"].(map[string]any); p["file"] != "broken.yaml" || first["line"] == nil {
		t.Errorf("the validation error does not name the file and its line: %v", first)
	}
}

// A save accepts a 5-field cron or a simple interval, and rejects a cron with a seconds field without writing a task
// file.
func TestScheduleFormatsOnSave(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	before := time.Now().Truncate(time.Minute)
	every := d.call("POST", "/tasks", map[string]any{"yaml": task("every-30m", "Check the inbox.",
		"  schedule:\n    interval: 30m\n    timezone: UTC\n")}, 201)
	after := time.Now().Truncate(time.Minute)
	// An interval counts from the minute the task was saved.
	next, err := time.Parse(time.RFC3339, fmt.Sprint(every["nextFireAt"]))
	if err != nil || next.Before(before.Add(30*time.Minute)) || next.After(after.Add(30*time.Minute)) {
		t.Errorf("interval: next firing %v (%v), want 30 minutes after the save", every["nextFireAt"], err)
	}

	weekdays := d.call("POST", "/tasks", map[string]any{"yaml": task("weekdays", "Write the standup notes.",
		"  schedule:\n    cron: \"0 9 * * 1-5\"\n    timezone: UTC\n")}, 201)
	next, err = time.Parse(time.RFC3339, fmt.Sprint(weekdays["nextFireAt"]))
	if day := next.UTC().Weekday(); err != nil || next.UTC().Hour() != 9 || next.Minute() != 0 ||
		day == time.Saturday || day == time.Sunday {
		t.Errorf("5-field cron: next firing %v (%v), want 09:00 UTC on a weekday", weekdays["nextFireAt"], err)
	}

	status, body := d.request("POST", "/tasks", map[string]any{"yaml": task("with-seconds", "Write the standup notes.",
		"  schedule:\n    cron: \"0 0 9 * * 1-5\"\n    timezone: UTC\n")}, nil)
	if status != 422 {
		t.Fatalf("6-field cron: status %d, want 422: %s", status, body)
	}
	var rejected struct {
		Error struct {
			Validation struct {
				Errors []struct {
					Path string `json:"path"`
				} `json:"errors"`
			} `json:"validation"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &rejected)
	var paths []string
	for _, e := range rejected.Error.Validation.Errors {
		paths = append(paths, e.Path)
	}
	if !slices.Contains(paths, "/spec/schedule/cron") {
		t.Errorf("6-field cron: errors at %v, want one at /spec/schedule/cron: %s", paths, body)
	}
	if _, err := os.Stat(filepath.Join(d.home, "tasks", "with-seconds.yaml")); !os.IsNotExist(err) {
		t.Errorf("a rejected save wrote the task file: %v", err)
	}
	if s, _ := d.request("GET", "/tasks/with-seconds", nil, nil); s != 404 {
		t.Errorf("a rejected save left a task: GET status %d, want 404", s)
	}
}

// The schedule preview and a save agree on each cron macro, on a macro in another case, and on a 5-field expression:
// both accept it, or both refuse it.
func TestCronMacrosAgreeOnPreviewAndSave(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	for i, c := range []struct {
		cron     string
		accepted bool
	}{
		{"@yearly", true}, {"@annually", true}, {"@monthly", true}, {"@weekly", true}, {"@daily", true},
		{"@midnight", true}, {"@hourly", true}, {"@DAILY", false}, {"0 9 * * 1-5", true},
	} {
		t.Run(c.cron, func(t *testing.T) {
			d := d.in(t)

			preview := d.call("POST", "/schedules/preview",
				map[string]any{"schedule": map[string]any{"cron": c.cron, "timezone": "UTC"}}, 200)
			occurrences, _ := preview["occurrences"].([]any)
			previewed := preview["error"] == nil && len(occurrences) > 0
			status, body := d.request("POST", "/tasks", map[string]any{"yaml": task(fmt.Sprintf("cron-%d", i), "Say hi.",
				"  enabled: false\n  schedule:\n    cron: \""+c.cron+"\"\n    timezone: UTC\n")}, nil)
			saved := status == 201
			if previewed != c.accepted || saved != c.accepted {
				t.Errorf("cron %q: preview accepted = %v (%v), save status %d (%s); want both accepted = %v",
					c.cron, previewed, preview, status, body, c.accepted)
			}
			if !c.accepted && status != 422 {
				t.Errorf("cron %q: save status %d, want 422", c.cron, status)
			}
		})
	}
}

// Saving a script task accepts each cron macro and a 5-field expression, and refuses a macro in another case with 422,
// writing no task file, as it does for any task. The tasks are disabled, so none fires while the test runs.
func TestScriptCronMacrosAgreeOnPreviewAndSave(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := startDaemon(t, home)
	for i, c := range []struct {
		cron     string
		accepted bool
	}{
		{"@yearly", true}, {"@annually", true}, {"@monthly", true}, {"@weekly", true}, {"@daily", true},
		{"@midnight", true}, {"@hourly", true}, {"@DAILY", false}, {"0 9 * * 1-5", true},
	} {
		t.Run(c.cron, func(t *testing.T) {
			d := d.in(t)

			id := fmt.Sprintf("script-cron-%d", i)
			status, body := d.request("POST", "/tasks", map[string]any{"yaml": scriptTask(id,
				"  enabled: false\n  script:\n    command: [/bin/echo, hi]\n  schedule:\n    cron: \""+c.cron+"\"\n    timezone: UTC\n")}, nil)
			if want := map[bool]int{true: 201, false: 422}[c.accepted]; status != want {
				t.Errorf("POST /tasks with cron %q: status %d (%s), want %d", c.cron, status, body, want)
			}
			_, err := os.Stat(filepath.Join(home, "tasks", id+".yaml"))
			if c.accepted && err != nil {
				t.Errorf("cron %q: the saved task has no file: %v", c.cron, err)
			}
			if !c.accepted && !os.IsNotExist(err) {
				t.Errorf("cron %q: a refused save wrote the task file: Stat = %v, want not exist", c.cron, err)
			}
		})
	}
}

// A script task whose cron is @daily is saved, imported, and loaded from its file at start, and each fires next at the
// coming midnight in its time zone, as any task does. An import leaves a script task disabled, and a disabled task has
// no next firing, so the imported one is enabled before it is read.
func TestScriptDailyMacroFiresAtMidnight(t *testing.T) {
	t.Parallel()
	const zone = "America/Sao_Paulo"
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	daily := "  script:\n    command: [/bin/echo, hi]\n  schedule:\n    cron: \"@daily\"\n    timezone: " + zone + "\n"
	home := t.TempDir()
	before := time.Now()
	d := startDaemon(t, home)
	d.call("POST", "/tasks", map[string]any{"yaml": scriptTask("saved", daily)}, 201)
	d.call("POST", "/tasks/import", map[string]any{"yaml": scriptTask("imported", daily)}, 201)
	d.stop()
	if err := os.WriteFile(filepath.Join(home, "tasks", "loaded.yaml"), []byte(scriptTask("loaded", daily)), 0o600); err != nil {
		t.Fatal(err)
	}
	d = startDaemon(t, home)
	d.call("POST", "/tasks/imported/enable", nil, 200)
	after := time.Now()
	// The midnight that follows an instant, in the task's time zone.
	midnightAfter := func(at time.Time) time.Time {
		y, m, day := at.In(loc).Date()
		return time.Date(y, m, day+1, 0, 0, 0, 0, loc)
	}
	for _, id := range []string{"saved", "imported", "loaded"} {
		got := d.call("GET", "/tasks/"+id, nil, 200)
		if got["type"] != "script" {
			t.Errorf("GET /tasks/%s: type %v, want script", id, got["type"])
		}
		next, err := time.Parse(time.RFC3339, fmt.Sprint(got["nextFireAt"]))
		// The midnight after the test began, or the one after it if a midnight passed while the test ran.
		if err != nil || (!next.Equal(midnightAfter(before)) && !next.Equal(midnightAfter(after))) {
			t.Errorf("GET /tasks/%s: next firing %v (%v), want %v in %s", id, got["nextFireAt"], err, midnightAfter(before), zone)
		}
	}
}

// A task whose cron is @daily is saved, imported, and loaded from its file at start, and each fires next at the coming
// midnight in its time zone.
func TestDailyMacroFiresAtMidnight(t *testing.T) {
	t.Parallel()
	const zone = "America/Sao_Paulo"
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	daily := "  schedule:\n    cron: \"@daily\"\n    timezone: " + zone + "\n"
	home := t.TempDir()
	before := time.Now()
	d := startDaemon(t, home)
	d.call("POST", "/tasks", map[string]any{"yaml": task("saved", "Say hi.", daily)}, 201)
	d.call("POST", "/tasks/import", map[string]any{"yaml": task("imported", "Say hi.", daily)}, 201)
	d.stop()
	if err := os.WriteFile(filepath.Join(home, "tasks", "loaded.yaml"), []byte(task("loaded", "Say hi.", daily)), 0o600); err != nil {
		t.Fatal(err)
	}
	d = startDaemon(t, home)
	after := time.Now()
	// The midnight that follows an instant, in the task's time zone.
	midnightAfter := func(at time.Time) time.Time {
		y, m, day := at.In(loc).Date()
		return time.Date(y, m, day+1, 0, 0, 0, 0, loc)
	}
	for _, id := range []string{"saved", "imported", "loaded"} {
		got := d.call("GET", "/tasks/"+id, nil, 200)
		next, err := time.Parse(time.RFC3339, fmt.Sprint(got["nextFireAt"]))
		// The midnight after the test began, or the one after it if a midnight passed while the test ran.
		if err != nil || (!next.Equal(midnightAfter(before)) && !next.Equal(midnightAfter(after))) {
			t.Errorf("%s: next firing %v (%v), want %v in %s", id, got["nextFireAt"], err, midnightAfter(before), zone)
		}
	}
}

type sseEvent struct {
	ID   int64
	Type string
	Data map[string]any
	Raw  []byte // the data line as the daemon wrote it
}

func (d *daemon) stream(t *testing.T, lastID int64) (<-chan sseEvent, func()) {
	req, _ := http.NewRequest("GET", d.base+"/events/stream", nil)
	req.Header.Set("Authorization", "Bearer "+d.token)
	if lastID > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(lastID, 10))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("stream: %v", err)
	}
	ch := make(chan sseEvent, 1000)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<22)
		var cur sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "id: "):
				cur.ID, _ = strconv.ParseInt(strings.TrimPrefix(line, "id: "), 10, 64)
			case strings.HasPrefix(line, "event: "):
				cur.Type = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				cur.Raw = []byte(strings.TrimPrefix(line, "data: "))
				_ = json.Unmarshal(cur.Raw, &cur.Data)
			case line == "" && cur.Type != "":
				ch <- cur
				cur = sseEvent{}
			}
		}
	}()
	return ch, func() { resp.Body.Close() }
}

// eventSchemaURL is the $id of contracts/schemas/event.schema.json.
const eventSchemaURL = "https://harmflow.com/schemas/v1alpha1/event.schema.json"

// eventSchema is contracts/schemas/event.schema.json, compiled once. Like the daemon's own validator, it checks the
// timestamp as a date-time.
var eventSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	f, err := os.Open(filepath.Join(repoRoot(), "contracts", "schemas", "event.schema.json"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	doc, err := jsonschema.UnmarshalJSON(f)
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource(eventSchemaURL, doc); err != nil {
		return nil, err
	}
	return c.Compile(eventSchemaURL)
})

// loggedEvent is an event as one of its sources holds it: an SSE frame, the replay the API serves, or a JSONL line.
type loggedEvent struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

// checkEvent checks one event's JSON against event.schema.json and returns its id and type.
func checkEvent(t *testing.T, source string, raw []byte) loggedEvent {
	t.Helper()
	s, err := eventSchema()
	if err != nil {
		t.Fatalf("compiling event.schema.json: %v", err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err == nil {
		err = s.Validate(doc)
	}
	if err != nil {
		t.Errorf("%s: an event does not fit event.schema.json: %v\n%s", source, err, raw)
	}
	var e loggedEvent
	_ = json.Unmarshal(raw, &e)
	return e
}

// checkFrame checks an SSE frame's data against the schema, and its id and event lines against its data.
func checkFrame(t *testing.T, e sseEvent) loggedEvent {
	t.Helper()
	got := checkEvent(t, "SSE", e.Raw)
	if got.ID != e.ID || got.Type != e.Type {
		t.Errorf("the frame's id %d and event %s differ from its data's %d and %s", e.ID, e.Type, got.ID, got.Type)
	}
	return got
}

// storedLog returns an execution's events from GET /executions/{executionId}/events and from the lines of
// logs/<execution>.jsonl, once both hold its execution.completed, each checked against event.schema.json.
func (d *daemon) storedLog(t *testing.T, executionID string) (api, jsonl []loggedEvent) {
	t.Helper()
	var replay struct {
		Events []json.RawMessage `json:"events"`
	}
	var lines [][]byte
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		status, body := d.request("GET", "/executions/"+executionID+"/events", nil, nil)
		if status != 200 {
			t.Fatalf("GET /executions/%s/events: %d %s", executionID, status, body)
		}
		if err := json.Unmarshal(body, &replay); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(d.home, "logs", executionID+".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		lines = bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n"))
		completed := []byte(`"type":"execution.completed"`)
		if bytes.Contains(body, completed) && bytes.Contains(data, completed) || time.Now().After(deadline) {
			break
		}
	}
	for _, raw := range replay.Events {
		api = append(api, checkEvent(t, "GET /executions/{executionId}/events", raw))
	}
	for _, line := range lines {
		jsonl = append(jsonl, checkEvent(t, executionID+".jsonl", line))
	}
	return api, jsonl
}

// throughCompletion is a source's events from its first, which must be execution.created, to its execution.completed,
// or its execution.needs_attention for a session that selected a work item and wrote no report. A notice of the end may
// follow it, so the sources are compared up to there.
func throughCompletion(t *testing.T, source string, events []loggedEvent) []loggedEvent {
	t.Helper()
	end := slices.IndexFunc(events, func(e loggedEvent) bool {
		return e.Type == "execution.completed" || e.Type == "execution.needs_attention"
	})
	if len(events) == 0 || events[0].Type != "execution.created" || end < 0 {
		t.Errorf("%s does not run from execution.created to execution.completed or execution.needs_attention: %v",
			source, events)
		return events
	}
	return events[:end+1]
}

// sameEvents reports a source whose events differ from what the client received, by id, type, or order.
func sameEvents(t *testing.T, source string, got, received []loggedEvent) {
	t.Helper()
	if !slices.Equal(got, received) {
		t.Errorf("%s holds other events than the client received:\n%v\nreceived:\n%v", source, got, received)
	}
}

// Live events over SSE, and the same events, in the same order, in the replay the API serves and in the JSONL log; a
// reconnection resumes after the last id.
func TestRunStreamAndReplay(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	d.call("POST", "/tasks", map[string]any{"yaml": task("streamed", "SCENARIO=report", "")}, 201)
	events, closeStream := d.stream(t, 0)
	run := d.call("POST", "/tasks/streamed/run", nil, 202)
	id := run["executionId"].(string)
	var seen []sseEvent
	var streamed []loggedEvent
	// The wait follows the run's pace: it fails once silence passes with no event of the execution, not at a fixed time
	// from the request. Under a full run's load the run's process starts, the stand-in's sleep, and the daemon's reads of
	// progress.jsonl took more than 20 seconds together, while the stream carried each event as the daemon emitted it.
	const silence = 20 * time.Second
	quiet := time.NewTimer(silence)
	defer quiet.Stop()
	last := "the run request"
	for done := false; !done; {
		select {
		case e, ok := <-events:
			if !ok {
				t.Fatalf("the stream closed; saw %d events", len(seen))
			}
			got := checkFrame(t, e)
			if e.Data["executionId"] == id {
				seen = append(seen, e)
				streamed = append(streamed, got)
				done = e.Type == "execution.completed"
				last = e.Type
				quiet.Reset(silence)
			}
		case <-quiet.C:
			t.Fatalf("no event of the execution in %v since %s; saw %d events and no execution.completed", silence, last, len(seen))
		}
	}
	closeStream()
	types := map[string]bool{}
	for _, e := range seen {
		types[e.Type] = true
	}
	for _, want := range []string{"execution.created", "execution.started", "harness.started", "tool.started", "tool.completed",
		"harness.message", "test.completed", "pull_request.created", "execution.completed"} {
		if !types[want] {
			t.Errorf("SSE lacked %s", want)
		}
	}
	x := d.waitStatus(id, "completed")
	if x["pullRequestUrl"] != "https://github.com/o/r/pull/4" || x["testsStatus"] != "passed" {
		t.Errorf("execution %v", x)
	}
	// harmflow-app#39: the record and the API carry the attempt's usage, at the cost the CLI reported.
	usage, _ := x["attempts"].([]any)[0].(map[string]any)["usage"].(map[string]any)
	if usage["status"] != "reported" || usage["costSource"] != "reported" || usage["costUsd"] != 0.0364015 ||
		tokensOf(usage)["output"] != float64(866) || usage["models"].([]any)[0].(map[string]any)["price"] == nil {
		t.Errorf("usage %v", usage)
	}
	// The JSONL log is one file per execution; it and the replay agree with the stream event for event.
	api, jsonl := d.storedLog(t, id)
	received := throughCompletion(t, "the stream", streamed)
	sameEvents(t, "GET /executions/{executionId}/events", throughCompletion(t, "the replay", api), received)
	sameEvents(t, id+".jsonl", throughCompletion(t, id+".jsonl", jsonl), received)
	// Reconnecting after the third event delivers only the later ones.
	again, closeAgain := d.stream(t, seen[2].ID)
	defer closeAgain()
	first := <-again
	checkFrame(t, first)
	if first.ID <= seen[2].ID {
		t.Errorf("reconnect replayed %d, already received %d", first.ID, seen[2].ID)
	}
}

// A client that disconnects while an execution runs, and reconnects with Last-Event-ID set to the last event it
// received, receives every event emitted while it was away, in order, once each and with no replay_gap, and then live
// ones. What it received in the end is the stored log.
func TestReconnectionIsLossless(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	// With no notice, the stored log ends at execution.completed, so it can equal what the client received whole.
	d.call("POST", "/tasks", map[string]any{"yaml": task("ticking", "SCENARIO=ticks",
		"  notifications:\n    native:\n      events: []\n")}, 201)
	events, closeStream := d.stream(t, 0)
	id := d.call("POST", "/tasks/ticking/run", nil, 202)["executionId"].(string)
	var received []loggedEvent
	var lastID int64
	receive := func(e sseEvent) loggedEvent {
		if e.Type == "replay_gap" {
			t.Fatalf("replay_gap: %s", e.Raw)
		}
		got := checkFrame(t, e)
		lastID = max(lastID, e.ID)
		if e.Data["executionId"] == id {
			received = append(received, got)
		}
		return got
	}

	// 1. The client receives the execution's first events, up to its first message.
	timeout := time.After(20 * time.Second)
	for first := false; !first; {
		select {
		case e, ok := <-events:
			if !ok {
				t.Fatal("the stream closed")
			}
			got := receive(e)
			first = got.Type == "harness.message" && e.Data["executionId"] == id
		case <-timeout:
			t.Fatalf("no message of the execution; received %v", received)
		}
	}
	// 2. It disconnects, keeping what was already on its way, while the execution goes on emitting.
	closeStream()
	for e := range events {
		receive(e)
	}
	var missed []loggedEvent
	for deadline := time.Now().Add(20 * time.Second); len(missed) < 2; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the execution emitted %v after event %d, want at least two events", missed, lastID)
		}
		missed = d.eventsAfter(t, id, lastID)
	}
	if slices.ContainsFunc(missed, func(e loggedEvent) bool { return e.Type == "execution.completed" }) {
		t.Fatalf("the execution ended while the client was away, so no event can be live: %v", missed)
	}

	// 3. It reconnects. The daemon subscribed it before answering, so an event the log does not hold yet is live.
	again, closeAgain := d.stream(t, lastID)
	defer closeAgain()
	reconnectedAt := lastID
	if held := d.eventsAfter(t, id, lastID); len(held) > 0 {
		reconnectedAt = held[len(held)-1].ID
	}
	before := len(received)
	timeout = time.After(20 * time.Second)
	for done := false; !done; {
		select {
		case e, ok := <-again:
			if !ok {
				t.Fatal("the stream closed after the reconnection")
			}
			got := receive(e)
			done = got.Type == "execution.completed" && e.Data["executionId"] == id
		case <-timeout:
			t.Fatalf("no execution.completed after the reconnection; received %v", received[before:])
		}
	}

	// 4. Every event emitted while it was away arrived, in order and once each, then at least one live event.
	for i := 1; i < len(received); i++ {
		if received[i].ID <= received[i-1].ID {
			t.Errorf("event %d arrived after event %d", received[i].ID, received[i-1].ID)
		}
	}
	if again := received[before:]; len(again) < len(missed) || !slices.Equal(again[:len(missed)], missed) {
		t.Errorf("after the reconnection the client received %v, want the missed %v first", again, missed)
	}
	if received[len(received)-1].ID <= reconnectedAt {
		t.Errorf("no live event: the last one received, %d, was already in the log at %d", received[len(received)-1].ID,
			reconnectedAt)
	}
	api, jsonl := d.storedLog(t, id)
	sameEvents(t, "GET /executions/{executionId}/events", api, received)
	sameEvents(t, id+".jsonl", jsonl, received)
}

// eventsAfter is the execution's stored events after an id, by id and type.
func (d *daemon) eventsAfter(t *testing.T, executionID string, after int64) []loggedEvent {
	t.Helper()
	status, body := d.request("GET", fmt.Sprintf("/executions/%s/events?after=%d", executionID, after), nil, nil)
	var replay struct {
		Events []loggedEvent `json:"events"`
	}
	if err := json.Unmarshal(body, &replay); status != 200 || err != nil {
		t.Fatalf("GET /executions/%s/events: %d %v %s", executionID, status, err, body)
	}
	return replay.Events
}

// A running execution's detail and its row in the list give its current step and when it started, and no field of
// either speaks of a percentage or of progress.
func TestRunningExecutionShowsStepAndStart(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	d.call("POST", "/tasks", map[string]any{"yaml": task("steady", "SCENARIO=slow", "  execution:\n    cancelGraceSeconds: 1\n")}, 201)
	id := d.call("POST", "/tasks/steady/run", nil, 202)["executionId"].(string)
	d.waitStatus(id, "running")
	// The execution reads running before its harness's first line names a step.
	views := map[string]map[string]any{}
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		views["GET /executions/{executionId}"] = d.call("GET", "/executions/"+id, nil, 200)
		views["its row in GET /executions"] = nil
		for _, row := range d.list("/executions?taskId=steady") {
			if row["id"] == id {
				views["its row in GET /executions"] = row
			}
		}
		if stepOf(views["GET /executions/{executionId}"]) != "" && stepOf(views["its row in GET /executions"]) != "" {
			break
		}
	}
	for name, view := range views {
		if view["status"] != "running" || stepOf(view) == "" {
			t.Errorf("%s: status %v, current step %q", name, view["status"], stepOf(view))
		}
		if started, _ := view["startedAt"].(string); started == "" {
			t.Errorf("%s: no startedAt", name)
		} else if _, err := time.Parse(time.RFC3339Nano, started); err != nil {
			t.Errorf("%s: startedAt %q: %v", name, started, err)
		}
		if keys := progressKeys(view, ""); len(keys) > 0 {
			t.Errorf("%s has %v", name, keys)
		}
	}
	d.call("POST", "/executions/"+id+"/cancel", nil, 202)
	d.waitStatus(id, "cancelled")
}

// A running script execution's detail and its row in the list give its current step, the daemon's text naming the
// program with its key, and when it started, and no field of either speaks of a percentage or of progress. The program
// runs until the test creates a file, once it has read both views.
func TestScriptRunningExecutionShowsStepAndStart(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	release := filepath.Join(t.TempDir(), "release")
	d.call("POST", "/tasks", map[string]any{"yaml": scriptTask("steady", fmt.Sprintf(
		"  script:\n    command: [/bin/sh, -c, \"while [ ! -e %s ]; do sleep 0.1; done\"]\n", release))}, 201)
	id := d.call("POST", "/tasks/steady/run", nil, 202)["executionId"].(string)
	d.waitStatus(id, "running")
	views := map[string]map[string]any{}
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		views["GET /executions/{executionId}"] = d.call("GET", "/executions/"+id, nil, 200)
		views["its row in GET /executions"] = nil
		for _, row := range d.list("/executions?taskId=steady") {
			if row["id"] == id {
				views["its row in GET /executions"] = row
			}
		}
		if stepOf(views["GET /executions/{executionId}"]) != "" && stepOf(views["its row in GET /executions"]) != "" {
			break
		}
	}
	for name, view := range views {
		params, _ := view["currentStepParams"].(map[string]any)
		if view["status"] != "running" || stepOf(view) != "Running sh" || view["currentStepKey"] != "step_running_program" ||
			params["program"] != "sh" {
			t.Errorf("%s: status %v, current step %q, key %v, params %v; want running, %q, step_running_program, program sh",
				name, view["status"], stepOf(view), view["currentStepKey"], view["currentStepParams"], "Running sh")
		}
		if started, _ := view["startedAt"].(string); started == "" {
			t.Errorf("%s: no startedAt", name)
		} else if _, err := time.Parse(time.RFC3339Nano, started); err != nil {
			t.Errorf("%s: startedAt %q: %v", name, started, err)
		}
		if keys := progressKeys(view, ""); len(keys) > 0 {
			t.Errorf("%s has %v", name, keys)
		}
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.waitStatus(id, "completed")
}

// stepOf is the current step of an execution's view, empty when it has none.
func stepOf(view map[string]any) string {
	s, _ := view["currentStep"].(string)
	return s
}

// progressKeys lists the keys of a decoded JSON value, at any depth, whose name contains "percent" or "progress".
func progressKeys(v any, path string) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if name := strings.ToLower(k); strings.Contains(name, "percent") || strings.Contains(name, "progress") {
				out = append(out, path+"/"+k)
			}
			out = append(out, progressKeys(x, path+"/"+k)...)
		}
	case []any:
		for i, x := range t {
			out = append(out, progressKeys(x, path+"/"+strconv.Itoa(i))...)
		}
	}
	return out
}

// The raw output of a completed execution is what the CLI printed, stdout and stderr, with the token it contained
// redacted.
func TestRawOutputRedacted(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	d.call("POST", "/tasks", map[string]any{"yaml": task("leaky", "SCENARIO=secret", "")}, 201)
	id := d.call("POST", "/tasks/leaky/run", nil, 202)["executionId"].(string)
	d.waitStatus(id, "completed")
	out := d.call("GET", "/executions/"+id+"/output", nil, 200)
	attempts, _ := out["attempts"].([]any)
	if len(attempts) != 1 || out["logExpired"] != false {
		t.Fatalf("output %v", out)
	}
	a := attempts[0].(map[string]any)
	text, _ := a["text"].(string)
	if a["attempt"] != float64(1) || a["harness"] != "claude-code" || a["offset"] != float64(0) {
		t.Errorf("attempt %v harness %v offset %v", a["attempt"], a["harness"], a["offset"])
	}
	// The result line becomes events, never harness.output: finding it proves this is the capture.
	for _, want := range []string{`"type":"result"`, "warning: signing in with [REDACTED]", "Pushed with [REDACTED]"} {
		if !strings.Contains(text, want) {
			t.Errorf("the capture lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "ghp_") {
		t.Errorf("the token survived:\n%s", text)
	}
	// The record the API serves keeps the command and the final text, redacted, in its detail and list.
	detail, _ := json.Marshal(d.call("GET", "/executions/"+id, nil, 200))
	status, list := d.request("GET", "/executions?taskId=leaky", nil, nil)
	if status != 200 {
		t.Fatalf("list: status %d: %s", status, list)
	}
	for name, body := range map[string]string{"detail": string(detail), "list": string(list)} {
		if strings.Contains(body, "ghp_") || !strings.Contains(body, "Pushed with [REDACTED]") {
			t.Errorf("the execution %s keeps the token or lost the summary:\n%s", name, body)
		}
	}
	if !strings.Contains(string(detail), "git push https://x-access-token:[REDACTED]@github.com/o/r") {
		t.Errorf("the detail lacks the redacted command:\n%s", detail)
	}
	if status, _ := d.request("GET", "/executions/no-such-execution/output", nil, nil); status != 404 {
		t.Errorf("an unknown execution answered %d", status)
	}
}

// leakedPiece is the first piece of the secret, of eight characters or more, that text holds, or empty when it holds
// none. Any longer piece holds one of eight, so those are the ones searched.
func leakedPiece(text, secret string) string {
	for i := 0; i+8 <= len(secret); i++ {
		if piece := secret[i : i+8]; strings.Contains(text, piece) {
			return piece
		}
	}
	return ""
}

// A credential the harness printed reaches the live stream, and the replay the API serves after the run, only as
// [REDACTED]: no frame of the execution and no replayed event holds any piece of it, and the replay holds the same
// events, redacted text included, as the frames the client received.
func TestStreamAndReplayCarryTheCredentialRedacted(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	// The token the stand-in's secret scenario prints, built here, so no token-shaped literal is in the repository.
	secret := "ghp_" + strings.Repeat("x", 36)
	d.call("POST", "/tasks", map[string]any{"yaml": task("leaky-stream", "SCENARIO=secret", "")}, 201)
	events, closeStream := d.stream(t, 0)
	defer closeStream()
	id := d.call("POST", "/tasks/leaky-stream/run", nil, 202)["executionId"].(string)
	live := map[int64]map[string]any{}
	redacted := 0
	// The wait follows the run's pace, as in TestRunStreamAndReplay.
	const silence = 20 * time.Second
	quiet := time.NewTimer(silence)
	defer quiet.Stop()
	last := "the run request"
	for done := false; !done; {
		select {
		case e, ok := <-events:
			if !ok {
				t.Fatalf("the stream closed; saw %d events of the execution", len(live))
			}
			if e.Data["executionId"] != id {
				continue
			}
			checkFrame(t, e)
			if piece := leakedPiece(string(e.Raw), secret); piece != "" {
				t.Errorf("the %s frame %d holds %q of the credential: %s", e.Type, e.ID, piece, e.Raw)
			}
			if bytes.Contains(e.Raw, []byte("[REDACTED]")) {
				redacted++
			}
			live[e.ID] = e.Data
			done = e.Type == "execution.completed"
			last = e.Type
			quiet.Reset(silence)
		case <-quiet.C:
			t.Fatalf("no event of the execution in %v since %s; saw %d events and no execution.completed", silence, last,
				len(live))
		}
	}
	if redacted == 0 {
		t.Errorf("no frame of the execution holds [REDACTED]: the credential's text was not relayed")
	}

	d.storedLog(t, id) // waits until the replay holds the execution's end
	status, body := d.request("GET", "/executions/"+id+"/events", nil, nil)
	var replay struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(body, &replay); status != 200 || err != nil {
		t.Fatalf("GET /executions/%s/events: %d %v %s", id, status, err, body)
	}
	if piece := leakedPiece(string(body), secret); piece != "" {
		t.Errorf("GET /executions/%s/events holds %q of the credential: %s", id, piece, body)
	}
	replayed := 0
	for _, e := range replay.Events {
		n, _ := e["id"].(float64)
		frame, ok := live[int64(n)]
		if !ok {
			continue
		}
		replayed++
		if !reflect.DeepEqual(e, frame) {
			t.Errorf("GET /executions/%s/events: event %d = %v, want the live frame's %v", id, int64(n), e, frame)
		}
	}
	if replayed != len(live) {
		t.Errorf("GET /executions/%s/events replays %d of the %d events the stream carried", id, replayed, len(live))
	}
}

// What the daemon hands a harness — its arguments, its standard input, its environment, and the execution's
// context.json — holds no local API token. The environment holds HarmFlow's four identifiers and no other HARMFLOW_*
// variable, not even one the daemon itself was started with.
func TestHarnessIsHandedNoAPIToken(t *testing.T) {
	t.Parallel()
	const own = "HARMFLOW_ITEST_DAEMON_ONLY"
	d := startDaemon(t, t.TempDir(), own+"=set")
	if d.token == "" {
		t.Fatal("the daemon gave the tests' client no token to look for")
	}
	d.call("PUT", "/harnesses/claude-code", map[string]any{"path": recordingStandIn(t, "fake-claude", "claude")}, 200)
	d.call("POST", "/tasks", map[string]any{"yaml": task("handed", "Say hi.", "")}, 201)
	x := d.completedRun("handed")

	contextJSON, err := os.ReadFile(filepath.Join(x["executionDir"].(string), "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"its arguments": strings.Join(recordedArgs(t, x), "\x00"), "its standard input": recorded(t, x, "stdin"),
		"its environment": recorded(t, x, "env"), "context.json": string(contextJSON),
	} {
		if strings.Contains(text, d.token) {
			t.Errorf("the harness was handed the API token in %s", name)
		}
	}

	env := recordedEnv(t, x)
	want := map[string]string{"HARMFLOW_EXECUTION_ID": x["id"].(string), "HARMFLOW_TASK_ID": "handed",
		"HARMFLOW_EXECUTION_DIR": "", "HARMFLOW_WORKSPACE": ""}
	for k, v := range env {
		if !strings.HasPrefix(k, "HARMFLOW_") {
			continue
		}
		w, ok := want[k]
		switch {
		case !ok:
			t.Errorf("the harness's environment holds %s=%s, want only HarmFlow's four identifiers", k, v)
		case v == "" || w != "" && v != w:
			t.Errorf("the harness's environment holds %s=%q, want %q", k, v, cmp.Or(w, "a value"))
		}
	}
	for k := range want {
		if _, ok := env[k]; !ok {
			t.Errorf("the harness's environment lacks %s", k)
		}
	}
}

// The daemon applies log retention on its own when it starts, and deletes a log older than the default 30 days. The
// execution is still served with its pull request and its attempt, and its events read as expired.
func TestRetentionExpiresTheLogAtStart(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := startDaemon(t, home)
	d.call("POST", "/tasks", map[string]any{"yaml": task("aged", "SCENARIO=report", "")}, 201)
	id := d.call("POST", "/tasks/aged/run", nil, 202)["executionId"].(string)
	d.waitStatus(id, "completed")
	// A stopped daemon writes nothing more to the log, so it keeps the age set here.
	d.stop()
	logFile := filepath.Join(home, "logs", id+".jsonl")
	files := []string{logFile, filepath.Join(home, "logs", id, "attempt-1.raw"), filepath.Join(home, "runs", id)}
	for _, f := range files {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("before retention: %v", err)
		}
	}
	aged := time.Now().Add(-31 * 24 * time.Hour)
	if err := os.Chtimes(logFile, aged, aged); err != nil {
		t.Fatal(err)
	}
	d2 := startDaemon(t, home)
	// Retention runs in a goroutine at start, so the expiry shows up a little later.
	var x map[string]any
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if x = d2.call("GET", "/executions/"+id, nil, 200); x["logExpired"] == true {
			break
		}
	}
	if x["logExpired"] != true {
		t.Fatalf("the daemon did not expire the 31-day-old log: logExpired %v", x["logExpired"])
	}
	for _, f := range files {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("%s outlived retention: %v", f, err)
		}
	}
	attempts, _ := x["attempts"].([]any)
	if x["status"] != "completed" || x["workItem"] != "o/r#3" || x["pullRequestUrl"] != "https://github.com/o/r/pull/4" ||
		len(attempts) != 1 {
		t.Fatalf("the record lost what outlives an expired log: %v", x)
	}
	if a, _ := attempts[0].(map[string]any); a["harness"] != "claude-code" || a["outcome"] != "succeeded" {
		t.Errorf("the record lost its attempt: %v", a)
	}
	events := d2.call("GET", "/executions/"+id+"/events", nil, 200)
	if list, ok := events["events"].([]any); !ok || len(list) != 0 || events["logExpired"] != true {
		t.Errorf("the expired execution's events: %v", events)
	}
}

// Claude Code selects a work item and exhausts its quota; Codex finishes the same execution, in the same workspace and
// on the same work item. The stand-ins write no report, so the execution that selected the item needs attention
// (harmflow-app#1187).
func TestFailoverAcrossHarnesses(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	_ = os.MkdirAll(filepath.Join(d.home, "codex"), 0o700)
	_ = os.WriteFile(filepath.Join(d.home, "codex", "config.toml"), []byte("model = \"gpt-from-config\"\n"), 0o600)
	const prompt = "SCENARIO=quota ITEM=o/r#11"
	d.call("POST", "/tasks", map[string]any{"yaml": task("failover", prompt,
		"    fallback:\n      candidates:\n        - provider: codex\n")}, 201)
	run := d.call("POST", "/tasks/failover/run", nil, 202)
	x := d.waitStatus(run["executionId"].(string), "completed", "needs_attention", "failed")
	attempts := x["attempts"].([]any)
	if x["status"] != "needs_attention" || x["errorKey"] != "report_missing" || len(attempts) != 2 {
		t.Fatalf("status %v attempts %v error %v", x["status"], attempts, x["errorMessage"])
	}
	a1, a2 := attempts[0].(map[string]any), attempts[1].(map[string]any)
	if a1["harness"] != "claude-code" || a1["outcome"] != "quota_exhausted" || a2["harness"] != "codex" || a2["outcome"] != "succeeded" {
		t.Errorf("attempts %v %v", a1, a2)
	}
	// Claude Code's init line names its model; Codex's stream names none, and neither names its effort, so those are
	// absent, and the configured default is kept apart, never in their place.
	if a1["model"] != "claude-haiku-4-5-20251001" || a2["model"] != nil || a1["effort"] != nil || a2["effort"] != nil ||
		a1["configuredModel"] != "default" || a2["configuredModel"] != "default" ||
		a2["configuredEffort"] != "default" {
		t.Errorf("models and efforts: %v %v", a1, a2)
	}
	if x["model"] != nil {
		t.Errorf("the execution's model %v is not its current attempt's", x["model"])
	}
	// The replay and the JSONL log hold the same events, each fitting event.schema.json.
	id := run["executionId"].(string)
	events, jsonl := d.storedLog(t, id)
	sameEvents(t, id+".jsonl", throughCompletion(t, id+".jsonl", jsonl), throughCompletion(t, "the replay", events))
	var order []string
	for _, e := range events {
		switch e.Type {
		case "harness.quota_exhausted", "harness.switched", "harness.started":
			order = append(order, e.Type)
		}
	}
	if strings.Join(order, ",") != "harness.started,harness.quota_exhausted,harness.switched,harness.started" {
		t.Errorf("visible switch: %v", order)
	}
	// harmflow-app#39: each attempt keeps its own usage. Claude Code stopped before its result line, so its count is
	// partial; Codex ran the model its configuration sets, which the price table does not know.
	u1, _ := a1["usage"].(map[string]any)
	u2, _ := a2["usage"].(map[string]any)
	if u1["status"] != "partial" || u1["costUsd"] != nil || tokensOf(u1)["cacheWriteLong"] != float64(11511) {
		t.Errorf("attempt 1 usage: %v", u1)
	}
	if u2["status"] != "reported" || u2["modelSource"] != "config" || u2["costSource"] != "unpriced" ||
		tokensOf(u2)["input"] != float64(160035-135680) || tokensOf(u2)["cacheRead"] != float64(135680) {
		t.Errorf("attempt 2 usage: %v", u2)
	}
	if m := u2["models"].([]any)[0].(map[string]any); m["model"] != "gpt-from-config" {
		t.Errorf("attempt 2 model: %v", m)
	}
	// Each attempt keeps the prompt it sent and its own session context, under the contract's names.
	c1, _ := a1["sessionContext"].(string)
	c2, _ := a2["sessionContext"].(string)
	if a1["prompt"] != prompt || a2["prompt"] != prompt {
		t.Errorf("prompts %q and %q", a1["prompt"], a2["prompt"])
	}
	if !strings.HasPrefix(c1, "This session is run by HarmFlow") || strings.Contains(c1, "continuing the same execution") ||
		!strings.Contains(c2, "continuing the same execution") {
		t.Errorf("session contexts:\n%s\n---\n%s", c1, c2)
	}
	// harmflow-app#308: the second attempt works in the first one's workspace, and on its work item, which the
	// context.json it got names as the first attempt's.
	workspace := func(context string) string {
		_, rest, _ := strings.Cut(context, "\nWorkspace: ")
		path, _, _ := strings.Cut(rest, "\n")
		return path
	}
	if w1, w2 := workspace(c1), workspace(c2); w1 == "" || w2 != w1 || x["workspacePath"] != w1 {
		t.Errorf("workspaces %q and %q, the execution's %v; want one", w1, w2, x["workspacePath"])
	}
	dir, _ := x["executionDir"].(string)
	data, err := os.ReadFile(filepath.Join(dir, "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ctx struct {
		Execution struct {
			Attempt int `json:"attempt"`
		} `json:"execution"`
		Paths struct {
			Workspace string `json:"workspace"`
		} `json:"paths"`
		PreviousAttempts []struct {
			Number    int `json:"number"`
			WorkItems []struct {
				Key string `json:"key"`
			} `json:"workItems"`
		} `json:"previousAttempts"`
	}
	if err := json.Unmarshal(data, &ctx); err != nil {
		t.Fatal(err)
	}
	prev := ctx.PreviousAttempts
	if ctx.Execution.Attempt != 2 || ctx.Paths.Workspace != workspace(c1) || len(prev) != 1 || prev[0].Number != 1 ||
		len(prev[0].WorkItems) != 1 || prev[0].WorkItems[0].Key != "o/r#11" || x["workItem"] != "o/r#11" {
		t.Errorf("the second attempt's context.json does not give it the first one's workspace %q and work item o/r#11 "+
			"(the execution's is %v):\n%s", workspace(c1), x["workItem"], data)
	}
}

// harmflow-app#214: Claude Code writes partial.txt from the shell, which its stream does not report, then exhausts its
// quota. The first attempt's checkpoint lists the file, found in the plain workspace by its modification time, though
// the execution's changedFiles, which the harness reported, do not. Codex's session context, composed before its
// attempt started, names the file and says what the scan cannot see.
func TestFailoverCheckpointListsAShellWrittenFile(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	d.call("POST", "/tasks", map[string]any{"yaml": task("checkpoint", "SCENARIO=quota PARTIAL=1",
		"    fallback:\n      candidates:\n        - provider: codex\n")}, 201)
	run := d.call("POST", "/tasks/checkpoint/run", nil, 202)
	x := d.waitStatus(run["executionId"].(string), "completed", "failed")
	attempts, _ := x["attempts"].([]any)
	if x["status"] != "completed" || len(attempts) != 2 {
		t.Fatalf("status %v attempts %v error %v", x["status"], attempts, x["errorMessage"])
	}
	a1, a2 := attempts[0].(map[string]any), attempts[1].(map[string]any)
	cp, _ := a1["checkpoint"].(map[string]any)
	files, _ := cp["files"].([]any)
	if len(files) != 1 || cp["scanned"] != true || cp["scanLimited"] != nil || cp["more"] != nil {
		t.Fatalf("the first attempt's checkpoint = %v, want partial.txt alone, scanned", cp)
	}
	if f, _ := files[0].(map[string]any); f["path"] != "partial.txt" || f["status"] != "modified" {
		t.Errorf("the checkpoint's file = %v, want partial.txt modified", f)
	}
	if a2["checkpoint"] != nil {
		t.Errorf("the last attempt's checkpoint = %v, want none: no switch followed it", a2["checkpoint"])
	}
	if changed, _ := x["changedFiles"].([]any); slices.Contains(changed, any("partial.txt")) {
		t.Errorf("changedFiles %v hold partial.txt, which the fake harness never reports", changed)
	}
	c2, _ := a2["sessionContext"].(string)
	for _, s := range []string{"partial.txt (modified)", "a file it deleted, or one whose modification time was kept, is not listed"} {
		if !strings.Contains(c2, s) {
			t.Errorf("Codex's session context does not hold %q:\n%s", s, c2)
		}
	}
}

// harmflow-app#609: Claude Code prints a message that holds a token, writes partial.txt from the shell, then exhausts
// its quota. The record on disk, as Codex's attempt starts, has the first attempt's checkpoint with the file and the
// partial output, its last message with the token redacted. The attempt on Codex, which no switch follows, has none.
func TestFailoverCheckpointKeepsThePartialOutput(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	d.call("POST", "/tasks", map[string]any{"yaml": task("partial-output", "SCENARIO=quota PARTIAL=1 MESSAGE=1 CODEX=record",
		"    fallback:\n      candidates:\n        - provider: codex\n")}, 201)
	id := d.call("POST", "/tasks/partial-output/run", nil, 202)["executionId"].(string)
	x := d.waitStatus(id, "completed", "failed")
	attempts, _ := x["attempts"].([]any)
	if x["status"] != "completed" || len(attempts) != 2 {
		t.Fatalf("status %v attempts %v error %v", x["status"], attempts, x["errorMessage"])
	}
	data, err := os.ReadFile(filepath.Join(d.home, "runs", id, "record-at-start.json"))
	if err != nil {
		t.Fatalf("Codex's attempt kept no copy of the record on disk as it started: %v", err)
	}
	var atStart struct {
		Attempts []struct {
			Checkpoint *struct {
				Files []struct {
					Path   string `json:"path"`
					Status string `json:"status"`
				} `json:"files"`
				LastMessage string `json:"lastMessage"`
			} `json:"checkpoint"`
		} `json:"attempts"`
	}
	if err := json.Unmarshal(data, &atStart); err != nil || len(atStart.Attempts) == 0 || atStart.Attempts[0].Checkpoint == nil {
		t.Fatalf("the record on disk as Codex's attempt started has no checkpoint on the first attempt (%v):\n%s", err, data)
	}
	cp := atStart.Attempts[0].Checkpoint
	if len(cp.Files) != 1 || cp.Files[0].Path != "partial.txt" || cp.Files[0].Status != "modified" {
		t.Errorf("the checkpoint's files on disk = %+v, want partial.txt modified", cp.Files)
	}
	const want = "Wrote half of partial.txt with [REDACTED]"
	if cp.LastMessage != want {
		t.Errorf("the checkpoint's last message on disk = %q, want %q", cp.LastMessage, want)
	}
	if strings.Contains(string(data), "ghp_") {
		t.Errorf("the token survived in the record on disk:\n%s", data)
	}
	a1, a2 := attempts[0].(map[string]any), attempts[1].(map[string]any)
	if c, _ := a1["checkpoint"].(map[string]any); c["lastMessage"] != want {
		t.Errorf("GET /executions/%s gives the first attempt's checkpoint %v, want its last message %q", id, c, want)
	}
	if a2["checkpoint"] != nil {
		t.Errorf("the last attempt's checkpoint = %v, want none: no switch followed it", a2["checkpoint"])
	}
}

// A failover whose attempts both reported their usage. Claude Code's cost is the one its CLI printed; Codex's, at the
// model its configuration sets, is estimated from the price table and stamped on the attempt.
func TestFailoverCostsReportedAndEstimated(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	_ = os.MkdirAll(filepath.Join(d.home, "codex"), 0o700)
	_ = os.WriteFile(filepath.Join(d.home, "codex", "config.toml"), []byte("model = \"gpt-5.6-terra\"\n"), 0o600)
	d.call("POST", "/tasks", map[string]any{"yaml": task("costs", "SCENARIO=quotausage",
		"    fallback:\n      candidates:\n        - provider: codex\n")}, 201)
	run := d.call("POST", "/tasks/costs/run", nil, 202)
	x := d.waitStatus(run["executionId"].(string), "completed", "failed")
	attempts := x["attempts"].([]any)
	if x["status"] != "completed" || len(attempts) != 2 {
		t.Fatalf("status %v attempts %v error %v", x["status"], attempts, x["errorMessage"])
	}
	a1, a2 := attempts[0].(map[string]any), attempts[1].(map[string]any)
	if a1["harness"] != "claude-code" || a1["outcome"] != "quota_exhausted" || a2["harness"] != "codex" {
		t.Fatalf("attempts %v %v", a1, a2)
	}
	u1, _ := a1["usage"].(map[string]any)
	if u1["status"] != "reported" || u1["costSource"] != "reported" || u1["costUsd"] != 0.0364015 ||
		tokensOf(u1)["cacheWriteLong"] != float64(12752) || tokensOf(u1)["output"] != float64(866) {
		t.Errorf("attempt 1 usage: %v", u1)
	}
	u2, _ := a2["usage"].(map[string]any)
	m2, _ := u2["models"].([]any)[0].(map[string]any)
	cost, _ := u2["costUsd"].(float64)
	if u2["status"] != "reported" || u2["costSource"] != "estimated" || cost <= 0 || u2["pricesAsOf"] == "" ||
		u2["modelSource"] != "config" || m2["model"] != "gpt-5.6-terra" || m2["price"] == nil ||
		tokensOf(u2)["input"] != float64(160035-135680) {
		t.Errorf("attempt 2 usage: %v", u2)
	}
	// The replay and the JSONL log hold the same events, each fitting event.schema.json.
	id := run["executionId"].(string)
	events, jsonl := d.storedLog(t, id)
	sameEvents(t, id+".jsonl", throughCompletion(t, id+".jsonl", jsonl), throughCompletion(t, "the replay", events))
}

// A harness that exits on its own with a quota failure leaves a background process that redirects its output, and the
// execution fails over. The process is ended before the second attempt starts, and the log names it as left running.
func TestFailoverEndsWhatTheFirstAttemptLeft(t *testing.T) {
	needProcessTable(t)
	d := startDaemon(t, t.TempDir())
	d.call("POST", "/tasks", map[string]any{"yaml": task("leftover", "SCENARIO=leftover",
		"    fallback:\n      candidates:\n        - provider: codex\n  execution:\n    cancelGraceSeconds: 1\n")}, 201)
	run := d.call("POST", "/tasks/leftover/run", nil, 202)
	id := run["executionId"].(string)
	x := d.waitStatus(id, "completed", "failed")
	left := readPid(t, filepath.Join(x["executionDir"].(string), "leftover.pid"))
	t.Cleanup(func() {
		if !gone(left) {
			_ = syscall.Kill(left, syscall.SIGKILL)
		}
	})
	attempts := x["attempts"].([]any)
	if x["status"] != "completed" || len(attempts) != 2 {
		t.Fatalf("status %v attempts %v error %v", x["status"], attempts, x["errorMessage"])
	}
	if a1 := attempts[0].(map[string]any); a1["harness"] != "claude-code" || a1["outcome"] != "quota_exhausted" {
		t.Errorf("attempt 1 %v", a1)
	}
	if !gone(left) {
		t.Errorf("the background process %d the first attempt left survived the execution", left)
	}
	// The ended process is named before the second harness starts: the daemon names only a process it saw gone.
	var order []string
	for _, raw := range d.waitEvent(id, "execution.completed")["events"].([]any) {
		ev := raw.(map[string]any)
		p, _ := ev["payload"].(map[string]any)
		msg, _ := ev["message"].(string)
		switch {
		case ev["type"] == "harness.started":
			order = append(order, "harness.started")
		case ev["type"] == "process.ended" && p["pid"] == float64(left):
			if p["executable"] != "sleep" || ev["messageKey"] != "process_left_ended" ||
				!strings.Contains(msg, "sleep (pid "+strconv.Itoa(left)+")") {
				t.Errorf("the log names the background process as %v", ev)
			}
			order = append(order, "process.ended")
		}
	}
	if strings.Join(order, ",") != "harness.started,process.ended,harness.started" {
		t.Errorf("the log's order: %v, want the background process ended between the two harnesses", order)
	}
}

// tokensOf is the first model's token counts of an attempt's usage.
func tokensOf(usage map[string]any) map[string]any {
	models, _ := usage["models"].([]any)
	if len(models) == 0 {
		return nil
	}
	tokens, _ := models[0].(map[string]any)["tokens"].(map[string]any)
	return tokens
}

// Cancelling ends the harness and its children, the one in its group and the one in a session of its own, as Claude
// Code runs a tool command, and the log names the second; another task keeps running. The execution ends cancelled, and
// its record, log, raw output, workspace, and execution directory are kept.
func TestCancelEndsTheTree(t *testing.T) {
	needProcessTable(t)
	d := startDaemon(t, t.TempDir())
	d.call("POST", "/tasks", map[string]any{"yaml": task("slow-a", "SCENARIO=session PARTIAL=1", "  execution:\n    cancelGraceSeconds: 1\n")}, 201)
	d.call("POST", "/tasks", map[string]any{"yaml": task("slow-b", "SCENARIO=slow", "")}, 201)
	a := d.call("POST", "/tasks/slow-a/run", nil, 202)["executionId"].(string)
	b := d.call("POST", "/tasks/slow-b/run", nil, 202)["executionId"].(string)
	x := d.waitStatus(a, "running")
	y := d.waitStatus(b, "running")
	// Whatever the cancellation leaves, no stand-in outlives the test.
	killHarnessGroup(t, x["executionDir"].(string))
	killHarnessGroup(t, y["executionDir"].(string))
	// The stand-in writes child.pid after its partial work, so both are there before the cancel.
	child := readPid(t, filepath.Join(x["executionDir"].(string), "child.pid"))
	session := readPid(t, filepath.Join(x["executionDir"].(string), "session.pid"))
	// Named in the log as what it runs when the cancel finds it.
	waitPs(t, session, "ucomm", "sleep")
	d.call("POST", "/executions/"+a+"/cancel", nil, 202)
	x = d.waitStatus(a, "cancelled", "failed")
	if x["status"] != "cancelled" {
		t.Fatalf("the cancelled execution is %v: %v", x["status"], x["errorMessage"])
	}
	if x["cancelRequestedAt"] == nil {
		t.Error("the cancellation was not recorded")
	}
	if !gone(child) {
		t.Errorf("the harness's child %d survived the cancellation", child)
	}
	if !gone(session) {
		t.Errorf("the harness's child %d in a session of its own survived the cancellation", session)
	}
	named := false
	for _, raw := range d.call("GET", "/executions/"+a+"/events", nil, 200)["events"].([]any) {
		ev := raw.(map[string]any)
		p, _ := ev["payload"].(map[string]any)
		msg, _ := ev["message"].(string)
		if ev["type"] == "process.ended" && p["pid"] == float64(session) && p["executable"] == "sleep" &&
			ev["messageKey"] == "process_ended" && strings.Contains(msg, "sleep (pid "+strconv.Itoa(session)+")") {
			named = true
		}
		if ev["type"] == "process.ended" && p["pid"] == float64(child) {
			t.Errorf("the log names the child %d in the harness's group as ended outside it", child)
		}
	}
	if !named {
		t.Errorf("the log does not name the child %d in a session of its own", session)
	}
	if got := d.call("GET", "/executions/"+b, nil, 200); got["status"] != "running" {
		t.Errorf("the other task's execution is %v", got["status"])
	}

	if attempts, _ := x["attempts"].([]any); len(attempts) != 1 || attempts[0].(map[string]any)["outcome"] != "cancelled" {
		t.Errorf("attempts %v, want one cancelled", attempts)
	}
	waitRecord(t, d.home, a, "cancelled")
	var rec map[string]any
	data, err := os.ReadFile(filepath.Join(d.home, "state", "executions", a+".json"))
	if err == nil {
		err = json.Unmarshal(data, &rec)
	}
	if err != nil || rec["cancelRequestedAt"] == nil {
		t.Errorf("the record on disk lacks cancelRequestedAt (%v): %s", err, data)
	}
	log := d.waitEvent(a, "execution.cancelled")
	events := log["events"].([]any)
	types := map[string]bool{}
	for _, e := range events {
		types[e.(map[string]any)["type"].(string)] = true
	}
	if last := events[len(events)-1].(map[string]any)["type"]; last != "execution.cancelled" || log["logExpired"] != false {
		t.Errorf("the log ends in %v, logExpired %v", last, log["logExpired"])
	}
	for _, want := range []string{"harness.started", "tool.started", "step.started", "execution.cancel_requested"} {
		if !types[want] {
			t.Errorf("the log lacks %s", want)
		}
	}
	if types["execution.failed"] {
		t.Error("the log reads the execution failed")
	}
	out := d.call("GET", "/executions/"+a+"/output", nil, 200)
	captures, _ := out["attempts"].([]any)
	if len(captures) != 1 || out["logExpired"] != false {
		t.Fatalf("output %v", out)
	}
	if text, _ := captures[0].(map[string]any)["text"].(string); !strings.Contains(text, `"subtype":"init"`) ||
		!strings.Contains(text, `"command":"sleep 300"`) {
		t.Errorf("the raw capture lacks what the stand-in printed:\n%s", text)
	}
	for _, kept := range []string{filepath.Join(x["workspacePath"].(string), "partial.txt"),
		filepath.Join(x["executionDir"].(string), "progress.jsonl")} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("the cancellation lost %s: %v", kept, err)
		}
	}
}

// waitEvent returns the execution's stored log once it holds an event of the type: the status can read final before
// the event that says so is appended.
func (d *daemon) waitEvent(id, eventType string) map[string]any {
	d.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		log := d.call("GET", "/executions/"+id+"/events", nil, 200)
		for _, e := range log["events"].([]any) {
			if e.(map[string]any)["type"] == eventType {
				return log
			}
		}
	}
	d.t.Fatalf("the log of %s has no %s", id, eventType)
	return nil
}

// A process that keeps the harness's output, and that no search for the execution's processes finds, holds up neither
// the cancellation nor the task's next run nor the daemon's stop.
func TestAStrayKeepingTheOutputHoldsNothingUp(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	d.call("POST", "/tasks", map[string]any{"yaml": task("stray", "SCENARIO=stray", "  execution:\n    cancelGraceSeconds: 1\n")}, 201)
	stray := func(id string) int {
		x := d.waitStatus(id, "running")
		pid := readPid(t, filepath.Join(x["executionDir"].(string), "stray.pid"))
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
		// launchd adopted it, and it runs sleep without the execution's id: nothing can find it.
		waitPs(t, pid, "ppid", "1")
		waitPs(t, pid, "ucomm", "sleep")
		return pid
	}
	a := d.call("POST", "/tasks/stray/run", nil, 202)["executionId"].(string)
	first := stray(a)
	d.call("POST", "/executions/"+a+"/cancel", nil, 202)
	d.waitStatus(a, "cancelled")
	if syscall.Kill(first, 0) != nil {
		t.Fatalf("the stray %d was ended, so the bound went untested", first)
	}
	// The task is free: it runs again. The record reads cancelled a moment before the task is released, so the run
	// may wait for that, and then it starts.
	run := d.call("POST", "/tasks/stray/run", nil, 202)
	if run["outcome"] != "started" && run["outcome"] != "queued" {
		t.Fatalf("rerun %v", run)
	}
	second := stray(run["executionId"].(string))
	// SIGTERM stops the daemon while the stray keeps the running execution's output.
	_ = d.cmd.Process.Signal(syscall.SIGTERM)
	exited := make(chan struct{})
	go func() { _ = d.cmd.Wait(); close(exited) }()
	select {
	case <-exited:
	case <-time.After(30 * time.Second):
		_ = d.cmd.Process.Kill()
		<-exited
		t.Fatal("the daemon did not stop while the stray kept the output")
	}
	if syscall.Kill(second, 0) != nil {
		t.Errorf("the stray %d was ended, so the bound went untested", second)
	}
}

// waitPs waits until ps shows the value for the process's field.
func waitPs(t *testing.T, pid int, field, want string) {
	t.Helper()
	var got string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		out, _ := exec.Command("ps", "-o", field+"=", "-p", strconv.Itoa(pid)).Output()
		if got = strings.TrimSpace(string(out)); got == want {
			return
		}
	}
	t.Fatalf("process %d: %s is %q, want %q", pid, field, got, want)
}

// An execution running when the daemon is killed reads interrupted after the restart, with its log. Its harness, in a
// process group of its own, outlives the daemon; the restart ends it before the execution reads interrupted, with its
// child in its group and a command in a session of its own, as Claude Code runs a tool command, and the log names each.
func TestRestartInterrupts(t *testing.T) {
	needProcessTable(t)
	home := t.TempDir()
	d := startDaemon(t, home)
	d.call("POST", "/tasks", map[string]any{"yaml": task("crash", "SCENARIO=session", "  execution:\n    cancelGraceSeconds: 1\n")}, 201)
	id := d.call("POST", "/tasks/crash/run", nil, 202)["executionId"].(string)
	dir := d.waitStatus(id, "running")["executionDir"].(string)
	// Whatever the restart leaves, no stand-in outlives the test.
	killHarnessGroup(t, dir)
	child := readPid(t, filepath.Join(dir, "child.pid"))
	session := readPid(t, filepath.Join(dir, "session.pid"))
	waitPs(t, session, "ucomm", "sleep")
	// The record names the harness as soon as it starts.
	var harness int
	for deadline := time.Now().Add(15 * time.Second); harness == 0 && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		var rec struct {
			Attempts []struct {
				Process *struct {
					Pid int `json:"pid"`
				} `json:"process"`
			} `json:"attempts"`
		}
		data, err := os.ReadFile(filepath.Join(home, "state", "executions", id+".json"))
		if err == nil && json.Unmarshal(data, &rec) == nil && len(rec.Attempts) == 1 && rec.Attempts[0].Process != nil {
			harness = rec.Attempts[0].Process.Pid
		}
	}
	if harness == 0 {
		t.Fatal("the record on disk never named the harness process")
	}
	d.kill()
	if gone(harness) {
		t.Fatalf("the harness %d ended with the daemon, so the restart had nothing to end", harness)
	}
	d2 := startDaemon(t, home)
	x := d2.call("GET", "/executions/"+id, nil, 200)
	if x["status"] != "interrupted" {
		t.Fatalf("status %v", x["status"])
	}
	events := d2.call("GET", "/executions/"+id+"/events", nil, 200)
	if events["logExpired"] == true || len(events["events"].([]any)) == 0 {
		t.Error("the attempt's log was lost")
	}
	ended := map[int]bool{}
	started := 0
	for _, raw := range events["events"].([]any) {
		ev := raw.(map[string]any)
		p, _ := ev["payload"].(map[string]any)
		pid, _ := p["pid"].(float64)
		switch {
		case ev["type"] == "harness.started":
			started = int(pid)
		case ev["type"] == "process.ended" && ev["messageKey"] == "process_interrupted_ended":
			ended[int(pid)] = true
		}
	}
	if started != harness {
		t.Errorf("the record names the harness %d, harness.started %d", harness, started)
	}
	for name, pid := range map[string]int{"harness": harness, "child in its group": child, "command in a session": session} {
		if !gone(pid) {
			t.Errorf("the %s, %d, survived the restart", name, pid)
		}
		if !ended[pid] {
			t.Errorf("the log does not name the %s, %d, as ended", name, pid)
		}
	}
	// The task can run again right away.
	run := d2.call("POST", "/tasks/crash/run", nil, 202)
	if run["outcome"] != "started" {
		t.Errorf("rerun %v", run)
	}
	d2.call("POST", "/executions/"+run["executionId"].(string)+"/cancel", nil, 202)
}

// While Claude Code is busy in one task, a Codex task runs and completes; running the busy task again queues its firing
// instead of starting a second execution, and the first one keeps running.
func TestAnotherHarnessIsNotBlocked(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	d.call("POST", "/tasks", map[string]any{"yaml": task("busy", "SCENARIO=slow", "")}, 201)
	d.call("POST", "/tasks", map[string]any{"yaml": strings.Replace(task("other", "Say hello.", ""),
		"provider: claude-code", "provider: codex", 1)}, 201)
	busy := d.call("POST", "/tasks/busy/run", nil, 202)["executionId"].(string)
	x := d.waitStatus(busy, "running")
	killHarnessGroup(t, x["executionDir"].(string))

	run := d.call("POST", "/tasks/other/run", nil, 202)
	if run["outcome"] != "started" {
		t.Fatalf("the Codex task's run: %v", run)
	}
	done := d.waitStatus(run["executionId"].(string), "completed", "failed")
	attempts, _ := done["attempts"].([]any)
	if done["status"] != "completed" || len(attempts) != 1 || attempts[0].(map[string]any)["harness"] != "codex" {
		t.Errorf("the Codex task's execution: status %v, attempts %v, error %v", done["status"], attempts,
			done["errorMessage"])
	}

	again := d.call("POST", "/tasks/busy/run", nil, 202)
	if again["outcome"] != "queued" || again["executionId"] == busy {
		t.Errorf("running the busy task again: %v", again)
	}
	var running []any
	for _, e := range d.list("/executions?taskId=busy") {
		if e["status"] == "running" {
			running = append(running, e["id"])
		}
	}
	if len(running) != 1 || running[0] != busy {
		t.Errorf("the busy task's running executions: %v, want only %s", running, busy)
	}
	if got := d.call("GET", "/executions/"+busy, nil, 200); got["status"] != "running" {
		t.Errorf("the Claude Code execution is %v", got["status"])
	}
	// The waiting firing goes first, so that ending the running one starts no other stand-in.
	if id, _ := again["executionId"].(string); id != "" {
		d.call("POST", "/executions/"+id+"/cancel", nil, 202)
	}
	d.call("POST", "/executions/"+busy+"/cancel", nil, 202)
}

// The session selects a work item, Claude Code exhausts its quota, and Codex takes over; the daemon is killed while
// Codex runs. After the restart, the execution is interrupted with both its attempts, and the log and raw capture of
// each; the interruption counts once against the item. Starting again over that recovered state changes nothing.
func TestKillDuringTheSecondAttempt(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := startDaemon(t, home)
	d.call("POST", "/tasks", map[string]any{"yaml": task("failover-crash", "ITEM=o/r#5 SCENARIO=quota CODEX=slow",
		"    fallback:\n      candidates:\n        - provider: codex\n")}, 201)
	id := d.call("POST", "/tasks/failover-crash/run", nil, 202)["executionId"].(string)
	d.waitLogUntil(id, func(events []map[string]any) bool {
		for _, e := range events {
			if e["type"] == "tool.started" && e["attempt"] == float64(2) {
				return true
			}
		}
		return false
	})
	killHarnessGroup(t, d.call("GET", "/executions/"+id, nil, 200)["executionDir"].(string))
	before := d.events(id)
	d.kill()

	d2 := startDaemon(t, home)
	x := d2.call("GET", "/executions/"+id, nil, 200)
	attempts, _ := x["attempts"].([]any)
	if x["status"] != "interrupted" || len(attempts) != 2 {
		t.Fatalf("status %v, attempts %v", x["status"], attempts)
	}
	a1, a2 := attempts[0].(map[string]any), attempts[1].(map[string]any)
	if a1["harness"] != "claude-code" || a1["outcome"] != "quota_exhausted" || a2["harness"] != "codex" ||
		a2["outcome"] != "interrupted" {
		t.Errorf("attempts %v %v", a1, a2)
	}
	// The log keeps every event the API showed before the kill, in its order, with the events of both attempts.
	after := d2.events(id)
	if len(after) < len(before) {
		t.Fatalf("the log has %d events, the API showed %d before the kill", len(after), len(before))
	}
	for i, e := range before {
		if after[i]["id"] != e["id"] || after[i]["type"] != e["type"] {
			t.Fatalf("event %d is %v %v, the API showed %v %v before the kill", i, after[i]["id"], after[i]["type"],
				e["id"], e["type"])
		}
	}
	perAttempt := map[any]int{}
	for _, e := range after {
		perAttempt[e["attempt"]]++
	}
	if perAttempt[float64(1)] == 0 || perAttempt[float64(2)] == 0 {
		t.Errorf("events per attempt %v", perAttempt)
	}
	// The raw capture of each attempt holds a line its CLI printed.
	out := d2.call("GET", "/executions/"+id+"/output", nil, 200)
	captures, _ := out["attempts"].([]any)
	if len(captures) != 2 {
		t.Fatalf("output %v", out)
	}
	for i, want := range []struct{ harness, line string }{
		{"claude-code", `"type":"rate_limit_event"`}, {"codex", `"method":"item/started"`}} {
		t.Run(want.harness, func(t *testing.T) {

			c := captures[i].(map[string]any)
			if text, _ := c["text"].(string); c["attempt"] != float64(i+1) || c["harness"] != want.harness ||
				!strings.Contains(text, want.line) {
				t.Errorf("GET /executions/%s/output attempt %d = %v, want %s with %s", id, i+1, c, want.harness, want.line)
			}
		})
	}
	d2.interruptedOnce(id, "o/r#5")

	// A second start recovers nothing more: the record, the log, and the item stay as the first one left them.
	d2.kill()
	d3 := startDaemon(t, home)
	if again := d3.call("GET", "/executions/"+id, nil, 200); again["status"] != "interrupted" ||
		!reflect.DeepEqual(again["attempts"], x["attempts"]) || again["endedAt"] != x["endedAt"] {
		t.Errorf("the second start changed the execution:\n%v\nwas\n%v", again, x)
	}
	d3.interruptedOnce(id, "o/r#5")
}

// interruptedOnce checks that recovery recorded the execution's interruption once, in its log and against its work
// item, which keeps its key, has one entry in the queue, and reads failed after its one failure.
func (d *daemon) interruptedOnce(id, key string) {
	d.t.Helper()
	n := 0
	for _, e := range d.events(id) {
		if e["type"] == "execution.interrupted" {
			n++
		}
	}
	if n != 1 {
		d.t.Errorf("the log has %d execution.interrupted events, want 1", n)
	}
	items, _ := d.call("GET", "/queue", nil, 200)["workItems"].([]any)
	if len(items) != 1 {
		d.t.Fatalf("GET /queue lists %d work items, want 1: %v", len(items), items)
	}
	w := items[0].(map[string]any)
	if w["key"] != key || w["status"] != "failed" || w["failures"] != float64(1) || w["lastExecutionId"] != id {
		d.t.Errorf("work item %v; want %s failed once by %s", w, key, id)
	}
}

// The daemon's side: the session selects a work item, completes a git push, and waits; the daemon is killed as soon as
// the push's tool.completed is in the log. After the restart, the execution is interrupted and never continued, the
// item is failed with the push as its last operation, and the next run is a new execution whose context names both.
// That run selects the item again and writes no report, so it needs attention (harmflow-app#1187).
func TestKillAfterAPush(t *testing.T) {
	t.Parallel()
	const item, push = "o/r#7", "git push -u origin harmflow/7-crash"
	home := t.TempDir()
	d := startDaemon(t, home)
	_, repo := pushRepository(t)
	id, _ := d.runUntilPushed("pusher", repo, push)

	d2 := startDaemon(t, home)
	x := d2.call("GET", "/executions/"+id, nil, 200)
	if attempts, _ := x["attempts"].([]any); x["status"] != "interrupted" || len(attempts) != 1 ||
		attempts[0].(map[string]any)["outcome"] != "interrupted" {
		t.Fatalf("status %v, attempts %v", x["status"], x["attempts"])
	}
	items, _ := d2.call("GET", "/queue", nil, 200)["workItems"].([]any)
	if len(items) != 1 {
		t.Fatalf("GET /queue lists %d work items, want 1: %v", len(items), items)
	}
	if w := items[0].(map[string]any); w["key"] != item || w["status"] != "failed" || w["failures"] != float64(1) ||
		w["lastOperation"] != push || w["lastExecutionId"] != id {
		t.Errorf("work item %v; want %s failed once by %s, after %q", w, item, id, push)
	}

	run := d2.call("POST", "/tasks/pusher/run", nil, 202)
	next := d2.waitStatus(run["executionId"].(string), "completed", "needs_attention", "failed", "interrupted")
	if next["id"] == id || next["status"] != "needs_attention" || next["errorKey"] != "report_missing" {
		t.Fatalf("the next run: %v %v, error %v", next["id"], next["status"], next["errorMessage"])
	}
	ctx := readContext(t, next)
	if want := (interruptedEntry{id, item, push}); len(ctx.Interrupted) != 1 || ctx.Interrupted[0] != want {
		t.Errorf("the next context's interruptedExecutions %+v, want [%+v]", ctx.Interrupted, want)
	}
	if again := d2.call("GET", "/executions/"+id, nil, 200); again["status"] != "interrupted" ||
		len(again["attempts"].([]any)) != 1 {
		t.Errorf("the interrupted execution was continued: %v, attempts %v", again["status"], again["attempts"])
	}
}

// The session commits on a branch, pushes it to the workspace repository's origin, a local bare repository, and waits;
// the daemon is killed and restarted, and the task's next execution runs to its end. Nothing the interrupted one did is
// undone: the pushed branch and its commit, the local branch, and the workspace's files, the uncommitted one included.
// The next execution selects the item again and writes no report, so it needs attention (harmflow-app#1187).
func TestNothingUndoneAfterAKill(t *testing.T) {
	t.Parallel()
	const branch = "refs/heads/harmflow/7-crash"
	home := t.TempDir()
	d := startDaemon(t, home)
	remote, repo := pushRepository(t)
	_, pushed := d.runUntilPushed("no-undo", repo, "git push -u origin harmflow/7-crash")

	d2 := startDaemon(t, home)
	run := d2.call("POST", "/tasks/no-undo/run", nil, 202)
	if next := d2.waitStatus(run["executionId"].(string), "completed", "needs_attention", "failed",
		"interrupted"); next["status"] != "needs_attention" {
		t.Fatalf("the next execution: %v, error %v", next["status"], next["errorMessage"])
	}
	if got := git(t, remote, "rev-parse", branch); got != pushed {
		t.Errorf("the remote's branch is at %s, was pushed at %s", got, pushed)
	}
	if got := git(t, repo, "rev-parse", branch); got != pushed {
		t.Errorf("the local branch is at %s, was pushed at %s", got, pushed)
	}
	if got := git(t, repo, "symbolic-ref", "HEAD"); got != branch {
		t.Errorf("the workspace is on %s, was on %s", got, branch)
	}
	if got := git(t, repo, "log", "--format=%s", "main.."+branch); got != "fix: end the crash" {
		t.Errorf("the branch's commits since main: %q", got)
	}
	if got := git(t, repo, "status", "--porcelain"); got != "?? notes.txt" {
		t.Errorf("the workspace's status: %q", got)
	}
	for name, want := range map[string]string{"fix.txt": "the fix\n", "notes.txt": "work in progress\n"} {
		if data, err := os.ReadFile(filepath.Join(repo, name)); err != nil || string(data) != want {
			t.Errorf("%s: %q, %v; want %q", name, data, err, want)
		}
	}
}

// The daemon's side: the session selects a work item, opens a pull request, and waits; the daemon is killed once the
// execution names the pull request. The next execution's context lists the interrupted execution with its work item and
// the pull request as its last operation, and its recent executions carry the pull request's URL: what the next session
// reconciles with, instead of opening another. The next execution selects the item again and writes no report, so it
// needs attention (harmflow-app#1187).
func TestKillAfterAPullRequest(t *testing.T) {
	t.Parallel()
	const item, url = "o/r#8", "https://github.com/o/r/pull/8"
	home := t.TempDir()
	d := startDaemon(t, home)
	d.call("POST", "/tasks", map[string]any{"yaml": task("opener", "ITEM="+item+" SCENARIO=pullrequest", "")}, 201)
	id := d.call("POST", "/tasks/opener/run", nil, 202)["executionId"].(string)
	// The record is saved before the pull request's event is logged, so once the log has the event, the record on
	// disk names the pull request too.
	d.waitLogUntil(id, func(events []map[string]any) bool {
		for _, e := range events {
			if p, _ := e["payload"].(map[string]any); e["type"] == "pull_request.created" && p["url"] == url {
				return true
			}
		}
		return false
	})
	x := d.call("GET", "/executions/"+id, nil, 200)
	if x["pullRequestUrl"] != url {
		t.Fatalf("the execution's pullRequestUrl is %v once the log has the pull request", x["pullRequestUrl"])
	}
	killHarnessGroup(t, x["executionDir"].(string))
	d.kill()

	d2 := startDaemon(t, home)
	if x := d2.call("GET", "/executions/"+id, nil, 200); x["status"] != "interrupted" || x["pullRequestUrl"] != url {
		t.Fatalf("status %v, pullRequestUrl %v", x["status"], x["pullRequestUrl"])
	}
	run := d2.call("POST", "/tasks/opener/run", nil, 202)
	next := d2.waitStatus(run["executionId"].(string), "completed", "needs_attention", "failed", "interrupted")
	if next["status"] != "needs_attention" {
		t.Fatalf("the next execution: %v, error %v", next["status"], next["errorMessage"])
	}
	ctx := readContext(t, next)
	if want := (interruptedEntry{id, item, "pull_request.created " + url}); len(ctx.Interrupted) != 1 ||
		ctx.Interrupted[0] != want {
		t.Errorf("the next context's interruptedExecutions %+v, want [%+v]", ctx.Interrupted, want)
	}
	var recent *recentEntry
	for i := range ctx.Recent {
		if ctx.Recent[i].ExecutionID == id {
			recent = &ctx.Recent[i]
		}
	}
	if recent == nil || recent.Status != "interrupted" || recent.WorkItem != item || recent.PullRequestURL != url {
		t.Errorf("the next context's recentExecutions %+v; want %s interrupted, on %s, with %s", ctx.Recent, id, item, url)
	}
}

// pushRepository makes a local bare repository and a workspace repository on main whose origin it is.
func pushRepository(t *testing.T) (remote, repo string) {
	t.Helper()
	root := t.TempDir()
	remote, repo = filepath.Join(root, "remote.git"), filepath.Join(root, "repo")
	git(t, root, "init", "-q", "--bare", remote)
	git(t, root, "init", "-q", "-b", "main", repo)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("A repository.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "README.md")
	git(t, repo, "commit", "-q", "-m", "chore: start")
	git(t, repo, "remote", "add", "origin", remote)
	git(t, repo, "push", "-q", "origin", "main")
	return remote, repo
}

// runUntilPushed runs a task whose session selects o/r#7, commits on a branch of repo, pushes it, and waits. It kills
// the daemon as soon as the push's tool.completed is in the log, and returns the execution and the commit the session
// reported pushing.
func (d *daemon) runUntilPushed(taskID, repo, push string) (id, pushed string) {
	t := d.t
	t.Helper()
	// The repository is outside the home folder, so an allowed folder.
	d.call("PATCH", "/settings", map[string]any{"allowedFolders": []any{repo}}, 200)
	d.call("POST", "/tasks", map[string]any{"yaml": task(taskID, "ITEM=o/r#7 SCENARIO=push",
		"  workspace:\n    path: "+strconv.Quote(repo)+"\n")}, 201)
	id = d.call("POST", "/tasks/"+taskID+"/run", nil, 202)["executionId"].(string)
	d.waitLogUntil(id, func(events []map[string]any) bool {
		var tool any
		for _, e := range events {
			p, _ := e["payload"].(map[string]any)
			switch {
			case e["type"] == "tool.started" && p["command"] == push:
				tool = p["toolId"]
			case e["type"] == "tool.completed" && tool != nil && p["toolId"] == tool && p["status"] == "succeeded":
				output, _ := p["output"].(string)
				pushed = strings.TrimPrefix(output, "pushed ")
				return true
			}
		}
		return false
	})
	d.kill()
	// The daemon is gone, and the stand-in waits where it wrote its child's pid.
	killHarnessGroup(t, filepath.Join(d.home, "runs", id))
	if len(pushed) != 40 {
		t.Fatalf("the push reported %q, not a commit", pushed)
	}
	return id, pushed
}

// git runs git in dir with none of the user's or the system's configuration, and returns its trimmed output.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=HarmFlow", "-c", "user.email=harmflow@example.invalid"},
		args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// events returns the execution's log, as GET /executions/{id}/events serves it.
func (d *daemon) events(id string) []map[string]any {
	d.t.Helper()
	list, _ := d.call("GET", "/executions/"+id+"/events", nil, 200)["events"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, e := range list {
		m, _ := e.(map[string]any)
		out = append(out, m)
	}
	return out
}

// waitLogUntil polls the execution's log until done holds for the whole of it: unlike waitEvent, the condition can
// name an attempt or a tool, and the wait leaves room for a loaded host and the stand-ins' progress tick.
func (d *daemon) waitLogUntil(id string, done func([]map[string]any) bool) {
	d.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if done(d.events(id)) {
			return
		}
	}
	d.t.Fatalf("the log of %s never reached the event awaited:\n%v", id, d.events(id))
}

// interruptedEntry and recentEntry are entries of context.json's interruptedExecutions and recentExecutions.
type interruptedEntry struct {
	ExecutionID   string `json:"executionId"`
	WorkItem      string `json:"workItem"`
	LastOperation string `json:"lastOperation"`
}

type recentEntry struct {
	ExecutionID    string `json:"executionId"`
	Status         string `json:"status"`
	WorkItem       string `json:"workItem"`
	PullRequestURL string `json:"pullRequestUrl"`
}

// readContext reads the context.json the daemon gave the execution's session.
func readContext(t *testing.T, x map[string]any) (ctx struct {
	Interrupted []interruptedEntry `json:"interruptedExecutions"`
	Recent      []recentEntry      `json:"recentExecutions"`
}) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(x["executionDir"].(string), "context.json"))
	if err == nil {
		err = json.Unmarshal(data, &ctx)
	}
	if err != nil {
		t.Fatalf("context.json of %v: %v", x["id"], err)
	}
	return ctx
}

// A firing waiting when the daemon is killed starts after the restart; when its task file was disabled or deleted while
// the daemon was down, it is cancelled instead and never starts.
func TestWaitingFiringAcrossKill(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, path string)
		want   string
		reason string
	}{
		{"kept", func(*testing.T, string) {}, "running", ""},
		{"disabled", func(t *testing.T, path string) {
			data, err := os.ReadFile(path)
			if err == nil {
				err = os.WriteFile(path, []byte(strings.Replace(string(data), "spec:\n", "spec:\n  enabled: false\n", 1)), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
		}, "cancelled", "task_was_disabled"},
		{"deleted", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}, "cancelled", "task_file_removed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			d := startDaemon(t, home)
			d.call("POST", "/tasks", map[string]any{"yaml": task("waits", "SCENARIO=slow", "")}, 201)
			first := d.call("POST", "/tasks/waits/run", nil, 202)["executionId"].(string)
			x := d.waitStatus(first, "running")
			second := d.call("POST", "/tasks/waits/run", nil, 202)
			if second["outcome"] != "queued" {
				t.Fatalf("second run: %v", second)
			}
			waiting := second["executionId"].(string)
			killHarnessGroup(t, x["executionDir"].(string))
			waitRecord(t, home, first, "running")
			d.kill()
			tc.change(t, filepath.Join(home, "tasks", "waits.yaml"))
			d2 := startDaemon(t, home)
			if got := d2.call("GET", "/executions/"+first, nil, 200); got["status"] != "interrupted" {
				t.Errorf("the running execution is %v, want interrupted", got["status"])
			}
			got := d2.waitStatus(waiting, tc.want)
			if tc.want == "running" {
				killHarnessGroup(t, got["executionDir"].(string))
				d2.call("POST", "/executions/"+waiting+"/cancel", nil, 202)
				return
			}
			if got["errorKey"] != tc.reason || got["startedAt"] != nil || len(got["attempts"].([]any)) != 0 {
				t.Errorf("the dropped firing: reason %v, started at %v, attempts %v", got["errorKey"], got["startedAt"],
					got["attempts"])
			}
			if waits := d2.call("GET", "/queue", nil, 200)["waiting"].([]any); len(waits) != 0 {
				t.Errorf("GET /queue still lists %d waiting firings", len(waits))
			}
			if tc.name == "disabled" {
				if view := d2.call("GET", "/tasks/waits", nil, 200); view["enabled"] != false {
					t.Errorf("the task reads enabled %v", view["enabled"])
				}
			}
		})
	}
}

// killHarnessGroup ends the stand-in harness's process group when the test ends. A daemon killed with SIGKILL leaves
// its harness running, since it does not yet find or stop it after the restart (harmflow/harmflow-app#12).
func killHarnessGroup(t *testing.T, executionDir string) {
	t.Helper()
	var child int
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && child == 0; time.Sleep(100 * time.Millisecond) {
		data, _ := os.ReadFile(filepath.Join(executionDir, "child.pid"))
		child, _ = strconv.Atoi(strings.TrimSpace(string(data)))
	}
	if child == 0 {
		t.Fatal("the fake harness did not start its child")
	}
	pgid, err := syscall.Getpgid(child)
	if err != nil || pgid <= 1 || pgid == syscall.Getpgrp() {
		t.Fatalf("the fake harness's process group: %d, %v", pgid, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
}

// waitRecord waits until the execution's record on disk has the status: the daemon saves a running record at most
// every second, and a kill before that leaves it queued.
func waitRecord(t *testing.T, home, id, status string) {
	t.Helper()
	var rec struct {
		Status string `json:"status"`
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		data, err := os.ReadFile(filepath.Join(home, "state", "executions", id+".json"))
		if err == nil && json.Unmarshal(data, &rec) == nil && rec.Status == status {
			return
		}
	}
	t.Fatalf("the record of %s on disk is %q, want %q", id, rec.Status, status)
}

const daily = "  schedule:\n    cron: \"0 9 * * *\"\n    timezone: UTC\n"

// setNextFire moves tasks' next firing in state/scheduler.json while the daemon is stopped: the accepted way to
// simulate the daemon being down when a firing came due. The rest of the file is kept as it is.
func setNextFire(t *testing.T, home string, at time.Time, ids ...string) {
	t.Helper()
	path := filepath.Join(home, "state", "scheduler.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	tasks, _ := state["tasks"].(map[string]any)
	for _, id := range ids {
		s, ok := tasks[id].(map[string]any)
		if !ok {
			t.Fatalf("no scheduler state for %s: %s", id, data)
		}
		s["nextFireAt"] = at.UTC().Format(time.RFC3339)
	}
	if data, err = json.Marshal(state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// waitExecutions waits until a task has n executions and returns them.
func (d *daemon) waitExecutions(taskID string, n int) []map[string]any {
	d.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var runs []map[string]any
	for time.Now().Before(deadline) {
		if runs = d.list("/executions?taskId=" + taskID); len(runs) >= n {
			return runs
		}
		time.Sleep(100 * time.Millisecond)
	}
	d.t.Fatalf("%s has %d executions, want %d", taskID, len(runs), n)
	return nil
}

// nextFireAt is the task's next firing, as the API reports it.
func (d *daemon) nextFireAt(id string) time.Time {
	d.t.Helper()
	next, err := time.Parse(time.RFC3339, fmt.Sprint(d.call("GET", "/tasks/"+id, nil, 200)["nextFireAt"]))
	if err != nil {
		d.t.Fatalf("%s's next firing: %v", id, err)
	}
	return next
}

// scheduleOf reads the scheduler's record of a task from state/scheduler.json, with its last and next firings.
func scheduleOf(t *testing.T, home, id string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, "state", "scheduler.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Tasks map[string]map[string]any `json:"tasks"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	return state.Tasks[id]
}

// startCheck is how long a test gives the scheduler check a daemon runs as it starts, alongside its API, to fire what
// it finds due before the test asserts that it fired nothing: the check leaves no other trace.
const startCheck = time.Second

// Firings missed while the daemon was down follow each task's missed-run policy once after it starts again: one
// catch-up, or none. One more restart runs nothing.
func TestMissedFiringsAcrossRestart(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := startDaemon(t, home)
	d.call("POST", "/tasks", map[string]any{"yaml": task("daily", "Say hi.", daily)}, 201)
	d.call("POST", "/tasks", map[string]any{"yaml": task("daily-skip", "Say hi.", daily+"    missedRun:\n      policy: skip\n")}, 201)
	next := d.nextFireAt("daily")
	d.stop()
	setNextFire(t, home, next.Add(-3*24*time.Hour), "daily", "daily-skip") // down for three days
	d = startDaemon(t, home)
	// Both firings are decided in the same check, so the catch-up shows the skip was decided too.
	runs := d.waitExecutions("daily", 1)
	if len(runs) != 1 || runs[0]["trigger"] != "catch_up" {
		t.Fatalf("daily: %v", runs)
	}
	if runs := d.list("/executions?taskId=daily-skip"); len(runs) != 0 {
		t.Errorf("the skip policy ran %v", runs)
	}
	if next := d.nextFireAt("daily-skip"); !next.After(time.Now()) {
		t.Errorf("daily-skip's next firing is %v, in the past", next)
	}
	d.waitStatus(runs[0]["id"].(string), "completed")
	d.stop()
	d = startDaemon(t, home)
	time.Sleep(startCheck)
	if runs := d.list("/executions?taskId=daily"); len(runs) != 1 {
		t.Errorf("the second restart ran daily again: %v", runs)
	}
	if runs := d.list("/executions?taskId=daily-skip"); len(runs) != 0 {
		t.Errorf("the second restart ran daily-skip: %v", runs)
	}
}

// Firings survive the daemon being killed. The firing it was running reads interrupted and is not caught up again; the
// one waiting keeps its ID and starts, the task's only new execution; the scheduler's record of the last and next
// firings is what it was before the kill. One more restart runs nothing.
func TestFiringsSurviveAKill(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := startDaemon(t, home)
	d.call("POST", "/tasks", map[string]any{"yaml": task("waits", "SCENARIO=slow", daily)}, 201)
	next := d.nextFireAt("waits")
	d.stop()
	// The firing running at the kill is a catch-up, so the scheduler has processed it.
	setNextFire(t, home, next.Add(-3*24*time.Hour), "waits")
	d = startDaemon(t, home)
	runs := d.waitExecutions("waits", 1)
	if runs[0]["trigger"] != "catch_up" {
		t.Fatalf("the first execution: %v", runs[0])
	}
	caughtUp := runs[0]["id"].(string)
	x := d.waitStatus(caughtUp, "running")
	killHarnessGroup(t, x["executionDir"].(string))
	second := d.call("POST", "/tasks/waits/run", nil, 202)
	if second["outcome"] != "queued" {
		t.Fatalf("second run: %v", second)
	}
	waiting := second["executionId"].(string)
	before := scheduleOf(t, home, "waits")
	if before["lastFiredAt"] == nil || before["nextFireAt"] == nil {
		t.Fatalf("the scheduler's record before the kill: %v", before)
	}
	waitRecord(t, home, caughtUp, "running")
	d.kill()
	d = startDaemon(t, home)
	if got := d.call("GET", "/executions/"+caughtUp, nil, 200); got["status"] != "interrupted" {
		t.Errorf("the running execution is %v, want interrupted", got["status"])
	}
	got := d.waitStatus(waiting, "running")
	killHarnessGroup(t, got["executionDir"].(string))
	ids := map[string]bool{}
	catchUps := 0
	for _, r := range d.list("/executions?taskId=waits") {
		ids[r["id"].(string)] = true
		if r["trigger"] == "catch_up" {
			catchUps++
		}
	}
	if len(ids) != 2 || !ids[caughtUp] || !ids[waiting] || catchUps != 1 {
		t.Errorf("executions after the restart: %v, %d catch-ups; want %s and %s, one catch-up", ids, catchUps, caughtUp,
			waiting)
	}
	after := scheduleOf(t, home, "waits")
	if after["lastFiredAt"] != before["lastFiredAt"] || after["nextFireAt"] != before["nextFireAt"] {
		t.Errorf("the scheduler's record changed across the kill:\n before %v\n after  %v", before, after)
	}
	d.stop()
	d = startDaemon(t, home)
	time.Sleep(startCheck)
	if runs := d.list("/executions?taskId=waits"); len(runs) != 2 {
		t.Errorf("the second restart created an execution: %v", runs)
	}
}

// A scheduled task runs from its firing to completed while no client is connected. On the daemon's side, a client that
// connects only afterwards lists the execution, recovers its whole history, and resumes the stream after it.
func TestScheduledRunWithDashboardClosed(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	// The task the late client runs to cause a new event; with no schedule, it never fires.
	d.call("POST", "/tasks", map[string]any{"yaml": task("late", "SCENARIO=ok", "")}, 201)
	// Its notices are off, so no notification.created follows the completion in the log.
	scheduled := d.call("POST", "/tasks", map[string]any{"yaml": task("every-minute", "SCENARIO=ok",
		"  schedule:\n    cron: \"* * * * *\"\n    timezone: UTC\n  notifications:\n    native:\n      enabled: false\n")}, 201)
	if scheduled["nextFireAt"] == nil {
		t.Fatal("no next firing")
	}

	// From here until the execution ends, the test calls nothing and opens no stream: it reads logs/ only. Schedules
	// have no seconds field, so the firing comes at the next minute boundary, then within a scheduler tick.
	id, logged := waitLogEnd(t, d.home, "", nil)
	d.call("POST", "/tasks/every-minute/disable", nil, 200)
	if first, last := logged[0], logged[len(logged)-1]; first.Type != "execution.created" ||
		last.Type != "execution.completed" {
		t.Fatalf("the log runs from %s to %s, want execution.created to execution.completed", first.Type, last.Type)
	}
	x := d.call("GET", "/executions/"+id, nil, 200)
	if x["taskId"] != "every-minute" || x["trigger"] != "schedule" || x["status"] != "completed" {
		t.Errorf("execution %s: task %v, trigger %v, status %v", id, x["taskId"], x["trigger"], x["status"])
	}
	// The scheduler fired the occurrence the save announced, on a minute boundary.
	// Only the execution's own view carries scheduledFor; the list does not.
	scheduledFor, err := time.Parse(time.RFC3339Nano, fmt.Sprint(x["scheduledFor"]))
	announced, _ := time.Parse(time.RFC3339Nano, fmt.Sprint(scheduled["nextFireAt"]))
	if err != nil || !scheduledFor.Equal(scheduledFor.Truncate(time.Minute)) || !scheduledFor.Equal(announced) {
		t.Errorf("execution %s: scheduledFor %v (%v), want %v, the minute boundary the save announced", id,
			x["scheduledFor"], err, scheduled["nextFireAt"])
	}

	// A client that connects only now finds the execution, with its task, trigger, status, and times.
	list := d.list("/executions")
	if len(list) != 1 || list[0]["id"] != id {
		t.Fatalf("GET /executions lists %v, want only %s", list, id)
	}
	row := list[0]
	if row["taskId"] != "every-minute" || row["trigger"] != "schedule" || row["status"] != "completed" {
		t.Errorf("the listed execution: task %v, trigger %v, status %v", row["taskId"], row["trigger"], row["status"])
	}
	var times [3]time.Time
	for i, key := range []string{"createdAt", "startedAt", "endedAt"} {
		s, _ := row[key].(string)
		var err error
		if times[i], err = time.Parse(time.RFC3339Nano, s); err != nil {
			t.Fatalf("the listed execution's %s is %v: %v", key, row[key], err)
		}
	}
	if times[1].Before(times[0]) || times[2].Before(times[1]) {
		t.Errorf("created %v, started %v, ended %v are out of order", times[0], times[1], times[2])
	}

	// It gets the whole history, identical by id, type, and order to the lines of the JSONL file.
	status, body := d.request("GET", "/executions/"+id+"/events", nil, nil)
	var replay struct {
		Events     []logLine `json:"events"`
		LogExpired bool      `json:"logExpired"`
	}
	if status != 200 || json.Unmarshal(body, &replay) != nil || replay.LogExpired {
		t.Fatalf("GET /executions/%s/events: %d %s", id, status, body)
	}
	logged = readLog(t, filepath.Join(d.home, "logs", id+".jsonl"))
	if !slices.Equal(replay.Events, logged) {
		t.Fatalf("the replay differs from the log:\n%v\n%v", replay.Events, logged)
	}
	replayed := map[int64]bool{}
	for _, e := range replay.Events {
		replayed[e.ID] = true
	}
	lastID := replay.Events[len(replay.Events)-1].ID

	// It resumes the stream after the last replayed event, then runs another task. Since that event the daemon logged
	// only the disabling, so the stream brings that first, then the new execution, and no replayed event again.
	events, closeStream := d.stream(t, lastID)
	defer closeStream()
	lateID := d.call("POST", "/tasks/late/run", nil, 202)["executionId"].(string)
	var before []string
	timeout := time.After(20 * time.Second)
	for prev, found := lastID, false; !found; {
		select {
		case e, ok := <-events:
			if !ok {
				t.Fatal("the stream ended")
			}
			if e.ID <= prev || replayed[e.ID] || e.Type == "replay_gap" {
				t.Fatalf("the stream brought %s %d after %d, the last replayed being %d", e.Type, e.ID, prev, lastID)
			}
			prev = e.ID
			if found = e.Type == "execution.created" && e.Data["executionId"] == lateID; !found {
				before = append(before, e.Type+" "+fmt.Sprint(e.Data["taskId"]))
			}
		case <-timeout:
			t.Fatalf("no execution.created for %s; the stream brought %v", lateID, before)
		}
	}
	if !slices.Equal(before, []string{"task.updated every-minute"}) {
		t.Errorf("before the new execution, the stream brought %v, want only the disabling", before)
	}
	d.waitStatus(lateID, "completed")
}

// A client that closes its stream during an execution stops nothing. The execution goes on to completed with no client
// connected, and GET /health answers throughout from the same daemon.
func TestClosingTheStreamStopsNothing(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, t.TempDir())
	d.call("POST", "/tasks", map[string]any{"yaml": task("ticks", "SCENARIO=ticks", "")}, 201)
	health := d.call("GET", "/health", nil, 200)
	events, closeStream := d.stream(t, 0)
	id := d.call("POST", "/tasks/ticks/run", nil, 202)["executionId"].(string)
	var received int64
	timeout := time.After(20 * time.Second)
	for received == 0 {
		select {
		case e := <-events:
			if e.Data["executionId"] != id {
				continue
			}
			if terminalTypes[e.Type] {
				t.Fatalf("the execution ended (%s) before the client closed", e.Type)
			}
			if e.Type == "harness.message" {
				received = e.ID
			}
		case <-timeout:
			t.Fatal("no harness.message within 20 s")
		}
	}
	closeStream()
	logPath := filepath.Join(d.home, "logs", id+".jsonl")
	for _, l := range readLog(t, logPath) {
		if terminalTypes[l.Type] {
			t.Fatalf("the execution had ended (%s) when the client closed", l.Type)
		}
	}

	_, logged := waitLogEnd(t, d.home, id, func() {
		if h := d.call("GET", "/health", nil, 200); h["pid"] != health["pid"] || h["startedAt"] != health["startedAt"] {
			t.Fatalf("GET /health answered for another daemon: %v, then %v", health, h)
		}
	})
	var messages int
	for _, l := range logged {
		switch l.Type {
		case "execution.interrupted", "execution.cancelled", "daemon.stopping":
			t.Errorf("the log holds %s", l.Type)
		case "harness.message":
			if l.ID > received {
				messages++
			}
		}
	}
	if messages == 0 {
		t.Error("the harness logged no message after the client closed")
	}
	if x := d.call("GET", "/executions/"+id, nil, 200); x["status"] != "completed" {
		t.Errorf("the execution is %v, want completed", x["status"])
	}
}

// The daemon outlives the process that started it. A short-lived parent starts harmflowd as the desktop does, in a new
// process group with its standard streams closed. The test ends the parent's whole process group during an execution;
// the daemon keeps answering and completes the execution.
func TestDaemonOutlivesItsStarter(t *testing.T) {
	t.Parallel()
	d, pid, endParent := startDetachedDaemon(t, t.TempDir())
	if pgid, err := syscall.Getpgid(pid); err != nil || pgid != pid || pgid == syscall.Getpgrp() {
		t.Fatalf("the daemon %d is in process group %d (%v), want its own", pid, pgid, err)
	}
	health := d.call("GET", "/health", nil, 200)
	if health["pid"] != float64(pid) {
		t.Fatalf("GET /health answers for %v, the parent started %d", health["pid"], pid)
	}
	d.call("POST", "/tasks", map[string]any{"yaml": task("outlives", "SCENARIO=ticks", "")}, 201)
	id := d.call("POST", "/tasks/outlives/run", nil, 202)["executionId"].(string)
	d.waitStatus(id, "running")
	endParent()
	if x := d.call("GET", "/executions/"+id, nil, 200); x["status"] != "running" {
		t.Fatalf("the execution is %v once the parent ended, want running", x["status"])
	}
	if h := d.call("GET", "/health", nil, 200); h["pid"] != health["pid"] || h["startedAt"] != health["startedAt"] {
		t.Fatalf("GET /health answered for another daemon: %v, then %v", health, h)
	}
	x := d.waitStatus(id, "completed", "failed", "cancelled", "interrupted")
	if x["status"] != "completed" {
		t.Errorf("the execution is %v, want completed", x["status"])
	}
}

// runStarter is the test binary run as the short-lived parent of TestDaemonOutlivesItsStarter. It starts the daemon as
// the desktop's start command does (desktop/src-tauri/src/daemon.rs): in a process group of its own, with its standard
// streams on /dev/null, never waited for. It writes the daemon's PID, late when starterEnv+"_LATE" says so, as a parent
// a loaded machine slows down would, then stays until it is ended or its standard input closes.
func runStarter(bin string, args []string) int {
	pidFile := os.Getenv(starterEnv + "_PID")
	late, _ := time.ParseDuration(os.Getenv(starterEnv + "_LATE"))
	_ = os.Unsetenv(starterEnv)
	_ = os.Unsetenv(starterEnv + "_PID")
	_ = os.Unsetenv(starterEnv + "_LATE")
	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	time.Sleep(late)
	if err := os.WriteFile(pidFile+".tmp", []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.Rename(pidFile+".tmp", pidFile); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	return 0
}

// startDetachedDaemon starts harmflowd through runStarter, and returns the daemon, its PID, and a function that ends
// the parent with its whole process group. The daemon is no child of the test, so its cleanup stops it by its PID.
func startDetachedDaemon(t *testing.T, home string) (*daemon, int, func()) {
	t.Helper()
	_ = os.Remove(filepath.Join(home, "run", "daemon.json"))
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "daemon.pid")
	parent := exec.Command(self, "--home", home, "--builtins", repoRoot())
	parent.Env = append(os.Environ(), "HARMFLOW_TOKEN_STORE=file", "CODEX_HOME="+filepath.Join(home, "codex"),
		starterEnv+"="+binary, starterEnv+"_PID="+pidFile)
	// A process group of its own, as an app has, so ending it with its group leaves the test running.
	parent.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out bytes.Buffer
	parent.Stdout, parent.Stderr = &out, &out
	// The parent stays until this pipe closes, at the latest when the test process exits.
	if _, err := parent.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	endParent := func() {
		if parent.ProcessState == nil {
			_ = syscall.Kill(-parent.Process.Pid, syscall.SIGKILL)
			_ = parent.Wait()
		}
	}
	t.Cleanup(endParent)
	var pid int
	// When the wait below gives up, the parent may still have started the daemon, or start it before it is ended: in
	// a process group of its own, which ending the parent's leaves running, and with no watchdog. Once the parent is
	// ended and can start nothing more, the daemon is found by its home, whether the parent wrote its PID or not.
	t.Cleanup(func() {
		if pid != 0 {
			return
		}
		endParent()
		left, _ := daemonsOn(home)
		for _, p := range left {
			stopDetachedDaemon(p)
		}
	})
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline) && pid == 0; time.Sleep(50 * time.Millisecond) {
		data, _ := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(string(data))
	}
	if pid == 0 {
		t.Fatalf("the parent started no daemon:\n%s", out.String())
	}
	watchDaemon(t, pid, true)
	// The parent ends first, so that the daemon, once stopped, is reaped rather than left a zombie of the parent.
	t.Cleanup(func() {
		endParent()
		stopDetachedDaemon(pid)
	})
	d := &daemon{t: t, home: home}
	if d.base, d.token = awaitRuntime(home, runtimeWait); d.base == "" {
		t.Fatalf("the daemon %d wrote no runtime file:\n%s", pid, out.String())
	}
	if !awaitStarted(d.base, d.token, runtimeWait) {
		t.Fatalf("the daemon %d still read as starting %v after it wrote its runtime file:\n%s", pid, runtimeWait,
			out.String())
	}
	d.useFakeHarnesses()
	return d, pid, endParent
}

// stopDetachedDaemon stops the daemon with the PID, which is no child of the test: SIGTERM, then SIGKILL to its process
// group once 10 seconds have passed.
func stopDetachedDaemon(pid int) {
	_ = syscall.Kill(pid, syscall.SIGTERM)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// logLine is a line of an execution's JSONL log, or an event of its replay, as these tests compare them.
type logLine struct {
	ID          int64  `json:"id"`
	Type        string `json:"type"`
	ExecutionID string `json:"executionId"`
}

var terminalTypes = map[string]bool{"execution.completed": true, "execution.no_work": true, "execution.failed": true,
	"execution.cancelled": true, "execution.interrupted": true, "execution.needs_attention": true}

// readLog returns the complete lines of a JSONL log, in order; a last line still being written is left out.
func readLog(t *testing.T, path string) []logLine {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var lines []logLine
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			return lines
		}
		var l logLine
		if err := json.Unmarshal(data[:i], &l); err != nil {
			t.Fatalf("%s: %v: %s", path, err, data[:i])
		}
		lines = append(lines, l)
		data = data[i+1:]
	}
}

// waitLogEnd reads logs/ under home, and calls nothing on the daemon, until an execution's JSONL log holds a terminal
// event; it returns the execution's id and the log's lines. It waits while the log grows (executionSilence). An empty
// id waits for the only execution's log, which only the ceiling bounds until it appears. each, when set, runs between
// two reads.
func waitLogEnd(t *testing.T, home, id string, each func()) (string, []logLine) {
	t.Helper()
	dir := filepath.Join(home, "logs")
	pattern := "*.jsonl"
	if id != "" {
		pattern = id + ".jsonl"
	}
	p := newExecutionProgress()
	var limit string
	for {
		files, _ := filepath.Glob(filepath.Join(dir, pattern))
		if len(files) > 1 {
			t.Fatalf("logs/ holds %d execution logs, want one: %v", len(files), files)
		}
		if len(files) == 0 && id == "" {
			p.notYet()
		}
		var lines []logLine
		for _, f := range files {
			lines = readLog(t, f)
			for _, l := range lines {
				if terminalTypes[l.Type] {
					return strings.TrimSuffix(filepath.Base(f), ".jsonl"), lines
				}
			}
		}
		p.see(lines, nil)
		if limit = p.over(); limit != "" {
			break
		}
		if each != nil {
			each()
		}
		time.Sleep(250 * time.Millisecond)
	}
	var names []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		names = append(names, e.Name())
	}
	daemonLog, _ := os.ReadFile(filepath.Join(dir, "daemon.log"))
	if len(daemonLog) > 4000 {
		daemonLog = daemonLog[len(daemonLog)-4000:]
	}
	t.Fatalf("no execution log in logs/ ended after %s; %v; logs/ holds %v; daemon.log ends:\n%s", limit, p, names,
		daemonLog)
	return "", nil
}

// A firing that came due while the daemon was down follows the missed-run policy, even when the daemon is back a minute
// later.
func TestMisfireAcrossShortRestart(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := startDaemon(t, home)
	d.call("POST", "/tasks", map[string]any{"yaml": task("short", "Say hi.", daily)}, 201)
	d.call("POST", "/tasks", map[string]any{"yaml": task("short-skip", "Say hi.", daily+"    missedRun:\n      policy: skip\n")}, 201)
	d.stop()
	setNextFire(t, home, time.Now().Add(-60*time.Second), "short", "short-skip")
	d = startDaemon(t, home)
	// Both firings are decided in the same check, so the catch-up shows the skip was decided too.
	runs := d.waitExecutions("short", 1)
	if len(runs) != 1 || runs[0]["trigger"] != "catch_up" {
		t.Errorf("short: %v", runs)
	}
	if runs := d.list("/executions?taskId=short-skip"); len(runs) != 0 {
		t.Errorf("the skip policy ran %v", runs)
	}
}

// firings reads a task's firing history from state/scheduler.json.
func firings(t *testing.T, home, taskID string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, "state", "scheduler.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Firings map[string][]map[string]any `json:"firings"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	return state.Firings[taskID]
}

// The record of misfires skipped per the policy survives the daemon being killed.
func TestSkippedMisfireSurvivesAKill(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := startDaemon(t, home)
	d.call("POST", "/tasks", map[string]any{"yaml": task("daily-skip", "Say hi.", daily+"    missedRun:\n      policy: skip\n")}, 201)
	next, err := time.Parse(time.RFC3339, d.call("GET", "/tasks/daily-skip", nil, 200)["nextFireAt"].(string))
	if err != nil {
		t.Fatal(err)
	}
	d.stop()
	setNextFire(t, home, next.Add(-3*24*time.Hour), "daily-skip") // down for three days
	d = startDaemon(t, home)
	deadline := time.Now().Add(20 * time.Second)
	for len(firings(t, home, "daily-skip")) == 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	d.kill()
	d = startDaemon(t, home)
	h := firings(t, home, "daily-skip")
	if len(h) != 1 {
		t.Fatalf("firing history %v", h)
	}
	r := h[0]
	// Three misfires, or four if 09:00 UTC passed while the test ran.
	missed, _ := r["missed"].(float64)
	if r["outcome"] != "skipped" || r["policy"] != "skip" || r["trigger"] != "catch_up" || missed < 3 ||
		r["reasonKey"] != "firings_missed_skipped" {
		t.Errorf("record %v", r)
	}
	if runs := d.list("/executions?taskId=daily-skip"); len(runs) != 0 {
		t.Errorf("the skip policy ran %v", runs)
	}
}

// throwawayKeychain creates an unlocked keychain file for one test, with no lock timeout, and deletes it at cleanup
// with security delete-keychain, which also takes it off the search list. Its directory's name has a space, as the
// daemon passes the path quoted to security's interactive mode.
func throwawayKeychain(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("the Keychain is macOS's")
	}
	dir := filepath.Join(t.TempDir(), "throwaway keychain")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "harmflow-test.keychain-db")
	runSecurity(t, "create-keychain", "-p", "harmflow-test", path)
	// Registered after t.TempDir, so it runs before the directory is removed, and after the daemons stop.
	t.Cleanup(func() {
		if out, err := exec.Command("/usr/bin/security", "delete-keychain", path).CombinedOutput(); err != nil {
			t.Errorf("security delete-keychain %s: %v %s", path, err, out)
		}
	})
	runSecurity(t, "unlock-keychain", "-p", "harmflow-test", path)
	runSecurity(t, "set-keychain-settings", path) // no lock after a timeout or on sleep
	return path
}

func runSecurity(t *testing.T, args ...string) []byte {
	t.Helper()
	out, err := exec.Command("/usr/bin/security", args...).Output()
	if err != nil {
		var stderr []byte
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = ee.Stderr
		}
		t.Fatalf("security %s: %v %s", args[0], err, stderr)
	}
	return out
}

// keychainToken is what a client reads from keychain with security find-generic-password -s com.harmflow.local-api -a
// token -w, byte for byte.
func keychainToken(t *testing.T, keychain string) []byte {
	t.Helper()
	return runSecurity(t, "find-generic-password", "-s", "com.harmflow.local-api", "-a", "token", "-w", keychain)
}

// checkKeychainStore checks that run/daemon.json names the Keychain as the token store, and that no run/token exists.
func checkKeychainStore(t *testing.T, home string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, "run", "daemon.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rt struct {
		TokenStore string `json:"tokenStore"`
	}
	if err := json.Unmarshal(data, &rt); err != nil || rt.TokenStore != "keychain" {
		t.Errorf("run/daemon.json names the token store %q (%v), want keychain", rt.TokenStore, err)
	}
	if _, err := os.Stat(filepath.Join(home, "run", "token")); !os.IsNotExist(err) {
		t.Errorf("run/token: %v, want no file", err)
	}
}

// With the default store pointed at a throwaway keychain, the daemon keeps the token it makes on its first start in
// that keychain and writes no run/token. The token security reads from the keychain opens the API; a request without
// it, or with another, gets the guard's 401 (#79).
func TestKeychainTokenOpensTheAPI(t *testing.T) {
	keychain := throwawayKeychain(t)
	home := t.TempDir()
	d := startDaemonOn(t, home, keychain)
	checkKeychainStore(t, home)
	token := strings.TrimSpace(string(keychainToken(t, keychain)))
	if token == "" {
		t.Fatal("the keychain holds an empty token")
	}
	if status, kind, body := d.requestAs(token, "GET", "/health", nil); status != 200 {
		t.Fatalf("GET /health with the keychain's token: %d %s %s", status, kind, body)
	}
	for _, c := range []struct{ name, token string }{{"no Authorization header", ""}, {"another token", token + "x"}} {
		t.Run(c.name, func(t *testing.T) {

			if status, kind, body := d.requestAs(c.token, "GET", "/health", nil); !unauthorized(status, kind, body) {
				t.Errorf("GET /health with %s = %d %s %s, want 401 unauthorized", c.name, status, kind, body)
			}
		})
	}
}

// A restart on the same home and keychain keeps the token byte for byte. A rotation replaces it in the keychain: the
// new token works and the old one gets 401, also after another restart (#79).
func TestKeychainTokenAcrossRestartAndRotation(t *testing.T) {
	keychain := throwawayKeychain(t)
	home := t.TempDir()
	d := startDaemonOn(t, home, keychain)
	stored := keychainToken(t, keychain)
	old := strings.TrimSpace(string(stored))
	// health sends GET /health with a token the client holds, not the one startDaemonOn read again.
	health := func(name, token string, want int) {
		t.Helper()
		status, kind, body := d.requestAs(token, "GET", "/health", nil)
		if want == 401 && !unauthorized(status, kind, body) || want != 401 && status != want {
			t.Errorf("GET /health with the %s token: %d %s %s, want %d", name, status, kind, body, want)
		}
	}
	d.stop()
	d = startDaemonOn(t, home, keychain)
	if again := keychainToken(t, keychain); !bytes.Equal(again, stored) {
		t.Fatalf("the restart changed the keychain's token from %q to %q", stored, again)
	}
	checkKeychainStore(t, home)
	health("first", old, 200)

	if status, kind, body := d.requestAs(old, "POST", "/settings/token/rotate", nil); status != 200 {
		t.Fatalf("POST /settings/token/rotate: %d %s %s", status, kind, body)
	}
	rotated := keychainToken(t, keychain)
	fresh := strings.TrimSpace(string(rotated))
	if fresh == "" || fresh == old {
		t.Fatalf("the keychain holds %q after the rotation, was %q", fresh, old)
	}
	checkKeychainStore(t, home)
	health("rotated", old, 401)
	health("new", fresh, 200)

	d.stop()
	d = startDaemonOn(t, home, keychain)
	if again := keychainToken(t, keychain); !bytes.Equal(again, rotated) {
		t.Fatalf("the restart after the rotation changed the keychain's token from %q to %q", rotated, again)
	}
	health("new", fresh, 200)
	health("rotated", old, 401)
}
