// Package launchdjobs reads the jobs launchd defines on this Mac, read-only, for the system schedules screen. It reads
// the job definitions in the five folders launchd loads them from, and what `launchctl print` reports of each domain:
// the overrides that disable a job and the status of a job's last exit. A job's program and arguments are redacted as
// an execution's raw output is, and of its environment only the names are kept. It never writes a definition, never
// runs a launchctl subcommand other than print, and never starts a job's program. It is apart from package launchd,
// which writes the daemon's own user agent, and uses nothing of it.
package launchdjobs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/harmflow/harmflow-app/daemon/internal/adapters/eventlog"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// Location is one folder of job definitions: its path, the scope of its jobs, whether the operating system ships them,
// and the launchd domain they load in, "gui" for the user's session or "system".
type Location struct {
	Dir       string
	Scope     string
	Protected bool
	Domain    string
}

// The domains of a Location.
const (
	DomainGUI    = "gui"
	DomainSystem = "system"
)

// maxPlistBytes is the largest definition the reader decodes; a job definition is a few kilobytes at most.
const maxPlistBytes = 4 << 20

// Reader is the SystemJobReader on macOS.
type Reader struct {
	// Locations are the folders read, in order.
	Locations []Location
	// Print returns what `launchctl print <domain>` writes for a domain target such as "system" or "gui/501". It is
	// the only command the reader runs, and print only reports. Nil reads no launchd state: every job then keeps its
	// definition's own Disabled key, and no last exit.
	Print func(ctx context.Context, domain string) ([]byte, error)
	// UID is the user whose gui domain the agents load in.
	UID int
}

var _ ports.SystemJobReader = (*Reader)(nil)

// New returns the Reader of the user whose home directory is home: the user's own agents, and the agents and daemons
// of the machine and of the operating system. It runs launchctl on macOS alone.
func New(home string) *Reader {
	r := &Reader{
		Locations: []Location{
			{Dir: filepath.Join(home, "Library", "LaunchAgents"), Scope: ports.SystemJobScopeUser, Domain: DomainGUI},
			{Dir: "/Library/LaunchAgents", Scope: ports.SystemJobScopeSystem, Domain: DomainGUI},
			{Dir: "/Library/LaunchDaemons", Scope: ports.SystemJobScopeSystem, Domain: DomainSystem},
			{Dir: "/System/Library/LaunchAgents", Scope: ports.SystemJobScopeSystem, Protected: true, Domain: DomainGUI},
			{Dir: "/System/Library/LaunchDaemons", Scope: ports.SystemJobScopeSystem, Protected: true, Domain: DomainSystem},
		},
		UID: os.Getuid(),
	}
	if runtime.GOOS == "darwin" {
		r.Print = launchctlPrint
	}
	return r
}

// launchctlPrint runs printCommand and returns what it writes.
func launchctlPrint(ctx context.Context, domain string) ([]byte, error) {
	return printCommand(ctx, domain).Output()
}

// printCommand is `launchctl print <domain>`, without the CODEX_HOME that names a Codex installation
// (ports.WithoutCodexHome). print only reports a domain's state.
func printCommand(ctx context.Context, domain string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/bin/launchctl", "print", domain)
	cmd.Env = ports.WithoutCodexHome(nil)
	return cmd
}

// ReadJobs implements ports.SystemJobReader: every job definition of the locations that exist, with launchd's state of
// it, and each location or definition it could not read with the reason. A location that does not exist is skipped.
func (r *Reader) ReadJobs(ctx context.Context) ports.SystemJobReading {
	var out ports.SystemJobReading
	states := map[string]domainState{}
	for _, loc := range r.Locations {
		entries, err := os.ReadDir(loc.Dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		out.SourcesPresent = true
		if err != nil {
			out.Unreadable = append(out.Unreadable, unreadable(loc.Dir, ports.UnreadableLocation, err))
			continue
		}
		target := r.target(loc.Domain)
		state, ok := states[target]
		if !ok {
			state = r.domainState(ctx, target)
			states[target] = state
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".plist") {
				continue
			}
			path := filepath.Join(loc.Dir, name)
			job, bad := readJob(path, loc)
			if bad != nil {
				out.Unreadable = append(out.Unreadable, *bad)
				continue
			}
			if disabled, ok := state.disabled[job.Label]; ok {
				job.Disabled = disabled
			}
			if code, ok := state.lastExit[job.Label]; ok {
				job.LastExitCode = &code
			}
			out.Jobs = append(out.Jobs, job)
		}
	}
	return out
}

// target is the launchctl domain target of a Location's domain.
func (r *Reader) target(domain string) string {
	if domain == DomainGUI {
		return "gui/" + strconv.Itoa(r.UID)
	}
	return DomainSystem
}

// readJob reads the definition at path. A file that cannot be read, or decoded into a dictionary, comes back as an
// UnreadableJob instead.
func readJob(path string, loc Location) (ports.SystemJob, *ports.UnreadableJob) {
	data, err := readFile(path)
	if err != nil {
		bad := unreadable(path, ports.UnreadableEntry, err)
		return ports.SystemJob{}, &bad
	}
	v, err := decodePlist(data)
	if err != nil {
		return ports.SystemJob{}, &ports.UnreadableJob{Path: path, Kind: ports.UnreadableEntry,
			Reason: ports.UnreadableNotParseable, Detail: err.Error()}
	}
	dict, ok := v.(map[string]any)
	if !ok {
		return ports.SystemJob{}, &ports.UnreadableJob{Path: path, Kind: ports.UnreadableEntry,
			Reason: ports.UnreadableNotParseable, Detail: "the property list is not a dictionary"}
	}
	return jobOf(dict, path, loc), nil
}

// readFile reads at most maxPlistBytes of the file at path; a larger one is an error.
func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxPlistBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxPlistBytes {
		return nil, errors.New("larger than a job definition can be")
	}
	return data, nil
}

// unreadable is the UnreadableJob for an error reading path.
func unreadable(path, kind string, err error) ports.UnreadableJob {
	reason := ports.UnreadableReadFailed
	if errors.Is(err, fs.ErrPermission) {
		reason = ports.UnreadableNotPermitted
	}
	detail := err.Error()
	var pe *fs.PathError
	if errors.As(err, &pe) {
		detail = pe.Err.Error() // the path is the entry's own
	}
	return ports.UnreadableJob{Path: path, Kind: kind, Reason: reason, Detail: detail}
}

// jobOf is the job a definition's dictionary states. A key of the wrong type is read as missing, as launchd ignores it.
func jobOf(d map[string]any, path string, loc Location) ports.SystemJob {
	job := ports.SystemJob{Path: path, Scope: loc.Scope, Protected: loc.Protected}
	job.Label, _ = d["Label"].(string)
	if job.Label == "" {
		job.Label = strings.TrimSuffix(filepath.Base(path), ".plist")
	}
	args := stringItems(d["ProgramArguments"])
	if program, ok := d["Program"].(string); ok && program != "" {
		job.Program = program
		if len(args) > 0 { // with Program, ProgramArguments is the whole argument vector, its first the name
			args = args[1:]
		}
	} else if len(args) > 0 {
		job.Program, args = args[0], args[1:]
	}
	// Redacted as an execution's raw output is: a token passed in an argument is not shown.
	job.Program = eventlog.Redact(job.Program)
	for _, arg := range args {
		job.Arguments = append(job.Arguments, eventlog.Redact(arg))
	}
	// The names alone: a variable's value is often a credential.
	if env, ok := d["EnvironmentVariables"].(map[string]any); ok {
		for name := range env {
			job.EnvironmentNames = append(job.EnvironmentNames, name)
		}
		slices.Sort(job.EnvironmentNames)
	}
	switch c := d["StartCalendarInterval"].(type) {
	case map[string]any:
		job.Calendars = append(job.Calendars, calendarOf(c))
	case []any:
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				job.Calendars = append(job.Calendars, calendarOf(m))
			}
		}
	}
	if n, ok := d["StartInterval"].(int64); ok && n > 0 {
		job.IntervalSeconds = n
	}
	job.Disabled, _ = d["Disabled"].(bool)
	return job
}

// stringItems is v's strings, when v is an array; an item that is not a string is skipped.
func stringItems(v any) []string {
	a, _ := v.([]any)
	var out []string
	for _, item := range a {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// calendarOf is one dictionary of StartCalendarInterval; a key that is missing, or not an integer, is a wildcard.
func calendarOf(d map[string]any) ports.CalendarInterval {
	field := func(key string) *int {
		n, ok := d[key].(int64)
		if !ok || n < -1<<31 || n > 1<<31-1 {
			return nil
		}
		return new(int(n))
	}
	return ports.CalendarInterval{Minute: field("Minute"), Hour: field("Hour"), Day: field("Day"),
		Weekday: field("Weekday"), Month: field("Month")}
}

// domainState is what launchctl print reports of a domain: the jobs its overrides disable or enable, and the status
// of each job's last exit, by label.
type domainState struct {
	disabled map[string]bool
	lastExit map[string]int
}

// domainState reads the domain target's state; a domain that cannot be printed reports nothing.
func (r *Reader) domainState(ctx context.Context, target string) domainState {
	if r.Print == nil {
		return domainState{}
	}
	out, err := r.Print(ctx, target)
	if err != nil {
		return domainState{}
	}
	return parsePrint(string(out))
}

var (
	// A row of a domain's services: the job's pid, the status of its last exit, and its label, which may hold spaces.
	serviceRow = regexp.MustCompile(`^\s*(\S+)\s+(\S+)\s+(.+?)\s*$`)
	// A row of a domain's disabled services: the quoted label, and its override.
	overrideRow = regexp.MustCompile(`^\s*"(.*)"\s*=>\s*(\S+)\s*$`)
)

// parsePrint reads the "services" and "disabled services" blocks of what `launchctl print <domain>` writes. launchctl
// calls its output no API, so a row it cannot read is skipped, and the job keeps what its definition says.
func parsePrint(out string) domainState {
	s := domainState{disabled: map[string]bool{}, lastExit: map[string]int{}}
	block := ""
	for _, line := range strings.Split(out, "\n") {
		switch strings.TrimRight(line, " \t") {
		case "\tservices = {":
			block = "services"
			continue
		case "\tdisabled services = {":
			block = "disabled"
			continue
		case "\t}":
			block = ""
			continue
		}
		switch block {
		case "services":
			m := serviceRow.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			if code, err := strconv.Atoi(m[2]); err == nil {
				s.lastExit[m[3]] = code
			}
		case "disabled":
			m := overrideRow.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			switch m[2] {
			case "disabled", "true":
				s.disabled[m[1]] = true
			case "enabled", "false":
				s.disabled[m[1]] = false
			}
		}
	}
	return s
}
