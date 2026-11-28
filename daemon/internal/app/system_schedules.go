package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// The system schedules are the jobs the operating system's own scheduler starts on a time trigger: launchd's on macOS.
// HarmFlow only shows them. It reads them when asked, keeps nothing of them, writes nothing of them to disk or to the
// logs, and never changes or starts one; none is a task, and none reaches the scheduler, the executions, the events, or
// the notifications.

// SystemSchedulesView is one reading of the system schedules, as the API returns it: when it was made, whether the
// system has any of the places the jobs live in, the jobs with a time trigger, how many the reading hides, and the
// places and definitions it could not read.
type SystemSchedulesView struct {
	ReadAt         time.Time             `json:"readAt"`
	SourcesPresent bool                  `json:"sourcesPresent"`
	Entries        []SystemSchedule      `json:"entries"`
	HiddenCount    int                   `json:"hiddenCount"`
	Unreadable     []ports.UnreadableJob `json:"unreadable"`
}

// SystemSchedule is one job of the system's scheduler with a time trigger. Program and Arguments come redacted from the
// SystemJobReader, as an execution's output is; of its environment only the names are shown. NextRunAt is nil when it
// cannot be computed — the job is disabled, or has a StartInterval, which counts from when launchd loaded it — and
// LastRunAt always is, since launchd records no time of a job's runs.
type SystemSchedule struct {
	Label            string                  `json:"label"`
	Source           string                  `json:"source"`
	Scope            string                  `json:"scope"`
	Path             string                  `json:"path"`
	Program          string                  `json:"program"`
	Arguments        []string                `json:"arguments"`
	EnvironmentNames []string                `json:"environmentNames"`
	Triggers         []SystemScheduleTrigger `json:"triggers"`
	Enabled          bool                    `json:"enabled"`
	NextRunAt        *time.Time              `json:"nextRunAt,omitempty"`
	LastRunAt        *time.Time              `json:"lastRunAt,omitempty"`
	LastExitCode     *int                    `json:"lastExitCode,omitempty"`
}

// SystemScheduleTrigger is one time trigger of a system schedule, as written: a dictionary of StartCalendarInterval, or
// a StartInterval in seconds.
type SystemScheduleTrigger struct {
	Kind            string                  `json:"kind"`
	Calendar        *ports.CalendarInterval `json:"calendar,omitempty"`
	IntervalSeconds int64                   `json:"intervalSeconds,omitempty"`
}

// The kinds of a SystemScheduleTrigger, and the source of every system schedule.
const (
	TriggerCalendar      = "calendar"
	TriggerInterval      = "interval"
	SystemScheduleSource = "launchd"
)

// SystemSchedules reads the system schedules now. The jobs the operating system itself ships are left out, and counted
// in HiddenCount, unless includeHidden is set. With no SystemJobReader, the system has none of the sources.
func (a *App) SystemSchedules(ctx context.Context, includeHidden bool) SystemSchedulesView {
	now := a.now()
	view := SystemSchedulesView{ReadAt: now, Entries: []SystemSchedule{}, Unreadable: []ports.UnreadableJob{}}
	if a.d.SystemJobs == nil {
		return view
	}
	reading := a.d.SystemJobs.ReadJobs(ctx)
	view.SourcesPresent = reading.SourcesPresent
	view.Unreadable = append(view.Unreadable, reading.Unreadable...)
	own := ""
	if a.d.Service != nil {
		own = a.d.Service.Location() // the daemon's own user agent, which is no system schedule
	}
	for _, job := range reading.Jobs {
		if len(job.Calendars) == 0 && job.IntervalSeconds == 0 || job.Path == own {
			continue
		}
		if job.Protected && !includeHidden {
			view.HiddenCount++
			continue
		}
		view.Entries = append(view.Entries, a.systemSchedule(job, now))
	}
	slices.SortFunc(view.Entries, func(x, y SystemSchedule) int {
		if c := strings.Compare(x.Label, y.Label); c != 0 {
			return c
		}
		return strings.Compare(x.Path, y.Path)
	})
	return view
}

// systemSchedule is the job as the API shows it at now.
func (a *App) systemSchedule(job ports.SystemJob, now time.Time) SystemSchedule {
	s := SystemSchedule{
		Label: job.Label, Source: SystemScheduleSource, Scope: job.Scope, Path: job.Path,
		Program: job.Program, Arguments: []string{}, EnvironmentNames: []string{},
		Triggers: []SystemScheduleTrigger{}, Enabled: !job.Disabled, LastExitCode: job.LastExitCode,
	}
	s.Arguments = append(s.Arguments, job.Arguments...)
	s.EnvironmentNames = append(s.EnvironmentNames, job.EnvironmentNames...)
	for _, c := range job.Calendars {
		s.Triggers = append(s.Triggers, SystemScheduleTrigger{Kind: TriggerCalendar, Calendar: &c})
	}
	if job.IntervalSeconds > 0 {
		s.Triggers = append(s.Triggers, SystemScheduleTrigger{Kind: TriggerInterval, IntervalSeconds: job.IntervalSeconds})
	}
	if s.Enabled && job.IntervalSeconds == 0 {
		s.NextRunAt = nextCalendarRun(job.Calendars, now, a.d.Location)
	}
	return s
}

// nextCalendarRun is the earliest firing after now of any of the calendar intervals, in loc, as launchd reads them:
// like cron, a missing key is a wildcard and a day fires when either Day or Weekday matches it. Nil when an interval
// holds a value out of its range, which launchd would not fire on.
func nextCalendarRun(calendars []ports.CalendarInterval, now time.Time, loc *time.Location) *time.Time {
	var next *time.Time
	for _, c := range calendars {
		rule, err := domain.ParseCron(cronOf(c), loc)
		if err != nil {
			return nil
		}
		at := rule.Next(now)
		if at.IsZero() {
			continue
		}
		if next == nil || at.Before(*next) {
			next = &at
		}
	}
	return next
}

// cronOf is the cron expression of a calendar interval: minute, hour, day of the month, month, and day of the week.
func cronOf(c ports.CalendarInterval) string {
	field := func(v *int) string {
		if v == nil {
			return "*"
		}
		return fmt.Sprint(*v)
	}
	return strings.Join([]string{field(c.Minute), field(c.Hour), field(c.Day), field(c.Month), field(c.Weekday)}, " ")
}
