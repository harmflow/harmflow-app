package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/adapters/fsstore"
	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// scanStats counts the executions as Stats did before it read the kept orders: over every execution the daemon holds.
func scanStats(a *App) Stats {
	now := a.now().In(a.d.Location)
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, a.d.Location)
	const hours = 12
	start := now.Truncate(time.Hour).Add(-(hours - 1) * time.Hour)
	bucket := func(t *time.Time) int {
		if t == nil || t.Before(start) {
			return -1
		}
		return min(int(t.Sub(start)/time.Hour), hours-1)
	}
	s := Stats{Activity: Activity{Running: make([]int, hours), Queued: make([]int, hours), Completed: make([]int, hours),
		Failed: make([]int, hours), NoWork: make([]int, hours), OutOfQuota: make([]int, hours)}}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.eachSummaryLocked(func(x *domain.ExecutionSummary) {
		switch {
		case x.Status.IsActive():
			s.Running++
		case x.Status == domain.StatusQueued:
			s.Queued++
		}
		done := x.Status == domain.StatusCompleted
		noWork := x.Status == domain.StatusNoWork
		outOfQuota := x.Status == domain.StatusOutOfQuota
		failed := x.Status == domain.StatusFailed || x.Status == domain.StatusInterrupted
		if x.EndedAt != nil && !x.EndedAt.Before(midnight) {
			if done {
				s.CompletedToday++
			} else if noWork {
				s.NoWorkToday++
			} else if outOfQuota {
				s.OutOfQuotaToday++
			} else if failed {
				s.FailedToday++
			}
		}
		if i := bucket(x.StartedAt); i >= 0 {
			s.Activity.Running[i]++
			if x.StartedAt.Sub(x.CreatedAt) > 5*time.Second {
				s.Activity.Queued[i]++
			}
		}
		if i := bucket(x.EndedAt); i >= 0 {
			if done {
				s.Activity.Completed[i]++
			} else if noWork {
				s.Activity.NoWork[i]++
			} else if outOfQuota {
				s.Activity.OutOfQuota[i]++
			} else if failed {
				s.Activity.Failed[i]++
			}
		}
	})
	return s
}

// checkAgainstAScan compares what the kept orders give — the list of executions, each task's latest, and the counters —
// with a scan of every execution the daemon holds.
func checkAgainstAScan(t *testing.T, e *env, tasks []string, want int) {
	t.Helper()
	a := e.app
	var all []*domain.ExecutionSummary
	a.mu.Lock()
	a.eachSummaryLocked(func(s *domain.ExecutionSummary) { all = append(all, s) })
	a.mu.Unlock()
	if len(all) != want {
		t.Fatalf("the daemon holds %d executions, want %d", len(all), want)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt.After(all[j].CreatedAt) })
	var scanned, listed []string
	for _, s := range all {
		scanned = append(scanned, s.ID+" "+string(s.Status))
	}
	for _, s := range a.ListExecutions(ExecutionFilter{Limit: 500}).Rows {
		listed = append(listed, s.ID+" "+string(s.Status))
	}
	if !slices.Equal(listed, scanned) {
		t.Errorf("ListExecutions() = %v, want the scan's %v", listed, scanned)
	}
	if got := a.ListExecutions(ExecutionFilter{Limit: 2}); len(got.Rows) != 2 || got.Rows[0].ID != all[0].ID ||
		got.Rows[1].ID != all[1].ID || got.Total != want {
		t.Errorf("ListExecutions(limit 2) = %+v, want the two newest of %d", got, want)
	}
	for _, task := range tasks {
		var newest *domain.ExecutionSummary
		for _, s := range all {
			if s.TaskID == task && (newest == nil || s.CreatedAt.After(newest.CreatedAt)) {
				newest = s
			}
		}
		v, err := a.GetTask(task)
		switch {
		case err != nil:
			t.Errorf("GetTask(%q) = %v", task, err)
		case newest == nil && v.LastExecution != nil:
			t.Errorf("GetTask(%q).LastExecution = %+v, want none", task, v.LastExecution)
		case newest != nil && (v.LastExecution == nil || v.LastExecution.ID != newest.ID ||
			v.LastExecution.Status != newest.Status):
			t.Errorf("GetTask(%q).LastExecution = %+v, want %s %s", task, v.LastExecution, newest.ID, newest.Status)
		}
	}
	if got, want := a.Stats(), scanStats(a); !reflect.DeepEqual(got, want) {
		t.Errorf("Stats() = %+v, want the scan's %+v", got, want)
	}
}

// The list of executions, each task's latest, and the counters read the orders kept as executions are added and
// change status, and the orders a restart rebuilds from the index; each equals a scan of every execution.
func TestKeptOrdersMatchAScan(t *testing.T) {
	e := newEnv(t)
	tasks := []string{"alpha", "beta", "gamma"}
	for _, task := range tasks {
		e.create(task, "")
	}
	now := e.clock.Now()
	at := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	add := func(task string, created time.Duration, status domain.ExecutionStatus, started, ended *time.Time) *domain.Execution {
		x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: task}}, domain.TriggerManual, nil,
			*at(created))
		x.Status, x.StartedAt, x.EndedAt = status, started, ended
		e.app.mu.Lock()
		e.app.addExecutionLocked(x)
		e.app.mu.Unlock()
		e.app.persistExecution(x)
		return x
	}
	// Added out of creation order: one created two days ago that ends only now, one created before midnight that ended
	// after it, executions still running or waiting, and ones that ended in and out of the counted hours.
	add("alpha", -3*time.Hour, domain.StatusCompleted, at(-3*time.Hour), at(-2*time.Hour))
	old := add("beta", -48*time.Hour, domain.StatusRunning, at(-48*time.Hour), nil)
	add("alpha", -10*time.Hour, domain.StatusFailed, at(-10*time.Hour), at(-7*time.Hour))
	running := add("gamma", -time.Hour, domain.StatusRunning, at(-50*time.Minute), nil)
	add("beta", -30*time.Hour, domain.StatusNoWork, at(-30*time.Hour), at(-29*time.Hour))
	waiting := add("gamma", -30*time.Minute, domain.StatusQueued, nil, nil)
	add("alpha", -5*time.Hour, domain.StatusCompleted, at(-5*time.Hour), at(-4*time.Hour))
	checkAgainstAScan(t, e, tasks, 7)

	// Executions change status and end, and a new one is the newest of its task.
	end := func(x *domain.Execution, status domain.ExecutionStatus) {
		e.app.mu.Lock()
		x.Status, x.EndedAt = status, at(0)
		if x.StartedAt == nil {
			x.StartedAt = at(0)
		}
		x.Changed()
		e.app.mu.Unlock()
		e.app.persistExecution(x)
	}
	end(running, domain.StatusCompleted)
	end(old, domain.StatusInterrupted)
	e.app.mu.Lock()
	waiting.Status, waiting.StartedAt = domain.StatusRunning, at(0)
	waiting.Changed()
	e.app.mu.Unlock()
	e.app.persistExecution(waiting)
	add("beta", -time.Minute, domain.StatusFailed, at(-time.Minute), at(0))
	checkAgainstAScan(t, e, tasks, 8)
	e.app.mu.Lock()
	held := len(e.app.executions)
	e.app.mu.Unlock()
	if held != 1 {
		t.Errorf("the daemon holds %d records whole, want 1: only the running execution's", held)
	}

	// A restart reads the summaries from the index, and the execution left running is interrupted.
	e.clock.Advance(time.Hour)
	e = e.restart(t)
	checkAgainstAScan(t, e, tasks, 8)
	if v, err := e.app.GetExecution(waiting.ID); err != nil || v.Status != domain.StatusInterrupted {
		t.Errorf("after the restart, GetExecution(%q) = %s, %v; want interrupted", waiting.ID, v.Status, err)
	}
}

// An execution that found no work counts in the No work counter and its hourly series alone, never as completed or
// failed, and only from midnight in the machine's time zone, as the other two counters do.
func TestStatsCountsNoWorkApart(t *testing.T) {
	e := newEnv(t)
	e.create("alpha", "")
	now := e.clock.Now() // 08:00, so midnight is 8 hours ago and the counted hours start at 21:00 yesterday
	at := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	add := func(status domain.ExecutionStatus, ended time.Duration) {
		x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: "alpha"}}, domain.TriggerManual,
			nil, *at(ended - time.Minute))
		x.Status, x.StartedAt, x.EndedAt = status, at(ended-time.Minute), at(ended)
		e.app.mu.Lock()
		e.app.addExecutionLocked(x)
		e.app.mu.Unlock()
		e.app.persistExecution(x)
	}
	add(domain.StatusNoWork, -2*time.Hour)
	add(domain.StatusNoWork, -time.Hour)
	add(domain.StatusCompleted, -3*time.Hour)
	add(domain.StatusFailed, -4*time.Hour)
	add(domain.StatusNoWork, -10*time.Hour) // yesterday at 22:00: in the counted hours, not today

	s := e.app.Stats()
	if s.NoWorkToday != 2 || s.CompletedToday != 1 || s.FailedToday != 1 {
		t.Errorf("Stats() today = no work %d, completed %d, failed %d; want 2, 1, 1", s.NoWorkToday, s.CompletedToday,
			s.FailedToday)
	}
	want := make([]int, 12)
	want[1], want[9], want[10] = 1, 1, 1 // 22:00 yesterday, 06:00 and 07:00 today
	if !slices.Equal(s.Activity.NoWork, want) {
		t.Errorf("Activity.NoWork = %v, want %v", s.Activity.NoWork, want)
	}
	sum := func(xs []int) (n int) {
		for _, x := range xs {
			n += x
		}
		return n
	}
	if sum(s.Activity.Completed) != 1 || sum(s.Activity.Failed) != 1 {
		t.Errorf("Activity.Completed %v and Failed %v, want one each: no work counts in neither", s.Activity.Completed,
			s.Activity.Failed)
	}

	// A fifth execution that ends with no work counts at once.
	add(domain.StatusNoWork, 0)
	if got := e.app.Stats().NoWorkToday; got != 3 {
		t.Errorf("after one more ends with no work, NoWorkToday = %d, want 3", got)
	}
}

// An execution that ran out of quota counts in the Out of quota counter and its hourly series alone, never as failed,
// and only from midnight in the machine's time zone, as the other counters do.
func TestStatsCountsOutOfQuotaApart(t *testing.T) {
	e := newEnv(t)
	e.create("alpha", "")
	now := e.clock.Now() // 08:00, so midnight is 8 hours ago and the counted hours start at 21:00 yesterday
	at := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	add := func(status domain.ExecutionStatus, ended time.Duration) {
		x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: "alpha"}}, domain.TriggerManual,
			nil, *at(ended - time.Minute))
		x.Status, x.StartedAt, x.EndedAt = status, at(ended-time.Minute), at(ended)
		e.app.mu.Lock()
		e.app.addExecutionLocked(x)
		e.app.mu.Unlock()
		e.app.persistExecution(x)
	}
	add(domain.StatusOutOfQuota, -2*time.Hour)
	add(domain.StatusOutOfQuota, -time.Hour)
	add(domain.StatusCompleted, -3*time.Hour)
	add(domain.StatusFailed, -4*time.Hour)
	add(domain.StatusOutOfQuota, -10*time.Hour) // yesterday at 22:00: in the counted hours, not today

	s := e.app.Stats()
	if s.OutOfQuotaToday != 2 || s.CompletedToday != 1 || s.FailedToday != 1 || s.NoWorkToday != 0 {
		t.Errorf("Stats() today = out of quota %d, completed %d, failed %d, no work %d; want 2, 1, 1, 0",
			s.OutOfQuotaToday, s.CompletedToday, s.FailedToday, s.NoWorkToday)
	}
	want := make([]int, 12)
	want[1], want[9], want[10] = 1, 1, 1 // 22:00 yesterday, 06:00 and 07:00 today
	if !slices.Equal(s.Activity.OutOfQuota, want) {
		t.Errorf("Activity.OutOfQuota = %v, want %v", s.Activity.OutOfQuota, want)
	}
	sum := func(xs []int) (n int) {
		for _, x := range xs {
			n += x
		}
		return n
	}
	if sum(s.Activity.Failed) != 1 || sum(s.Activity.NoWork) != 0 {
		t.Errorf("Activity.Failed %v and NoWork %v, want one failure and no work: out of quota counts in neither",
			s.Activity.Failed, s.Activity.NoWork)
	}

	add(domain.StatusOutOfQuota, 0)
	if got := e.app.Stats(); got.OutOfQuotaToday != 3 || got.FailedToday != 1 {
		t.Errorf("after one more runs out of quota, OutOfQuotaToday = %d and FailedToday = %d, want 3 and 1",
			got.OutOfQuotaToday, got.FailedToday)
	}
}

// ListExecutions selects by the period an execution was created in, from its lower bound, inclusive, to its upper
// bound, exclusive, either one alone or both, and pages inside it with the cursor until the period's start.
func TestListExecutionsWithinAPeriod(t *testing.T) {
	e := newEnv(t)
	e.create("daily", "")
	now := e.clock.Now()
	day := func(n int) time.Time { return now.Add(time.Duration(n) * 24 * time.Hour) }
	ids := map[int]string{}
	// Added out of creation order, one a day over the last five days.
	for _, n := range []int{-3, -5, -1, -4, -2} {
		x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: "daily"}}, domain.TriggerSchedule, nil,
			day(n))
		started, ended := day(n), day(n).Add(time.Minute)
		x.Status, x.StartedAt, x.EndedAt = domain.StatusCompleted, &started, &ended
		e.app.mu.Lock()
		e.app.addExecutionLocked(x)
		e.app.mu.Unlock()
		e.app.persistExecution(x)
		ids[n] = x.ID
	}
	at := func(n int) *time.Time { t := day(n); return &t }
	later := day(-1).Add(time.Hour)
	// The total is the period's, whatever the page: neither the cursor nor the limit changes it.
	for _, c := range []struct {
		name  string
		f     ExecutionFilter
		want  []int
		total int
	}{
		{"a lower bound, which it includes", ExecutionFilter{CreatedFrom: at(-3)}, []int{-1, -2, -3}, 3},
		{"an upper bound, which it excludes", ExecutionFilter{CreatedUntil: at(-2)}, []int{-3, -4, -5}, 3},
		{"both bounds", ExecutionFilter{CreatedFrom: at(-4), CreatedUntil: at(-1)}, []int{-2, -3, -4}, 3},
		{"a period with no execution", ExecutionFilter{CreatedFrom: &later}, nil, 0},
		{"the first page of a period", ExecutionFilter{CreatedFrom: at(-4), CreatedUntil: at(-1), Limit: 2},
			[]int{-2, -3}, 3},
		{"the next page, the cursor inside the period", ExecutionFilter{CreatedFrom: at(-4), CreatedUntil: at(-1), Limit: 2,
			Before: at(-3)}, []int{-4}, 3},
		{"a cursor at the period's start", ExecutionFilter{CreatedFrom: at(-4), CreatedUntil: at(-1), Before: at(-4)}, nil,
			3},
	} {
		t.Run(c.name, func(t *testing.T) {
			var want []string
			for _, n := range c.want {
				want = append(want, ids[n])
			}
			page := e.app.ListExecutions(c.f)
			var got []string
			for _, s := range page.Rows {
				got = append(got, s.ID)
			}
			if !slices.Equal(got, want) || page.Total != c.total {
				t.Errorf("ListExecutions() = %v of %d, want %v of %d", got, page.Total, want, c.total)
			}
		})
	}
}

// ListExecutions selects by the trigger that fired an execution and by a search text, which matches a part of the
// task's name or ID, the repository, the work item, the execution's ID, or the harness, case aside; its total counts
// every execution the filters select, past the page, and the cursor pages through those alone.
func TestListExecutionsByTriggerAndSearch(t *testing.T) {
	e := newEnv(t)
	e.create("issues", "")
	e.create("standup", "")
	now := e.clock.Now()
	type made struct {
		task      string
		trigger   domain.Trigger
		workItem  string
		createdAt time.Duration
	}
	var ids []string
	// Newest first: two scheduled runs of the issues task with their work items, a manual one, and two of the standup.
	for _, m := range []made{
		{"issues", domain.TriggerSchedule, "org/core-banking#12", -1 * time.Minute},
		{"standup", domain.TriggerManual, "", -2 * time.Minute},
		{"issues", domain.TriggerSchedule, "org/payments#7", -3 * time.Minute},
		{"issues", domain.TriggerManual, "", -4 * time.Minute},
		{"standup", domain.TriggerSchedule, "", -5 * time.Minute},
	} {
		created := now.Add(m.createdAt)
		x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: m.task, Name: "Task " + m.task}},
			m.trigger, nil, created)
		x.Status, x.StartedAt, x.EndedAt, x.WorkItem = domain.StatusCompleted, &created, &created, m.workItem
		e.app.mu.Lock()
		e.app.addExecutionLocked(x)
		e.app.mu.Unlock()
		e.app.persistExecution(x)
		ids = append(ids, x.ID)
	}
	before := now.Add(-2 * time.Minute)
	for _, c := range []struct {
		name  string
		f     ExecutionFilter
		want  []int
		total int
	}{
		{"a trigger", ExecutionFilter{Trigger: string(domain.TriggerSchedule)}, []int{0, 2, 4}, 3},
		{"another trigger", ExecutionFilter{Trigger: string(domain.TriggerManual)}, []int{1, 3}, 2},
		{"a trigger that fired none", ExecutionFilter{Trigger: string(domain.TriggerCatchUp)}, nil, 0},
		{"a task's name, case aside", ExecutionFilter{Search: "  TASK ISSUES "}, []int{0, 2, 3}, 3},
		{"a task's ID", ExecutionFilter{Search: "standup"}, []int{1, 4}, 2},
		{"a work item", ExecutionFilter{Search: "payments#7"}, []int{2}, 1},
		{"an execution's ID", ExecutionFilter{Search: ids[3]}, []int{3}, 1},
		{"a text no execution holds", ExecutionFilter{Search: "nothing"}, nil, 0},
		{"a trigger and a search text", ExecutionFilter{Trigger: string(domain.TriggerSchedule), Search: "org/"},
			[]int{0, 2}, 2},
		{"the first page, the total past it", ExecutionFilter{Search: "issues", Limit: 1}, []int{0}, 3},
		{"the next page", ExecutionFilter{Search: "issues", Limit: 1, Before: &before}, []int{2}, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			var want []string
			for _, n := range c.want {
				want = append(want, ids[n])
			}
			page := e.app.ListExecutions(c.f)
			var got []string
			for _, s := range page.Rows {
				got = append(got, s.ID)
			}
			if !slices.Equal(got, want) || page.Total != c.total {
				t.Errorf("ListExecutions(%+v) = %v of %d, want %v of %d", c.f, got, page.Total, want, c.total)
			}
		})
	}
}

// walkExecutions lists the executions as ListExecutions did before it searched the creation order: it walks every
// execution from the newest, to the first one created before the period, counting the ones the filter selects.
func walkExecutions(a *App, f ExecutionFilter) ExecutionPage {
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	search := strings.ToLower(strings.TrimSpace(f.Search))
	a.mu.Lock()
	defer a.mu.Unlock()
	page := ExecutionPage{Rows: []ExecutionSummary{}}
	for i := len(a.byCreated) - 1; i >= 0; i-- {
		if f.CreatedFrom != nil && a.byCreated[i].at.Before(*f.CreatedFrom) {
			break
		}
		s, ok := a.summaryLocked(a.byCreated[i].id)
		switch {
		case !ok:
		case f.TaskID != "" && s.TaskID != f.TaskID:
		case len(f.Statuses) > 0 && !containsString(f.Statuses, string(s.Status)):
		case f.Active != nil && s.Status.IsActive() != *f.Active:
		case f.Trigger != "" && string(s.Trigger) != f.Trigger:
		case search != "" && !holds(s, search):
		case f.CreatedUntil != nil && !s.CreatedAt.Before(*f.CreatedUntil):
		default:
			page.Total++
			if len(page.Rows) < limit && (f.Before == nil || s.CreatedAt.Before(*f.Before)) {
				page.Rows = append(page.Rows, row(s))
			}
		}
	}
	return page
}

// Over a few thousand executions, the page and the total ListExecutions gives for a filter of the period and the
// cursor alone, read from the creation order, are those of a walk of every execution: the first page, the next ones
// from a cursor among executions created at the same instant, a cursor past either end, and a period bounded on either
// side or both. A filter of any other field still gives the walk's.
func TestListExecutionsOverALongHistory(t *testing.T) {
	e := newEnv(t)
	e.create("alpha", "")
	e.create("beta", "")
	now := e.clock.Now()
	const n = 3000
	minute := func(m int) *time.Time { t := now.Add(time.Duration(-m) * time.Minute); return &t }
	e.app.mu.Lock()
	// Three executions are created in each minute, oldest first; the five newest are still running, held whole, and
	// the rest ended, held as their summaries.
	for i := range n {
		task := "alpha"
		if i%4 == 0 {
			task = "beta"
		}
		created := *minute((n - 1 - i) / 3)
		x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: task}}, domain.TriggerSchedule, nil,
			created)
		x.Status, x.StartedAt = domain.StatusRunning, &created
		e.app.addExecutionLocked(x)
		if i < n-5 {
			ended := created.Add(30 * time.Second)
			x.Status, x.EndedAt = domain.StatusCompleted, &ended
			e.app.keepEndedLocked(x, x.Summarize())
		}
	}
	e.app.mu.Unlock()
	active := true
	for _, c := range []struct {
		name string
		f    ExecutionFilter
	}{
		{"the first page", ExecutionFilter{Limit: 50}},
		{"the default limit", ExecutionFilter{}},
		{"the largest page", ExecutionFilter{Limit: 500}},
		{"a cursor at an instant three executions share", ExecutionFilter{Limit: 50, Before: minute(400)}},
		{"a cursor past the newest", ExecutionFilter{Limit: 50, Before: minute(-1)}},
		{"a cursor before the oldest", ExecutionFilter{Limit: 50, Before: minute(n)}},
		{"a period's start", ExecutionFilter{Limit: 50, CreatedFrom: minute(30)}},
		{"a period's start past the newest", ExecutionFilter{Limit: 50, CreatedFrom: minute(-1)}},
		{"a period's end", ExecutionFilter{Limit: 50, CreatedUntil: minute(900)}},
		{"a period's end before the oldest", ExecutionFilter{Limit: 50, CreatedUntil: minute(n)}},
		{"both bounds", ExecutionFilter{Limit: 50, CreatedFrom: minute(700), CreatedUntil: minute(100)}},
		{"both bounds, a cursor inside", ExecutionFilter{Limit: 50, CreatedFrom: minute(700), CreatedUntil: minute(100),
			Before: minute(650)}},
		{"both bounds, the cursor at the start", ExecutionFilter{Limit: 50, CreatedFrom: minute(700),
			CreatedUntil: minute(100), Before: minute(700)}},
		{"an end before the start", ExecutionFilter{Limit: 50, CreatedFrom: minute(100), CreatedUntil: minute(700)}},
		{"a task, which walks", ExecutionFilter{Limit: 50, TaskID: "beta", Before: minute(400)}},
		{"the active ones, which walks", ExecutionFilter{Limit: 50, Active: &active}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, want := e.app.ListExecutions(c.f), walkExecutions(e.app, c.f)
			ids := func(p ExecutionPage) []string {
				var out []string
				for _, s := range p.Rows {
					out = append(out, s.ID)
				}
				return out
			}
			if !slices.Equal(ids(got), ids(want)) || got.Total != want.Total {
				t.Errorf("ListExecutions(%+v) = %v of %d, want the walk's %v of %d", c.f, ids(got), got.Total, ids(want),
					want.Total)
			}
			if !reflect.DeepEqual(got.Rows, want.Rows) {
				t.Errorf("ListExecutions(%+v) rows differ from the walk's", c.f)
			}
		})
	}
	if got := e.app.ListExecutions(ExecutionFilter{Limit: 50}); len(got.Rows) != 50 || got.Total != n {
		t.Errorf("ListExecutions(limit 50) = %d rows of %d, want 50 of %d", len(got.Rows), got.Total, n)
	}
}

// An execution's row carries its current attempt's reported effort and its configured model and effort, kept apart:
// none of them with no attempt or for a script's attempt, and the reported effort absent when the harness reported
// none. After a harness switch, they are the new attempt's. A restart reads them from the index.
func TestExecutionRowCarriesTheCurrentAttemptsEffort(t *testing.T) {
	e := newEnv(t)
	e.create("effort", "")
	now := e.clock.Now()
	type want struct{ effort, configuredModel, configuredEffort string }
	cases := []struct {
		name     string
		attempts []domain.Attempt
		want     want
	}{
		{"no attempt yet", nil, want{}},
		{"an effort the harness reported", []domain.Attempt{{Number: 1, Harness: domain.HarnessClaudeCode,
			Model: "claude-opus-5-5", Effort: "xhigh", ConfiguredModel: "claude-opus-5-5", ConfiguredEffort: "xhigh"}},
			want{"xhigh", "claude-opus-5-5", "xhigh"}},
		{"no effort reported", []domain.Attempt{{Number: 1, Harness: domain.HarnessClaudeCode, Model: "claude-opus-5-5",
			ConfiguredModel: "default", ConfiguredEffort: "high"}}, want{"", "default", "high"}},
		{"a harness switch", []domain.Attempt{
			{Number: 1, Harness: domain.HarnessClaudeCode, Effort: "low", ConfiguredModel: "default", ConfiguredEffort: "low"},
			{Number: 2, Harness: domain.HarnessCodex, ConfiguredModel: "gpt-5.5-codex", ConfiguredEffort: "medium"},
		}, want{"", "gpt-5.5-codex", "medium"}},
		{"a script's attempt", []domain.Attempt{{Number: 1}}, want{}},
	}
	ids := make([]string, len(cases))
	for i, c := range cases {
		created := now.Add(time.Duration(i-len(cases)) * time.Minute)
		x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: "effort"}}, domain.TriggerManual, nil,
			created)
		x.Status, x.StartedAt, x.EndedAt = domain.StatusCompleted, &created, &created
		for _, at := range c.attempts {
			at.StartedAt = created
			x.Attempts = append(x.Attempts, at)
		}
		e.app.mu.Lock()
		e.app.addExecutionLocked(x)
		e.app.mu.Unlock()
		e.app.persistExecution(x)
		ids[i] = x.ID
	}
	check := func(t *testing.T) {
		rows := map[string]ExecutionSummary{}
		for _, s := range e.app.ListExecutions(ExecutionFilter{TaskID: "effort"}).Rows {
			rows[s.ID] = s
		}
		for i, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				s := rows[ids[i]]
				if got := (want{s.Effort, s.ConfiguredModel, s.ConfiguredEffort}); got != c.want {
					t.Errorf("ListExecutions() row = %+v, want %+v", got, c.want)
				}
			})
		}
	}
	t.Run("as added", check)
	e = e.restart(t)
	t.Run("after a restart", check)
}

// The full record of an execution that ended is read from its file when it is asked for: GetExecution, its output,
// its events, and a cancel that finds it ended all know it.
func TestEndedExecutionReadWhenAskedFor(t *testing.T) {
	e := newEnv(t)
	e.create("done", "")
	now := e.clock.Now()
	x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: "done"}}, domain.TriggerManual, nil, now)
	x.Status, x.EndedAt, x.LastOperation = domain.StatusCompleted, &now, "opened draft PR o/r#3"
	x.Attempts = append(x.Attempts, domain.Attempt{Number: 1, Harness: domain.HarnessClaudeCode, StartedAt: now})
	x.Commands = nil // a record saved without commands reads with none, not null
	if err := e.app.d.Executions.Save(x); err != nil {
		t.Fatal(err)
	}
	e = e.restart(t)
	e.app.mu.Lock()
	_, whole := e.app.executions[x.ID]
	_, ended := e.app.ended[x.ID]
	e.app.mu.Unlock()
	if whole || !ended {
		t.Fatalf("after a restart, the ended execution is held whole %v, as a summary %v; want only its summary", whole, ended)
	}
	v, err := e.app.GetExecution(x.ID)
	if err != nil || v.LastOperation != x.LastOperation || len(v.Attempts) != 1 || v.Commands == nil {
		t.Errorf("GetExecution(%q) = %+v, %v; want the record on disk, with its commands empty", x.ID, v, err)
	}
	if out, err := e.app.ExecutionOutput(x.ID, 100); err != nil || len(out.Attempts) != 1 {
		t.Errorf("ExecutionOutput(%q) = %+v, %v; want its one attempt", x.ID, out, err)
	}
	if _, _, err := e.app.ExecutionEvents(x.ID, 0, 0); err != nil {
		t.Errorf("ExecutionEvents(%q) = %v", x.ID, err)
	}
	if err := e.app.CancelExecution(x.ID); err == nil || err.(*Error).Code != CodeConflict {
		t.Errorf("CancelExecution(%q) = %v, want a conflict: it ended", x.ID, err)
	}
	if _, err := e.app.GetExecution("exec-unknown"); err == nil || err.(*Error).Code != CodeNotFound {
		t.Errorf("GetExecution of an unknown execution = %v, want not found", err)
	}
}

// Each new execution's record names the daemon build that ran it — its version, its full commit, and whether that
// commit's tree had uncommitted changes, false included — as it is stored and as the API serves it.
func TestExecutionRecordsTheBuild(t *testing.T) {
	const revision = "45a57bb0c3f1d2e4a5b6c7d8e9f0a1b2c3d4e5f6"
	cases := []struct {
		name  string
		dirty bool
	}{
		{"clean build", false},
		{"dirty build", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, func(e *env) { e.revision, e.dirty = revision, c.dirty })
			e.create("built", "")
			e.claude.setScript(func(ports.RunRequest) string { return "echo 'END ok'" })
			r, err := e.app.RunTask("built")
			if err != nil {
				t.Fatal(err)
			}
			served := e.wait(r.ExecutionID, domain.StatusCompleted)
			want := domain.Build{Version: "test", Commit: revision, Dirty: c.dirty}
			if served.Build == nil || *served.Build != want {
				t.Errorf("GetExecution(%q).Build = %+v, want %+v", r.ExecutionID, served.Build, want)
			}
			data, err := json.Marshal(served)
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				Build map[string]any `json:"build"`
			}
			if err := json.Unmarshal(data, &body); err != nil {
				t.Fatal(err)
			}
			if body.Build["version"] != "test" || body.Build["commit"] != revision || body.Build["dirty"] != c.dirty {
				t.Errorf("json.Marshal(GetExecution(%q)).build = %v, want version test, commit %s, and dirty %v",
					r.ExecutionID, body.Build, revision, c.dirty)
			}
			stored, err := e.records.Load(r.ExecutionID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Build == nil || *stored.Build != want {
				t.Errorf("Load(%q).Build = %+v, want %+v", r.ExecutionID, stored.Build, want)
			}
		})
	}
}

// A record written before the build was recorded reads without error and names no version and no commit, as it is
// held and as the API serves it.
func TestAnOlderRecordReadsWithNoBuild(t *testing.T) {
	e := newEnv(t)
	e.create("older", "")
	now := e.clock.Now()
	x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: "older"}}, domain.TriggerManual, nil,
		now)
	x.Status, x.EndedAt = domain.StatusCompleted, &now
	if err := e.app.d.Executions.Save(x); err != nil {
		t.Fatal(err)
	}
	e = e.restart(t)
	v, err := e.app.GetExecution(x.ID)
	if err != nil || v.Build != nil {
		t.Errorf("GetExecution(%q) of a record written before the build was recorded = build %+v, %v; want none",
			x.ID, v.Build, err)
	}
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"build"`) {
		t.Errorf(`json.Marshal(GetExecution(%q)) = %s, want no "build" key`, x.ID, data)
	}
}

// The redaction pass runs only on a record saved at an older schema, which it saves again at the current one, so
// each record is redacted once; a record at the current schema was redacted on arrival and is not read at start.
func TestRedactionPassOnlyForOlderRecords(t *testing.T) {
	e := newEnv(t)
	token := "ghp_" + strings.Repeat("f", 36)
	save := func(version string) *domain.Execution {
		now := e.clock.Now()
		x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: "kept"}}, domain.TriggerManual,
			nil, now)
		x.SchemaVersion, x.Status, x.EndedAt, x.Summary = version, domain.StatusCompleted, &now, "Pushed with "+token
		if err := e.app.d.Executions.Save(x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	older, current := save("2"), save(domain.ExecutionSchemaVersion)
	path := func(x *domain.Execution) string { return filepath.Join(e.paths.Executions, x.ID+".json") }
	read := func(x *domain.Execution) string {
		data, err := os.ReadFile(path(x))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	e = e.restart(t)
	if got := read(older); strings.Contains(got, token) || !strings.Contains(got, `"schemaVersion": "`+
		domain.ExecutionSchemaVersion+`"`) {
		t.Errorf("the older record was not saved again redacted at the current schema:\n%s", got)
	}
	// The current record was never read for redaction, so what it holds is as it was saved: the test wrote it
	// unredacted on purpose, which a daemon never does.
	if got := read(current); !strings.Contains(got, token) {
		t.Errorf("the record at the current schema was redacted again:\n%s", got)
	}
	info, err := os.Stat(path(older))
	if err != nil {
		t.Fatal(err)
	}
	e = e.restart(t)
	if again, err := os.Stat(path(older)); err != nil || !again.ModTime().Equal(info.ModTime()) {
		t.Errorf("a second start saved the redacted record again (%v): %v, then %v", err, info.ModTime(), again.ModTime())
	}
	if v, err := e.app.GetExecution(older.ID); err != nil || v.Summary != "Pushed with [REDACTED]" {
		t.Errorf("GetExecution(%q) = %q, %v; want its redacted summary", older.ID, v.Summary, err)
	}
}

// unheldSaves is an execution repository that notes each save of an execution that ended made with no HoldIndex
// under way: a save that writes the whole index.
type unheldSaves struct {
	ports.ExecutionRepository

	mu    sync.Mutex
	holds int
	saved []string
}

var _ ports.ExecutionRepository = (*unheldSaves)(nil)

func (u *unheldSaves) HoldIndex() func() {
	release := u.ExecutionRepository.HoldIndex()
	u.mu.Lock()
	u.holds++
	u.mu.Unlock()
	return func() {
		u.mu.Lock()
		u.holds--
		u.mu.Unlock()
		release()
	}
}

func (u *unheldSaves) Save(x *domain.Execution) error {
	u.mu.Lock()
	if x.Status.IsTerminal() && u.holds == 0 {
		u.saved = append(u.saved, x.ID)
	}
	u.mu.Unlock()
	return u.ExecutionRepository.Save(x)
}

// The first start at the current schema saves every older record again, and each execution it interrupts: it makes
// those saves with the index held, so it writes the index once, not once per record, and the index holds each record
// at the current schema.
func TestRecoveryWritesTheIndexOnce(t *testing.T) {
	e := newEnv(t)
	want := map[string]bool{}
	for _, status := range []domain.ExecutionStatus{domain.StatusCompleted, domain.StatusFailed, domain.StatusCompleted,
		domain.StatusRunning} {
		now := e.clock.Now()
		x := domain.NewExecution(domain.TaskDocument{Metadata: domain.TaskMetadata{ID: "kept"}}, domain.TriggerManual,
			nil, now)
		x.SchemaVersion, x.Status = "2", status
		if status.IsTerminal() {
			x.EndedAt = &now
		}
		if err := e.app.d.Executions.Save(x); err != nil {
			t.Fatal(err)
		}
		want[x.ID] = true
		e.clock.Advance(time.Minute)
	}
	u := &unheldSaves{}
	e = e.restart(t, func(n *env) {
		u.ExecutionRepository = n.records
		n.records = u
	})
	u.mu.Lock()
	saved := u.saved
	u.mu.Unlock()
	if len(saved) != 0 {
		t.Errorf("the start saved %v with the index not held, writing the index once per record", saved)
	}
	data, err := os.ReadFile(filepath.Join(e.paths.Executions, fsstore.IndexFile))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Executions []struct {
			Summary domain.ExecutionSummary `json:"summary"`
		} `json:"executions"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, en := range doc.Executions {
		got[en.Summary.ID] = true
		if en.Summary.SchemaVersion != domain.ExecutionSchemaVersion || !en.Summary.Status.IsTerminal() {
			t.Errorf("the index holds %s at schema %q, %s; want it ended, at %q", en.Summary.ID,
				en.Summary.SchemaVersion, en.Summary.Status, domain.ExecutionSchemaVersion)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the index holds %v, want %v", got, want)
	}
}
