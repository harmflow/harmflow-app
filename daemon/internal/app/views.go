package app

import (
	"sort"
	"strings"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// ExecutionSummary is the row of an execution in lists; no progress percentage is invented.
type ExecutionSummary struct {
	ID                string                 `json:"id"`
	TaskID            string                 `json:"taskId"`
	TaskName          string                 `json:"taskName"`
	TaskType          string                 `json:"taskType"`
	Status            domain.ExecutionStatus `json:"status"`
	Trigger           domain.Trigger         `json:"trigger"`
	CreatedAt         time.Time              `json:"createdAt"`
	StartedAt         *time.Time             `json:"startedAt,omitempty"`
	EndedAt           *time.Time             `json:"endedAt,omitempty"`
	Harness           string                 `json:"harness"`
	Model             string                 `json:"model,omitempty"`
	Effort            string                 `json:"effort,omitempty"`
	ConfiguredModel   string                 `json:"configuredModel,omitempty"`
	ConfiguredEffort  string                 `json:"configuredEffort,omitempty"`
	AttemptCount      int                    `json:"attemptCount"`
	CurrentStep       string                 `json:"currentStep,omitempty"`
	CurrentStepKey    string                 `json:"currentStepKey,omitempty"`
	CurrentStepParams map[string]string      `json:"currentStepParams,omitempty"`
	Repository        string                 `json:"repository,omitempty"`
	WorkItem          string                 `json:"workItem,omitempty"`
	PullRequestURL    string                 `json:"pullRequestUrl,omitempty"`
	TestsStatus       string                 `json:"testsStatus,omitempty"`
	Summary           string                 `json:"summary,omitempty"`
	ErrorMessage      string                 `json:"errorMessage,omitempty"`
	ErrorKey          string                 `json:"errorKey,omitempty"`
	ErrorParams       map[string]string      `json:"errorParams,omitempty"`
	WarningCount      int                    `json:"warningCount"`
}

func summarize(x *domain.Execution) ExecutionSummary { return row(x.Summarize()) }

// row is an execution's row in lists, from its summary.
func row(s *domain.ExecutionSummary) ExecutionSummary {
	return ExecutionSummary{
		ID: s.ID, TaskID: s.TaskID, TaskName: s.TaskName, TaskType: s.TaskType, Status: s.Status, Trigger: s.Trigger,
		CreatedAt: s.CreatedAt, StartedAt: s.StartedAt, EndedAt: s.EndedAt, Harness: s.Harness, Model: s.Model,
		Effort: s.Effort, ConfiguredModel: s.ConfiguredModel, ConfiguredEffort: s.ConfiguredEffort,
		AttemptCount: s.AttemptCount, CurrentStep: s.CurrentStep, CurrentStepKey: s.CurrentStepKey,
		CurrentStepParams: s.CurrentStepParams, Repository: s.Repository, WorkItem: s.WorkItem,
		PullRequestURL: s.PullRequestURL, TestsStatus: s.TestsStatus, Summary: trimTo(s.Summary, 300),
		ErrorMessage: trimTo(s.ErrorMessage, 300), ErrorKey: s.ErrorKey, ErrorParams: trimParams(s.ErrorParams, 300),
		WarningCount: s.WarningCount,
	}
}

// trimParams shortens each param as trimTo does the en-US text, for the rows of a list.
func trimParams(p map[string]string, n int) map[string]string {
	if p == nil {
		return nil
	}
	out := make(map[string]string, len(p))
	for k, v := range p {
		out[k] = trimTo(v, n)
	}
	return out
}

// ExecutionFilter selects executions: of one task, in some statuses, active or not, fired by one trigger, holding a
// search text, created in a period, and created before an instant, the paging cursor; a zero field selects all. The
// search text matches, case aside, a part of the task's name or ID, the repository, the work item, the execution's ID,
// or the harness. The period runs from CreatedFrom, inclusive, to CreatedUntil, exclusive. Limit caps the list, 100
// when it is not between 1 and 500.
type ExecutionFilter struct {
	TaskID       string
	Statuses     []string
	Active       *bool
	Trigger      string
	Search       string
	Limit        int
	Before       *time.Time
	CreatedFrom  *time.Time
	CreatedUntil *time.Time
}

// ExecutionPage is one page of the executions a filter selects, newest first, and Total, how many executions the
// filter selects with no cursor and no limit, so that every page of a list gives the same total.
type ExecutionPage struct {
	Rows  []ExecutionSummary
	Total int
}

// ListExecutions lists the executions the filter selects, newest first. A filter of the period and the cursor alone,
// as History's first page is, reads the page and the total from the creation order, so that neither grows with the
// history. Any other filter walks the executions from the newest, to the first one created before the period,
// counting the ones the filter selects and keeping those of the page.
func (a *App) ListExecutions(f ExecutionFilter) ExecutionPage {
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	search := strings.ToLower(strings.TrimSpace(f.Search))
	a.mu.Lock()
	defer a.mu.Unlock()
	if f.TaskID == "" && len(f.Statuses) == 0 && f.Active == nil && f.Trigger == "" && search == "" {
		return a.periodPageLocked(f, limit)
	}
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

// periodPageLocked is ListExecutions for a filter that selects by the period and the cursor alone. It selects every
// execution a.byCreated lists from the period's start to its end, so the total is the length of that span, and the
// page is the newest of the span created before the cursor, each bound found by a binary search.
func (a *App) periodPageLocked(f ExecutionFilter, limit int) ExecutionPage {
	from, until := 0, len(a.byCreated)
	if f.CreatedFrom != nil {
		from = a.createdIndexLocked(*f.CreatedFrom)
	}
	if f.CreatedUntil != nil {
		until = max(from, a.createdIndexLocked(*f.CreatedUntil))
	}
	page := ExecutionPage{Rows: []ExecutionSummary{}, Total: until - from}
	end := until
	if f.Before != nil {
		end = min(end, a.createdIndexLocked(*f.Before))
	}
	for i := end - 1; i >= from && len(page.Rows) < limit; i-- {
		if s, ok := a.summaryLocked(a.byCreated[i].id); ok {
			page.Rows = append(page.Rows, row(s))
		}
	}
	return page
}

// createdIndexLocked is the index in a.byCreated of the first execution created at or after t.
func (a *App) createdIndexLocked(t time.Time) int {
	return sort.Search(len(a.byCreated), func(i int) bool { return !a.byCreated[i].at.Before(t) })
}

// holds reports whether an execution's task name or ID, repository, work item, ID, or harness holds text, which is in
// lower case.
func holds(s *domain.ExecutionSummary, text string) bool {
	for _, v := range []string{s.TaskName, s.TaskID, s.Repository, s.WorkItem, s.ID, s.Harness} {
		if strings.Contains(strings.ToLower(v), text) {
			return true
		}
	}
	return false
}

// ExecutionView is the full record as the API returns it.
type ExecutionView struct {
	ExecutionSummary
	ScheduledFor       *time.Time              `json:"scheduledFor,omitempty"`
	FollowsExecutionID string                  `json:"followsExecutionId,omitempty"`
	RunAgainCount      int                     `json:"runAgainCount,omitempty"`
	CancelRequestedAt  *time.Time              `json:"cancelRequestedAt,omitempty"`
	TimeoutAt          *time.Time              `json:"timeoutAt,omitempty"`
	DefinitionRevision string                  `json:"definitionRevision,omitempty"`
	Build              *domain.Build           `json:"build,omitempty"`
	WorkspacePath      string                  `json:"workspacePath,omitempty"`
	ExecutionDir       string                  `json:"executionDir,omitempty"`
	Attempts           []domain.Attempt        `json:"attempts"`
	WorkItems          []domain.WorkItemResult `json:"workItems"`
	Warnings           []domain.Warning        `json:"warnings"`
	ChangedFiles       []string                `json:"changedFiles"`
	Commands           []domain.CommandRecord  `json:"commands"`
	LastOperation      string                  `json:"lastOperation,omitempty"`
	LogExpired         bool                    `json:"logExpired"`
	HarnessSwitches    int                     `json:"harnessSwitches"`
	Script             *domain.ScriptRun       `json:"script,omitempty"`
}

// GetExecution returns a copy of an execution's full record, read from its file once the execution ended; an unknown
// execution is CodeNotFound.
func (a *App) GetExecution(id string) (ExecutionView, error) {
	c, err := a.record(id)
	if err != nil {
		return ExecutionView{}, err
	}
	return ExecutionView{
		ExecutionSummary: summarize(c), ScheduledFor: c.ScheduledFor, FollowsExecutionID: c.FollowsExecutionID,
		RunAgainCount: c.RunAgainCount, CancelRequestedAt: c.CancelRequestedAt,
		TimeoutAt: c.TimeoutAt, DefinitionRevision: c.DefinitionRevision, Build: c.Build, WorkspacePath: c.WorkspacePath,
		ExecutionDir: c.ExecutionDir, Attempts: c.Attempts, WorkItems: c.WorkItems, Warnings: c.Warnings,
		ChangedFiles: c.ChangedFiles, Commands: c.Commands, LastOperation: c.LastOperation, LogExpired: c.LogExpired,
		HarnessSwitches: c.HarnessSwitches, Script: c.Script,
	}, nil
}

// ExecutionOutput is what the harness printed, attempt by attempt, as captured and redacted.
type ExecutionOutput struct {
	Attempts   []AttemptOutput `json:"attempts"`
	LogExpired bool            `json:"logExpired"`
}

// AttemptOutput is the end of one attempt's capture: Text starts at byte Offset of a capture of Size bytes.
type AttemptOutput struct {
	Attempt int    `json:"attempt"`
	Harness string `json:"harness"`
	Size    int64  `json:"size"`
	Offset  int64  `json:"offset"`
	Text    string `json:"text"`
}

// ExecutionOutput reads the end of each attempt's capture, at most limit bytes of each.
func (a *App) ExecutionOutput(id string, limit int64) (ExecutionOutput, error) {
	var attempts []domain.Attempt
	out := ExecutionOutput{Attempts: []AttemptOutput{}}
	a.mu.Lock()
	if x := a.executions[id]; x != nil {
		attempts = append(attempts, x.Attempts...)
		out.LogExpired = x.LogExpired
		a.mu.Unlock()
	} else {
		a.mu.Unlock()
		x, err := a.record(id)
		if err != nil {
			return ExecutionOutput{}, err
		}
		attempts, out.LogExpired = x.Attempts, x.LogExpired
	}
	for _, at := range attempts {
		c, err := a.d.Events.ReadRaw(id, at.Number, limit)
		if err != nil {
			return ExecutionOutput{}, err
		}
		out.Attempts = append(out.Attempts, AttemptOutput{Attempt: at.Number, Harness: at.Harness, Size: c.Size,
			Offset: c.Offset, Text: c.Text})
	}
	return out, nil
}

// Activity counts executions per hour, oldest hour first: those started in it, those started in it after waiting more
// than 5 seconds, and those that ended in it completed, failed, with no work, or out of quota.
type Activity struct {
	Running    []int `json:"running"`
	Queued     []int `json:"queued"`
	Completed  []int `json:"completed"`
	Failed     []int `json:"failed"`
	NoWork     []int `json:"noWork"`
	OutOfQuota []int `json:"outOfQuota"`
}

// Stats is the execution counters: executions running and queued now, those that completed, failed, found no work, or
// ran out of quota since midnight, and their activity over the last hours. An execution that found no work counts in
// NoWorkToday alone, and one that ran out of quota in OutOfQuotaToday alone, never in FailedToday.
type Stats struct {
	Running         int      `json:"running"`
	Queued          int      `json:"queued"`
	CompletedToday  int      `json:"completedToday"`
	FailedToday     int      `json:"failedToday"`
	NoWorkToday     int      `json:"noWorkToday"`
	OutOfQuotaToday int      `json:"outOfQuotaToday"`
	Activity        Activity `json:"activity"`
}

// Stats counts executions for the counters of the executions screen, with per-hour activity for the last 12 hours.
func (a *App) Stats() Stats {
	now := a.now().In(a.d.Location)
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, a.d.Location)
	const hours = 12
	start := now.Truncate(time.Hour).Add(-(hours - 1) * time.Hour)
	bucket := func(t *time.Time) int {
		if t == nil || t.Before(start) {
			return -1
		}
		i := int(t.Sub(start) / time.Hour)
		if i >= hours {
			return hours - 1
		}
		return i
	}
	s := Stats{Activity: Activity{Running: make([]int, hours), Queued: make([]int, hours), Completed: make([]int, hours),
		Failed: make([]int, hours), NoWork: make([]int, hours), OutOfQuota: make([]int, hours)}}
	count := func(status domain.ExecutionStatus, created time.Time, started, ended *time.Time) {
		if ended != nil && !ended.Before(midnight) {
			switch status {
			case domain.StatusCompleted:
				s.CompletedToday++
			case domain.StatusNoWork:
				s.NoWorkToday++
			case domain.StatusOutOfQuota:
				s.OutOfQuotaToday++
			case domain.StatusFailed, domain.StatusInterrupted:
				s.FailedToday++
			}
		}
		if i := bucket(started); i >= 0 {
			s.Activity.Running[i]++
			if started.Sub(created) > 5*time.Second {
				s.Activity.Queued[i]++
			}
		}
		if i := bucket(ended); i >= 0 {
			switch status {
			case domain.StatusCompleted:
				s.Activity.Completed[i]++
			case domain.StatusNoWork:
				s.Activity.NoWork[i]++
			case domain.StatusOutOfQuota:
				s.Activity.OutOfQuota[i]++
			case domain.StatusFailed, domain.StatusInterrupted:
				s.Activity.Failed[i]++
			}
		}
	}
	// What started or ended since the earlier of midnight and the first hour counted is at or after it in a.byEnd.
	since := midnight
	if start.Before(since) {
		since = start
	}
	a.mu.Lock()
	for _, x := range a.executions {
		switch {
		case x.Status.IsActive():
			s.Running++
		case x.Status == domain.StatusQueued:
			s.Queued++
		}
		count(x.Status, x.CreatedAt, x.StartedAt, x.EndedAt)
	}
	for i := len(a.byEnd) - 1; i >= 0 && !a.byEnd[i].at.Before(since); i-- {
		if x := a.ended[a.byEnd[i].id]; x != nil {
			count(x.Status, x.CreatedAt, x.StartedAt, x.EndedAt)
		}
	}
	a.mu.Unlock()
	return s
}

// System is the last sample of the machine's gauges and of the size of HarmFlow's data directory; with no SystemInfo,
// every gauge is left out.
func (a *App) System() ports.SystemGauges {
	if a.d.System == nil {
		return ports.SystemGauges{}
	}
	return a.d.System.Snapshot(a.d.Paths.Home)
}

// Upcoming is a task's next scheduled firing.
type Upcoming struct {
	TaskID     string    `json:"taskId"`
	TaskName   string    `json:"taskName"`
	Harness    string    `json:"harness,omitempty"`
	NextFireAt time.Time `json:"nextFireAt"`
}

// QueueView is the queue as the API returns it: the firings waiting for their task, oldest first, the next scheduled
// firings, soonest first, and the work items still in play, last updated first.
type QueueView struct {
	Waiting   []ExecutionSummary `json:"waiting"`
	Upcoming  []Upcoming         `json:"upcoming"`
	WorkItems []domain.WorkItem  `json:"workItems"`
}

// Queue is what waits: firings waiting for their task, the next scheduled firings, and the work items the task's
// sessions reported that are still in play. A closed item is left out as soon as it closes (harmflow-app#341): the
// ledger keeps it, and the execution that closed it is in the history.
func (a *App) Queue() QueueView {
	a.mu.Lock()
	defer a.mu.Unlock()
	q := QueueView{Waiting: []ExecutionSummary{}, Upcoming: []Upcoming{}, WorkItems: []domain.WorkItem{}}
	var waiting []*domain.Execution
	for _, x := range a.executions {
		if x.Status == domain.StatusQueued {
			waiting = append(waiting, x)
		}
	}
	sortByCreated(waiting)
	for _, x := range waiting {
		q.Waiting = append(q.Waiting, summarize(x))
	}
	for id, s := range a.sched {
		e := a.tasks[id]
		if e == nil || s.NextFireAt == nil || !e.doc.IsEnabled() || e.invalid != nil {
			continue
		}
		q.Upcoming = append(q.Upcoming, Upcoming{TaskID: id, TaskName: e.doc.Metadata.Name,
			Harness: e.doc.Effective().Spec.Harness.Preferred.Provider, NextFireAt: *s.NextFireAt})
	}
	sort.Slice(q.Upcoming, func(i, j int) bool { return q.Upcoming[i].NextFireAt.Before(q.Upcoming[j].NextFireAt) })
	for _, task := range sortedKeys(a.ledger) {
		for _, key := range sortedKeys(a.ledger[task]) {
			if w := a.ledger[task][key]; !w.Status.Closed() {
				q.WorkItems = append(q.WorkItems, *w)
			}
		}
	}
	sort.SliceStable(q.WorkItems, func(i, j int) bool { return q.WorkItems[i].UpdatedAt.After(q.WorkItems[j].UpdatedAt) })
	return q
}

// Diagnostics lists the directories and the local API's address.
type Diagnostics struct {
	Version      string `json:"version"`
	Address      string `json:"address"`
	HomeDir      string `json:"homeDir"`
	TasksDir     string `json:"tasksDir"`
	StateDir     string `json:"stateDir"`
	LogsDir      string `json:"logsDir"`
	WorkspaceDir string `json:"workspaceDir"`
	RunsDir      string `json:"runsDir"`
	RuntimeFile  string `json:"runtimeFile"`
	TokenStore   string `json:"tokenStore"`
	BuiltinsDir  string `json:"builtinsDir"`
}

// Diagnostics returns the version, the installation's directories, the API's address, and the kind of the token's
// store.
func (a *App) Diagnostics(address, tokenStore string) Diagnostics {
	p := a.d.Paths
	return Diagnostics{Version: a.d.Version, Address: address, HomeDir: p.Home, TasksDir: p.Tasks, StateDir: p.State,
		LogsDir: p.Logs, WorkspaceDir: p.Workspace, RunsDir: p.Runs, RuntimeFile: p.RuntimeFile, TokenStore: tokenStore,
		BuiltinsDir: p.Builtins}
}

// ParseStatuses splits a comma-separated status filter.
func ParseStatuses(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
