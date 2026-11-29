package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/adapters/eventlog"
	"github.com/harmflow/harmflow-app/daemon/internal/adapters/schema"
	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// TaskView is a task as the API returns it.
type TaskView struct {
	ID                string           `json:"id"`
	Name              string           `json:"name"`
	Description       string           `json:"description,omitempty"`
	Type              string           `json:"type"`
	Enabled           bool             `json:"enabled"`
	Revision          string           `json:"revision"`
	Harness           string           `json:"harness"`
	FallbackHarnesses []string         `json:"fallbackHarnesses"`
	Schedule          string           `json:"schedule,omitempty"`
	Timezone          string           `json:"timezone,omitempty"`
	NextFireAt        *time.Time       `json:"nextFireAt,omitempty"`
	Running           bool             `json:"running"`
	Queued            bool             `json:"queued"`
	DeletePending     bool             `json:"deletePending,omitempty"`
	Repositories      []string         `json:"repositories"`
	LastExecution     *ExecutionRef    `json:"lastExecution,omitempty"`
	Warnings          []domain.Warning `json:"warnings"`
	Invalid           bool             `json:"invalid,omitempty"`

	Document   any               `json:"document,omitempty"`
	Effective  any               `json:"effective,omitempty"`
	YAML       string            `json:"yaml,omitempty"`
	Path       string            `json:"path,omitempty"`
	Validation *ValidationResult `json:"validation,omitempty"`
}

// ExecutionRef is a short reference to an execution, such as a task's last one.
type ExecutionRef struct {
	ID        string                 `json:"id"`
	Status    domain.ExecutionStatus `json:"status"`
	CreatedAt time.Time              `json:"createdAt"`
	EndedAt   *time.Time             `json:"endedAt,omitempty"`
}

// loadTasks reads every task file at start; a file that fails validation is listed as invalid and never fires, and is
// reported as one the watcher finds. It asks no harness (catalogStart): checkTasks completes the validation once the
// daemon has started, for each file still at the revision loadTasks recorded.
func (a *App) loadTasks(ctx context.Context) error {
	files, err := a.d.Tasks.List()
	if err != nil {
		return err
	}
	for _, f := range files {
		e := a.loadTaskFile(ctx, f, catalogStart)
		a.mu.Lock()
		e.loadedRevision = f.Revision
		invalid := e.invalid
		a.mu.Unlock()
		if invalid != nil {
			a.emit(invalidEvent(f, invalid, domain.T("task_file_invalid", "the task file {{file}} fails validation",
				"file", taskFileName(f))))
		}
	}
	return nil
}

// taskFileName is the name of the task's file in the tasks directory, which a task file's error names.
func taskFileName(f ports.TaskFile) string {
	if f.Path == "" {
		return f.ID + ".yaml"
	}
	return filepath.Base(f.Path)
}

// invalidEvent announces a task file that fails validation, at start or from the watcher.
func invalidEvent(f ports.TaskFile, r *ValidationResult, text domain.Text) domain.Event {
	return domain.Event{Type: domain.EventTaskInvalid, TaskID: f.ID, Severity: domain.SeverityWarning,
		Payload: map[string]any{"file": taskFileName(f), "errors": r.Errors, "revision": f.Revision}}.Says(text)
}

// checkTasks validates again, with the checks that ask the harnesses, every task file loadTasks loaded and found valid,
// one after another, until ctx ends. A file created, changed, or written by the daemon since, before the check runs or
// while it does, was validated in full by whatever did it, and is left as it is. A task found invalid is announced as
// the watcher announces one, and keeps its last valid definition; one whose warnings changed is announced as updated,
// so the dashboard reads it again.
func (a *App) checkTasks(ctx context.Context) { a.checkTaskFiles(ctx, false) }

// checkTaskFiles is checkTasks over the files loadTasks loaded, or, with all, over every valid task file whatever wrote
// it: a change of a setting the checks read, such as the AI tools' sandbox, leaves every task's warnings to read again.
func (a *App) checkTaskFiles(ctx context.Context, all bool) {
	loaded := func(e *taskEntry) bool { return e.loadedRevision != "" && e.file.Revision == e.loadedRevision }
	a.mu.Lock()
	var files []ports.TaskFile
	for _, e := range a.tasks {
		if e.invalid == nil && (all || loaded(e)) {
			files = append(files, e.file)
		}
	}
	a.mu.Unlock()
	slices.SortFunc(files, func(x, y ports.TaskFile) int { return strings.Compare(x.ID, y.ID) })
	for _, f := range files {
		r := a.validate(ctx, TaskInput{YAML: string(f.Content)}, catalogLenient)
		if ctx.Err() != nil {
			return
		}
		a.mu.Lock()
		e := a.tasks[f.ID]
		if e == nil || e.file.Revision != f.Revision || (!all && e.loadedRevision != f.Revision) || e.invalid != nil {
			a.mu.Unlock()
			continue
		}
		before := e.warnings
		a.applyValidationLocked(f, r)
		invalid, changed := e.invalid, !reflect.DeepEqual(before, e.warnings)
		a.mu.Unlock()
		switch {
		case invalid != nil:
			a.rescheduleTask(f.ID)
			a.emit(invalidEvent(f, invalid, domain.T("task_file_invalid", "the task file {{file}} fails validation",
				"file", taskFileName(f))))
		case changed:
			a.emit(domain.Event{Type: domain.EventTaskUpdated, TaskID: f.ID, Payload: map[string]any{"revision": f.Revision}}.Says(
				domain.T("task_checked", "the task was checked against its harnesses")))
		}
	}
}

// loadTaskFile validates a task file in mode and makes it the task's current file.
func (a *App) loadTaskFile(ctx context.Context, f ports.TaskFile, mode catalogMode) *taskEntry {
	r := a.validate(ctx, TaskInput{YAML: string(f.Content)}, mode)
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.applyValidationLocked(f, r)
}

// applyValidationLocked makes f, validated as r, the task's current file: its definition when it is valid, its errors
// when it is not, beside the last valid definition. a.mu is held.
func (a *App) applyValidationLocked(f ports.TaskFile, r *ValidationResult) *taskEntry {
	e := a.tasks[f.ID]
	if e == nil {
		e = &taskEntry{}
		a.tasks[f.ID] = e
	}
	if e.file.Revision != f.Revision {
		e.loadedRevision = "" // a change from outside, validated in full by the watcher
	}
	e.file = f
	if r.Valid && r.doc.Metadata.ID != f.ID {
		r.Valid = false
		r.addError("/metadata/id", domain.T("id_file_mismatch", `metadata.id "{{id}}" must match the file name {{file}}.yaml`,
			"id", r.doc.Metadata.ID, "file", f.ID))
	}
	if r.Valid {
		e.doc = *r.doc
		e.invalid = nil
		e.warnings = issuesToWarnings(r.Warnings)
	} else {
		// Each error names its file, beside the line and column it keeps.
		file := taskFileName(f)
		for i := range r.Errors {
			r.Errors[i].Text = domain.T("task_file_error", "{{file}}: {{detail}}", "file", file).Nest("detail", r.Errors[i].Text)
		}
		e.invalid = r
		if e.doc.Metadata.ID == "" {
			// Never valid since it was loaded: keep a skeleton so the dashboard can list it and show the errors.
			e.doc = domain.TaskDocument{Metadata: domain.TaskMetadata{ID: f.ID, Name: f.ID}}
			e.doc.Spec.Enabled = boolPtr(false)
		}
		w := domain.Warning{Code: domain.WarningExternalEditInvalid,
			Text: domain.T("task_file_invalid", "the task file {{file}} fails validation", "file", file)}
		if len(r.Errors) > 0 {
			w.Text, w.Subject = r.Errors[0].Text, r.Errors[0].Path
		}
		e.warnings = []domain.Warning{w}
	}
	return e
}

func boolPtr(b bool) *bool { return &b }

func issuesToWarnings(issues []schemaIssue) []domain.Warning {
	out := []domain.Warning{}
	for _, is := range issues {
		code := is.Code
		switch code {
		case domain.WarningPolicyUnenforced, domain.WarningMissingAgent, domain.WarningMissingSkill,
			domain.WarningInvalidFallback, domain.WarningHarnessNotReady:
		default:
			code = domain.WarningOther
		}
		out = append(out, domain.Warning{Code: code, Text: is.Text, Subject: is.Path})
	}
	return out
}

func (a *App) entry(id string) (*taskEntry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.tasks[id]
	if !ok {
		return nil, newError(CodeNotFound, domain.T("task_not_found", "no task {{task}}", "task", id))
	}
	return e, nil
}

// ListTasks returns every task with its next firing and latest execution.
func (a *App) ListTasks() []TaskView {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]TaskView, 0, len(a.tasks))
	for _, id := range sortedKeys(a.tasks) {
		out = append(out, a.viewLocked(id, false))
	}
	return out
}

// GetTask returns a task's full view, with its document, effective document, YAML, and validation; an unknown task is
// CodeNotFound.
func (a *App) GetTask(id string) (TaskView, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.tasks[id]; !ok {
		return TaskView{}, newError(CodeNotFound, domain.T("task_not_found", "no task {{task}}", "task", id))
	}
	return a.viewLocked(id, true), nil
}

func (a *App) viewLocked(id string, full bool) TaskView {
	e := a.tasks[id]
	doc := e.doc
	eff := doc.Effective()
	v := TaskView{
		ID: id, Name: doc.Metadata.Name, Description: doc.Metadata.Description, Type: doc.Spec.Type,
		Enabled: doc.IsEnabled() && e.invalid == nil, Revision: e.file.Revision, Harness: eff.Spec.Harness.Preferred.Provider,
		FallbackHarnesses: []string{}, Schedule: doc.ScheduleRule(), Repositories: []string{},
		DeletePending: e.deletePending, Warnings: append([]domain.Warning{}, e.warnings...), Invalid: e.invalid != nil,
	}
	if e.invalid != nil && e.doc.Spec.Type == "" {
		v.Enabled = false
	}
	if f := eff.Spec.Harness.Fallback; f != nil { // a script task has no harness
		for _, c := range f.Candidates {
			v.FallbackHarnesses = append(v.FallbackHarnesses, c.Provider)
		}
	}
	if doc.Spec.Schedule != nil {
		v.Timezone = doc.Spec.Schedule.Timezone
		if v.Timezone == "" {
			v.Timezone = a.d.Location.String()
		}
	}
	if s := a.sched[id]; s != nil && v.Enabled && s.NextFireAt != nil {
		t := *s.NextFireAt
		v.NextFireAt = &t
	}
	for _, r := range doc.Repositories() {
		v.Repositories = append(v.Repositories, r.Name)
	}
	_, v.Running = a.running[id]
	// A waiting firing has not ended, so the executions held whole have it; the task's newest is kept as executions are
	// added.
	for _, x := range a.executions {
		if x.TaskID == id && x.Status == domain.StatusQueued {
			v.Queued = true
		}
	}
	if l, ok := a.latest[id]; ok {
		if last, ok := a.summaryLocked(l.id); ok {
			v.LastExecution = &ExecutionRef{ID: last.ID, Status: last.Status, CreatedAt: last.CreatedAt, EndedAt: last.EndedAt}
		}
	}
	if full {
		if e.invalid != nil {
			v.Validation = e.invalid
			v.Document = e.invalid.Document
		} else {
			v.Document = toMap(doc)
		}
		v.Effective = toMap(eff)
		v.YAML = string(e.file.Content)
		v.Path = e.file.Path
	}
	return v
}

// invalidError says what the first problem is; the validation it carries lists them all.
func (a *App) invalidError(r *ValidationResult) *Error {
	text := domain.T("task_invalid", "the task fails validation")
	if len(r.Errors) > 0 {
		text = r.Errors[0].Text
		if r.Errors[0].Path != "" {
			text.Message = r.Errors[0].Path + ": " + text.Message
		}
	}
	return &Error{Code: CodeValidationFailed, Text: text, Validation: r}
}

// CreateTask validates and writes a new task file; the daemon is its only writer.
func (a *App) CreateTask(ctx context.Context, in TaskInput) (TaskView, error) {
	return a.createTask(ctx, in, catalogStrict, false, false)
}

// ImportTask accepts a portable task, warning about agents and skills this machine lacks. An imported
// script task is saved disabled, whatever its file says: it runs a program with the user's rights, and runs only once
// the user has seen it and enabled it.
func (a *App) ImportTask(ctx context.Context, yamlText string, overwrite bool) (TaskView, error) {
	return a.createTask(ctx, TaskInput{YAML: yamlText}, catalogLenient, overwrite, true)
}

func (a *App) createTask(ctx context.Context, in TaskInput, mode catalogMode, overwrite, imported bool) (TaskView, error) {
	r := a.validate(ctx, in, mode)
	if !r.Valid {
		return TaskView{}, a.invalidError(r)
	}
	if imported && r.doc.IsScript() {
		if err := disableImported(r); err != nil {
			return TaskView{}, err
		}
	}
	if mode == catalogStrict {
		if err := dropUndeclared(r); err != nil {
			return TaskView{}, err
		}
	}
	id := r.doc.Metadata.ID
	a.mu.Lock()
	_, exists := a.tasks[id]
	_, running := a.running[id]
	a.mu.Unlock()
	if exists && (!overwrite || running) {
		return TaskView{}, newError(CodeConflict,
			domain.T("task_exists", "a task with the identifier {{task}} already exists", "task", id))
	}
	if _, err := a.d.Tasks.Get(id); err == nil && !overwrite {
		return TaskView{}, newError(CodeConflict,
			domain.T("task_file_exists", "a task file {{task}}.yaml already exists", "task", id))
	}
	f, err := a.d.Tasks.Save(id, r.content, "")
	if err != nil {
		return TaskView{}, err
	}
	a.afterWrite(f, domain.EventTaskCreated, *r.doc, issuesToWarnings(r.Warnings))
	v, _ := a.GetTask(id) // fails only for a task that is not there, and this one was just written
	v.Validation = r
	return v, nil
}

// UpdateTask writes an edit that started from baseRevision; a file changed meanwhile is a conflict, never a silent
// overwrite. The identifier and the type stay as the task was saved. A running execution keeps the definition it
// started with.
func (a *App) UpdateTask(ctx context.Context, id string, in TaskInput) (TaskView, error) {
	e, err := a.entry(id)
	if err != nil {
		return TaskView{}, err
	}
	if in.BaseRevision == "" {
		return TaskView{}, newError(CodeBadRequest,
			domain.T("base_revision_required", "baseRevision is required to update a task"))
	}
	r := a.validate(ctx, in, catalogStrict)
	if !r.Valid {
		return TaskView{}, a.invalidError(r)
	}
	if r.doc.Metadata.ID != id {
		return TaskView{}, a.invalidError(withError(r, "/metadata/id",
			domain.T("id_immutable", "the identifier cannot change; duplicate the task instead")))
	}
	a.mu.Lock()
	savedType, revision := e.doc.Spec.Type, e.file.Revision
	a.mu.Unlock()
	// The type to keep is the last valid definition's, and a file never valid has none. An edit from an older revision
	// is left to Save, whose conflict says to reload: the file may have changed the type itself.
	if savedType != "" && in.BaseRevision == revision && r.doc.Spec.Type != savedType {
		return TaskView{}, a.invalidError(withError(r, "/spec/type",
			domain.T("type_immutable", "the type cannot change; create a new task instead")))
	}
	// A value no cited agent or skill declares any longer, which validation warned about, is not written again.
	if err := dropUndeclared(r); err != nil {
		return TaskView{}, err
	}
	f, err := a.d.Tasks.Save(id, r.content, in.BaseRevision)
	if errors.Is(err, ports.ErrConflict) {
		return TaskView{}, &Error{Code: CodeConflict, CurrentRevision: f.Revision, Text: domain.T("task_changed_on_disk",
			"the task file changed since this edit started; reload it before saving")}
	}
	if err != nil {
		return TaskView{}, err
	}
	a.afterWrite(f, domain.EventTaskUpdated, *r.doc, issuesToWarnings(r.Warnings))
	v, _ := a.GetTask(id) // fails only for a task that is not there, and this one was just written
	v.Validation = r
	return v, nil
}

func withError(r *ValidationResult, path string, text domain.Text) *ValidationResult {
	r.Valid = false
	r.addError(path, text)
	return r
}

// afterWrite makes f, which the daemon just wrote, the task's current file, with its definition and warnings.
func (a *App) afterWrite(f ports.TaskFile, eventType string, doc domain.TaskDocument, warnings []domain.Warning) {
	a.mu.Lock()
	e := a.tasks[f.ID]
	if e == nil {
		e = &taskEntry{}
		a.tasks[f.ID] = e
	}
	e.file = f
	e.doc = doc
	e.invalid = nil
	e.warnings = warnings
	e.selfRevision = f.Revision
	e.loadedRevision = "" // validated in full before it was written, or a valid one with only spec.enabled changed
	enabled := e.doc.IsEnabled()
	a.mu.Unlock()
	a.rescheduleTask(f.ID)
	if !enabled {
		a.dropQueued(f.ID, domain.T("task_was_disabled", "the task was disabled"))
	}
	a.emit(domain.Event{Type: eventType, TaskID: f.ID, Message: doc.Metadata.Name,
		Payload: map[string]any{"revision": f.Revision}})
}

// DeleteTask removes a task; a running one goes once its execution finishes. Its records stay.
func (a *App) DeleteTask(id string) (bool, error) {
	a.mu.Lock()
	e, ok := a.tasks[id]
	if !ok {
		a.mu.Unlock()
		return false, newError(CodeNotFound, domain.T("task_not_found", "no task {{task}}", "task", id))
	}
	if _, running := a.running[id]; running {
		e.deletePending = true
		a.mu.Unlock()
		a.dropQueued(id, domain.T("task_being_deleted", "the task is being deleted"))
		a.emit(domain.Event{Type: domain.EventTaskUpdated, TaskID: id, Payload: map[string]any{"deletePending": true}}.Says(
			domain.T("task_delete_pending", "deletion waits for the running execution")))
		return true, nil
	}
	a.mu.Unlock()
	a.dropQueued(id, domain.T("task_was_deleted", "the task was deleted"))
	return false, a.removeTask(id)
}

func (a *App) removeTask(id string) error {
	if err := a.d.Tasks.Delete(id); err != nil && !errors.Is(err, ports.ErrNotFound) {
		return err
	}
	a.mu.Lock()
	delete(a.tasks, id)
	delete(a.sched, id)
	a.mu.Unlock()
	a.saveSchedule()
	a.emit(domain.Event{Type: domain.EventTaskDeleted, TaskID: id})
	return nil
}

// DuplicateTask copies a task under a new identifier, disabled.
func (a *App) DuplicateTask(ctx context.Context, id string) (TaskView, error) {
	e, err := a.entry(id)
	if err != nil {
		return TaskView{}, err
	}
	a.mu.Lock()
	doc := e.doc
	newID := id + "-copy"
	for n := 2; a.tasks[newID] != nil; n++ {
		newID = fmt.Sprintf("%s-copy-%d", id, n)
	}
	a.mu.Unlock()
	if len(newID) > 64 {
		newID = newID[len(newID)-64:]
		newID = strings.TrimLeft(newID, "-")
	}
	doc.Metadata.ID = newID
	doc.Metadata.Name = doc.Metadata.Name + " (copy)"
	doc.Spec.Enabled = boolPtr(false)
	out, err := marshalYAML(doc)
	if err != nil {
		return TaskView{}, err
	}
	return a.createTask(ctx, TaskInput{YAML: string(out)}, catalogLenient, false, false)
}

// disableImported sets spec.enabled to false in an imported script task's YAML, keeping the rest of the file, and says
// so in the warnings the import returns.
func disableImported(r *ValidationResult) error {
	out, err := setYAMLField(r.content, "spec", "enabled", false)
	if err != nil {
		return err
	}
	r.content, r.YAML = out, string(out)
	_, r.node, _ = schema.ParseYAML(out)
	r.doc.Spec.Enabled = boolPtr(false)
	r.addWarning("/spec/enabled", domain.WarningOther, domain.T("script_imported_disabled",
		"an imported script task is saved disabled; check its program, then enable it"))
	return nil
}

// SetEnabled toggles spec.enabled in place, keeping the file's comments. The file is the task's last valid one with
// that field alone changed, so it is not validated again: the toggle asks no harness for the task's agents and skills,
// and the task keeps the warnings its last save or load gave it. A file changed meanwhile is a conflict. Disabling lets
// a running execution finish and drops a waiting firing.
func (a *App) SetEnabled(_ context.Context, id string, enabled bool) (TaskView, error) {
	e, err := a.entry(id)
	if err != nil {
		return TaskView{}, err
	}
	a.mu.Lock()
	content, rev := e.file.Content, e.file.Revision
	invalid, doc, warnings := e.invalid, e.doc, slices.Clone(e.warnings)
	unchecked := e.loadedRevision != "" && e.loadedRevision == rev // loaded at start, not yet checked by checkTasks
	a.mu.Unlock()
	if invalid != nil {
		return TaskView{}, a.invalidError(invalid)
	}
	out, err := setYAMLField(content, "spec", "enabled", enabled)
	if err != nil {
		return TaskView{}, err
	}
	f, err := a.d.Tasks.Save(id, out, rev)
	if errors.Is(err, ports.ErrConflict) {
		return TaskView{}, &Error{Code: CodeConflict, CurrentRevision: f.Revision, Text: domain.T("task_changed_on_disk",
			"the task file changed since this edit started; reload it before saving")}
	}
	if err != nil {
		return TaskView{}, err
	}
	doc.Spec.Enabled = boolPtr(enabled)
	a.afterWrite(f, domain.EventTaskUpdated, doc, warnings)
	if unchecked {
		// The toggle checked nothing, so a file checkTasks has not checked yet is still its to check.
		a.mu.Lock()
		if e := a.tasks[id]; e != nil && e.file.Revision == f.Revision {
			e.loadedRevision = f.Revision
		}
		a.mu.Unlock()
	}
	return a.GetTask(id)
}

// ExportTask returns the portable YAML: the definition only, with no state, logs, or credentials.
func (a *App) ExportTask(id string) ([]byte, error) {
	e, err := a.entry(id)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	content := e.file.Content
	a.mu.Unlock()
	return portable(content), nil
}

// portable is a task or template file as it is exported: its secrets masked, as the event log masks them, and the rest
// of the file, comments included, as it is.
func portable(content []byte) []byte {
	return []byte(eventlog.Redact(string(content)))
}

// watchLoop detects external edits of task files and of the user's template files.
func (a *App) watchLoop(ctx context.Context) {
	defer a.wg.Done()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.scanTaskFiles(ctx)
			a.scanTemplateFiles()
		}
	}
}

func (a *App) scanTaskFiles(ctx context.Context) {
	files, err := a.d.Tasks.List()
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, f := range files {
		seen[f.ID] = true
		a.mu.Lock()
		e := a.tasks[f.ID]
		changed := e == nil || e.file.Revision != f.Revision
		self := e != nil && e.selfRevision == f.Revision
		a.mu.Unlock()
		if !changed || self {
			continue
		}
		ne := a.loadTaskFile(ctx, f, catalogLenient)
		a.rescheduleTask(f.ID)
		a.mu.Lock()
		invalid := ne.invalid
		enabled := ne.doc.IsEnabled()
		a.mu.Unlock()
		if invalid != nil {
			a.emit(invalidEvent(f, invalid, domain.T("task_changed_externally_invalid",
				"the task file {{file}} was changed outside HarmFlow and fails validation; the last valid definition stays",
				"file", taskFileName(f))))
			continue
		}
		// Disabled in its file, a task drops its waiting firing as one disabled through the API does.
		if !enabled {
			a.dropQueued(f.ID, domain.T("task_was_disabled", "the task was disabled"))
		}
		a.emit(domain.Event{Type: domain.EventTaskChangedExternally, TaskID: f.ID, Payload: map[string]any{"revision": f.Revision}}.Says(
			domain.T("task_changed_externally", "the task file was changed outside HarmFlow")))
	}
	removed := domain.T("task_file_removed", "the task file was removed")
	a.mu.Lock()
	var gone []string
	var drops []droppedFiring
	for id, e := range a.tasks {
		if !seen[id] {
			if _, running := a.running[id]; running {
				// The task goes once its execution finishes; its waiting firing goes now, as DeleteTask's does.
				e.deletePending = true
				drops = append(drops, a.dropQueuedLocked(id, removed)...)
				continue
			}
			gone = append(gone, id)
			drops = append(drops, a.dropQueuedLocked(id, removed)...)
		}
	}
	for _, id := range gone {
		delete(a.tasks, id)
		delete(a.sched, id)
	}
	a.mu.Unlock()
	a.announceDropped(drops)
	for _, id := range gone {
		a.emit(domain.Event{Type: domain.EventTaskDeleted, TaskID: id}.Says(
			domain.T("task_removed_externally", "the task file was removed outside HarmFlow")))
	}
}

// expand resolves ${NAME} references with the path variables of Settings.
func (a *App) expand(p string) (string, error) {
	a.mu.Lock()
	vars := map[string]string{}
	for k, v := range a.settings.PathVariables {
		vars[k] = v
	}
	a.mu.Unlock()
	return domain.ExpandPath(p, a.d.Paths.UserHome, vars, os.Getenv)
}
