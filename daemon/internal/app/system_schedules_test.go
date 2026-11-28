package app

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// fakeSystemJobs stands in for the reader of the system's scheduler: it returns its reading, and counts the readings.
type fakeSystemJobs struct {
	reading ports.SystemJobReading
	reads   int
}

var _ ports.SystemJobReader = (*fakeSystemJobs)(nil)

func (f *fakeSystemJobs) ReadJobs(context.Context) ports.SystemJobReading {
	f.reads++
	return f.reading
}

// systemJobsReading is a reading of the kinds of job the system schedules screen chooses among: an agent started at
// login alone, agents on a StartInterval and on a StartCalendarInterval, the daemon's own user agent, a job the
// operating system ships, a disabled one, and an unreadable folder and definition.
func systemJobsReading() ports.SystemJobReading {
	exit := 78
	return ports.SystemJobReading{
		SourcesPresent: true,
		Jobs: []ports.SystemJob{
			{Label: "com.example.runatload", Path: "/u/com.example.runatload.plist", Scope: ports.SystemJobScopeUser,
				Program: "/bin/at-login"},
			{Label: "com.example.interval", Path: "/u/com.example.interval.plist", Scope: ports.SystemJobScopeUser,
				Program: "/bin/sync", Arguments: []string{"--token", "[REDACTED]"}, EnvironmentNames: []string{"PATH"},
				IntervalSeconds: 3600},
			{Label: "com.example.calendar", Path: "/u/com.example.calendar.plist", Scope: ports.SystemJobScopeUser,
				Program: "/bin/backup", LastExitCode: &exit, Calendars: []ports.CalendarInterval{
					{Hour: new(9), Minute: new(30)},
					{Weekday: new(7), Hour: new(6), Minute: new(0)},
				}},
			// The daemon's own user agent, given a time trigger here so that only its path leaves it out.
			{Label: "com.harmflow.daemon", Path: "/LaunchAgents/com.harmflow.daemon.plist",
				Scope: ports.SystemJobScopeUser, Calendars: []ports.CalendarInterval{{}}},
			{Label: "com.apple.shipped", Path: "/System/Library/LaunchDaemons/com.apple.shipped.plist",
				Scope: ports.SystemJobScopeSystem, Protected: true, IntervalSeconds: 86400},
			{Label: "com.apple.disabled", Path: "/System/Library/LaunchAgents/com.apple.disabled.plist",
				Scope: ports.SystemJobScopeSystem, Protected: true, Disabled: true,
				Calendars: []ports.CalendarInterval{{Minute: new(0)}}},
			{Label: "com.example.both", Path: "/Library/LaunchDaemons/com.example.both.plist",
				Scope: ports.SystemJobScopeSystem, IntervalSeconds: 60, Calendars: []ports.CalendarInterval{{Minute: new(5)}}},
		},
		Unreadable: []ports.UnreadableJob{
			{Path: "/Library/LaunchDaemons", Kind: ports.UnreadableLocation, Reason: ports.UnreadableNotPermitted},
			{Path: "/u/com.example.broken.plist", Kind: ports.UnreadableEntry, Reason: ports.UnreadableNotParseable,
				Detail: "XML syntax error"},
		},
	}
}

// Only the jobs with a time trigger are listed, never the daemon's own user agent, and the operating system's own are
// hidden and counted until asked for. Each entry shows every field, with its triggers as written; its next run is
// computed from its calendar intervals, the earliest of them, in the machine's time zone, and left out when a
// StartInterval makes it unknown or the job is disabled. The unreadable folders and definitions are reported beside the
// entries, and the time of the reading is the clock's.
func TestSystemSchedules(t *testing.T) {
	jobs := &fakeSystemJobs{reading: systemJobsReading()}
	e := newEnv(t, func(e *env) {
		e.systemJobs = jobs
		e.service = &fakeAutostart{}
	})
	now := e.clock.Now() // Tuesday 2026-10-20 08:00 UTC

	got := e.app.SystemSchedules(context.Background(), false)
	if !got.ReadAt.Equal(now) || !got.SourcesPresent || got.HiddenCount != 2 {
		t.Errorf("SystemSchedules(false) read at %v, sources %v, hidden %d; want %v, true, 2", got.ReadAt,
			got.SourcesPresent, got.HiddenCount, now)
	}
	if !reflect.DeepEqual(got.Unreadable, systemJobsReading().Unreadable) {
		t.Errorf("SystemSchedules(false).Unreadable = %+v, want %+v", got.Unreadable, systemJobsReading().Unreadable)
	}
	nine30 := time.Date(2026, 10, 20, 9, 30, 0, 0, time.UTC)
	exit := 78
	want := []SystemSchedule{
		{Label: "com.example.both", Source: "launchd", Scope: "system", Path: "/Library/LaunchDaemons/com.example.both.plist",
			Arguments: []string{}, EnvironmentNames: []string{}, Enabled: true, Triggers: []SystemScheduleTrigger{
				{Kind: TriggerCalendar, Calendar: &ports.CalendarInterval{Minute: new(5)}},
				{Kind: TriggerInterval, IntervalSeconds: 60},
			}},
		{Label: "com.example.calendar", Source: "launchd", Scope: "user", Path: "/u/com.example.calendar.plist",
			Program: "/bin/backup", Arguments: []string{}, EnvironmentNames: []string{}, Enabled: true,
			NextRunAt: &nine30, LastExitCode: &exit, Triggers: []SystemScheduleTrigger{
				{Kind: TriggerCalendar, Calendar: &ports.CalendarInterval{Hour: new(9), Minute: new(30)}},
				{Kind: TriggerCalendar, Calendar: &ports.CalendarInterval{Weekday: new(7), Hour: new(6), Minute: new(0)}},
			}},
		{Label: "com.example.interval", Source: "launchd", Scope: "user", Path: "/u/com.example.interval.plist",
			Program: "/bin/sync", Arguments: []string{"--token", "[REDACTED]"}, EnvironmentNames: []string{"PATH"},
			Enabled: true, Triggers: []SystemScheduleTrigger{{Kind: TriggerInterval, IntervalSeconds: 3600}}},
	}
	if !reflect.DeepEqual(got.Entries, want) {
		t.Errorf("SystemSchedules(false).Entries =\n%+v\nwant\n%+v", got.Entries, want)
	}

	all := e.app.SystemSchedules(context.Background(), true)
	if all.HiddenCount != 0 {
		t.Errorf("SystemSchedules(true).HiddenCount = %d, want 0", all.HiddenCount)
	}
	var labels []string
	for _, s := range all.Entries {
		labels = append(labels, s.Label)
		if s.Label == "com.apple.disabled" && (s.Enabled || s.NextRunAt != nil) {
			t.Errorf("the disabled job is enabled %v, next run %v; want disabled with no next run", s.Enabled, s.NextRunAt)
		}
		if s.LastRunAt != nil {
			t.Errorf("%s has a last run at %v, which launchd does not record", s.Label, s.LastRunAt)
		}
	}
	if want := []string{"com.apple.disabled", "com.apple.shipped", "com.example.both", "com.example.calendar",
		"com.example.interval"}; !slices.Equal(labels, want) {
		t.Errorf("SystemSchedules(true) labels = %v, want %v", labels, want)
	}
	if jobs.reads != 2 {
		t.Errorf("the reader was read %d times for two requests, want 2: every request reads anew", jobs.reads)
	}
}

// A system schedule is none of HarmFlow's tasks: reading them adds no task, execution, queued firing, event, or
// notification.
func TestSystemSchedulesStayApartFromTasks(t *testing.T) {
	e := newEnv(t, func(e *env) { e.systemJobs = &fakeSystemJobs{reading: systemJobsReading()} })
	before := taskEvents(e)
	if got := e.app.SystemSchedules(context.Background(), true); len(got.Entries) == 0 {
		t.Fatal("SystemSchedules(true) listed nothing")
	}
	if n := len(e.app.ListTasks()); n != 0 {
		t.Errorf("ListTasks() = %d tasks, want none", n)
	}
	if page := e.app.ListExecutions(ExecutionFilter{}); page.Total != 0 {
		t.Errorf("ListExecutions() = %d executions, want none", page.Total)
	}
	if q := e.app.Queue(); len(q.Waiting) != 0 || len(q.Upcoming) != 0 {
		t.Errorf("Queue() = %+v, want nothing waiting or upcoming", q)
	}
	if n := len(e.app.Notifications(false)); n != 0 {
		t.Errorf("Notifications() = %d, want none", n)
	}
	if after := taskEvents(e); !slices.Equal(after, before) {
		t.Errorf("reading the system schedules published %v, want no task or execution event", after[len(before):])
	}
}

// taskEvents lists the types of the task.* and execution.* events the daemon published since it started. The others,
// such as the harness detection's, come on the daemon's own time, whatever the test does.
func taskEvents(e *env) []string {
	ch, _, cancel := e.app.Subscribe(1)
	defer cancel()
	var out []string
	for {
		select {
		case ev := <-ch:
			if strings.HasPrefix(ev.Type, "task.") || strings.HasPrefix(ev.Type, "execution.") {
				out = append(out, ev.Type)
			}
		default:
			return out
		}
	}
}

// Without a reader, as in a daemon built for a system without launchd, there are none of the sources.
func TestSystemSchedulesWithoutAReader(t *testing.T) {
	e := newEnv(t)
	got := e.app.SystemSchedules(context.Background(), false)
	if got.SourcesPresent || len(got.Entries) != 0 || len(got.Unreadable) != 0 || got.Entries == nil || got.Unreadable == nil {
		t.Errorf("SystemSchedules() without a reader = %+v, want no sources and empty lists", got)
	}
}

// The next run follows launchd's reading of a calendar interval: a missing key is a wildcard, Weekday 7 is Sunday, a
// day fires when either Day or Weekday matches it, the time is the machine's own, and a value out of range has none.
func TestNextCalendarRun(t *testing.T) {
	saoPaulo, err := time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC) // a Tuesday
	for _, c := range []struct {
		name      string
		calendars []ports.CalendarInterval
		loc       *time.Location
		want      time.Time
	}{
		{"every minute", []ports.CalendarInterval{{}}, time.UTC, now.Add(time.Minute)},
		{"top of each hour", []ports.CalendarInterval{{Minute: new(0)}}, time.UTC, now.Add(time.Hour)},
		{"Sunday as 7", []ports.CalendarInterval{{Weekday: new(7), Hour: new(6), Minute: new(0)}}, time.UTC,
			time.Date(2026, 10, 25, 6, 0, 0, 0, time.UTC)},
		{"day or weekday", []ports.CalendarInterval{{Day: new(30), Weekday: new(4), Hour: new(0), Minute: new(0)}}, time.UTC,
			time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)},
		{"earliest of several", []ports.CalendarInterval{{Hour: new(23), Minute: new(0)}, {Hour: new(12), Minute: new(0)}},
			time.UTC, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)},
		{"local time", []ports.CalendarInterval{{Hour: new(9), Minute: new(0)}}, saoPaulo,
			time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)},
		{"out of range", []ports.CalendarInterval{{Hour: new(25)}}, time.UTC, time.Time{}},
		{"never", []ports.CalendarInterval{{Month: new(2), Day: new(30)}}, time.UTC, time.Time{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := nextCalendarRun(c.calendars, now, c.loc)
			if c.want.IsZero() {
				if got != nil {
					t.Errorf("nextCalendarRun(%+v) = %v, want none", c.calendars, got)
				}
				return
			}
			if got == nil || !got.Equal(c.want) {
				t.Errorf("nextCalendarRun(%+v) = %v, want %v", c.calendars, got, c.want)
			}
		})
	}
}
