package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/adapters/fsstore"
	"github.com/harmflow/harmflow-app/daemon/internal/adapters/harness/procutil"
	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// scriptYAML is a script task whose spec holds body, indented under spec.
func scriptYAML(id, body string) string {
	return fmt.Sprintf(`apiVersion: harmflow/v1alpha1
kind: Task
metadata:
  id: %s
  name: Script %s
spec:
  type: script
%s`, id, id, body)
}

func (e *env) createScript(id, body string) TaskView {
	e.t.Helper()
	v, err := e.app.CreateTask(e.t.Context(), TaskInput{YAML: scriptYAML(id, body)})
	if err != nil {
		e.t.Fatalf("create %s: %v", id, err)
	}
	return v
}

func (e *env) runScript(id string, want ...domain.ExecutionStatus) ExecutionView {
	e.t.Helper()
	res, err := e.app.RunTask(id)
	if err != nil || res.Outcome != "started" {
		e.t.Fatalf("run %s: %v %+v", id, err, res)
	}
	x := e.wait(res.ExecutionID, want...)
	e.idle(id)
	return x
}

// output waits for the execution's last event and returns its program's output lines, each with its stream.
func (e *env) output(id string) []string {
	e.t.Helper()
	var lines []string
	if !e.poll(5*time.Second, func() bool {
		events, _, _ := e.app.ExecutionEvents(id, 0, 0)
		lines = nil
		ended := false
		for _, ev := range events {
			if ev.Type == domain.EventScriptOutput {
				lines = append(lines, fmt.Sprint(ev.Payload["stream"])+": "+ev.Message)
			}
			ended = ended || domain.TerminalEventFor(domain.StatusCompleted) == ev.Type ||
				ev.Type == domain.EventExecutionFailed || ev.Type == domain.EventExecutionCancelled ||
				ev.Type == domain.EventExecutionInterrupted
		}
		return ended
	}) {
		e.t.Fatalf("execution %s never ended", id)
	}
	return lines
}

func contains(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}

func hasWarning(ws []domain.Warning, key string) bool {
	for _, w := range ws {
		if w.Key == key {
			return true
		}
	}
	return false
}

func issueAt(issues []schemaIssue, path string) *schemaIssue {
	for i := range issues {
		if issues[i].Path == path {
			return &issues[i]
		}
	}
	return nil
}

// A script task validates with no prompt and no harness, and one that sets a prompt is rejected with an error naming
// it; command and inline are one or the other.
func TestScriptTaskValidates(t *testing.T) {
	e := newEnv(t)
	r := e.app.Validate(t.Context(), TaskInput{YAML: scriptYAML("plain", "  script:\n    command: [/bin/echo, hi]\n")})
	if !r.Valid {
		t.Fatalf("a script task with no prompt or harness: %+v", r.Errors)
	}
	r = e.app.Validate(t.Context(), TaskInput{YAML: scriptYAML("prompted", "  prompt: do it\n  script:\n    command: [/bin/echo]\n")})
	if is := issueAt(r.Errors, "/spec/prompt"); r.Valid || is == nil || is.Key != "schema_false" {
		t.Errorf("a script task with a prompt: %+v", r.Errors)
	}
	both := "  script:\n    command: [/bin/echo]\n    inline:\n      interpreter: [/bin/sh]\n      source: echo hi\n"
	if r = e.app.Validate(t.Context(), TaskInput{YAML: scriptYAML("both", both)}); r.Valid {
		t.Error("a script task with both command and inline validated")
	}
	if r = e.app.Validate(t.Context(), TaskInput{YAML: scriptYAML("neither", "  script:\n    workingDirectory: /tmp\n")}); r.Valid {
		t.Error("a script task with neither command nor inline validated")
	}
	reserved := "  script:\n    command: [/bin/echo]\n    environment:\n      HARMFLOW_EXECUTION_ID: forged\n"
	if r = e.app.Validate(t.Context(), TaskInput{YAML: scriptYAML("forged", reserved)}); r.Valid {
		t.Error("a script task replaced one of HarmFlow's own variables")
	}
	// Every other type still needs its prompt and harness, and takes no script block.
	if r = e.app.Validate(t.Context(), TaskInput{YAML: taskYAML("general", "  script:\n    command: [/bin/echo]\n")}); r.Valid {
		t.Error("a general task with a script block validated")
	}
}

// A script task takes no harness, with or without a model, an effort, or a fallback chain, and no agents or skills:
// each is rejected with an error naming its field, and the same task without it validates. The form's document, sent as
// JSON, is held to the same rule.
func TestScriptTaskRejectsHarnessAgentsAndSkills(t *testing.T) {
	e := newEnv(t)
	const program = "  script:\n    command: [/bin/echo, hi]\n"
	if r := e.app.Validate(t.Context(), TaskInput{YAML: scriptYAML("plain", program)}); !r.Valid {
		t.Fatalf("Validate(script task with an argument list) errors = %+v, want valid", r.Errors)
	}
	for _, tc := range []struct {
		name, field, path string
	}{
		{"harness", "  harness:\n    preferred:\n      provider: claude-code\n", "/spec/harness"},
		{"harness with a model and an effort",
			"  harness:\n    preferred:\n      provider: claude-code\n      model: default\n      effort: high\n", "/spec/harness"},
		{"harness with a fallback chain",
			"  harness:\n    preferred:\n      provider: claude-code\n" + codexFallback, "/spec/harness"},
		{"agents", "  agents: [user-agent]\n", "/spec/agents"},
		{"skills", "  skills: [user-skill]\n", "/spec/skills"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := e.app.Validate(t.Context(), TaskInput{YAML: scriptYAML("extra", program+tc.field)})
			if is := issueAt(r.Errors, tc.path); r.Valid || is == nil || is.Key != "schema_false" {
				t.Errorf("Validate(script task with %s) = valid %v, errors %+v; want schema_false at %s", tc.name, r.Valid,
					r.Errors, tc.path)
			}
		})
	}

	// The form sends its document as JSON, through the same entry point the local API uses.
	const head = `{"apiVersion":"harmflow/v1alpha1","kind":"Task","metadata":{"id":"formed","name":"Formed"},` +
		`"spec":{"type":"script","script":{"command":["/bin/echo","hi"]}`
	if r := e.app.Validate(t.Context(), TaskInput{Document: []byte(head + `}}`)}); !r.Valid {
		t.Fatalf("Validate(the form's script document) errors = %+v, want valid", r.Errors)
	}
	doc := head + `,"harness":{"preferred":{"provider":"claude-code","model":"default","effort":"high"}}}}`
	r := e.app.Validate(t.Context(), TaskInput{Document: []byte(doc)})
	if is := issueAt(r.Errors, "/spec/harness"); r.Valid || is == nil || is.Key != "schema_false" {
		t.Errorf("Validate(the form's script document with a harness) = valid %v, errors %+v; want schema_false at "+
			"/spec/harness", r.Valid, r.Errors)
	}
}

// A script task's execution reads no harness's quota, though the harnesses report one, and carries no quota warning
// or event.
func TestScriptTaskReadsNoQuota(t *testing.T) {
	e := newEnv(t)
	e.claude.setQuota(sessionFull)
	e.createScript("unmetered", "  script:\n    command: [/bin/echo, hi]\n")
	claude, codex := e.claude.reads(), e.codex.reads()
	x := e.runScript("unmetered", domain.StatusCompleted)
	if n := e.claude.reads() - claude + e.codex.reads() - codex; n != 0 {
		t.Errorf("%d quota reads for a script execution, want 0", n)
	}
	for _, w := range x.Warnings {
		if strings.Contains(w.Key, "quota") {
			t.Errorf("execution warning %+v, want no quota warning", w)
		}
	}
	e.output(x.ID) // waits for the execution's last event
	events, _, _ := e.app.ExecutionEvents(x.ID, 0, 0)
	for _, ev := range events {
		if strings.Contains(ev.Type, "quota") || strings.Contains(ev.MessageKey, "quota") {
			t.Errorf("event %s (%s), want no quota event", ev.Type, ev.MessageKey)
		}
	}
}

// An argument list runs with no shell, the exit status decides the result, and an execution has one attempt and no
// harness.
func TestScriptRunsAndTheExitStatusDecides(t *testing.T) {
	e := newEnv(t)
	e.createScript("echo", "  script:\n    command: [/bin/echo, \"$HOME; echo injected\"]\n")
	x := e.runScript("echo", domain.StatusCompleted)
	if lines := e.output(x.ID); len(lines) != 1 || lines[0] != "stdout: $HOME; echo injected" {
		t.Errorf("output %q", lines)
	}
	if len(x.Attempts) != 1 || x.Attempts[0].Harness != "" || x.Harness != "" || *x.Attempts[0].ExitCode != 0 ||
		x.Attempts[0].Outcome != domain.AttemptSucceeded {
		t.Errorf("attempts %+v, harness %q", x.Attempts, x.Harness)
	}
	if s := x.Script; s == nil || s.Program != "/bin/echo" || len(s.Command) != 2 || *s.ExitCode != 0 || s.Process != nil {
		t.Errorf("script record %+v", x.Script)
	}

	e.createScript("three", "  script:\n    command: [/bin/sh, -c, \"exit 3\"]\n")
	x = e.runScript("three", domain.StatusFailed)
	if x.ErrorKey != "script_exit_code" || x.ErrorParams["code"] != "3" || *x.Script.ExitCode != 3 || x.Script.Signal != "" {
		t.Errorf("exit 3: %s %v, script %+v", x.ErrorKey, x.ErrorParams, x.Script)
	}
	if len(x.Attempts) != 1 {
		t.Errorf("a failed program was retried: %+v", x.Attempts)
	}

	e.createScript("killed", "  script:\n    command: [/bin/sh, -c, \"kill -9 $$\"]\n")
	x = e.runScript("killed", domain.StatusFailed)
	if x.ErrorKey != "script_signaled" || x.Script.Signal != "SIGKILL" || x.ErrorParams["signal"] != "SIGKILL" {
		t.Errorf("killed: %s %v, script %+v", x.ErrorKey, x.ErrorParams, x.Script)
	}
}

// harmflow-app#1132: a program that exits non-zero after macOS refused it an Apple Event with -1743 on its standard
// error fails with its exit code and a reason that names the Automation permission and where to grant it; under the
// login agent, the reason also says that turning autostart off lets macOS ask. A stand-in program prints the line
// osascript prints, so no app is controlled. The program's exit, a success with the same line, and the line on standard
// output keep today's outcome.
func TestScriptAutomationDenied(t *testing.T) {
	const deniedLine = `136:231: execution error: Not authorized to send Apple events to Mail. (-1743)`
	cases := []struct {
		name       string
		source     string
		loginAgent bool
		status     domain.ExecutionStatus
		key        string
	}{
		{"denied", "echo '" + deniedLine + "' >&2\nexit 1\n", false, domain.StatusFailed, "script_automation_denied"},
		{"denied under the login agent", "echo '" + deniedLine + "' >&2\nexit 1\n", true, domain.StatusFailed,
			"script_automation_denied_login_agent"},
		{"another error on standard error", "echo 'execution error: (-17430)' >&2\nexit 1\n", true, domain.StatusFailed,
			"script_exit_code"},
		{"the line on standard output", "echo '" + deniedLine + "'\nexit 1\n", true, domain.StatusFailed,
			"script_exit_code"},
		{"a success that printed the line", "echo '" + deniedLine + "' >&2\nexit 0\n", true, domain.StatusCompleted, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, func(e *env) { e.loginAgent = c.loginAgent })
			e.createScript("denied", "  script:\n    inline:\n      interpreter: [/bin/sh]\n      source: |\n"+
				indent(c.source, "        "))
			x := e.runScript("denied", c.status)
			if x.ErrorKey != c.key {
				t.Errorf("run: errorKey %q, want %q (error %q)", x.ErrorKey, c.key, x.ErrorMessage)
			}
			if x.Script == nil || x.Script.ExitCode == nil {
				t.Fatalf("run: script record %+v, want an exit code", x.Script)
			}
			if c.status == domain.StatusCompleted {
				return
			}
			if *x.Script.ExitCode != 1 || x.ErrorParams["code"] != "1" || x.Attempts[0].ExitCode == nil ||
				*x.Attempts[0].ExitCode != 1 {
				t.Errorf("run: exit code %d, params %v, attempts %+v; want code 1 kept", *x.Script.ExitCode, x.ErrorParams,
					x.Attempts)
			}
			if c.key == "script_exit_code" {
				return
			}
			if !strings.Contains(x.ErrorMessage, "System Settings › Privacy & Security › Automation") {
				t.Errorf("run: error %q, want it to name where to grant the Automation permission", x.ErrorMessage)
			}
			if got := strings.Contains(x.ErrorMessage, "autostart"); got != c.loginAgent {
				t.Errorf("run: error %q names autostart = %v, want %v", x.ErrorMessage, got, c.loginAgent)
			}
			// The program's own exit still reads as its exit code in the log.
			e.output(x.ID)
			events, _, _ := e.app.ExecutionEvents(x.ID, 0, 0)
			exited := false
			for _, ev := range events {
				exited = exited || ev.Type == domain.EventScriptExited && ev.MessageKey == "script_exit_code"
			}
			if !exited {
				t.Error("run: no script.exited event with script_exit_code")
			}
		})
	}
}

// indent prefixes every line of s with prefix.
func indent(s, prefix string) string {
	lines := strings.SplitAfter(s, "\n")
	var b strings.Builder
	for _, l := range lines {
		if l != "" {
			b.WriteString(prefix + l)
		}
	}
	return b.String()
}

// The -1743 code counts only as a whole number, wherever it stands in the line.
func TestAutomationDenied(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{"136:231: execution error: Not authorized to send Apple events to Mail. (-1743)", true},
		{"Error: Error: Not authorized to send Apple events to System Events. (-1743)", true},
		{"-1743", true},
		{"error -17430", false},
		{"error -21743", false},
		{"error 1743", false},
		{"Not authorized to send Apple events", false},
	}
	for _, c := range cases {
		if got := automationDenied([]byte(c.line)); got != c.want {
			t.Errorf("automationDenied(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

// An inline script runs through its interpreter from a file in the execution's directory, in the working directory,
// with the task's variables, as the user, with the default timeout.
func TestInlineScriptEnvironmentAndWorkingDirectory(t *testing.T) {
	e := newEnv(t)
	wd := t.TempDir()
	e.createScript("inline", fmt.Sprintf(`  script:
    inline:
      interpreter: [/bin/sh]
      source: |
        echo "script=$0"
        echo "wd=$(pwd -P)"
        echo "greeting=$GREETING"
        echo "uid=$(id -u)"
        echo "path=$PATH"
    workingDirectory: %s
    environment:
      GREETING: hello
`, wd))
	x := e.runScript("inline", domain.StatusCompleted)
	lines := e.output(x.ID)
	realWD, _ := filepath.EvalSymlinks(wd)
	script := filepath.Join(x.ExecutionDir, "script.sh")
	for _, want := range []string{"stdout: script=" + script, "stdout: wd=" + realWD, "stdout: greeting=hello",
		"stdout: uid=" + strconv.Itoa(os.Getuid()), "stdout: path=" + os.Getenv("PATH")} {
		if !contains(lines, want) {
			t.Errorf("missing %q in %q", want, lines)
		}
	}
	if data, err := os.ReadFile(script); err != nil || !strings.Contains(string(data), "greeting=$GREETING") {
		t.Errorf("the script file: %v %q", err, data)
	}
	if x.TimeoutAt == nil || x.StartedAt == nil || x.TimeoutAt.Sub(*x.StartedAt) != 60*time.Minute {
		t.Errorf("timeout %v from %v", x.TimeoutAt, x.StartedAt)
	}
	if x.Script.Environment["GREETING"] != "hello" || x.Script.WorkingDirectory != wd || x.Script.ScriptPath != script {
		t.Errorf("script record %+v", x.Script)
	}

	e.createScript("home", "  script:\n    command: [/bin/sh, -c, \"pwd -P\"]\n")
	x = e.runScript("home", domain.StatusCompleted)
	home, _ := filepath.EvalSymlinks(e.app.d.Paths.UserHome)
	if lines := e.output(x.ID); !contains(lines, "stdout: "+home) {
		t.Errorf("default working directory: %q, want %s", lines, home)
	}
	if x.TimeoutAt == nil || x.StartedAt == nil || x.TimeoutAt.Sub(*x.StartedAt) != 60*time.Minute {
		t.Errorf("home: timeout %v from %v, want 60 minutes after the start", x.TimeoutAt, x.StartedAt)
	}
}

// A task's variable replaces one of the same name from the environment the daemon gives its processes: the program
// sees the task's value, under the name once, and a variable the task does not set reaches it unchanged. The app tests
// leave HarnessEnv unset, so that environment is the test process's own.
func TestScriptVariableReplacesAnInheritedOne(t *testing.T) {
	t.Setenv("GREETING", "inherited")
	t.Setenv("PARTING", "inherited too")
	e := newEnv(t)
	// env, by its absolute path, prints the whole environment, so no lookup depends on the variable.
	e.createScript("replace", "  script:\n    command: [/usr/bin/env]\n    environment:\n      GREETING: hello\n")
	x := e.runScript("replace", domain.StatusCompleted)
	var greetings, partings []string
	for _, l := range e.output(x.ID) {
		if v, ok := strings.CutPrefix(l, "stdout: GREETING="); ok {
			greetings = append(greetings, v)
		}
		if v, ok := strings.CutPrefix(l, "stdout: PARTING="); ok {
			partings = append(partings, v)
		}
	}
	if len(greetings) != 1 || greetings[0] != "hello" {
		t.Errorf("GREETING in the program's environment = %q, want once, \"hello\"", greetings)
	}
	if len(partings) != 1 || partings[0] != "inherited too" {
		t.Errorf("PARTING in the program's environment = %q, want once, \"inherited too\"", partings)
	}
	if got := x.Script.Environment["GREETING"]; got != "hello" {
		t.Errorf("the record's GREETING = %q, want \"hello\"", got)
	}
}

// harmflow-app#1028: the daemon's CODEX_HOME names a Codex installation, whose environment reaches no other process, so
// a script's program starts without it; a task that sets CODEX_HOME itself gives its program the task's value, once.
func TestScriptProgramStartsWithoutTheDaemonsCodexHome(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	e := newEnv(t)
	for _, c := range []struct {
		id, environment string
		want            []string
	}{
		{"unset", "", nil},
		{"its-own", "    environment:\n      CODEX_HOME: /the-task-home\n", []string{"/the-task-home"}},
	} {
		t.Run(c.id, func(t *testing.T) {
			// env, by its absolute path, prints the whole environment, so no lookup depends on the variable.
			e.createScript(c.id, "  script:\n    command: [/usr/bin/env]\n"+c.environment)
			x := e.runScript(c.id, domain.StatusCompleted)
			var got []string
			for _, l := range e.output(x.ID) {
				if v, ok := strings.CutPrefix(l, "stdout: CODEX_HOME="); ok {
					got = append(got, v)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("CODEX_HOME in the program's environment = %q, want %q", got, c.want)
			}
		})
	}
}

// Standard output and error reach the events, each line with its stream, and are kept redacted.
func TestScriptOutputIsMarkedAndRedacted(t *testing.T) {
	e := newEnv(t)
	token := "ghp_" + strings.Repeat("a", 36)
	e.createScript("streams", fmt.Sprintf("  script:\n    command: [/bin/sh, -c, \"echo out; echo %s >&2\"]\n", token))
	x := e.runScript("streams", domain.StatusCompleted)
	lines := e.output(x.ID)
	if !contains(lines, "stdout: out") || !contains(lines, "stderr: [REDACTED]") {
		t.Errorf("output %q", lines)
	}
	out, err := e.app.ExecutionOutput(x.ID, 0)
	if err != nil || len(out.Attempts) != 1 || strings.Contains(out.Attempts[0].Text, token) ||
		!strings.Contains(out.Attempts[0].Text, "out\n") {
		t.Errorf("raw capture %+v %v", out, err)
	}
}

// The record keeps the program redacted like its raw output: a command's arguments, an inline script's interpreter
// arguments and source, and the values of the task's variables, as the daemon returns it and as a restarted daemon
// reads it back. A variable's name and the parts of an argument that hold no credential are kept as written.
func TestScriptRecordIsRedacted(t *testing.T) {
	e := newEnv(t)
	token := "ghp_" + strings.Repeat("a", 36)
	e.createScript("command", fmt.Sprintf(
		"  script:\n    command: [/bin/echo, --token=%s]\n    environment:\n      API_KEY: %s\n", token, token))
	e.createScript("inline", fmt.Sprintf(`  script:
    inline:
      interpreter: [/usr/bin/env, GH_TOKEN=%s, /bin/sh]
      source: echo %s
    environment:
      API_KEY: %s
`, token, token, token))
	command := e.runScript("command", domain.StatusCompleted).ID
	inline := e.runScript("inline", domain.StatusCompleted).ID
	vars := map[string]string{"API_KEY": "[REDACTED]"}

	check := func(e *env, when string) {
		t.Helper()
		x, err := e.app.GetExecution(command)
		if err != nil {
			t.Fatalf("GetExecution(%s) %s: %v", command, when, err)
		}
		if want := []string{"/bin/echo", "--token=[REDACTED]"}; !slices.Equal(x.Script.Command, want) {
			t.Errorf("GetExecution(%s).Script.Command %s = %q, want %q", command, when, x.Script.Command, want)
		}
		if !maps.Equal(x.Script.Environment, vars) {
			t.Errorf("GetExecution(%s).Script.Environment %s = %q, want %q", command, when, x.Script.Environment, vars)
		}
		noToken(t, x.Script, command, when, token)

		x, err = e.app.GetExecution(inline)
		if err != nil {
			t.Fatalf("GetExecution(%s) %s: %v", inline, when, err)
		}
		if want := []string{"/usr/bin/env", "GH_TOKEN=[REDACTED]", "/bin/sh"}; !slices.Equal(x.Script.Interpreter, want) {
			t.Errorf("GetExecution(%s).Script.Interpreter %s = %q, want %q", inline, when, x.Script.Interpreter, want)
		}
		if want := "echo [REDACTED]"; x.Script.Source != want {
			t.Errorf("GetExecution(%s).Script.Source %s = %q, want %q", inline, when, x.Script.Source, want)
		}
		if !maps.Equal(x.Script.Environment, vars) {
			t.Errorf("GetExecution(%s).Script.Environment %s = %q, want %q", inline, when, x.Script.Environment, vars)
		}
		noToken(t, x.Script, inline, when, token)
	}
	check(e, "after the run")
	check(e.restart(t), "after a restart")
}

// The record keeps the working directory and the program's path redacted like the raw output, as the daemon returns it
// and as a restarted daemon reads it back, while the program still runs from its real path in the real directory. The
// parts of each path that hold no credential are kept as written.
func TestScriptRecordRedactsItsPaths(t *testing.T) {
	e := newEnv(t)
	token := "ghp_" + strings.Repeat("a", 36)
	base := t.TempDir()
	dir := filepath.Join(base, token)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("os.Mkdir(%s): %v", dir, err)
	}
	// The program leaves a file where it runs, which proves both its path and its working directory were the real ones.
	tool := filepath.Join(dir, "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\ntouch ran\n"), 0o700); err != nil {
		t.Fatalf("os.WriteFile(%s): %v", tool, err)
	}
	e.createScript("paths", fmt.Sprintf("  script:\n    command: [%s]\n    workingDirectory: %s\n", tool, dir))
	id := e.runScript("paths", domain.StatusCompleted).ID
	if _, err := os.Stat(filepath.Join(dir, "ran")); err != nil {
		t.Errorf("the program's mark in its working directory: %v, want the file the program wrote", err)
	}

	wantDir := filepath.Join(base, "[REDACTED]")
	wantProgram := filepath.Join(wantDir, "tool")
	check := func(e *env, when string) {
		t.Helper()
		x, err := e.app.GetExecution(id)
		if err != nil {
			t.Fatalf("GetExecution(%s) %s: %v", id, when, err)
		}
		if x.Script.WorkingDirectory != wantDir {
			t.Errorf("GetExecution(%s).Script.WorkingDirectory %s = %q, want %q", id, when, x.Script.WorkingDirectory,
				wantDir)
		}
		if x.Script.Program != wantProgram {
			t.Errorf("GetExecution(%s).Script.Program %s = %q, want %q", id, when, x.Script.Program, wantProgram)
		}
		if want := []string{wantProgram}; !slices.Equal(x.Script.Command, want) {
			t.Errorf("GetExecution(%s).Script.Command %s = %q, want %q", id, when, x.Script.Command, want)
		}
		noToken(t, x.Script, id, when, token)
	}
	check(e, "after the run")
	check(e.restart(t), "after a restart")
}

// noToken fails t when the script record holds token anywhere.
func noToken(t *testing.T, rec *domain.ScriptRun, id, when, token string) {
	t.Helper()
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("json.Marshal(record of %s): %v", id, err)
	}
	if strings.Contains(string(data), token) {
		t.Errorf("the record of %s %s holds the token: %s", id, when, data)
	}
}

// script.started comes before every line of the program's output, and script.exited after it, also for a program that
// writes at once, whose first lines once raced the record of its start. The order was a race, so the test runs often.
func TestScriptStartedComesBeforeItsOutput(t *testing.T) {
	e := newEnv(t)
	e.createScript("early", "  script:\n    command: [/bin/sh, -c, \"echo one; echo two >&2\"]\n")
	for run := 1; run <= 30; run++ {
		x := e.runScript("early", domain.StatusCompleted)
		e.output(x.ID) // waits for the execution's last event
		events, _, _ := e.app.ExecutionEvents(x.ID, 0, 0)
		var started, exited int64
		var output []int64
		for _, ev := range events {
			switch ev.Type {
			case domain.EventScriptStarted:
				started = ev.ID
			case domain.EventScriptExited:
				exited = ev.ID
			case domain.EventScriptOutput:
				output = append(output, ev.ID)
			}
		}
		if started == 0 || exited == 0 || len(output) != 2 {
			t.Fatalf("run %d: script.started %d, script.exited %d, and %d output lines, want both events and 2 lines",
				run, started, exited, len(output))
		}
		for _, id := range output {
			if id < started || id > exited {
				t.Fatalf("run %d: script.output %d is not between script.started %d and script.exited %d",
					run, id, started, exited)
			}
		}
	}
}

// floodLines is how many lines the flood task writes to each stream: more than its pipe and the recorder's queue of 64
// lines hold, so a program whose output is never released stalls on a write until its timeout ends it.
const floodLines = 5000

// floodScript is a task that writes floodLines numbered lines to stdout and as many to stderr, and exits with code 0.
var floodScript = fmt.Sprintf(`  script:
    command: [/bin/sh, -c, "i=1; while [ $i -le %d ]; do echo \"out $i of the lines no pipe holds\"; echo \"err $i of the lines no pipe holds\" >&2; i=$((i+1)); done"]
  execution:
    timeoutMinutes: 1
`, floodLines)

// floodLinesOf is the output floodScript writes to stream, as output returns it, in order.
func floodLinesOf(stream, word string) []string {
	lines := make([]string, floodLines)
	for i := range lines {
		lines[i] = fmt.Sprintf("%s: %s %d of the lines no pipe holds", stream, word, i+1)
	}
	return lines
}

// runFlood runs the flood task, which must complete with script.started before each of its output lines, every line
// recorded once, each stream in its own order. It returns the types of the execution's other events, in order.
func (e *env) runFlood(task string) []string {
	e.t.Helper()
	x := e.runScript(task, domain.StatusCompleted)
	lines := e.output(x.ID)
	var stdout, stderr []string
	for _, l := range lines {
		if strings.HasPrefix(l, "stderr: ") {
			stderr = append(stderr, l)
		} else {
			stdout = append(stdout, l)
		}
	}
	if !slices.Equal(stdout, floodLinesOf("stdout", "out")) || !slices.Equal(stderr, floodLinesOf("stderr", "err")) {
		e.t.Errorf("the flood recorded %d stdout and %d stderr lines, want each of the %d lines of each stream once, in order",
			len(stdout), len(stderr), floodLines)
	}
	events, _, _ := e.app.ExecutionEvents(x.ID, 0, 0)
	var others []string
	var started int64
	for _, ev := range events {
		switch ev.Type {
		case domain.EventScriptOutput:
			if started == 0 || ev.ID < started {
				e.t.Fatalf("script.output %d comes before script.started %d", ev.ID, started)
			}
			continue
		case domain.EventScriptStarted:
			started = ev.ID
		}
		others = append(others, ev.Type)
	}
	return others
}

// scriptSaves stands in for the execution repository. It notes the process identity of each save of a script
// execution's record made before its script.started event, and fails those saves while failing is set.
type scriptSaves struct {
	ports.ExecutionRepository
	failing atomic.Bool
	mu      sync.Mutex
	started map[string]bool           // the executions whose script.started was logged
	early   []*domain.ProcessIdentity // the identity each save before script.started held
	failed  int                       // the saves it failed
}

var _ ports.ExecutionRepository = (*scriptSaves)(nil)

// wrap puts the double in front of the env's execution repository and watches its event log for script.started.
func (s *scriptSaves) wrap(e *env) {
	s.ExecutionRepository, e.records = e.records, s
	s.started = map[string]bool{}
	e.events.setHook(func(ev domain.Event) {
		if ev.Type == domain.EventScriptStarted {
			s.mu.Lock()
			s.started[ev.ExecutionID] = true
			s.mu.Unlock()
		}
	})
}

func (s *scriptSaves) Save(x *domain.Execution) error {
	if x.Script == nil || x.Status.IsTerminal() {
		return s.ExecutionRepository.Save(x)
	}
	s.mu.Lock()
	early := !s.started[x.ID]
	if early {
		s.early = append(s.early, x.Script.Process)
	}
	fail := early && s.failing.Load()
	if fail {
		s.failed++
	}
	s.mu.Unlock()
	if fail {
		return errors.New("no space left on device")
	}
	return s.ExecutionRepository.Save(x)
}

// takeEarly returns the identities the saves before script.started held since the last call, and how many it failed.
func (s *scriptSaves) takeEarly() ([]*domain.ProcessIdentity, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	early, failed := s.early, s.failed
	s.early, s.failed = nil, 0
	return early, failed
}

// When reading the program's process identity fails, the held output is still released: a program that writes more
// than its pipes hold is not stalled, every line comes after script.started, and the record holds no identity.
func TestHeldOutputIsReleasedWhenTheIdentityReadFails(t *testing.T) {
	saves := &scriptSaves{}
	var failing atomic.Bool
	e := newEnv(t, saves.wrap, func(e *env) {
		e.identify = func(ctx context.Context, pid int) (domain.ProcessIdentity, error) {
			if failing.Load() {
				return domain.ProcessIdentity{}, errors.New("ps: exit status 1")
			}
			return identifyProcess(ctx, pid)
		}
	})
	e.createScript("flood", floodScript)
	want := e.runFlood("flood")
	_, _ = saves.takeEarly()

	failing.Store(true)
	if got := e.runFlood("flood"); !slices.Equal(got, want) {
		t.Errorf("events with the identity read failing = %v, want %v as when it succeeds", got, want)
	}
	early, _ := saves.takeEarly()
	if len(early) == 0 {
		t.Fatal("the record was not saved before script.started")
	}
	for i, id := range early {
		if id != nil {
			t.Errorf("save %d before script.started holds the process identity %+v, want none", i+1, *id)
		}
	}
}

// When saving the execution's record before script.started fails, the held output is still released: a program that
// writes more than its pipes hold is not stalled, and every line comes after script.started.
func TestHeldOutputIsReleasedWhenTheRecordSaveFails(t *testing.T) {
	saves := &scriptSaves{}
	e := newEnv(t, saves.wrap)
	e.createScript("flood", floodScript)
	want := e.runFlood("flood")
	_, _ = saves.takeEarly()

	saves.failing.Store(true)
	if got := e.runFlood("flood"); !slices.Equal(got, want) {
		t.Errorf("events with the save failing = %v, want %v as when it succeeds", got, want)
	}
	if _, failed := saves.takeEarly(); failed == 0 {
		t.Error("no save of the record before script.started failed")
	}
}

// Cancelling, and the timeout, stop the program and the process it started in the background.
func TestScriptStopEndsItsProcesses(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	body := fmt.Sprintf(`  script:
    command: [/bin/sh, -c, "sleep 600 & echo $! > %s/child; sleep 600"]
  execution:
    cancelGraceSeconds: 1
`, dir)
	e.createScript("cancel", body)
	res, _ := e.app.RunTask("cancel")
	child := waitForPid(t, filepath.Join(dir, "child"))
	if err := e.app.CancelExecution(res.ExecutionID); err != nil {
		t.Fatal(err)
	}
	x := e.wait(res.ExecutionID, domain.StatusCancelled)
	e.idle("cancel")
	if alive(child) {
		t.Errorf("the background child %d survived the cancellation", child)
	}
	if x.Attempts[0].Outcome != domain.AttemptCancelled {
		t.Errorf("attempt %+v", x.Attempts[0])
	}

	// Set before the run starts, on this App alone: long enough on a loaded host for the shell to start its child first.
	e.app.d.TimeoutUnit = 3 * time.Second
	_ = os.Remove(filepath.Join(dir, "child"))
	e.createScript("slow", strings.Replace(body, "cancelGraceSeconds: 1", "cancelGraceSeconds: 1\n    timeoutMinutes: 1", 1))
	res, _ = e.app.RunTask("slow")
	child = waitForPid(t, filepath.Join(dir, "child"))
	x = e.wait(res.ExecutionID, domain.StatusFailed)
	e.idle("slow")
	if x.ErrorKey != "execution_timed_out" || x.Attempts[0].Outcome != domain.AttemptTimedOut || alive(child) {
		t.Errorf("timed out: %s, attempt %+v, child alive %v", x.ErrorKey, x.Attempts[0], alive(child))
	}
}

// Cancelling, and the timeout, end a program that ignores SIGTERM, and the child it started that ignores it too, once
// the grace period is over: neither outlives the execution, and the attempt records SIGKILL's exit code, 137.
//
// The program ignores SIGTERM before it writes its pid, and its child inherits the ignore, sets it again, and writes
// its own pid before it execs sleep: the test waits for both pids before it cancels or lets the timeout elapse, so a
// SIGTERM that came before a trap was in place cannot end either process early and leave the grace unused.
func TestScriptStopEndsAProgramIgnoringSIGTERM(t *testing.T) {
	// The execution ends only once the grace is over, and the timed-out one once its timeout has elapsed too, so the
	// wait is those and the margin TestScriptExitKeepsItsResultThroughACancel measured for the kill and the end under
	// load.
	const grace, timeout = time.Second, 3 * time.Second
	const killAndEnd = 30 * time.Second
	e := newEnv(t)
	dir := t.TempDir()
	body := fmt.Sprintf(`  script:
    command: [/bin/sh, -c, "trap '' TERM; echo $$ > %[1]s/program; /bin/sh -c 'trap \"\" TERM; echo $$ > %[1]s/child; exec sleep 600' & sleep 600"]
  execution:
    cancelGraceSeconds: 1
`, dir)
	pids := func() (int, int) {
		t.Helper()
		return waitForPid(t, filepath.Join(dir, "program")), waitForPid(t, filepath.Join(dir, "child"))
	}
	ended := func(name string, x ExecutionView, outcome domain.AttemptOutcome, program, child int) {
		t.Helper()
		if alive(program) {
			t.Errorf("%s: the program %d survived the grace period", name, program)
		}
		if alive(child) {
			t.Errorf("%s: the background child %d survived the grace period", name, child)
		}
		at := x.Attempts[0]
		if at.Outcome != outcome {
			t.Errorf("%s: attempt outcome = %q, want %q", name, at.Outcome, outcome)
		}
		if c := at.ExitCode; c == nil || *c != 137 {
			got := "none"
			if c != nil {
				got = strconv.Itoa(*c)
			}
			t.Errorf("%s: attempt exit code = %s, want 137, SIGKILL's once the grace was over", name, got)
		}
		if x.Script == nil || x.Script.Signal != "SIGKILL" {
			t.Errorf("%s: script record %+v, want it ended by SIGKILL", name, x.Script)
		}
	}

	e.createScript("cancel", body)
	res, _ := e.app.RunTask("cancel")
	program, child := pids()
	if err := e.app.CancelExecution(res.ExecutionID); err != nil {
		t.Fatal(err)
	}
	x := e.waitWithin(grace+killAndEnd, res.ExecutionID, domain.StatusCancelled)
	e.idle("cancel")
	ended("cancelled", x, domain.AttemptCancelled, program, child)

	// Set before the run starts, on this App alone: long enough on a loaded host for the program to set its trap and
	// start its child first.
	e.app.d.TimeoutUnit = timeout
	_ = os.Remove(filepath.Join(dir, "program"))
	_ = os.Remove(filepath.Join(dir, "child"))
	e.createScript("slow", strings.Replace(body, "cancelGraceSeconds: 1", "cancelGraceSeconds: 1\n    timeoutMinutes: 1", 1))
	res, _ = e.app.RunTask("slow")
	program, child = pids()
	x = e.waitWithin(timeout+grace+killAndEnd, res.ExecutionID, domain.StatusFailed)
	e.idle("slow")
	if x.ErrorKey != "execution_timed_out" {
		t.Errorf("timed out: error key = %q, want execution_timed_out", x.ErrorKey)
	}
	ended("timed out", x, domain.AttemptTimedOut, program, child)
}

// heldStep holds the first call of a step that writes to disk until free is called, and closes held once it holds it.
type heldStep struct {
	first   sync.Once
	freed   sync.Once
	held    chan struct{}
	release chan struct{}
}

func newHeldStep() *heldStep {
	return &heldStep{held: make(chan struct{}), release: make(chan struct{})}
}

// hold blocks the first caller until free; every later caller passes.
func (h *heldStep) hold() {
	h.first.Do(func() {
		close(h.held)
		<-h.release
	})
}

func (h *heldStep) free() { h.freed.Do(func() { close(h.release) }) }

// heldNotices stands in for the state store: it holds the save of the notices whose newest is an execution's failure.
type heldNotices struct {
	ports.StateStore
	step *heldStep
}

var _ ports.StateStore = (*heldNotices)(nil)

func (h *heldNotices) Save(name string, v any) error {
	if list, ok := v.([]Notification); ok && name == "notifications" && len(list) > 0 &&
		list[0].EventType == domain.EventExecutionFailed {
		h.step.hold()
	}
	return h.StateStore.Save(name, v)
}

// heldIndex stands in for the execution repository and holds where it writes the index file: in the save of a record
// of an execution that ended, made with no HoldIndex under way, or else in the last release of a HoldIndex under which
// such a save was made.
type heldIndex struct {
	ports.ExecutionRepository
	step    *heldStep
	mu      sync.Mutex
	holds   int
	pending bool
}

var _ ports.ExecutionRepository = (*heldIndex)(nil)

func (h *heldIndex) Save(x *domain.Execution) error {
	err := h.ExecutionRepository.Save(x)
	h.mu.Lock()
	writes := x.Status.IsTerminal() && h.holds == 0
	h.pending = h.pending || x.Status.IsTerminal() && h.holds > 0
	h.mu.Unlock()
	if writes {
		h.step.hold()
	}
	return err
}

func (h *heldIndex) HoldIndex() func() {
	release := h.ExecutionRepository.HoldIndex()
	h.mu.Lock()
	h.holds++
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		h.holds--
		writes := h.holds == 0 && h.pending
		if writes {
			h.pending = false
		}
		h.mu.Unlock()
		if writes {
			h.step.hold()
		}
		release()
	}
}

// harmflow-app#886: once an execution has failed, neither the save of its failure's notice nor the write of the index
// file stands between its terminal status and its task leaving the running set. With either step held, the task
// leaves it; released, the step is still done, and the notice is still published after the failure.
func TestScriptTaskLeavesTheRunningSetWhileItsEndIsWritten(t *testing.T) {
	for _, tc := range []struct {
		name string
		wrap func(step *heldStep) func(*env)
		// written reports whether the held step's write holds the failed execution.
		written func(e *env, id string) bool
	}{
		{"notice save held", func(step *heldStep) func(*env) {
			return func(e *env) { e.state = &heldNotices{StateStore: e.state, step: step} }
		}, func(e *env, id string) bool {
			var list []Notification
			if _, err := e.app.d.State.Load("notifications", &list); err != nil {
				return false
			}
			return slices.ContainsFunc(list, func(n Notification) bool {
				return n.ExecutionID == id && n.EventType == domain.EventExecutionFailed
			})
		}},
		{"index write held", func(step *heldStep) func(*env) {
			return func(e *env) { e.records = &heldIndex{ExecutionRepository: e.records, step: step} }
		}, func(e *env, id string) bool {
			data, err := os.ReadFile(filepath.Join(e.paths.Executions, fsstore.IndexFile))
			if err != nil {
				return false
			}
			var doc struct {
				Executions []struct {
					Summary domain.ExecutionSummary `json:"summary"`
				} `json:"executions"`
			}
			if json.Unmarshal(data, &doc) != nil {
				return false
			}
			for _, en := range doc.Executions {
				if en.Summary.ID == id && en.Summary.Status == domain.StatusFailed {
					return true
				}
			}
			return false
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := newHeldStep()
			e := newEnv(t, tc.wrap(step))
			t.Cleanup(step.free) // before the App stops, which waits for its executions
			e.createScript("fails", `  script:
    command: [/bin/sh, -c, "exit 1"]
`)
			res, err := e.app.RunTask("fails")
			if err != nil || res.Outcome != "started" {
				t.Fatalf("RunTask(fails) = %+v, %v; want it started", res, err)
			}
			select {
			case <-step.held:
			case <-time.After(time.Minute):
				t.Fatal("the step to hold never ran")
			}
			e.wait(res.ExecutionID, domain.StatusFailed)
			e.idle("fails")

			step.free()
			if !e.poll(10*time.Second, func() bool { return tc.written(e, res.ExecutionID) }) {
				t.Errorf("once released, the held step never wrote execution %s", res.ExecutionID)
			}
			var order []string
			ch, _, cancel := e.app.Subscribe(1)
			defer cancel()
			for drained := false; !drained; {
				select {
				case ev := <-ch:
					if ev.ExecutionID == res.ExecutionID && (ev.Type == domain.EventExecutionFailed ||
						ev.Type == domain.EventNotificationCreated && ev.Payload["eventType"] == domain.EventExecutionFailed) {
						order = append(order, ev.Type)
					}
				default:
					drained = true
				}
			}
			if want := []string{domain.EventExecutionFailed, domain.EventNotificationCreated}; !slices.Equal(order, want) {
				t.Errorf("events of execution %s = %v, want %v", res.ExecutionID, order, want)
			}
		})
	}
}

// A program that exits on its own leaves no background process running once the execution ends, even one that redirects
// its output, and the log names it; the execution keeps the result the program's exit status gives.
//
// $! is the shell the program forks, which runs sleep only once it execs, and the log names a leftover by what it is
// when it is ended. Under load the program could exit before that exec, so before it writes the child's pid and exits
// it polls, 50 times at most, until the kernel names the child sleep: ps's ucomm, padded to 16 columns, reads the name
// the log gives.
func TestScriptExitEndsWhatTheProgramLeft(t *testing.T) {
	needProcessTable(t)
	e := newEnv(t)
	dir := t.TempDir()
	e.createScript("leaves", fmt.Sprintf(`  script:
    command: [/bin/sh, -c, "sleep 600 >/dev/null 2>&1 & c=$!; i=0; while [ $i -lt 50 ]; do case $(ps -o ucomm= -p $c) in sleep*) break;; esac; sleep 0.05; i=$((i+1)); done; echo $c > %s/child"]
  execution:
    cancelGraceSeconds: 1
`, dir))
	x := e.runScript("leaves", domain.StatusCompleted)
	child := waitForPid(t, filepath.Join(dir, "child"))
	if alive(child) {
		t.Errorf("the background child %d survived the program's exit", child)
	}
	if x.Attempts[0].Outcome != domain.AttemptSucceeded || *x.Script.ExitCode != 0 {
		t.Errorf("attempt %+v, script %+v", x.Attempts[0], x.Script)
	}
	events, _, _ := e.app.ExecutionEvents(x.ID, 0, 0)
	named := false
	for _, ev := range events {
		named = named || ev.Type == domain.EventProcessEnded && ev.MessageKey == "process_left_ended" &&
			fmt.Sprint(ev.Payload["pid"]) == strconv.Itoa(child) && ev.Payload["executable"] == "sleep"
	}
	if !named {
		t.Errorf("the log does not name the background child %d: %+v", child, events)
	}
}

// A program that exits on its own keeps the result its exit status gives, though a cancel comes while the process it
// left running, which ignores SIGTERM, is ended over the grace period.
//
// $! is the subshell the program forks, which ignores SIGTERM only once it has run its trap, and the daemon sends
// SIGTERM to what the program left as soon as the program exits. Under load the program could exit before that trap
// ran: the subshell died of the SIGTERM, nothing was left for the grace period, and the execution ended before the
// cancel came. So the subshell marks its trap in place before it execs sleep, and the program polls for the mark, 100
// times at most, before it writes the child's pid and exits; a trap never set fails the wait for that pid rather than
// the cancel.
func TestScriptExitKeepsItsResultThroughACancel(t *testing.T) {
	// The execution ends only once the grace is over, since the leftover outlasts it, so the wait is the grace and a
	// margin for the kill and the execution's end. Unloaded, the end came within 0.1 s of the grace. At a load average of
	// 95 to 167 it came up to 7.8 s after it: the daemon's steps around the grace stretched with the load (identifying
	// the program and logging its start, when the cancel came first; starting the stop; waiting out the grace itself),
	// while the kill and the records of the end stayed under 0.1 s. The margin is about four times that.
	const grace = 2 * time.Second
	const killAndEnd = 30 * time.Second
	e := newEnv(t)
	dir := t.TempDir()
	e.createScript("late", fmt.Sprintf(`  script:
    command: [/bin/sh, -c, "(trap '' TERM; : > %[1]s/trapped; exec sleep 600) >/dev/null 2>&1 & c=$!; i=0; while [ ! -e %[1]s/trapped ] && [ $i -lt 100 ]; do sleep 0.05; i=$((i+1)); done; [ -e %[1]s/trapped ] && echo $c > %[1]s/child; echo $$ > %[1]s/program"]
  execution:
    cancelGraceSeconds: %[2]d
`, dir, int(grace/time.Second)))
	res, err := e.app.RunTask("late")
	if err != nil || res.Outcome != "started" {
		t.Fatalf("run late: %v %+v", err, res)
	}
	child := waitForPid(t, filepath.Join(dir, "child"))
	waitReaped(t, waitForPid(t, filepath.Join(dir, "program")))
	if err := e.app.CancelExecution(res.ExecutionID); err != nil {
		t.Fatal(err)
	}
	x := e.waitWithin(grace+killAndEnd, res.ExecutionID, domain.StatusCompleted)
	e.idle("late")
	if x.Attempts[0].Outcome != domain.AttemptSucceeded {
		t.Errorf("attempt %+v", x.Attempts[0])
	}
	if alive(child) {
		t.Errorf("the background child %d survived the program's exit", child)
	}
}

// waitReaped waits until the process has exited and been reaped, then a moment more, so that what waits for it has
// seen it exit.
func waitReaped(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			time.Sleep(100 * time.Millisecond)
			return
		}
	}
	t.Fatalf("process %d never exited", pid)
}

// needProcessTable skips a test of what the daemon finds and ends outside a harness's or a program's group, which
// only a build that reads the process table does.
func needProcessTable(t *testing.T) {
	t.Helper()
	if !procutil.ReadsProcessTable() {
		t.Skip("needs the process table, which this build does not read")
	}
}

func waitForPid(t *testing.T, path string) int {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				return pid
			}
		}
	}
	t.Fatalf("no pid in %s", path)
	return 0
}

func alive(pid int) bool {
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return false
		}
	}
	return true
}

// A daemon that starts after a crash ends what an interrupted script execution's program left running, and nothing in
// a group it cannot prove is that program's.
func TestRecoveryEndsWhatTheProgramLeft(t *testing.T) {
	e := newEnv(t)
	start := func() (*procutil.Process, procutil.Identity) {
		p, err := procutil.StartLines(ports.Invocation{Path: "/bin/sh", Args: []string{"-c", "sleep 600 & sleep 600"}},
			nil, func([]byte) {}, func([]byte) {})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.Stop(0) })
		id, err := procutil.Identify(t.Context(), p.Pid())
		if err != nil {
			t.Fatal(err)
		}
		return p, id
	}
	record := func(id procutil.Identity) *domain.Execution {
		x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: "left"},
			Spec: domain.TaskSpec{Type: domain.TypeScriptTask}}, domain.TriggerManual, nil, time.Now())
		x.Status = domain.StatusRunning
		x.Script = &domain.ScriptRun{Program: "/bin/sh",
			Process: &domain.ProcessIdentity{Group: id.Group, LeaderStart: id.LeaderStart, Boot: id.Boot}}
		_ = e.app.d.Executions.Save(x)
		return x
	}
	ours, oursID := start()
	theirs, theirsID := start()
	theirsID.LeaderStart = "Thu Jan  1 00:00:00 1970" // the id now names a group another program leads
	x, other := record(oursID), record(theirsID)
	if err := e.app.recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ours.Done():
	case <-time.After(5 * time.Second):
		t.Error("the program the interrupted execution left is still running")
	}
	got, _ := e.app.GetExecution(x.ID)
	if got.Status != domain.StatusInterrupted || !hasWarning(got.Warnings, "script_leftovers_ended") || got.Script.Process != nil {
		t.Errorf("interrupted execution %s, warnings %+v, script %+v", got.Status, got.Warnings, got.Script)
	}
	select {
	case <-theirs.Done():
		t.Error("a group the record could not prove was the program's was ended")
	default:
	}
	if g, _ := e.app.GetExecution(other.ID); hasWarning(g.Warnings, "script_leftovers_ended") {
		t.Errorf("warnings %+v", g.Warnings)
	}
}

// The record keeps the program as it ran, whatever edit follows.
func TestScriptRecordKeepsWhatRan(t *testing.T) {
	e := newEnv(t)
	body := "  script:\n    inline:\n      interpreter: [/bin/sh]\n      source: echo first\n"
	e.createScript("edited", body)
	x := e.runScript("edited", domain.StatusCompleted)
	view, _ := e.app.GetTask("edited")
	if _, err := e.app.UpdateTask(t.Context(), "edited", TaskInput{YAML: strings.Replace(view.YAML, "echo first", "echo second", 1),
		BaseRevision: view.Revision}); err != nil {
		t.Fatal(err)
	}
	got, _ := e.app.GetExecution(x.ID)
	if got.Script.Source != "echo first" || got.Script.Interpreter[0] != "/bin/sh" {
		t.Errorf("record %+v", got.Script)
	}
}

// A task that declares only other systems shows why it does not run here, and no firing starts it.
func TestScriptDoesNotRunOnAnUndeclaredSystem(t *testing.T) {
	e := newEnv(t)
	v := e.createScript("windows", "  script:\n    command: [/bin/echo]\n    systems: [windows]\n"+
		"  schedule:\n    interval: 1h\n")
	if !hasWarning(v.Warnings, "script_system_not_declared") {
		t.Errorf("task warnings %+v", v.Warnings)
	}
	_, err := e.app.RunTask("windows")
	if ae, ok := err.(*Error); !ok || ae.Code != CodeConflict || ae.Key != "script_system_not_declared" ||
		ae.Params["systems"] != "windows" || ae.Params["system"] != e.app.d.OS {
		t.Errorf("run by hand: %#v", err)
	}
	e.clock.Advance(61 * time.Minute)
	e.app.Tick()
	if xs := e.executions("windows"); len(xs) != 0 {
		t.Errorf("a firing started it: %+v", xs)
	}
	e.createScript("here", fmt.Sprintf("  script:\n    command: [/bin/echo]\n    systems: [%s]\n", e.app.d.OS))
	e.runScript("here", domain.StatusCompleted)
}

// A program not found on this machine is a warning on save, and its execution fails naming it.
func TestMissingInterpreterWarnsAndFails(t *testing.T) {
	e := newEnv(t)
	v := e.createScript("pwsh", "  script:\n    inline:\n      interpreter: [no-such-interpreter-xyz]\n      source: x\n")
	if !hasWarning(v.Warnings, "script_program_not_found") {
		t.Errorf("task warnings %+v", v.Warnings)
	}
	x := e.runScript("pwsh", domain.StatusFailed)
	if x.ErrorKey != "script_program_not_found" || x.ErrorParams["program"] != "no-such-interpreter-xyz" {
		t.Errorf("error %s %v", x.ErrorKey, x.ErrorParams)
	}
	e.createScript("nowhere", "  script:\n    command: [/bin/echo]\n    workingDirectory: /no/such/dir\n")
	if x = e.runScript("nowhere", domain.StatusFailed); x.ErrorKey != "script_working_directory_missing" {
		t.Errorf("missing working directory: %s", x.ErrorKey)
	}
}

// An imported script task is saved disabled, whatever its file says, also over an existing task. Never enabled, it
// still runs by hand, as any disabled task does, and stays disabled.
func TestImportedScriptTaskIsDisabled(t *testing.T) {
	e := newEnv(t)
	yaml := scriptYAML("imported", "  enabled: true\n  script:\n    command: [/bin/echo, hi]\n")
	for _, overwrite := range []bool{false, true} {
		v, err := e.app.ImportTask(t.Context(), yaml, overwrite)
		if err != nil {
			t.Fatal(err)
		}
		if v.Enabled || !strings.Contains(v.YAML, "enabled: false") || !hasWarning(issuesToWarnings(v.Validation.Warnings),
			"script_imported_disabled") {
			t.Errorf("overwrite %v: enabled %v, yaml %q", overwrite, v.Enabled, v.YAML)
		}
		if x := e.runScript("imported", domain.StatusCompleted); x.Trigger != domain.TriggerManual {
			t.Errorf("overwrite %v: the run by hand has trigger %s, want %s", overwrite, x.Trigger, domain.TriggerManual)
		}
		if v, _ := e.app.GetTask("imported"); v.Enabled {
			t.Errorf("overwrite %v: the imported task reads enabled after its run by hand, want disabled", overwrite)
		}
	}
	// Any other type keeps its enabled state on import.
	if v, _ := e.app.ImportTask(t.Context(), taskYAML("general", ""), false); !v.Enabled {
		t.Error("a general task was imported disabled")
	}
}

// With the default profile, the restriction nothing enforces is named on the task and the execution.
func TestScriptRestrictionsAreUnenforced(t *testing.T) {
	e := newEnv(t)
	v := e.createScript("confined", "  script:\n    command: [/bin/echo]\n")
	if !hasWarning(v.Warnings, "restriction_script_unenforced") {
		t.Errorf("task warnings %+v", v.Warnings)
	}
	x := e.runScript("confined", domain.StatusCompleted)
	if len(x.Warnings) != 1 || x.Warnings[0].Code != domain.WarningPolicyUnenforced || x.Warnings[0].Subject != "restrictToWorkspace" {
		t.Errorf("execution warnings %+v", x.Warnings)
	}
	if keys := e.eventKeys(x.ID, domain.EventExecutionCompleted); keys[domain.EventPolicyUnenforced] != "restriction_script_unenforced" {
		t.Errorf("events %v", keys)
	}
	if got := scriptRestrictions(domain.Permissions{Profile: domain.ProfileReadOnly, Network: domain.NetworkDeny}); len(got) != 2 {
		t.Errorf("read-only with no network: %+v", got)
	}
	programs := domain.Permissions{Profile: domain.ProfileCustom,
		Custom: &domain.CustomPermissions{DeniedPrograms: []string{"curl"}}}
	if got := scriptRestrictions(programs); len(got) != 1 || got[0].Subject != "program_lists" {
		t.Errorf("scriptRestrictions(denied programs) = %+v, want program_lists alone", got)
	}
}

// A script task is caught up, queued, and notified like any task.
func TestScriptTaskSharesTheScheduler(t *testing.T) {
	e := newEnv(t)
	e.createScript("weekly", "  script:\n    command: [/bin/sh, -c, \"exit 1\"]\n  schedule:\n    interval: 1h\n")
	e.clock.Advance(3 * time.Hour) // the computer slept through two firings
	e.app.Tick()
	var xs []ExecutionSummary
	e.poll(5*time.Second, func() bool { xs = e.executions("weekly"); return len(xs) == 1 && xs[0].Status.IsTerminal() })
	if len(xs) != 1 || xs[0].Trigger != domain.TriggerCatchUp || xs[0].Status != domain.StatusFailed {
		t.Fatalf("catch-up %+v", xs)
	}
	e.idle("weekly")
	found := false
	for _, n := range e.app.Notifications(false) {
		found = found || (n.ExecutionID == xs[0].ID && n.EventType == domain.EventExecutionFailed)
	}
	if !found {
		t.Error("no notice of the failed program")
	}

	dir := t.TempDir()
	e.createScript("busy", fmt.Sprintf("  script:\n    command: [/bin/sh, -c, \"echo $$ > %s/pid; sleep 600\"]\n", dir))
	first, _ := e.app.RunTask("busy")
	waitForPid(t, filepath.Join(dir, "pid"))
	second, _ := e.app.RunTask("busy")
	third, _ := e.app.RunTask("busy")
	if second.Outcome != "queued" || third.Outcome != "coalesced" || third.ExecutionID != second.ExecutionID {
		t.Errorf("overlapping firings %+v %+v", second, third)
	}
	_ = e.app.CancelExecution(second.ExecutionID)
	_ = e.app.CancelExecution(first.ExecutionID)
	e.wait(first.ExecutionID, domain.StatusCancelled)
	e.idle("busy")
}

// A script task's waiting firing is listed in the queue, and its ended executions in the task's history and in the
// recent history, newest first, with their status and trigger. The program sleeps until its flag file exists, so only
// the first run waits.
func TestScriptTaskInTheQueueAndTheHistory(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	e.createScript("listed", fmt.Sprintf("  script:\n    command: [/bin/sh, -c, \"[ -e %[1]s/go ] && exit 0; echo $$ > %[1]s/pid; "+
		"sleep 600\"]\n  schedule:\n    interval: 1h\n  execution:\n    cancelGraceSeconds: 1\n", dir))
	first, err := e.app.RunTask("listed")
	if err != nil || first.Outcome != "started" {
		t.Fatalf("RunTask(listed) = %+v, %v, want started", first, err)
	}
	waitForPid(t, filepath.Join(dir, "pid"))
	second, _ := e.app.RunTask("listed")
	if second.Outcome != "queued" {
		t.Fatalf("RunTask(listed) while its program runs = %+v, want queued", second)
	}
	if q := e.app.Queue().Waiting; len(q) != 1 || q[0].ID != second.ExecutionID || q[0].TaskID != "listed" ||
		q[0].Status != domain.StatusQueued || q[0].Trigger != domain.TriggerManual {
		t.Errorf("Queue().Waiting = %+v, want the manual run %s of listed", q, second.ExecutionID)
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.app.CancelExecution(first.ExecutionID); err != nil {
		t.Fatal(err)
	}
	e.wait(first.ExecutionID, domain.StatusCancelled)
	e.wait(second.ExecutionID, domain.StatusCompleted)
	e.idle("listed")
	e.clock.Advance(61 * time.Minute) // the interval's firing comes due
	e.app.Tick()
	var runs []ExecutionSummary
	e.poll(10*time.Second, func() bool { runs = e.executions("listed"); return len(runs) == 3 && runs[0].Status.IsTerminal() })
	e.idle("listed")

	describe := func(list []ExecutionSummary) []string {
		var out []string
		for _, s := range list {
			out = append(out, fmt.Sprintf("%s %s %s", s.TaskID, s.Status, s.Trigger))
		}
		return out
	}
	want := []string{"listed completed schedule", "listed completed manual", "listed cancelled manual"}
	if got := describe(e.executions("listed")); !slices.Equal(got, want) {
		t.Errorf("the task's history = %q, want %q", got, want)
	}
	recent := e.app.ListExecutions(ExecutionFilter{Limit: 10}).Rows
	if got := describe(recent); !slices.Equal(got, want) {
		t.Errorf("the recent history = %q, want %q", got, want)
	}
	if len(recent) == 3 && (recent[1].ID != second.ExecutionID || recent[2].ID != first.ExecutionID) {
		t.Errorf("the recent history lists %s and %s, want %s and %s", recent[1].ID, recent[2].ID, second.ExecutionID,
			first.ExecutionID)
	}
}

// eventID is the ID of the execution's first event of the type in its log, or 0 when it has none.
func (e *env) eventID(executionID, eventType string) int64 {
	e.t.Helper()
	events, _, err := e.app.ExecutionEvents(executionID, 0, 0)
	if err != nil {
		e.t.Fatalf("ExecutionEvents(%s): %v", executionID, err)
	}
	for _, ev := range events {
		if ev.Type == eventType {
			return ev.ID
		}
	}
	return 0
}

// A script task on an interval with the queue policy keeps one waiting firing while its program runs, however many of
// its schedule's firings arrive, and that firing starts once the running execution has ended on its own.
func TestScriptScheduledFiringsQueue(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	hold, pid := filepath.Join(dir, "hold"), filepath.Join(dir, "pid")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.createScript("every", fmt.Sprintf("  script:\n    command: [/bin/sh, -c, \"echo $$ > %s; while [ -e %s ]; do sleep 0.05; done\"]\n"+
		"  schedule:\n    interval: 2m\n  concurrency:\n    overlappingRuns: queue\n", pid, hold))
	// fireNext moves the clock just past the task's next firing and lets the scheduler tick, as its loop would.
	fireNext := func() firingRecord {
		t.Helper()
		v, err := e.app.GetTask("every")
		if err != nil || v.NextFireAt == nil {
			t.Fatalf("GetTask(every) = next %v, %v; want a next firing", v.NextFireAt, err)
		}
		e.clock.Advance(v.NextFireAt.Sub(e.clock.Now()) + time.Second)
		e.app.Tick()
		return e.lastFiring("every")
	}

	first := fireNext()
	if first.Outcome != "started" || first.Trigger != domain.TriggerSchedule {
		t.Fatalf("first firing %+v, want started on the schedule", first)
	}
	waitForPid(t, pid)
	second, third := fireNext(), fireNext()
	if second.Outcome != "queued" || second.Trigger != domain.TriggerSchedule || second.ExecutionID == first.ExecutionID {
		t.Errorf("second firing %+v, want queued on the schedule, apart from %s", second, first.ExecutionID)
	}
	if third.Outcome != "coalesced" || third.ExecutionID != second.ExecutionID {
		t.Errorf("third firing %+v, want coalesced into %s", third, second.ExecutionID)
	}
	var waiting []ExecutionSummary
	for _, x := range e.executions("every") {
		if x.Status == domain.StatusQueued {
			waiting = append(waiting, x)
		}
	}
	if len(waiting) != 1 || waiting[0].ID != second.ExecutionID || waiting[0].Trigger != domain.TriggerSchedule {
		t.Fatalf("waiting executions %+v, want only %s, on the schedule", waiting, second.ExecutionID)
	}
	if x, _ := e.app.GetExecution(first.ExecutionID); x.Status != domain.StatusRunning {
		t.Fatalf("first execution is %s while its program runs, want running", x.Status)
	}

	// The program ends on its own, with exit code 0; nothing is cancelled.
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	done := e.wait(first.ExecutionID, domain.StatusCompleted)
	next := e.wait(second.ExecutionID, domain.StatusCompleted)
	e.idle("every")
	for _, x := range []ExecutionView{done, next} {
		if len(x.Attempts) != 1 || x.Attempts[0].ExitCode == nil || *x.Attempts[0].ExitCode != 0 {
			t.Errorf("execution %s attempts %+v, want one that exited 0", x.ID, x.Attempts)
		}
	}
	if next.Trigger != domain.TriggerSchedule {
		t.Errorf("waiting execution's trigger %s, want %s", next.Trigger, domain.TriggerSchedule)
	}
	// The waiting execution starts only after the first one has ended: event IDs increase across every execution's log.
	ended, started := e.eventID(first.ExecutionID, domain.EventExecutionCompleted), e.eventID(second.ExecutionID, domain.EventExecutionStarted)
	if ended == 0 || started <= ended {
		t.Errorf("first execution ended at event %d and the waiting one started at %d, want it to start after", ended, started)
	}
	if xs := e.executions("every"); len(xs) != 2 {
		t.Errorf("%d executions, want 2: %+v", len(xs), xs)
	}
}

// A script task goes through every use case a task has, none of which may assume a harness.
func TestScriptTaskThroughEveryUseCase(t *testing.T) {
	e := newEnv(t)
	e.createScript("full", "  script:\n    command: [/bin/echo, hi]\n")
	if list := e.app.ListTasks(); len(list) != 1 || list[0].Harness != "" || list[0].Type != domain.TypeScriptTask {
		t.Errorf("list %+v", list)
	}
	v, err := e.app.GetTask("full")
	if err != nil || strings.Contains(v.YAML, "harness") || strings.Contains(v.YAML, "prompt") {
		t.Fatalf("get: %v %q", err, v.YAML)
	}
	if _, err := e.app.UpdateTask(t.Context(), "full", TaskInput{YAML: strings.Replace(v.YAML, "hi", "there", 1),
		BaseRevision: v.Revision}); err != nil {
		t.Errorf("update: %v", err)
	}
	if _, err := e.app.SetEnabled(t.Context(), "full", false); err != nil {
		t.Errorf("disable: %v", err)
	}
	if _, err := e.app.SetEnabled(t.Context(), "full", true); err != nil {
		t.Errorf("enable: %v", err)
	}
	if cp, err := e.app.DuplicateTask(t.Context(), "full"); err != nil || cp.Enabled {
		t.Errorf("duplicate: %v %+v", err, cp)
	}
	exported, err := e.app.ExportTask("full")
	if err != nil {
		t.Fatal(err)
	}
	if r := e.app.Validate(t.Context(), TaskInput{YAML: string(exported)}); !r.Valid {
		t.Errorf("the exported file does not validate: %+v", r.Errors)
	}
	// The form sends a document as JSON, and the daemon writes YAML with no harness or prompt for it.
	doc := `{"apiVersion":"harmflow/v1alpha1","kind":"Task","metadata":{"id":"formed","name":"Formed"},` +
		`"spec":{"type":"script","script":{"command":["/bin/echo"]}}}`
	created, err := e.app.CreateTask(t.Context(), TaskInput{Document: []byte(doc)})
	if err != nil || strings.Contains(created.YAML, "harness") || strings.Contains(created.YAML, "prompt") {
		t.Errorf("created from the form: %v %q", err, created.YAML)
	}
	e.runScript("full", domain.StatusCompleted)
	_ = e.app.Queue()
	_ = e.app.Stats()
}
