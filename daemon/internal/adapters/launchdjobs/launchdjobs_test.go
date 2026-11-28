package launchdjobs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// fixtureReader is a Reader over the fixture folders: testdata/user as the user's agents, testdata/library as the
// machine's daemons, and testdata/system as the operating system's own agents. print stands in for launchctl print.
func fixtureReader(print func(ctx context.Context, domain string) ([]byte, error)) *Reader {
	return &Reader{
		Locations: []Location{
			{Dir: filepath.Join("testdata", "user"), Scope: ports.SystemJobScopeUser, Domain: DomainGUI},
			{Dir: filepath.Join("testdata", "library"), Scope: ports.SystemJobScopeSystem, Domain: DomainSystem},
			{Dir: filepath.Join("testdata", "system"), Scope: ports.SystemJobScopeSystem, Protected: true, Domain: DomainGUI},
		},
		Print: print,
		UID:   501,
	}
}

// What launchctl print writes of the user's gui domain and of the system domain, cut to the blocks the reader reads.
const (
	printGUI = `gui/501 = {
	type = gui
	services = {
		       0      -9 	com.example.calendar
		   15724   (pe) 	com.example.interval
		       0      0 	com.apple.example
	}
	disabled services = {
		"com.example.interval" => enabled
		"com.apple.example" => disabled
	}
}
`
	printSystem = `system = {
	type = system
	services = {
		       0      78 	com.example.daily
		       0      0 	com.example.with spaces
	}
	disabled services = {
		"com.example.daily" => false
	}
}
`
)

func fakePrint(calls *[]string) func(ctx context.Context, domain string) ([]byte, error) {
	return func(_ context.Context, domain string) ([]byte, error) {
		*calls = append(*calls, domain)
		switch domain {
		case "gui/501":
			return []byte(printGUI), nil
		case "system":
			return []byte(printSystem), nil
		}
		return nil, errors.New("no such domain")
	}
}

// Every definition of the fixture folders is read, whatever its triggers: choosing the ones with a time trigger is the
// use case's. Each field comes from the definition, the program and arguments redacted, the environment by its names
// alone, and the state from what launchctl print reports: an override beats the definition's own Disabled key, and a
// last exit is read only when launchd reports a number. The broken definition is reported beside the others, which are
// all still read, and a file that is not a .plist is skipped.
func TestReadJobsReadsEveryDefinition(t *testing.T) {
	var calls []string
	got := fixtureReader(fakePrint(&calls)).ReadJobs(context.Background())

	if !got.SourcesPresent {
		t.Error("ReadJobs().SourcesPresent = false, want true")
	}
	byLabel := map[string]ports.SystemJob{}
	for _, j := range got.Jobs {
		byLabel[j.Label] = j
	}
	labels := slices.Sorted(func(yield func(string) bool) {
		for l := range byLabel {
			if !yield(l) {
				return
			}
		}
	})
	want := []string{"com.apple.example", "com.example.calendar", "com.example.daily", "com.example.interval",
		"com.example.runatload", "com.harmflow.daemon"}
	if !slices.Equal(labels, want) {
		t.Fatalf("ReadJobs() labels = %v, want %v", labels, want)
	}

	minus9, seventyEight := -9, 78
	wantJobs := map[string]ports.SystemJob{
		"com.example.interval": {
			Label: "com.example.interval", Path: filepath.Join("testdata", "user", "com.example.interval.plist"),
			Scope: ports.SystemJobScopeUser, Program: "/usr/local/bin/sync & report",
			Arguments:        []string{"--token", "[REDACTED]", "--verbose"},
			EnvironmentNames: []string{"PATH", "SYNC_PASSWORD"}, IntervalSeconds: 3600,
		},
		"com.example.calendar": {
			Label: "com.example.calendar", Path: filepath.Join("testdata", "user", "com.example.calendar.plist"),
			Scope: ports.SystemJobScopeUser, Program: "/usr/bin/backup", Arguments: []string{"--full"},
			Calendars: []ports.CalendarInterval{
				{Hour: new(3), Minute: new(15)},
				{Weekday: new(7), Hour: new(9), Minute: new(0)},
			},
			LastExitCode: &minus9,
		},
		"com.example.daily": {
			Label: "com.example.daily", Path: filepath.Join("testdata", "library", "com.example.daily.plist"),
			Scope: ports.SystemJobScopeSystem, Program: "/opt/example/bin/daily", Arguments: []string{"--note=café ☕"},
			Calendars: []ports.CalendarInterval{{Day: new(1), Hour: new(2), Minute: new(30)}},
			// The definition says Disabled, and launchd's override enables it.
			Disabled: false, LastExitCode: &seventyEight,
		},
		"com.apple.example": {
			Label: "com.apple.example", Path: filepath.Join("testdata", "system", "com.apple.example.plist"),
			Scope: ports.SystemJobScopeSystem, Protected: true, Program: "/usr/libexec/example",
			IntervalSeconds: 86400, Disabled: true, LastExitCode: new(0),
		},
		"com.example.runatload": {
			Label: "com.example.runatload", Path: filepath.Join("testdata", "user", "com.example.runatload.plist"),
			Scope: ports.SystemJobScopeUser, Program: "/usr/local/bin/at-login",
		},
	}
	for label, want := range wantJobs {
		if got := byLabel[label]; !reflect.DeepEqual(got, want) {
			t.Errorf("ReadJobs() job %s =\n%+v\nwant\n%+v", label, got, want)
		}
	}

	wantBad := []ports.UnreadableJob{{Path: filepath.Join("testdata", "user", "com.example.broken.plist"),
		Kind: ports.UnreadableEntry, Reason: ports.UnreadableNotParseable}}
	if len(got.Unreadable) != 1 || got.Unreadable[0].Detail == "" {
		t.Fatalf("ReadJobs().Unreadable = %+v, want one entry with its detail", got.Unreadable)
	}
	got.Unreadable[0].Detail = ""
	if !reflect.DeepEqual(got.Unreadable, wantBad) {
		t.Errorf("ReadJobs().Unreadable = %+v, want %+v", got.Unreadable, wantBad)
	}

	// Each domain is printed once, whatever the number of its folders, and nothing else is asked of launchctl.
	slices.Sort(calls)
	if want := []string{"gui/501", "system"}; !slices.Equal(calls, want) {
		t.Errorf("launchctl print was called for %v, want %v", calls, want)
	}
}

// The only command the reader builds is launchctl print, which reports a domain and changes nothing: no subcommand
// that loads, unloads, enables, disables, starts, or kills a job.
func TestPrintCommandOnlyPrints(t *testing.T) {
	cmd := printCommand(context.Background(), "gui/501")
	if want := []string{"/bin/launchctl", "print", "gui/501"}; !slices.Equal(cmd.Args, want) {
		t.Errorf("printCommand(gui/501).Args = %q, want %q", cmd.Args, want)
	}
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "CODEX_HOME=") {
			t.Errorf("printCommand(gui/501).Env holds %q", kv)
		}
	}
}

// The reader reads the five folders launchd loads definitions from, the user's own under the given home, and runs
// launchctl on macOS alone.
func TestNewReadsLaunchdFolders(t *testing.T) {
	r := New("/Users/me")
	want := []Location{
		{Dir: "/Users/me/Library/LaunchAgents", Scope: ports.SystemJobScopeUser, Domain: DomainGUI},
		{Dir: "/Library/LaunchAgents", Scope: ports.SystemJobScopeSystem, Domain: DomainGUI},
		{Dir: "/Library/LaunchDaemons", Scope: ports.SystemJobScopeSystem, Domain: DomainSystem},
		{Dir: "/System/Library/LaunchAgents", Scope: ports.SystemJobScopeSystem, Protected: true, Domain: DomainGUI},
		{Dir: "/System/Library/LaunchDaemons", Scope: ports.SystemJobScopeSystem, Protected: true, Domain: DomainSystem},
	}
	if !reflect.DeepEqual(r.Locations, want) {
		t.Errorf("New(/Users/me).Locations = %+v, want %+v", r.Locations, want)
	}
	if got, want := r.Print != nil, runtime.GOOS == "darwin"; got != want {
		t.Errorf("New(/Users/me).Print set = %v, want %v on %s", got, want, runtime.GOOS)
	}
	if r.UID != os.Getuid() {
		t.Errorf("New(/Users/me).UID = %d, want %d", r.UID, os.Getuid())
	}
}

// A folder that does not exist is skipped, and when none exists the system has none of the sources, as on Linux.
func TestReadJobsWithNoSources(t *testing.T) {
	dir := t.TempDir()
	r := &Reader{Locations: []Location{{Dir: filepath.Join(dir, "absent"), Scope: ports.SystemJobScopeUser}}}
	got := r.ReadJobs(context.Background())
	if got.SourcesPresent || len(got.Jobs) != 0 || len(got.Unreadable) != 0 {
		t.Errorf("ReadJobs() over an absent folder = %+v, want no sources, jobs, or unreadable entries", got)
	}
}

// A folder that exists and cannot be read is reported with its path and the reason, and every other folder is still
// read. A path through a file is one no user can read, whatever the user.
func TestReadJobsReportsAnUnreadableFolder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := fixtureReader(nil)
	bad := filepath.Join(file, "LaunchAgents")
	r.Locations = append([]Location{{Dir: bad, Scope: ports.SystemJobScopeUser, Domain: DomainGUI}}, r.Locations...)
	got := r.ReadJobs(context.Background())
	if len(got.Unreadable) != 2 {
		t.Fatalf("ReadJobs().Unreadable = %+v, want the folder and the broken definition", got.Unreadable)
	}
	u := got.Unreadable[0]
	if u.Path != bad || u.Kind != ports.UnreadableLocation || u.Reason != ports.UnreadableReadFailed || u.Detail == "" {
		t.Errorf("ReadJobs().Unreadable[0] = %+v, want %s as an unreadable location, read_failed, with its detail", u, bad)
	}
	if len(got.Jobs) != 6 {
		t.Errorf("ReadJobs() read %d jobs beside the unreadable folder, want 6", len(got.Jobs))
	}
}

// needPermissions skips a test of a folder or file the user may not read, which a superuser reads anyway.
func needPermissions(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("needs a user that file permissions apply to, not the superuser")
	}
}

// A folder, or a definition, that the user's rights do not let the daemon read is reported as not permitted, and the
// reader asks for nothing more.
func TestReadJobsReportsWhatItIsNotPermittedToRead(t *testing.T) {
	needPermissions(t)
	root := t.TempDir()
	closed := filepath.Join(root, "closed")
	open := filepath.Join(root, "open")
	for _, dir := range []string{closed, open} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	private := filepath.Join(open, "com.example.private.plist")
	if err := os.WriteFile(private, []byte("<plist><dict/></plist>"), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })

	r := &Reader{Locations: []Location{{Dir: closed, Scope: ports.SystemJobScopeSystem},
		{Dir: open, Scope: ports.SystemJobScopeSystem}}}
	got := r.ReadJobs(context.Background())
	want := []ports.UnreadableJob{
		{Path: closed, Kind: ports.UnreadableLocation, Reason: ports.UnreadableNotPermitted, Detail: "permission denied"},
		{Path: private, Kind: ports.UnreadableEntry, Reason: ports.UnreadableNotPermitted, Detail: "permission denied"},
	}
	if !reflect.DeepEqual(got.Unreadable, want) {
		t.Errorf("ReadJobs().Unreadable = %+v, want %+v", got.Unreadable, want)
	}
	if !got.SourcesPresent {
		t.Error("ReadJobs().SourcesPresent = false with two folders present")
	}
}

// A definition whose root is not a dictionary, or that is larger than a job definition can be, is reported as an
// entry, not read.
func TestReadJobsReportsOddDefinitions(t *testing.T) {
	dir := t.TempDir()
	array := filepath.Join(dir, "array.plist")
	huge := filepath.Join(dir, "huge.plist")
	if err := os.WriteFile(array, []byte("<plist><array/></plist>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(huge, make([]byte, maxPlistBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	got := (&Reader{Locations: []Location{{Dir: dir}}}).ReadJobs(context.Background())
	if len(got.Jobs) != 0 || len(got.Unreadable) != 2 {
		t.Fatalf("ReadJobs() = %+v, want two unreadable entries", got)
	}
	if u := got.Unreadable[0]; u.Path != array || u.Reason != ports.UnreadableNotParseable {
		t.Errorf("ReadJobs().Unreadable[0] = %+v, want %s not parseable", u, array)
	}
	if u := got.Unreadable[1]; u.Path != huge || u.Reason != ports.UnreadableReadFailed {
		t.Errorf("ReadJobs().Unreadable[1] = %+v, want %s read_failed", u, huge)
	}
}

// A domain launchctl cannot print leaves each job with its definition's own state; a definition with no Label is named
// after its file, and a key of the wrong type is read as missing.
func TestReadJobsWithoutLaunchdState(t *testing.T) {
	dir := t.TempDir()
	def := `<plist><dict>
		<key>ProgramArguments</key><string>not an array</string>
		<key>StartInterval</key><string>60</string>
		<key>StartCalendarInterval</key><array><dict><key>Hour</key><string>3</string></dict><string>x</string></array>
		<key>Disabled</key><true/>
	</dict></plist>`
	if err := os.WriteFile(filepath.Join(dir, "com.example.nameless.plist"), []byte(def), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Reader{Locations: []Location{{Dir: dir, Domain: DomainSystem}},
		Print: func(context.Context, string) ([]byte, error) { return nil, errors.New("launchctl failed") }}
	got := r.ReadJobs(context.Background())
	want := ports.SystemJob{Label: "com.example.nameless", Path: filepath.Join(dir, "com.example.nameless.plist"),
		Calendars: []ports.CalendarInterval{{}}, Disabled: true}
	if len(got.Jobs) != 1 || !reflect.DeepEqual(got.Jobs[0], want) {
		t.Errorf("ReadJobs().Jobs = %+v, want [%+v]", got.Jobs, want)
	}
}

// parsePrint reads the services and the overrides of a domain; a row it cannot read is skipped, and a label may hold
// spaces.
func TestParsePrint(t *testing.T) {
	s := parsePrint(printSystem + "\tservices = {\n\t\tgarbage\n\t}\n")
	if want := map[string]int{"com.example.daily": 78, "com.example.with spaces": 0}; !reflect.DeepEqual(s.lastExit, want) {
		t.Errorf("parsePrint().lastExit = %v, want %v", s.lastExit, want)
	}
	if want := map[string]bool{"com.example.daily": false}; !reflect.DeepEqual(s.disabled, want) {
		t.Errorf("parsePrint().disabled = %v, want %v", s.disabled, want)
	}
	s = parsePrint(printGUI)
	if _, ok := s.lastExit["com.example.interval"]; ok {
		t.Error("parsePrint() read a last exit for a running job, whose status is (pe)")
	}
	if want := map[string]bool{"com.example.interval": false, "com.apple.example": true}; !reflect.DeepEqual(s.disabled, want) {
		t.Errorf("parsePrint().disabled = %v, want %v", s.disabled, want)
	}
}
