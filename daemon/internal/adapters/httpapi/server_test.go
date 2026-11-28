package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/adapters/eventlog"
	"github.com/harmflow/harmflow-app/daemon/internal/adapters/fsstore"
	"github.com/harmflow/harmflow-app/daemon/internal/adapters/schema"
	"github.com/harmflow/harmflow-app/daemon/internal/app"
	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// busyTask is a script task whose program runs until the execution is stopped; it needs no harness.
const busyTask = `apiVersion: harmflow/v1alpha1
kind: Task
metadata:
  id: busy
  name: Busy
spec:
  type: script
  script:
    command: [/bin/sleep, "600"]
  execution:
    cancelGraceSeconds: 1
`

// startedApp starts the daemon's use cases over a new installation, with no harness, and stops them when the test ends.
func startedApp(t *testing.T) *app.App {
	t.Helper()
	return startedAppWith(t, nil, nil)
}

// startedAppWith is startedApp with system as the reader of the machine's gauges and github as the reader of GitHub's
// rate limits; nil reads none.
func startedAppWith(t *testing.T, system ports.SystemInfo, github ports.GitHubRateLimitReader) *app.App {
	t.Helper()
	return startedAppOn(t, func(d *app.Deps) { d.System, d.GitHub = system, github })
}

// startedAppOn is startedApp with configure run on its Deps before the App is made.
func startedAppOn(t *testing.T, configure func(*app.Deps)) *app.App {
	t.Helper()
	paths := app.NewPaths(t.TempDir(), t.TempDir(), t.TempDir())
	tasks, err := fsstore.NewTasks(paths.Tasks)
	if err != nil {
		t.Fatal(err)
	}
	templates, err := fsstore.NewTasks(paths.Templates)
	if err != nil {
		t.Fatal(err)
	}
	state, err := fsstore.NewState(paths.State)
	if err != nil {
		t.Fatal(err)
	}
	execs, err := fsstore.NewExecutions(paths.Executions)
	if err != nil {
		t.Fatal(err)
	}
	events, err := eventlog.New(paths.Logs, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	v, err := schema.New()
	if err != nil {
		t.Fatal(err)
	}
	deps := app.Deps{Paths: paths, Version: "test", Location: time.UTC, Tasks: tasks, Templates: templates,
		State: state, Executions: execs, Events: events, Validator: v, TickInterval: time.Hour,
		Logger: log.New(io.Discard, "", 0)}
	configure(&deps)
	a, err := app.New(deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Stop(domain.Text{Message: "test done"}) })
	return a
}

// harmflow-app#628: with an execution active, POST /api/v1/daemon/stop without force answers 409 with the
// executions_running error and its count, through the handler the daemon serves, and the daemon goes on.
func TestUnforcedStopRequestIsRefusedWhileAnExecutionIsActive(t *testing.T) {
	a := startedApp(t)
	if _, err := a.CreateTask(t.Context(), app.TaskInput{YAML: busyTask}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	res, err := a.RunTask("busy")
	if err != nil {
		t.Fatalf("RunTask(%q): %v", "busy", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		x, err := a.GetExecution(res.ExecutionID)
		if err == nil && x.Status == domain.StatusRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("execution %s is %s after 30 s, want %s", res.ExecutionID, x.Status, domain.StatusRunning)
		}
		time.Sleep(20 * time.Millisecond)
	}

	s := &Server{App: a}
	s.SetToken(validToken)
	r := httptest.NewRequest("POST", "/api/v1/daemon/stop", strings.NewReader(`{"force":false}`))
	r.Host = "127.0.0.1:7000"
	r.Header.Set("Authorization", "Bearer "+validToken)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)

	if w.Code != 409 {
		t.Errorf("POST /api/v1/daemon/stop: status %d, want 409", w.Code)
	}
	var body struct {
		Error struct {
			Code   string            `json:"code"`
			Key    string            `json:"messageKey"`
			Params map[string]string `json:"params"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("POST /api/v1/daemon/stop: body %q: %v", w.Body.String(), err)
	}
	if body.Error.Code != app.CodeExecutionsRunning || body.Error.Key != "executions_running" ||
		body.Error.Params["count"] != "1" {
		t.Errorf("POST /api/v1/daemon/stop: error %+v, want code %q, key %q, count 1", body.Error,
			app.CodeExecutionsRunning, "executions_running")
	}
	select {
	case <-a.ShutdownRequested:
		t.Error("ShutdownRequested is closed after a refused stop, want it open")
	default:
	}
	if !a.AcceptingFirings() {
		t.Error("AcceptingFirings() = false after a refused stop, want true")
	}
	if x, _ := a.GetExecution(res.ExecutionID); x.Status != domain.StatusRunning {
		t.Errorf("execution %s is %s after a refused stop, want %s", res.ExecutionID, x.Status, domain.StatusRunning)
	}
}

// harmflow-app#995: with an execution running, POST /api/v1/daemon/stop with force answers 202 at once: the handler
// asks for the stop and waits for neither the stop nor the execution, which main stops once ShutdownRequested closes.
func TestForcedStopRequestIsAnsweredAtOnce(t *testing.T) {
	a := startedApp(t)
	id := runningBusy(t, a)
	s := &Server{App: a}
	s.SetToken(validToken)

	asked := time.Now()
	if status, key := postStop(t, s, `{"force":true}`); status != 202 {
		t.Fatalf("POST /api/v1/daemon/stop with force: status %d (%s), want 202", status, key)
	}
	if took := time.Since(asked); took > 2*time.Second {
		t.Errorf("POST /api/v1/daemon/stop with force took %s, want it answered at once", took)
	}
	if !closedWithin(a.ShutdownRequested, 100*time.Millisecond) {
		t.Error("ShutdownRequested is open once the forced stop was answered, want it closed")
	}
	if x, _ := a.GetExecution(id); x.Status != domain.StatusRunning {
		t.Errorf("execution %s is %s once the forced stop was answered, want %s until main stops the daemon", id, x.Status,
			domain.StatusRunning)
	}
}

// GET /api/v1/executions reads the period from createdFrom, inclusive, and createdUntil, exclusive, RFC 3339 instants
// apart from the before cursor; a malformed one bounds nothing.
func TestListExecutionsReadsThePeriod(t *testing.T) {
	a := startedApp(t)
	if _, err := a.CreateTask(t.Context(), app.TaskInput{YAML: busyTask}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	res, err := a.RunTask("busy")
	if err != nil {
		t.Fatalf("RunTask(%q): %v", "busy", err)
	}
	x, err := a.GetExecution(res.ExecutionID)
	if err != nil {
		t.Fatalf("GetExecution(%q): %v", res.ExecutionID, err)
	}
	// at is the instant d after the execution's creation, as the query writes it.
	at := func(d time.Duration) string { return x.CreatedAt.Add(d).UTC().Format(time.RFC3339Nano) }
	s := &Server{App: a}
	s.SetToken(validToken)
	for _, c := range []struct {
		name  string
		query url.Values
		want  []string
	}{
		{"a period from its creation", url.Values{"createdFrom": {at(0)}}, []string{x.ID}},
		{"a period from after it", url.Values{"createdFrom": {at(time.Nanosecond)}}, nil},
		{"a period until after it", url.Values{"createdUntil": {at(time.Hour)}}, []string{x.ID}},
		{"a period until its creation", url.Values{"createdUntil": {at(0)}}, nil},
		{"a period around it", url.Values{"createdFrom": {at(-time.Hour)}, "createdUntil": {at(time.Hour)}},
			[]string{x.ID}},
		{"a period around it, the cursor at its creation", url.Values{"createdFrom": {at(-time.Hour)},
			"createdUntil": {at(time.Hour)}, "before": {at(0)}}, nil},
		{"a malformed bound", url.Values{"createdFrom": {"tomorrow"}}, []string{x.ID}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := "/api/v1/executions?" + c.query.Encode()
			r := httptest.NewRequest("GET", path, nil)
			r.Host = "127.0.0.1:7000"
			r.Header.Set("Authorization", "Bearer "+validToken)
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatalf("GET %s: status %d, want 200", path, w.Code)
			}
			var rows []app.ExecutionSummary
			if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
				t.Fatalf("GET %s: body %q: %v", path, w.Body.String(), err)
			}
			var got []string
			for _, row := range rows {
				got = append(got, row.ID)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("GET %s = %v, want %v", path, got, c.want)
			}
		})
	}
}

// GET /api/v1/executions filters by the trigger and the search text of its query, and reports in X-Total-Count how
// many executions its filters match, past the page, while the body stays the page's bare array.
func TestListExecutionsReportsTheFilteredTotal(t *testing.T) {
	a := startedApp(t)
	if _, err := a.CreateTask(t.Context(), app.TaskInput{YAML: busyTask}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	res, err := a.RunTask("busy")
	if err != nil {
		t.Fatalf("RunTask(%q): %v", "busy", err)
	}
	s := &Server{App: a}
	s.SetToken(validToken)
	for _, c := range []struct {
		name  string
		query url.Values
		want  []string
		total string
	}{
		{"no filter", url.Values{}, []string{res.ExecutionID}, "1"},
		{"the trigger that fired it", url.Values{"trigger": {"manual"}}, []string{res.ExecutionID}, "1"},
		{"another trigger", url.Values{"trigger": {"schedule"}}, nil, "0"},
		{"its task's name, case aside", url.Values{"search": {"BUSY"}}, []string{res.ExecutionID}, "1"},
		{"a text it does not hold", url.Values{"search": {"standup"}}, nil, "0"},
		{"both, matching", url.Values{"trigger": {"manual"}, "search": {"busy"}}, []string{res.ExecutionID}, "1"},
		{"a page past it", url.Values{"limit": {"1"}, "before": {"2000-01-01T00:00:00Z"}}, nil, "1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := "/api/v1/executions?" + c.query.Encode()
			r := httptest.NewRequest("GET", path, nil)
			r.Host = "127.0.0.1:7000"
			r.Header.Set("Authorization", "Bearer "+validToken)
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatalf("GET %s: status %d, want 200", path, w.Code)
			}
			if got := w.Header().Get("X-Total-Count"); got != c.total {
				t.Errorf("GET %s: X-Total-Count %q, want %q", path, got, c.total)
			}
			var rows []app.ExecutionSummary
			if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
				t.Fatalf("GET %s: body %q is not an array: %v", path, w.Body.String(), err)
			}
			var got []string
			for _, row := range rows {
				got = append(got, row.ID)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("GET %s = %v, want %v", path, got, c.want)
			}
		})
	}
}

// fakeSystem is a SystemInfo that answers gauges, and sends each directory it is asked about to dirs while it has room.
type fakeSystem struct {
	gauges ports.SystemGauges
	dirs   chan string
}

func (f *fakeSystem) Snapshot(dir string) ports.SystemGauges {
	select {
	case f.dirs <- dir:
	default:
	}
	return f.gauges
}

// get serves GET path through the handler the daemon serves and decodes its 200 answer into keys.
func get(t *testing.T, s *Server, path string) map[string]any {
	t.Helper()
	r := httptest.NewRequest("GET", path, nil)
	r.Host = "127.0.0.1:7000"
	r.Header.Set("Authorization", "Bearer "+validToken)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("GET %s: status %d, want 200", path, w.Code)
	}
	var keys map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &keys); err != nil {
		t.Fatalf("GET %s: body %q: %v", path, w.Body.String(), err)
	}
	return keys
}

// POST /api/v1/tasks/{taskId}/template saves the task as a template of the user's and answers 201 with it, which GET
// /api/v1/templates then lists; the same identifier again answers 409 with template_exists, and nothing more is
// written.
func TestSaveAsTemplateRoute(t *testing.T) {
	a := startedApp(t)
	if _, err := a.CreateTask(t.Context(), app.TaskInput{YAML: busyTask}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	s := &Server{App: a}
	s.SetToken(validToken)
	post := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/v1/tasks/busy/template",
			strings.NewReader(`{"id":"sleeper","name":"Sleeper","description":"Sleeps."}`))
		r.Host = "127.0.0.1:7000"
		r.Header.Set("Authorization", "Bearer "+validToken)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	w := post()
	var created app.Template
	if err := json.Unmarshal(w.Body.Bytes(), &created); w.Code != 201 || err != nil || created.ID != "sleeper" ||
		created.Source != app.TemplateUser || created.Type != domain.TypeScriptTask {
		t.Fatalf("POST /api/v1/tasks/busy/template: status %d, body %s, want 201 with the template", w.Code, w.Body)
	}
	if w := post(); w.Code != 409 || !strings.Contains(w.Body.String(), `"template_exists"`) {
		t.Errorf("POST /api/v1/tasks/busy/template again: status %d, body %s, want 409 template_exists", w.Code, w.Body)
	}
	var ids []string
	for _, tp := range a.Templates(t.Context()) {
		ids = append(ids, tp.ID)
	}
	if !slices.Equal(ids, []string{"sleeper"}) {
		t.Errorf("Templates() = %v, want [sleeper]", ids)
	}
}

// The routes of a template of the user's, through the handler the daemon serves: POST /api/v1/templates creates an
// empty one of a type (201), GET reads it with its document, text, and revision, POST .../validate checks an edit and
// writes nothing, PUT writes an edit from its revision (200; 400 with none), POST .../duplicate copies it (201), and
// DELETE removes it (204), after which GET answers 404.
func TestUserTemplateRoutes(t *testing.T) {
	a := startedApp(t)
	s := &Server{App: a}
	s.SetToken(validToken)
	serve := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		r := httptest.NewRequest(method, path, reader)
		r.Host = "127.0.0.1:7000"
		r.Header.Set("Authorization", "Bearer "+validToken)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		var keys map[string]any
		if w.Body.Len() > 0 {
			if err := json.Unmarshal(w.Body.Bytes(), &keys); err != nil {
				t.Fatalf("%s %s: body %q: %v", method, path, w.Body, err)
			}
		}
		return w.Code, keys
	}

	code, created := serve("POST", "/api/v1/templates", `{"id":"triage","name":"Triage","description":"Sorts.","type":"general"}`)
	if code != 201 || created["id"] != "triage" || created["type"] != "general" || created["revision"] == "" {
		t.Fatalf("POST /api/v1/templates = %d %v, want 201 with the template", code, created)
	}
	code, got := serve("GET", "/api/v1/templates/triage", "")
	if code != 200 || got["revision"] != created["revision"] || !strings.Contains(got["yaml"].(string), "type: general") ||
		got["document"] == nil {
		t.Fatalf("GET /api/v1/templates/triage = %d %v, want its document, text, and revision", code, got)
	}
	edited := strings.Replace(got["yaml"].(string), "type: general", "type: general\n  prompt: Sort the issues.", 1)
	input := func(revision any) string {
		data, _ := json.Marshal(map[string]any{"yaml": edited, "baseRevision": revision})
		return string(data)
	}
	if code, r := serve("POST", "/api/v1/templates/triage/validate", input(nil)); code != 200 || r["valid"] != true || r["document"] == nil {
		t.Errorf("POST /api/v1/templates/triage/validate = %d %v, want 200, valid, with its document", code, r)
	}
	if code, r := serve("PUT", "/api/v1/templates/triage", input(nil)); code != 400 ||
		r["error"].(map[string]any)["messageKey"] != "template_base_revision_required" {
		t.Errorf("PUT /api/v1/templates/triage with no revision = %d %v, want 400", code, r)
	}
	code, updated := serve("PUT", "/api/v1/templates/triage", input(got["revision"]))
	if code != 200 || updated["yaml"] != edited || updated["revision"] == got["revision"] {
		t.Errorf("PUT /api/v1/templates/triage = %d %v, want 200 with the edit at a new revision", code, updated)
	}
	if code, cp := serve("POST", "/api/v1/templates/triage/duplicate", ""); code != 201 || cp["id"] != "triage-copy" {
		t.Errorf("POST /api/v1/templates/triage/duplicate = %d %v, want 201 with triage-copy", code, cp)
	}
	if code, _ := serve("DELETE", "/api/v1/templates/triage", ""); code != 204 {
		t.Errorf("DELETE /api/v1/templates/triage = %d, want 204", code)
	}
	if code, _ := serve("GET", "/api/v1/templates/triage", ""); code != 404 {
		t.Errorf("GET /api/v1/templates/triage after DELETE = %d, want 404", code)
	}
}

// A template of the user's moves between machines through the handler the daemon serves: GET .../export answers its
// YAML as a file named after it (200); POST /api/v1/templates/import with dryRun checks it and writes nothing (200),
// and without saves it (201); the same identifier again answers 409 with template_exists unless overwrite is set, an
// hf- identifier answers 422 with template_id_reserved, and an identifier no template has answers 404 on export.
func TestTemplateImportExportRoutes(t *testing.T) {
	a := startedApp(t)
	s := &Server{App: a}
	s.SetToken(validToken)
	serve := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		r := httptest.NewRequest(method, path, reader)
		r.Host = "127.0.0.1:7000"
		r.Header.Set("Authorization", "Bearer "+validToken)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	keys := func(w *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("body %q: %v", w.Body, err)
		}
		return out
	}
	importing := func(yaml string, overwrite, dryRun bool) string {
		data, _ := json.Marshal(map[string]any{"yaml": yaml, "overwrite": overwrite, "dryRun": dryRun})
		return string(data)
	}

	if w := serve("POST", "/api/v1/templates", `{"id":"triage","name":"Triage","description":"Sorts.","type":"general"}`); w.Code != 201 {
		t.Fatalf("POST /api/v1/templates = %d %s, want 201", w.Code, w.Body)
	}
	w := serve("GET", "/api/v1/templates/triage/export", "")
	exported := w.Body.String()
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/yaml" ||
		w.Header().Get("Content-Disposition") != `attachment; filename="triage.yaml"` || !strings.Contains(exported, "id: triage") {
		t.Fatalf("GET /api/v1/templates/triage/export = %d %v %q, want its YAML as triage.yaml", w.Code, w.Header(), exported)
	}
	if w := serve("GET", "/api/v1/templates/none/export", ""); w.Code != 404 {
		t.Errorf("GET /api/v1/templates/none/export = %d, want 404", w.Code)
	}
	if w := serve("POST", "/api/v1/templates/import", importing(exported, false, false)); w.Code != 409 ||
		keys(w)["error"].(map[string]any)["messageKey"] != "template_exists" {
		t.Errorf("POST /api/v1/templates/import of triage again = %d %s, want 409 template_exists", w.Code, w.Body)
	}
	renamed := strings.Replace(exported, "id: triage", "id: sorting", 1)
	if w := serve("POST", "/api/v1/templates/import", importing(renamed, false, true)); w.Code != 200 ||
		keys(w)["id"] != "sorting" || keys(w)["document"] == nil {
		t.Errorf("POST /api/v1/templates/import as a dry run = %d %s, want 200 with its document", w.Code, w.Body)
	}
	if w := serve("GET", "/api/v1/templates/sorting", ""); w.Code != 404 {
		t.Errorf("GET /api/v1/templates/sorting after the dry run = %d, want 404", w.Code)
	}
	if w := serve("POST", "/api/v1/templates/import", importing(renamed, false, false)); w.Code != 201 || keys(w)["revision"] == "" {
		t.Errorf("POST /api/v1/templates/import of sorting = %d %s, want 201 with the template", w.Code, w.Body)
	}
	if w := serve("POST", "/api/v1/templates/import", importing(exported, true, false)); w.Code != 201 {
		t.Errorf("POST /api/v1/templates/import of triage, replacing = %d %s, want 201", w.Code, w.Body)
	}
	reserved := strings.Replace(exported, "id: triage", "id: hf-triage", 1)
	if w := serve("POST", "/api/v1/templates/import", importing(reserved, true, false)); w.Code != 422 ||
		keys(w)["error"].(map[string]any)["messageKey"] != "template_id_reserved" {
		t.Errorf("POST /api/v1/templates/import of hf-triage = %d %s, want 422 template_id_reserved", w.Code, w.Body)
	}
}

// GET /api/v1/system answers the machine's gauges, each under its key, a gauge not read yet left out and one read as
// 0 kept; GET /api/v1/stats answers the execution counters alone.
func TestSystemGaugesHaveTheirOwnRoute(t *testing.T) {
	system := &fakeSystem{
		gauges: ports.SystemGauges{CPUPercent: new(12.5), MemoryUsedBytes: new(int64(0)), MemoryTotalBytes: new(int64(16e9)),
			DiskUsedBytes: new(int64(48e9)), DiskTotalBytes: new(int64(500e9))},
		dirs: make(chan string, 1),
	}
	a := startedAppWith(t, system, nil)
	s := &Server{App: a}
	s.SetToken(validToken)

	got := get(t, s, "/api/v1/system")
	want := map[string]any{"cpuPercent": 12.5, "memoryUsedBytes": 0.0, "memoryTotalBytes": 16e9, "diskUsedBytes": 48e9,
		"diskTotalBytes": 500e9}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("GET /api/v1/system = %v, want %v", got, want)
	}
	select {
	case dir := <-system.dirs:
		if home := a.Paths().Home; dir != home {
			t.Errorf("GET /api/v1/system read the disk of %q, want HarmFlow's directory %q", dir, home)
		}
	default:
		t.Error("GET /api/v1/system read no gauges, want the SystemInfo's snapshot")
	}

	stats := get(t, s, "/api/v1/stats")
	if _, ok := stats["system"]; ok {
		t.Errorf("GET /api/v1/stats = %v, want no system field", stats)
	}
	for _, k := range []string{"running", "queued", "completedToday", "failedToday", "noWorkToday", "activity"} {
		if _, ok := stats[k]; !ok {
			t.Errorf("GET /api/v1/stats = %v, want %s", stats, k)
		}
	}
	activity, _ := stats["activity"].(map[string]any)
	for _, k := range []string{"running", "queued", "completed", "failed", "noWork"} {
		if _, ok := activity[k]; !ok {
			t.Errorf("GET /api/v1/stats activity = %v, want %s", activity, k)
		}
	}
	select {
	case <-system.dirs:
		t.Error("GET /api/v1/stats read the gauges, want only the execution counters")
	default:
	}
}

// GET /api/v1/spend answers the month's spend per day, from the first of the month to today, with its total in both
// units.
func TestSpendRouteAnswersTheMonthPerDay(t *testing.T) {
	s := &Server{App: startedApp(t)}
	s.SetToken(validToken)
	got := get(t, s, "/api/v1/spend")
	for _, k := range []string{"month", "daysInMonth", "days", "total"} {
		if _, ok := got[k]; !ok {
			t.Errorf("GET /api/v1/spend = %v, want %s", got, k)
		}
	}
	days, _ := got["days"].([]any)
	if len(days) == 0 {
		t.Fatalf("GET /api/v1/spend days = %v, want today at least", got["days"])
	}
	day, _ := days[0].(map[string]any)
	for _, k := range []string{"date", "costUsd", "tokens", "attempts", "undercount", "harnesses"} {
		if _, ok := day[k]; !ok {
			t.Errorf("GET /api/v1/spend days[0] = %v, want %s", day, k)
		}
	}
	// A day no attempt ended on lists no harness, as an empty list rather than null.
	if harnesses, ok := day["harnesses"].([]any); !ok || len(harnesses) != 0 {
		t.Errorf("GET /api/v1/spend days[0].harnesses = %v, want [] with no execution", day["harnesses"])
	}
	if total, _ := got["total"].(map[string]any); total["costUsd"] != 0.0 || total["tokens"] != 0.0 {
		t.Errorf("GET /api/v1/spend total = %v, want zero in both units with no execution", got["total"])
	}
}

// fakeSystemJobs stands in for the reader of the system's scheduler: one job the user's, one the operating system's.
type fakeSystemJobs struct{}

func (fakeSystemJobs) ReadJobs(context.Context) ports.SystemJobReading {
	return ports.SystemJobReading{SourcesPresent: true, Jobs: []ports.SystemJob{
		{Label: "com.example.mine", Path: "/u/com.example.mine.plist", Scope: ports.SystemJobScopeUser,
			IntervalSeconds: 60},
		{Label: "com.apple.shipped", Path: "/System/Library/LaunchDaemons/com.apple.shipped.plist",
			Scope: ports.SystemJobScopeSystem, Protected: true, Calendars: []ports.CalendarInterval{{Hour: new(3)}}},
	}, Unreadable: []ports.UnreadableJob{{Path: "/Library/LaunchDaemons", Kind: ports.UnreadableLocation,
		Reason: ports.UnreadableNotPermitted}}}
}

// GET /api/v1/system-schedules answers a reading of the system schedules, the operating system's own hidden and
// counted unless includeHidden=true. It is read-only: every other method on it is refused.
func TestSystemSchedulesRouteIsReadOnly(t *testing.T) {
	s := &Server{App: startedAppOn(t, func(d *app.Deps) { d.SystemJobs = fakeSystemJobs{} })}
	s.SetToken(validToken)

	got := get(t, s, "/api/v1/system-schedules")
	for _, k := range []string{"readAt", "sourcesPresent", "entries", "hiddenCount", "unreadable"} {
		if _, ok := got[k]; !ok {
			t.Errorf("GET /api/v1/system-schedules = %v, want %s", got, k)
		}
	}
	entries, _ := got["entries"].([]any)
	if len(entries) != 1 || got["hiddenCount"] != 1.0 || got["sourcesPresent"] != true {
		t.Errorf("GET /api/v1/system-schedules = %v, want the user's entry, one hidden, sources present", got)
	}
	entry, _ := entries[0].(map[string]any)
	for _, k := range []string{"label", "source", "scope", "path", "program", "arguments", "environmentNames", "triggers",
		"enabled"} {
		if _, ok := entry[k]; !ok {
			t.Errorf("GET /api/v1/system-schedules entries[0] = %v, want %s", entry, k)
		}
	}
	if _, ok := entry["nextRunAt"]; ok {
		t.Errorf("GET /api/v1/system-schedules entries[0] = %v, want no nextRunAt for a StartInterval", entry)
	}
	if all := get(t, s, "/api/v1/system-schedules?includeHidden=true"); all["hiddenCount"] != 0.0 ||
		len(all["entries"].([]any)) != 2 {
		t.Errorf("GET /api/v1/system-schedules?includeHidden=true = %v, want both entries and none hidden", all)
	}

	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		r := httptest.NewRequest(method, "/api/v1/system-schedules", strings.NewReader("{}"))
		r.Host = "127.0.0.1:7000"
		r.Header.Set("Authorization", "Bearer "+validToken)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /api/v1/system-schedules = %d, want 405", method, w.Code)
		}
	}
}

// With no SystemInfo, GET /api/v1/system answers an empty object: every gauge left out.
func TestSystemRouteWithoutAReaderLeavesOutEveryGauge(t *testing.T) {
	s := &Server{App: startedApp(t)}
	s.SetToken(validToken)
	if got := get(t, s, "/api/v1/system"); len(got) != 0 {
		t.Errorf("GET /api/v1/system with no SystemInfo = %v, want {}", got)
	}
}

// harmflow-app#486: the typeface round-trips through the settings routes: GET /api/v1/settings reads harmflow before
// anything is saved, PATCH saves system and answers it, GET then reads it, and a value outside the two is refused with
// settings_typeface_invalid, nothing saved.
func TestTypefaceRoundTripsThroughTheSettingsRoutes(t *testing.T) {
	s := &Server{App: startedApp(t)}
	s.SetToken(validToken)
	if got := get(t, s, "/api/v1/settings")["typeface"]; got != "harmflow" {
		t.Errorf("GET /api/v1/settings typeface = %v before anything is saved, want harmflow", got)
	}
	patch := func(body string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest("PATCH", "/api/v1/settings", strings.NewReader(body))
		r.Host = "127.0.0.1:7000"
		r.Header.Set("Authorization", "Bearer "+validToken)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		var answer map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
			t.Fatalf("PATCH /api/v1/settings %s: body %q: %v", body, w.Body.String(), err)
		}
		return w.Code, answer
	}
	if status, answer := patch(`{"typeface":"system"}`); status != 200 || answer["typeface"] != "system" {
		t.Errorf("PATCH /api/v1/settings typeface system = %d, typeface %v, want 200, system", status, answer["typeface"])
	}
	if got := get(t, s, "/api/v1/settings")["typeface"]; got != "system" {
		t.Errorf("GET /api/v1/settings typeface = %v after saving system, want system", got)
	}
	status, answer := patch(`{"typeface":"serif"}`)
	refusal, _ := answer["error"].(map[string]any)
	if status != 422 || refusal["messageKey"] != "settings_typeface_invalid" {
		t.Errorf("PATCH /api/v1/settings typeface serif = %d, error %v, want 422, settings_typeface_invalid", status,
			answer["error"])
	}
	if got := get(t, s, "/api/v1/settings")["typeface"]; got != "system" {
		t.Errorf("GET /api/v1/settings typeface = %v after a refused value, want system", got)
	}
}

// fakeGitHub is a GitHubRateLimitReader that answers limits, and counts its reads.
type fakeGitHub struct {
	limits ports.GitHubRateLimit
	reads  atomic.Int64
}

func (f *fakeGitHub) RateLimit(context.Context) ports.GitHubRateLimit {
	f.reads.Add(1)
	return f.limits
}

// GET /api/v1/github/rate-limit answers GitHub's count of the gh login's hourly limits, REST and GraphQL, each with its
// limit, its use, and its reset, from a route of its own: GET /api/v1/system neither reads nor carries it.
func TestGitHubRateLimitHasItsOwnRoute(t *testing.T) {
	github := &fakeGitHub{limits: ports.GitHubRateLimit{
		REST:    &ports.RateLimitBucket{Limit: 2000, Used: 500, ResetAt: time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)},
		GraphQL: &ports.RateLimitBucket{Limit: 5000, Used: 1000, ResetAt: time.Date(2026, 11, 14, 10, 30, 0, 0, time.UTC)},
	}}
	s := &Server{App: startedAppWith(t, &fakeSystem{dirs: make(chan string, 1)}, github)}
	s.SetToken(validToken)

	got := get(t, s, "/api/v1/github/rate-limit")
	want := map[string]any{
		"rest":    map[string]any{"limit": 2000.0, "used": 500.0, "resetAt": "2026-11-14T10:00:00Z"},
		"graphql": map[string]any{"limit": 5000.0, "used": 1000.0, "resetAt": "2026-11-14T10:30:00Z"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("GET /api/v1/github/rate-limit = %v, want %v", got, want)
	}
	if n := github.reads.Load(); n != 1 {
		t.Errorf("GET /api/v1/github/rate-limit read the limits %d times, want once", n)
	}

	system := get(t, s, "/api/v1/system")
	for _, k := range []string{"rest", "graphql", "github"} {
		if _, ok := system[k]; ok {
			t.Errorf("GET /api/v1/system = %v, want no %s field", system, k)
		}
	}
	if n := github.reads.Load(); n != 1 {
		t.Errorf("GET /api/v1/system read GitHub's limits, %d reads in all; want only the rate-limit route's", n)
	}
}

// With no reader, or one that could read neither bucket, GET /api/v1/github/rate-limit answers an empty object: both
// buckets left out, which the interface shows as —.
func TestGitHubRateLimitRouteLeavesOutWhatItCannotRead(t *testing.T) {
	for _, c := range []struct {
		name   string
		github ports.GitHubRateLimitReader
	}{{"no reader", nil}, {"nothing read", &fakeGitHub{}}} {
		t.Run(c.name, func(t *testing.T) {
			s := &Server{App: startedAppWith(t, nil, c.github)}
			s.SetToken(validToken)
			if got := get(t, s, "/api/v1/github/rate-limit"); len(got) != 0 {
				t.Errorf("GET /api/v1/github/rate-limit = %v, want {}", got)
			}
		})
	}
}

// A route added through Routes is served by the handler Prepare builds, behind the same checks as the API's own: a
// request without the token is refused, and one with it reaches the route. The API's own routes still answer beside it.
func TestAddedRouteIsServedBehindTheToken(t *testing.T) {
	added := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]any{"added": true}) })
	s := &Server{App: startedApp(t), Routes: []Route{{Pattern: "GET /api/v1/added", Handler: added}}}
	s.SetToken(validToken)
	if err := s.Prepare(); err != nil {
		t.Fatalf("Prepare() = %v, want nil", err)
	}
	serve := func(path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "127.0.0.1:7000"
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, r)
		return w
	}
	if w := serve("/api/v1/added", ""); w.Code != 401 {
		t.Errorf("GET /api/v1/added without a token: status %d, want 401", w.Code)
	}
	if w := serve("/api/v1/added", "not-the-token"); w.Code != 401 {
		t.Errorf("GET /api/v1/added with a wrong token: status %d, want 401", w.Code)
	}
	if w := serve("/api/v1/added", validToken); w.Code != 200 || !strings.Contains(w.Body.String(), `"added":true`) {
		t.Errorf("GET /api/v1/added with the token: status %d, body %q, want 200 from the added route", w.Code, w.Body.String())
	}
	if w := serve("/api/v1/health", validToken); w.Code != 200 {
		t.Errorf("GET /api/v1/health beside an added route: status %d, want 200", w.Code)
	}
}

// Prepare refuses a route it cannot add, rather than serve without it or panic, and builds no handler: one with no
// handler, a path outside /api/v1/, a host, a pattern http.ServeMux refuses, or one that conflicts with the API's own
// routes or with another added route.
func TestPrepareRefusesARouteItCannotAdd(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	cases := []struct {
		name   string
		routes []Route
	}{
		{"no handler", []Route{{Pattern: "GET /api/v1/added"}}},
		{"outside the API", []Route{{Pattern: "GET /added", Handler: ok}}},
		{"another version", []Route{{Pattern: "GET /api/v2/added", Handler: ok}}},
		{"with a host", []Route{{Pattern: "example.com/api/v1/added", Handler: ok}}},
		{"not a pattern", []Route{{Pattern: "GET /api/v1/{added", Handler: ok}}},
		{"the API's own route", []Route{{Pattern: "GET /api/v1/health", Handler: ok}}},
		{"twice", []Route{{Pattern: "GET /api/v1/added", Handler: ok}, {Pattern: "GET /api/v1/added", Handler: ok}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &Server{App: startedApp(t), Routes: c.routes}
			err := s.Prepare()
			if last := c.routes[len(c.routes)-1].Pattern; err == nil || !strings.Contains(err.Error(), strconv.Quote(last)) {
				t.Errorf("Prepare() with %v = %v, want an error naming %q", c.routes, err, last)
			}
			if s.handler != nil {
				t.Errorf("Prepare() with %v built a handler, want none", c.routes)
			}
		})
	}
}

// With no route added, Prepare builds the API's own routes alone, as Handler does.
func TestPrepareWithNoAddedRoute(t *testing.T) {
	s := &Server{App: startedApp(t)}
	s.SetToken(validToken)
	if err := s.Prepare(); err != nil {
		t.Fatalf("Prepare() = %v, want nil", err)
	}
	for _, c := range []struct {
		path string
		want int
	}{{"/api/v1/health", 200}, {"/api/v1/added", 404}} {
		r := httptest.NewRequest("GET", c.path, nil)
		r.Host = "127.0.0.1:7000"
		r.Header.Set("Authorization", "Bearer "+validToken)
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("GET %s: status %d, want %d", c.path, w.Code, c.want)
		}
	}
}

// served serves s on a free loopback port. It returns where Serve's result is sent once Serve returns, and a client of
// its own, whose connections close when the test ends.
func served(t *testing.T, s *Server) (<-chan error, *http.Client) {
	t.Helper()
	if err := s.Listen(0); err != nil {
		t.Fatalf("Listen(0) = %v, want nil", err)
	}
	result := make(chan error, 1)
	go func() { result <- s.Serve() }()
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	return result, &http.Client{Transport: tr}
}

// getServed sends GET path, with the token, to the server s serves.
func getServed(client *http.Client, s *Server, path string) (*http.Response, error) {
	r, err := http.NewRequest("GET", "http://"+s.Address()+path, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+validToken)
	return client.Do(r)
}

// harmflow-app#1000: with an event stream open, Shutdown ends the stream's handler and returns nil at once, instead
// of waiting for the stream until its deadline.
func TestShutdownEndsAnOpenEventStream(t *testing.T) {
	s := &Server{App: startedApp(t)}
	s.SetToken(validToken)
	serveErr, client := served(t, s)
	res, err := getServed(client, s, "/api/v1/events/stream")
	if err != nil {
		t.Fatalf("GET /api/v1/events/stream: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("GET /api/v1/events/stream: status %d, want 200", res.StatusCode)
	}
	// The body ends without an error only when the handler returned: a connection closed under an open stream ends
	// the chunked body early, with io.ErrUnexpectedEOF.
	ended := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, res.Body)
		ended <- err
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	err = s.Shutdown(ctx)
	if elapsed := time.Since(start); err != nil || elapsed > time.Second {
		t.Errorf("Shutdown(5 s) with an event stream open = %v after %v, want nil within 1 s", err, elapsed)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("reading the event stream after Shutdown = %v, want its end", err)
		}
	case <-time.After(time.Second):
		t.Error("the event stream is still open 1 s after Shutdown, want it ended")
	}
	if err := <-serveErr; err != nil {
		t.Errorf("Serve() = %v, want nil", err)
	}
}

// A Shutdown that comes before Serve has begun, as when the daemon's start fails at once, leaves Serve nothing to
// serve: Serve returns nil at once and closes the listener, so nothing answers on the port.
func TestShutdownBeforeServeServesNothing(t *testing.T) {
	s := &Server{App: startedApp(t)}
	s.SetToken(validToken)
	if err := s.Listen(0); err != nil {
		t.Fatalf("Listen(0) = %v, want nil", err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown() before Serve = %v, want nil", err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- s.Serve() }()
	select {
	case err := <-serveErr:
		if err != nil {
			t.Errorf("Serve() after Shutdown = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve() after Shutdown has not returned after 5 s, want it to return at once")
	}
	if conn, err := net.DialTimeout("tcp", s.Address(), time.Second); err == nil {
		conn.Close()
		t.Errorf("dialing %s after Shutdown and Serve = a connection, want it refused", s.Address())
	}
}

// A request that does not end still holds Shutdown until its caller's deadline, and Shutdown then returns the
// deadline's error.
func TestShutdownWaitsForARequestUntilItsDeadline(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	hang := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(204)
	})
	s := &Server{App: startedApp(t), Routes: []Route{{Pattern: "GET /api/v1/hang", Handler: hang}}}
	s.SetToken(validToken)
	serveErr, client := served(t, s)
	answered := make(chan error, 1)
	go func() {
		res, err := getServed(client, s, "/api/v1/hang")
		if err == nil {
			res.Body.Close()
		}
		answered <- err
	}()
	if !closedWithin(started, 5*time.Second) {
		t.Fatal("GET /api/v1/hang has not reached its handler after 5 s")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown(100 ms) with a request running = %v, want %v", err, context.DeadlineExceeded)
	}
	close(release)
	if err := <-answered; err != nil {
		t.Errorf("GET /api/v1/hang = %v, want its answer", err)
	}
	if err := <-serveErr; err != nil {
		t.Errorf("Serve() = %v, want nil", err)
	}
}

// harmflow-app#465: POST /api/v1/executions/{id}/approvals/{requestId} takes only a decision HarmFlow offers, answers
// 404 for an execution it does not know, and 409 when no such request waits: a script task's program asks none.
func TestAnswerApprovalRoute(t *testing.T) {
	a := startedApp(t)
	if _, err := a.CreateTask(t.Context(), app.TaskInput{YAML: busyTask}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	res, err := a.RunTask("busy")
	if err != nil {
		t.Fatalf("RunTask(%q): %v", "busy", err)
	}
	s := &Server{App: a}
	s.SetToken(validToken)
	for _, c := range []struct {
		name, execution, body string
		want                  int
	}{
		{"a decision HarmFlow does not offer", res.ExecutionID, `{"decision":"cancel"}`, 400},
		{"no decision", res.ExecutionID, `{}`, 400},
		{"a body that is not JSON", res.ExecutionID, `decline`, 400},
		{"an unknown execution", "exec-none", `{"decision":"accept"}`, 404},
		{"no request waits", res.ExecutionID, `{"decision":"accept"}`, 409},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := "/api/v1/executions/" + c.execution + "/approvals/7"
			r := httptest.NewRequest("POST", path, strings.NewReader(c.body))
			r.Host = "127.0.0.1:7000"
			r.Header.Set("Authorization", "Bearer "+validToken)
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != c.want {
				t.Errorf("POST %s %s: status %d (%s), want %d", path, c.body, w.Code, w.Body.String(), c.want)
			}
		})
	}
}
