package integration

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// realClaudeEnv opts in to the tests that start the installed, signed-in Claude Code instead of the stand-in: each
// starts a real session and spends a little of the account's usage, so they run only on request, never in CI.
const realClaudeEnv = "HARMFLOW_TEST_CLAUDE_CODE"

// realClaude is the installed claude's path; it skips the test unless realClaudeEnv opts in and claude is on the PATH.
func realClaude(t *testing.T) string {
	t.Helper()
	if os.Getenv(realClaudeEnv) != "1" {
		t.Skipf("starts a real Claude Code session: set %s=1 on a machine where claude is signed in", realClaudeEnv)
	}
	path, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not on PATH")
	}
	return path
}

// waitEnd waits until an execution has ended, for as long as a real session may take.
func (d *daemon) waitEnd(id string, timeout time.Duration) map[string]any {
	d.t.Helper()
	var x map[string]any
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(time.Second) {
		if x = d.call("GET", "/executions/"+id, nil, 200); x["endedAt"] != nil {
			return x
		}
	}
	d.t.Fatalf("execution %s still %v after %s", id, x["status"], timeout)
	return nil
}

// A task's permissions become Claude Code's own. In a real headless session, a command the task allows runs, while make
// stays refused although a rule allows it: Claude Code asks for an approval no one can give. Tasks that build with make
// run its recipes command by command instead; this test fails the day Claude Code runs make, so they can call it again.
func TestClaudeCodeRefusesMakeInATask(t *testing.T) {
	claude := realClaude(t)
	d := startDaemon(t, t.TempDir())
	d.call("PUT", "/harnesses/claude-code", map[string]any{"path": claude}, 200)
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d.call("PATCH", "/settings", map[string]any{"allowedFolders": []any{work}}, 200)
	if err := os.WriteFile(filepath.Join(work, "Makefile"), []byte("stamp:\n\techo made > stamp.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prompt := "Run these two commands with the Bash tool, each exactly as written, one per call, and nothing else: " +
		"`touch control.txt`, then `make stamp`. Then say what each one did."
	extra := fmt.Sprintf(`      model: haiku
      effort: low
  workspace:
    path: %s
  permissions:
    profile: custom
    custom:
      allowedTools: ["Bash(touch:*)", "Bash(make:*)"]
  execution:
    timeoutMinutes: 5
`, work)
	d.call("POST", "/tasks", map[string]any{"yaml": task("claude-make", prompt, extra)}, 201)
	id := d.call("POST", "/tasks/claude-make/run", nil, 202)["executionId"].(string)
	x := d.waitEnd(id, 4*time.Minute)

	if _, err := os.Stat(filepath.Join(work, "control.txt")); err != nil {
		t.Fatalf("the session did not run the command its permissions allow, so it says nothing about make: "+
			"execution %v, %v", x["status"], x["errorMessage"])
	}
	if _, err := os.Stat(filepath.Join(work, "stamp.txt")); err == nil {
		t.Errorf("Claude Code ran make in a headless session: the refusal this test pins down is gone, and tasks may " +
			"call make again instead of running its recipes")
	}
}

// A Claude Code task cites a user's agent and a user's skill, and its prompt, the copy of another user's agent, asks
// the session to delegate to the one and use the other, each by name, and says nothing else of them. The real Claude
// Code loads both by name from the configuration directory the daemon runs with, where HarmFlow found them, and the
// session follows each one's own instructions: each writes a marker in the workspace with a content only those
// instructions hold. The signed-in Claude Code reads the user's own configuration directory, so the items go there,
// under names unique to the run, and are removed when the test ends.
func TestCitedUserItemsReachARealClaudeCode(t *testing.T) {
	claude := realClaude(t)
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := runSuffix()
	reviewer, tester, notes := "reviewer-"+run, "tester-"+run, "review-notes-"+run
	agentMarker, skillMarker := newMarker(work, tester), newMarker(work, notes)
	config := claudeConfigDir(t)
	writeTemp(t, filepath.Join(config, "agents", reviewer+".md"), itemFile(reviewer, "Reviews a change.", citingPrompt(tester, notes)))
	writeTemp(t, filepath.Join(config, "agents", tester+".md"), itemFile(tester, "Tries a change.", agentMarker.instruction()))
	writeTemp(t, filepath.Join(config, "skills", notes, "SKILL.md"), itemFile(notes, "Writes review notes.", skillMarker.instruction()))

	d := startDaemon(t, t.TempDir())
	d.call("PUT", "/harnesses/claude-code", map[string]any{"path": claude}, 200)
	d.call("PATCH", "/settings", map[string]any{"allowedFolders": []any{work}}, 200)
	copied := d.userAgentCopy(reviewer)
	doc := map[string]any{"apiVersion": "harmflow/v1alpha1", "kind": "Task",
		"metadata": map[string]any{"id": "cited-claude-code", "name": "Cited items on Claude Code",
			"description": copied["description"]},
		"spec": map[string]any{
			"type":      "general",
			"prompt":    copied["prompt"],
			"origin":    map[string]any{"agent": reviewer, "hash": copied["hash"]},
			"agents":    []any{tester},
			"skills":    []any{notes},
			"harness":   map[string]any{"preferred": map[string]any{"provider": "claude-code", "model": "haiku", "effort": "low"}},
			"workspace": map[string]any{"path": work},
			"execution": map[string]any{"timeoutMinutes": 5},
		}}
	d.call("POST", "/tasks", map[string]any{"document": doc}, 201)
	id := d.call("POST", "/tasks/cited-claude-code/run", nil, 202)["executionId"].(string)
	// Longer than the task's timeout, so that the execution's own end says why a session ran too long.
	x := d.waitEnd(id, 6*time.Minute)

	if x["status"] != "completed" {
		t.Errorf("execution %s = %v (%v), want completed", id, x["status"], x["errorMessage"])
	}
	agentMarker.check(t)
	skillMarker.check(t)
}

// A Claude Code task's skills are the ones the installed, signed-in Claude Code lists, as the init line of a session
// started in the home folder reports them, whatever the task's workspace and the folders it adds. A skill in Claude
// Code's configuration directory is offered by GET /catalog for any workspace and folder, and a task citing it saves
// with no skill_list_unverified warning; a skill in the workspace's .claude/skills, or in that of a custom profile's
// writable path, is not offered, and a task citing it saves with a skill_missing warning, naming Claude Code's skill
// list.
// Every skill has a name unique to the run, and the configuration directory's is removed when the test ends. The daemon
// writes no line of its own for a listing, so a failure prints what it says of one: the skills its catalog offers on
// Claude Code and the problems it reports, and daemon.log.
func TestRealClaudeCodeListsInstalledSkills(t *testing.T) {
	claude := realClaude(t)
	work, added := resolvedTempDir(t), resolvedTempDir(t)
	run := runSuffix()
	workSkill, addedSkill, configSkill := "workspace-skill-"+run, "added-skill-"+run, "config-skill-"+run
	for _, s := range []struct{ dir, name, description string }{
		{filepath.Join(work, ".claude"), workSkill, "A skill of the task's workspace."},
		{filepath.Join(added, ".claude"), addedSkill, "A skill of a folder the task adds."},
		{claudeConfigDir(t), configSkill, "A skill of Claude Code's configuration directory."},
	} {
		writeTemp(t, filepath.Join(s.dir, "skills", s.name, "SKILL.md"), itemFile(s.name, s.description, "Reply with OK."))
	}

	d := startDaemon(t, t.TempDir())
	d.call("PUT", "/harnesses/claude-code", map[string]any{"path": claude}, 200)
	d.call("PATCH", "/settings", map[string]any{"allowedFolders": []any{work, added}}, 200)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("what the daemon says of Claude Code's skill list:\n%s", d.skillListLog([][]string{{work, added}}))
		}
	})

	offered := d.claudeCodeSkillsOffered(work, added)
	if !slices.Contains(offered, configSkill) {
		t.Errorf("GET /catalog for the workspace %s adding %s offers %q on Claude Code, want %s among them", work, added,
			offered, configSkill)
	}
	for _, name := range []string{workSkill, addedSkill} {
		if slices.Contains(offered, name) {
			t.Errorf("GET /catalog offers %s on Claude Code, want only the installation's skills", name)
		}
	}

	spec := func(skills ...any) map[string]any {
		return map[string]any{
			"type":        "general",
			"prompt":      "Reply with OK.",
			"skills":      skills,
			"harness":     map[string]any{"preferred": map[string]any{"provider": "claude-code", "model": "haiku", "effort": "low"}},
			"workspace":   map[string]any{"path": work},
			"permissions": map[string]any{"profile": "custom", "custom": map[string]any{"writablePaths": []any{added}}},
		}
	}
	saved := d.call("POST", "/tasks", map[string]any{"document": map[string]any{"apiVersion": "harmflow/v1alpha1",
		"kind": "Task", "metadata": map[string]any{"id": "listed-skills", "name": "Listed skills"},
		"spec": spec(configSkill)}}, 201)
	for _, w := range skillListWarnings(saved) {
		t.Errorf("POST /tasks listed-skills warns %v, want no skill_list_unverified and no missing skill", w)
	}

	for i, skill := range []string{workSkill, addedSkill} {
		saved := d.call("POST", "/tasks", map[string]any{"document": map[string]any{"apiVersion": "harmflow/v1alpha1",
			"kind": "Task", "metadata": map[string]any{"id": fmt.Sprintf("project-skill-%d", i), "name": "Project skill"},
			"spec": spec(skill)}}, 201)
		warnings := skillListWarnings(saved)
		if !slices.ContainsFunc(warnings, func(w map[string]any) bool {
			params, _ := w["params"].(map[string]any)
			message, _ := w["message"].(string)
			return w["messageKey"] == "skill_missing" && params["name"] == skill && params["source"] == "skill_list" &&
				strings.Contains(message, "Claude Code's skill list")
		}) {
			t.Errorf("POST /tasks citing %s warns %v, want skill_missing naming %s and Claude Code's skill list", skill,
				warnings, skill)
		}
	}
}

// A plugin's skill is one of the user's skills on Claude Code, under the name the installed Claude Code reports for it,
// <plugin>:<skill>. The test installs, enables, and writes no plugin: it takes a skill of one the signed-in Claude Code
// already has, installed for the user and enabled, and the name expected for it from the plugin's own files in Claude
// Code's configuration directory, not from the daemon. GET /catalog offers that skill on Claude Code, as the user's,
// and a task citing it saves with no skill_list_unverified warning and no missing skill. A failure prints what the
// daemon says of Claude Code's skill list and daemon.log, so a change in how the init line names a plugin's skill can
// be read from it.
func TestRealClaudeCodeOffersAnInstalledPluginsSkill(t *testing.T) {
	claude := realClaude(t)
	// Before the daemon starts, so that a machine with no such plugin starts no session.
	skill := installedPluginSkill(t, claudeConfigDir(t))
	work := resolvedTempDir(t)

	d := startDaemon(t, t.TempDir())
	d.call("PUT", "/harnesses/claude-code", map[string]any{"path": claude}, 200)
	d.call("PATCH", "/settings", map[string]any{"allowedFolders": []any{work}}, 200)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("what the daemon says of Claude Code's skill list:\n%s", d.skillListLog([][]string{{work}}))
		}
	})

	if offered := d.claudeCodeSkillsOffered(work); !slices.Contains(offered, skill.name) {
		t.Errorf("GET /catalog for the workspace %s offers %q on Claude Code, want %s among them, the skill of %s%s",
			work, offered, skill.name, skill.file, skill.declaredOther())
	}

	saved := d.call("POST", "/tasks", map[string]any{"document": map[string]any{"apiVersion": "harmflow/v1alpha1",
		"kind": "Task", "metadata": map[string]any{"id": "plugin-skill", "name": "Plugin skill"},
		"spec": map[string]any{
			"type":      "general",
			"prompt":    "Reply with OK.",
			"skills":    []any{skill.name},
			"harness":   map[string]any{"preferred": map[string]any{"provider": "claude-code", "model": "haiku", "effort": "low"}},
			"workspace": map[string]any{"path": work},
		}}}, 201)
	for _, w := range skillListWarnings(saved) {
		t.Errorf("POST /tasks citing %s warns %v, want no skill_list_unverified and no missing skill", skill.name, w)
	}
}

// skillListWarnings are the warnings of a saved task that say Claude Code's skill list could not be read or that a
// skill is missing. The validator's warnings are in the saved task's validation; the task's own, in its warnings.
func skillListWarnings(saved map[string]any) []map[string]any {
	warnings, _ := saved["warnings"].([]any)
	if v, _ := saved["validation"].(map[string]any); v != nil {
		checked, _ := v["warnings"].([]any)
		warnings = append(warnings, checked...)
	}
	var found []map[string]any
	for _, x := range warnings {
		if w, _ := x.(map[string]any); w["messageKey"] == "skill_list_unverified" || w["code"] == "missing_skill" {
			found = append(found, w)
		}
	}
	return found
}

// pluginSkill is a skill an installed plugin brings, as the plugin's own files name it.
type pluginSkill struct {
	name     string // <plugin>:<the skill's folder>, the name Claude Code is expected to report
	declared string // the name the skill's front matter declares, if any
	file     string // the skill's SKILL.md
}

// declaredOther says, for a failure message, the name the skill's front matter declares when it is not its folder's.
func (s pluginSkill) declaredOther() string {
	if _, folder, _ := strings.Cut(s.name, ":"); s.declared != "" && s.declared != folder {
		return fmt.Sprintf(", whose front matter names it %s", s.declared)
	}
	return ""
}

// installedPluginSkill is the first skill, by the plugin's key and the skill's folder, of a plugin installed for the
// user in Claude Code's configuration directory config and enabled in its settings.json. It reads the plugins' own
// files: installed_plugins.json, each plugin's .claude-plugin/plugin.json, and its skills/<skill>/SKILL.md, so it
// starts no process and writes nothing. It skips the test when no such plugin brings a skill.
func installedPluginSkill(t *testing.T, config string) pluginSkill {
	t.Helper()
	const need = "needs a plugin that brings a skill, installed for the user and enabled in the signed-in Claude Code; " +
		"the test installs none"
	var installed struct {
		Plugins map[string][]struct {
			Scope       string `json:"scope"`
			InstallPath string `json:"installPath"`
		} `json:"plugins"`
	}
	var settings struct {
		EnabledPlugins map[string]bool `json:"enabledPlugins"`
	}
	for _, f := range []struct {
		path string
		into any
	}{
		{filepath.Join(config, "plugins", "installed_plugins.json"), &installed},
		{filepath.Join(config, "settings.json"), &settings},
	} {
		data, err := os.ReadFile(f.path)
		if err != nil {
			t.Skipf("%s: %v", need, err)
		}
		if err := json.Unmarshal(data, f.into); err != nil {
			t.Skipf("%s: reading %s: %v", need, f.path, err)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(installed.Plugins)) {
		if !settings.EnabledPlugins[key] {
			continue
		}
		for _, p := range installed.Plugins[key] {
			if p.Scope != "user" {
				continue
			}
			plugin, _, _ := strings.Cut(key, "@")
			var manifest struct {
				Name string `json:"name"`
			}
			if data, err := os.ReadFile(filepath.Join(p.InstallPath, ".claude-plugin", "plugin.json")); err == nil &&
				json.Unmarshal(data, &manifest) == nil && manifest.Name != "" {
				plugin = manifest.Name
			}
			// Glob returns the files sorted, so the first is the first skill by its folder.
			if files, _ := filepath.Glob(filepath.Join(p.InstallPath, "skills", "*", "SKILL.md")); len(files) > 0 {
				return pluginSkill{name: plugin + ":" + filepath.Base(filepath.Dir(files[0])),
					declared: declaredName(files[0]), file: files[0]}
			}
		}
	}
	t.Skipf("%s: none of the plugins %q in %s is installed for the user, enabled in settings.json, and brings a skill",
		need, slices.Sorted(maps.Keys(installed.Plugins)), filepath.Join(config, "plugins", "installed_plugins.json"))
	return pluginSkill{}
}

// declaredName is the name the front matter of the Markdown file at path declares, or "" when it declares none.
func declaredName(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	front, ok := strings.CutPrefix(string(data), "---\n")
	if !ok {
		return ""
	}
	front, _, _ = strings.Cut(front, "\n---")
	for line := range strings.Lines(front) {
		if v, ok := strings.CutPrefix(line, "name:"); ok {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

// resolvedTempDir is a temporary folder with its symbolic links resolved, as the daemon resolves a task's paths.
func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// catalogFor is GET /catalog for a task in workspace that adds the folders added.
func (d *daemon) catalogFor(workspace string, added ...string) map[string]any {
	d.t.Helper()
	q := url.Values{"workspace": {workspace}, "addDir": added}
	return d.call("GET", "/catalog?"+q.Encode(), nil, 200)
}

// claudeCodeSkillsOffered are the names of the user's skills GET /catalog offers on Claude Code for a task in workspace
// that adds the folders added.
func (d *daemon) claudeCodeSkillsOffered(workspace string, added ...string) []string {
	d.t.Helper()
	return claudeCodeUserSkills(d.catalogFor(workspace, added...)["skills"])
}

// skillListLog is what the daemon says of Claude Code's skill list for each set of folders, a workspace first and the
// folders it adds after it: the user's skills its catalog offers on Claude Code and the problems it reports, then the
// end of daemon.log.
func (d *daemon) skillListLog(folders [][]string) string {
	d.t.Helper()
	var b strings.Builder
	for _, f := range folders {
		var problems []any
		all, _ := d.catalogFor(f[0], f[1:]...)["problems"].([]any)
		for _, x := range all {
			if p, _ := x.(map[string]any); p["harness"] == "claude-code" {
				problems = append(problems, p)
			}
		}
		fmt.Fprintf(&b, "%s adding %q: offers %q; problems %v\n", f[0], f[1:], d.claudeCodeSkillsOffered(f[0], f[1:]...),
			problems)
	}
	daemonLog, _ := os.ReadFile(filepath.Join(d.home, "logs", "daemon.log"))
	if len(daemonLog) > 4000 {
		daemonLog = daemonLog[len(daemonLog)-4000:]
	}
	fmt.Fprintf(&b, "daemon.log ends:\n%s", daemonLog)
	return b.String()
}

// A Claude Code task cites a built-in skill, and its prompt asks the session to use it by name and says nothing else of
// it. The real Claude Code loads the skill from the plugin HarmFlow hands it in the execution's directory and follows
// it, and the user's Claude Code configuration keeps its files: the settings, the instructions, the agents, the skills,
// and the plugins. The signed-in Claude Code reads the user's own configuration directory, so the test compares that
// one, and writes nothing into it.
func TestBuiltinSkillLoadsInARealClaudeCode(t *testing.T) {
	builtinSkillLoads(t, realClaudeHarness(t, realClaude(t)), false)
}

// A built-in skill whose front matter declares a parameter still loads in the real Claude Code, and the value the task
// gives the parameter reaches the session in context.json, where the skill's instructions read it.
func TestDeclaringSkillLoadsInARealClaudeCode(t *testing.T) {
	builtinSkillLoads(t, realClaudeHarness(t, realClaude(t)), true)
}

// realClaudeHarness is the installed Claude Code at path, run with the user's own configuration directory.
func realClaudeHarness(t *testing.T, path string) realHarness {
	t.Helper()
	return realHarness{
		id:        "claude-code",
		path:      path,
		preferred: map[string]any{"provider": "claude-code", "model": "haiku", "effort": "low"},
		config:    claudeConfigDir(t),
		files:     []string{"settings.json", "CLAUDE.md", "agents", "skills", "plugins"},
		// The plugins and the skills an organization manages for the account, which the signed-in Claude Code fetches
		// again when a session starts: the list it received, with its etag, and the round of the fetch.
		state: []string{filepath.Join("plugins", "synced"), filepath.Join("skills", "synced")},
	}
}

// realHarness is a real CLI that a test runs a task on, and the user's configuration that the daemon runs it with.
type realHarness struct {
	id        string         // the harness's identifier in the API
	path      string         // the installed CLI
	preferred map[string]any // the task's preferred harness
	config    string         // the folder of the user's configuration
	files     []string       // the entries of config that hold the user's configuration files
	// state are folders under files that the CLI itself rewrites when a session starts, whoever starts it. What they
	// hold is the CLI's own session state, no configuration file and nothing HarmFlow writes, so the comparison leaves
	// them out.
	state []string
	env   []string // added to the daemon's environment
}

// builtinSkillLoads runs a task citing a built-in skill on the real harness h, through a daemon whose built-ins are the
// test's own. The skill's instructions tell the session to write a marker in the workspace, with a content only they
// hold, and the task's prompt only names the skill. A declaring skill declares a required text parameter in its front
// matter instead, which the task gives the marker's content as its value, and its instructions tell the session to
// write the value context.json gives it. The session must follow the skill, and the files of the user's
// configuration must be as they were before the daemon started: none added, none removed, each with its bytes. A
// session writes its own state on every run, such as its transcripts, history, and caches, outside those files.
func builtinSkillLoads(t *testing.T, h realHarness, declaring bool) {
	t.Helper()
	const skill = "hf-test-marker"
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := newMarker(work, skill)
	builtins := t.TempDir()
	skillFile := itemFile(skill, "Writes a marker file.", m.instruction())
	if declaring {
		skillFile = fmt.Sprintf("---\nname: %s\ndescription: Writes a marker file.\nparameters:\n"+
			"  - {name: marker, type: text, description: The line the marker holds, required: true}\n---\n"+
			"Read the file context.json in the execution directory HarmFlow names. Write a file at %s that holds the value "+
			"of task.declaredParameters.skills.%s.marker in it, exactly, and nothing else.\n", skill, m.path, skill)
	}
	writeTemp(t, filepath.Join(builtins, "skills", skill, "SKILL.md"), skillFile)
	// Before the daemon starts, so that what its detection of the harness writes is caught too.
	before := snapshotConfig(t, h)

	d := startDaemonWith(t, t.TempDir(), daemonOptions{builtins: builtins}, h.env...)
	d.call("PUT", "/harnesses/"+h.id, map[string]any{"path": h.path}, 200)
	d.call("PATCH", "/settings", map[string]any{"allowedFolders": []any{work}}, 200)
	id := "builtin-" + h.id
	doc := map[string]any{"apiVersion": "harmflow/v1alpha1", "kind": "Task",
		"metadata": map[string]any{"id": id, "name": "Built-in skill on " + h.id},
		"spec": map[string]any{
			"type":      "general",
			"prompt":    fmt.Sprintf("Use the %s skill, by name. Do what it says, and nothing else.", skill),
			"skills":    []any{skill},
			"harness":   map[string]any{"preferred": h.preferred},
			"workspace": map[string]any{"path": work},
			"execution": map[string]any{"timeoutMinutes": 5},
		}}
	if declaring {
		doc["spec"].(map[string]any)["parameters"] = map[string]any{"skills": map[string]any{skill: map[string]any{"marker": m.content}}}
	}
	d.call("POST", "/tasks", map[string]any{"document": doc}, 201)
	run := d.call("POST", "/tasks/"+id+"/run", nil, 202)["executionId"].(string)
	// Longer than the task's timeout, so that the execution's own end says why a session ran too long.
	x := d.waitEnd(run, 6*time.Minute)

	if x["status"] != "completed" {
		t.Errorf("execution %s = %v (%v), want completed", run, x["status"], x["errorMessage"])
	}
	m.check(t)
	// A write when the daemon stops is caught too.
	d.stop()
	configUnchanged(t, h, before)
}

// A Claude Code task cites a user's agent whose front matter declares a parameter, and its prompt asks the session to
// delegate to the agent by name and says nothing else of it. The real Claude Code still loads the agent, and the value
// the task gives the parameter reaches the session in context.json, where the agent's instructions read it.
func TestDeclaringAgentLoadsInARealClaudeCode(t *testing.T) {
	declaringAgentLoads(t, realClaudeHarness(t, realClaude(t)))
}

// declaringAgentLoads runs a task citing a user's agent on the real harness h. The agent is written into the user's
// configuration of h, under a name unique to the run, as TestCitedUserItemsReachARealClaudeCode writes its agents, and
// removed when the test ends. Its front matter declares a required text parameter, which the task gives the content of
// a marker as its value, and its instructions tell the session to write, at the marker's path in the workspace, the
// value context.json gives it. The session must follow the agent, and the files of the user's configuration must be as
// they were before the daemon started, with the agent the test wrote, as builtinSkillLoads checks them.
func declaringAgentLoads(t *testing.T, h realHarness) {
	t.Helper()
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	agent := "declaring-" + runSuffix()
	m := newMarker(work, agent)
	instructions := fmt.Sprintf("Read the file context.json in the execution directory HarmFlow names, the folder the "+
		"environment variable HARMFLOW_EXECUTION_DIR holds. Write a file at %s that holds the value of "+
		"task.declaredParameters.agents.%s.marker in it, exactly, and nothing else.", m.path, agent)
	writeTemp(t, filepath.Join(h.config, "agents", agent+".md"), itemFile(agent, "Writes a marker file.", instructions,
		"parameters:", "  - {name: marker, type: text, description: The line the marker holds, required: true}"))
	// Before the daemon starts, so that what its detection of the harness writes is caught too.
	before := snapshotConfig(t, h)

	d := startDaemon(t, t.TempDir(), h.env...)
	d.call("PUT", "/harnesses/"+h.id, map[string]any{"path": h.path}, 200)
	d.call("PATCH", "/settings", map[string]any{"allowedFolders": []any{work}}, 200)
	id := "declaring-agent-" + h.id
	doc := map[string]any{"apiVersion": "harmflow/v1alpha1", "kind": "Task",
		"metadata": map[string]any{"id": id, "name": "Declaring agent on " + h.id},
		"spec": map[string]any{
			"type":       "general",
			"prompt":     fmt.Sprintf("Delegate to the %s agent, by name. Do what it says, and nothing else.", agent),
			"agents":     []any{agent},
			"parameters": map[string]any{"agents": map[string]any{agent: map[string]any{"marker": m.content}}},
			"harness":    map[string]any{"preferred": h.preferred},
			"workspace":  map[string]any{"path": work},
			"execution":  map[string]any{"timeoutMinutes": 5},
		}}
	d.call("POST", "/tasks", map[string]any{"document": doc}, 201)
	run := d.call("POST", "/tasks/"+id+"/run", nil, 202)["executionId"].(string)
	// Longer than the task's timeout, so that the execution's own end says why a session ran too long.
	x := d.waitEnd(run, 6*time.Minute)

	if x["status"] != "completed" {
		t.Errorf("execution %s = %v (%v), want completed", run, x["status"], x["errorMessage"])
	}
	m.check(t)
	// A write when the daemon stops is caught too.
	d.stop()
	configUnchanged(t, h, before)
}

// configUnchanged fails the test unless the files of the user's configuration of h are as snapshotConfig read them in
// before: none added, none removed, each with its bytes.
func configUnchanged(t *testing.T, h realHarness, before map[string]string) {
	t.Helper()
	after := snapshotConfig(t, h)
	for entry, was := range before {
		switch now, ok := after[entry]; {
		case !ok:
			t.Errorf("after the execution, the user's %s configuration in %s lost %s", h.id, h.config, entry)
		case now != was:
			t.Errorf("after the execution, the user's %s configuration in %s has %s = %s, want it unchanged, %s",
				h.id, h.config, entry, now, was)
		}
	}
	for entry, now := range after {
		if _, ok := before[entry]; !ok {
			t.Errorf("after the execution, the user's %s configuration in %s gained %s (%s)", h.id, h.config, entry, now)
		}
	}
}

// snapshotConfig is every entry of the user's configuration of h that its files name, and every entry under those that
// are folders, but for its state, by its path relative to the configuration's folder: a folder as such, a symbolic link
// by its target, which is not followed, a regular file by the SHA-256 of its bytes, and any other file by its type. A
// name the folder does not hold has no entry, so that it counts as gained if it appears.
func snapshotConfig(t *testing.T, h realHarness) map[string]string {
	t.Helper()
	entries := map[string]string{}
	for _, name := range h.files {
		root := filepath.Join(h.config, name)
		if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(h.config, path)
			if err != nil {
				return err
			}
			switch {
			case e.IsDir() && slices.Contains(h.state, rel):
				return fs.SkipDir
			case e.Type()&fs.ModeSymlink != 0:
				target, err := os.Readlink(path)
				if err != nil {
					return err
				}
				entries[rel] = "a link to " + target
			case e.IsDir():
				entries[rel] = "a folder"
			case !e.Type().IsRegular():
				entries[rel] = "a file of type " + e.Type().String()
			default:
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				entries[rel] = fmt.Sprintf("a file of SHA-256 %x", sha256.Sum256(data))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("reading the user's configuration in %s: %v", root, err)
		}
	}
	return entries
}

// claudeConfigDir is the configuration directory of the signed-in Claude Code, which the daemon reads too:
// CLAUDE_CONFIG_DIR, or ~/.claude.
func claudeConfigDir(t *testing.T) string {
	t.Helper()
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".claude")
}

// userAgentCopy is what selecting the user's agent copies into a task, as GET /catalog gives it.
func (d *daemon) userAgentCopy(name string) map[string]any {
	d.t.Helper()
	for _, x := range d.call("GET", "/catalog", nil, 200)["agents"].([]any) {
		if a := x.(map[string]any); a["name"] == name && a["source"] == "user" {
			if c, ok := a["copy"].(map[string]any); ok {
				return c
			}
		}
	}
	d.t.Fatalf("GET /catalog lists no user's agent %s with a copy", name)
	return nil
}

// citingPrompt asks a session to delegate to the agent and to use the skill, each by name, and says nothing of what
// either does.
func citingPrompt(agent, skill string) string {
	return fmt.Sprintf("Delegate to the %s agent, and use the %s skill, each by name. Do what each of them says, and "+
		"nothing else.", agent, skill)
}

// runSuffix is unique to the run and keeps a name an identifier a task can cite. A test that writes items among the
// user's own names them with it, so that none takes the place of one of the user's.
func runSuffix() string { return strconv.FormatInt(time.Now().UnixNano(), 36) }

// itemFile is an agent's or a skill's Markdown file, with the front matter that names and describes it, followed by
// the lines of front matter more, such as a parameters list.
func itemFile(name, description, body string, more ...string) string {
	var front strings.Builder
	for _, line := range more {
		front.WriteString(line + "\n")
	}
	return fmt.Sprintf("---\nname: %s\ndescription: %s\n%s---\n%s\n", name, description, front.String(), body)
}

// writeTemp writes a file, with the folders it lacks, and removes them when the test ends, so that what a test writes
// among the user's own items leaves them as they were.
func writeTemp(t *testing.T, path, content string) {
	t.Helper()
	var made []string // the innermost first
	for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		made = append(made, dir)
	}
	t.Cleanup(func() {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("removing %s: %v", path, err)
		}
		for _, dir := range made {
			_ = os.Remove(dir) // a folder something else wrote into meanwhile stays
		}
	})
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// marker is a file the instructions of a cited agent or skill tell the session to write in the workspace, with a
// content no other text of the task holds.
type marker struct{ item, path, content string }

func newMarker(work, item string) marker {
	return marker{item: item, path: filepath.Join(work, item+".txt"), content: item + " " + rand.Text()}
}

// instruction is what the item's instructions say: write the marker.
func (m marker) instruction() string {
	return fmt.Sprintf("Write a file at %s that holds this line, exactly, and nothing else:\n\n%s", m.path, m.content)
}

// check fails the test unless the session wrote the marker with its content, which only the item's instructions hold.
func (m marker) check(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(m.path)
	if err != nil {
		t.Errorf("the session did not follow %s, which the task cites: %v", m.item, err)
		return
	}
	if got := strings.TrimSpace(string(data)); got != m.content {
		t.Errorf("the marker of %s holds %q, want %q", m.item, got, m.content)
	}
}
