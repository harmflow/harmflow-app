package integration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// launchdFolders are the folders of the machine's and the operating system's own launchd jobs, which the daemon reads
// for the system schedules screen and no test writes.
var launchdFolders = []string{"/Library/LaunchAgents", "/Library/LaunchDaemons", "/System/Library/LaunchAgents",
	"/System/Library/LaunchDaemons"}

// folderState is each file under the folders, by path, with its size, mode, modification time, and, when the test can
// read it, a hash of its content: what writing, replacing, or removing a definition changes. A folder that does not
// exist, as on Linux, adds nothing.
func folderState(t *testing.T, folders ...string) map[string]string {
	t.Helper()
	state := map[string]string{}
	for _, dir := range folders {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				state[path] = "unreadable: " + err.Error()
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			entry := fmt.Sprintf("%d %v %d", info.Size(), info.Mode(), info.ModTime().UnixNano())
			if data, err := os.ReadFile(path); err == nil && !d.IsDir() {
				sum := sha256.Sum256(data)
				entry += " " + hex.EncodeToString(sum[:])
			}
			state[path] = entry
			return nil
		})
	}
	return state
}

// launchdOverrides is what launchctl reports of the overrides that enable or disable the jobs of the user's gui domain
// and of the system domain, which a launchctl enable, disable, load, or unload would change; empty where there is no
// launchctl, as on Linux.
func launchdOverrides() string {
	if _, err := os.Stat("/bin/launchctl"); err != nil {
		return ""
	}
	var b strings.Builder
	for _, domain := range []string{"gui/" + strconv.Itoa(os.Getuid()), "system"} {
		out, _ := exec.Command("/bin/launchctl", "print-disabled", domain).Output()
		b.Write(out)
	}
	return b.String()
}

// The daemon reads the system schedules through the local API, from a user's LaunchAgents folder of fixtures and from
// the real launchd folders of the machine, and changes nothing: no definition is written, no launchd override changes,
// and no job's program is started. Only the jobs with a time trigger are listed, never the daemon's own user agent, an
// environment variable by its name alone and a token in an argument redacted; a broken definition is reported beside
// them; the operating system's own jobs are hidden and counted until asked for. Nothing read reaches the daemon's own
// files, its tasks, executions, or notifications.
func TestSystemSchedulesAreReadOnly(t *testing.T) {
	t.Parallel()
	userHome := t.TempDir()
	agents := filepath.Join(userHome, "Library", "LaunchAgents")
	if err := os.MkdirAll(agents, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "started")
	token := "ghp_" + strings.Repeat("a1B2", 9)
	secret := "do-not-show-this-value"
	definitions := map[string]string{
		"com.example.marker.plist": `<plist version="1.0"><dict>
			<key>Label</key><string>com.example.marker</string>
			<key>ProgramArguments</key><array><string>/bin/sh</string><string>-c</string>
				<string>touch ` + marker + `</string><string>--token=` + token + `</string></array>
			<key>EnvironmentVariables</key><dict><key>SECRET_VALUE</key><string>` + secret + `</string></dict>
			<key>RunAtLoad</key><true/>
			<key>StartInterval</key><integer>1</integer>
		</dict></plist>`,
		"com.example.calendar.plist": `<plist version="1.0"><dict>
			<key>Label</key><string>com.example.calendar</string>
			<key>ProgramArguments</key><array><string>/usr/bin/true</string></array>
			<key>StartCalendarInterval</key><dict><key>Minute</key><integer>0</integer></dict>
		</dict></plist>`,
		"com.example.runatload.plist": `<plist version="1.0"><dict>
			<key>Label</key><string>com.example.runatload</string>
			<key>ProgramArguments</key><array><string>/usr/bin/true</string></array>
			<key>RunAtLoad</key><true/>
		</dict></plist>`,
		// The daemon's own user agent, given a time trigger so that only being the daemon's own leaves it out.
		"com.harmflow.daemon.plist": `<plist version="1.0"><dict>
			<key>Label</key><string>com.harmflow.daemon</string>
			<key>ProgramArguments</key><array><string>/usr/bin/true</string></array>
			<key>StartInterval</key><integer>60</integer>
		</dict></plist>`,
		"com.example.broken.plist": `<plist version="1.0"><dict><key>Label</key></plist>`,
	}
	for name, def := range definitions {
		if err := os.WriteFile(filepath.Join(agents, name), []byte(def), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	folders := append([]string{agents}, launchdFolders...)
	beforeFiles, beforeOverrides := folderState(t, folders...), launchdOverrides()

	// The daemon's HOME alone: a parallel test cannot set the test process's environment.
	d := startDaemon(t, t.TempDir(), "HOME="+userHome)
	status, raw := d.request("GET", "/system-schedules", nil, nil)
	if status != 200 {
		t.Fatalf("GET /system-schedules: %d %s", status, raw)
	}
	var shown struct {
		ReadAt         string           `json:"readAt"`
		SourcesPresent bool             `json:"sourcesPresent"`
		Entries        []map[string]any `json:"entries"`
		HiddenCount    int              `json:"hiddenCount"`
		Unreadable     []map[string]any `json:"unreadable"`
	}
	if err := json.Unmarshal(raw, &shown); err != nil {
		t.Fatalf("GET /system-schedules: %v: %s", err, raw)
	}
	if !shown.SourcesPresent || shown.ReadAt == "" {
		t.Errorf("GET /system-schedules sources %v, read at %q; want sources present and a time", shown.SourcesPresent,
			shown.ReadAt)
	}
	mine := map[string]map[string]any{}
	for _, e := range shown.Entries {
		if e["scope"] == "user" {
			mine[fmt.Sprint(e["label"])] = e
		}
		if strings.HasPrefix(fmt.Sprint(e["path"]), "/System/Library/") {
			t.Errorf("GET /system-schedules lists %v, which the operating system ships, without includeHidden", e["path"])
		}
	}
	if len(mine) != 2 || mine["com.example.marker"] == nil || mine["com.example.calendar"] == nil {
		t.Fatalf("GET /system-schedules lists the user's %v, want com.example.marker and com.example.calendar alone",
			keysOf(mine))
	}
	m := mine["com.example.marker"]
	wantArgs := []any{"-c", "touch " + marker, "--token=[REDACTED]"}
	if m["program"] != "/bin/sh" || !reflect.DeepEqual(m["arguments"], wantArgs) ||
		!reflect.DeepEqual(m["environmentNames"], []any{"SECRET_VALUE"}) || m["enabled"] != true {
		t.Errorf("com.example.marker = %v, want /bin/sh %v, SECRET_VALUE by name, enabled", m, wantArgs)
	}
	if _, ok := m["nextRunAt"]; ok {
		t.Errorf("com.example.marker has a next run %v, which a StartInterval leaves unknown", m["nextRunAt"])
	}
	if _, ok := mine["com.example.calendar"]["nextRunAt"]; !ok {
		t.Errorf("com.example.calendar = %v, want its next run", mine["com.example.calendar"])
	}
	for _, s := range []string{secret, token} {
		if strings.Contains(string(raw), s) {
			t.Errorf("GET /system-schedules shows %q", s)
		}
	}
	broken := filepath.Join(agents, "com.example.broken.plist")
	found := false
	for _, u := range shown.Unreadable {
		if u["path"] == broken && u["kind"] == "entry" && u["reason"] == "not_parseable" {
			found = true
		}
	}
	if !found {
		t.Errorf("GET /system-schedules unreadable = %v, want %s not parseable", shown.Unreadable, broken)
	}

	all := d.call("GET", "/system-schedules?includeHidden=true", nil, 200)
	shipped := 0
	entries, _ := all["entries"].([]any)
	for _, e := range entries {
		if strings.HasPrefix(fmt.Sprint(e.(map[string]any)["path"]), "/System/Library/") {
			shipped++
		}
	}
	if all["hiddenCount"] != 0.0 || shown.HiddenCount != shipped {
		t.Errorf("hidden %d, then %v with includeHidden; want %d, the jobs listed from /System/Library, then 0",
			shown.HiddenCount, all["hiddenCount"], shipped)
	}

	// No job's program was started, nothing was written to the folders, and no override changed.
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("com.example.marker's program ran: %s exists (%v)", marker, err)
	}
	if after := folderState(t, folders...); !reflect.DeepEqual(after, beforeFiles) {
		for _, path := range sortedUnion(beforeFiles, after) {
			if beforeFiles[path] != after[path] {
				t.Errorf("%s changed: %q, was %q", path, after[path], beforeFiles[path])
			}
		}
	}
	if after := launchdOverrides(); after != beforeOverrides {
		t.Errorf("launchd's overrides changed:\n%s\nwere:\n%s", after, beforeOverrides)
	}

	// A system schedule is none of HarmFlow's tasks, and what was read is kept nowhere in the daemon's own files.
	if tasks := d.list("/tasks"); len(tasks) != 0 {
		t.Errorf("GET /tasks = %v, want none", tasks)
	}
	if executions := d.list("/executions"); len(executions) != 0 {
		t.Errorf("GET /executions = %v, want none", executions)
	}
	if notices := d.list("/notifications"); len(notices) != 0 {
		t.Errorf("GET /notifications = %v, want none", notices)
	}
	_ = filepath.WalkDir(d.home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err == nil && (strings.Contains(string(data), "com.example.marker") || strings.Contains(string(data), marker)) {
			t.Errorf("%s holds what the daemon read of com.example.marker", path)
		}
		return nil
	})
}

func keysOf(m map[string]map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
