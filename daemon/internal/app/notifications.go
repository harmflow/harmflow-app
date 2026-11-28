package app

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/harmflow/harmflow-app/daemon/internal/domain"
)

// Notification is a notice for the user. The daemon only records and emits it; the tray process of the desktop shows
// it natively, and one nobody could show is held as unread until the dashboard opens.
type Notification struct {
	ID          string            `json:"id"`
	CreatedAt   time.Time         `json:"createdAt"`
	EventType   string            `json:"eventType"`
	TaskID      string            `json:"taskId,omitempty"`
	ExecutionID string            `json:"executionId,omitempty"`
	Title       string            `json:"title"`
	Body        string            `json:"body"`
	Severity    string            `json:"severity"`
	Read        bool              `json:"read"`
	Params      map[string]string `json:"params"`
}

// maxNotifications is the size read notices are trimmed to; unread ones are never trimmed.
const maxNotifications = 500

// failureEvents pass the "failures and attention only" level.
var failureEvents = map[string]bool{
	domain.EventExecutionFailed: true, domain.EventExecutionNeedsAttention: true, domain.EventTestFailed: true,
	domain.EventHarnessUnavailable: true, domain.EventHarnessNoAlternative: true,
}

// reasonParam names the param a notice's text reads the event's message from: why it failed, or why it was sent.
var reasonParam = map[string]string{
	domain.EventExecutionFailed: "error", domain.EventExecutionNeedsAttention: "reason",
	domain.EventHarnessUnavailable: "reason", domain.EventHarnessNoAlternative: "reason",
	domain.EventExecutionOutOfQuota: "reason",
}

// notifiable maps an emitted event to the notifiable event a task chooses. A harness chain that ended on quota is no
// failure, so its no-alternative event notifies nothing: the execution's out_of_quota event is the one a task chooses.
func notifiable(e domain.Event) string {
	switch e.Type {
	case domain.EventHarnessNoAlternative:
		if reason, _ := e.Payload["reason"].(string); reason == string(domain.ClassQuotaExhausted) {
			return ""
		}
		return e.Type
	case domain.EventExecutionStarted, domain.EventExecutionCompleted, domain.EventExecutionFailed,
		domain.EventExecutionCancelled, domain.EventExecutionNeedsAttention, domain.EventPullRequestCreated,
		domain.EventPullRequestUpdated, domain.EventTestFailed, domain.EventHarnessUnavailable,
		domain.EventExecutionOutOfQuota:
		return e.Type
	case domain.EventExecutionInterrupted:
		return domain.EventExecutionFailed
	}
	return ""
}

// notifyFor creates a notice when the event is one the task chose and the global level lets it through. An
// event of a running execution comes with the definition it started with, so an edit, a new name included, applies from
// the next execution; any other event reads the current one. The global level is a setting, not part of the
// task, and applies at once.
func (a *App) notifyFor(e domain.Event, started *domain.TaskDocument) {
	if signInEvents[e.Type] || tokenEvents[e.Type] {
		a.notifySignIn(e)
		return
	}
	if e.Type == domain.EventRunAgainLimitReached {
		a.notifyRunAgainLimit(e)
		return
	}
	if e.Type == domain.EventApprovalRequested {
		a.notifyApproval(e)
		return
	}
	kind := notifiable(e)
	if kind == "" || e.TaskID == "" {
		return
	}
	a.mu.Lock()
	level := a.settings.NotificationLevel
	t := a.tasks[e.TaskID]
	var doc domain.TaskDocument
	if started != nil {
		doc = *started
	} else if t != nil {
		doc = t.doc
	}
	a.mu.Unlock()
	switch level {
	case "none":
		return
	case "failures_and_attention":
		if !failureEvents[kind] {
			return
		}
	}
	if t == nil {
		return
	}
	native := doc.Effective().Spec.Notifications.Native
	if !*native.Enabled || !containsString(native.Events, kind) {
		return
	}
	n := Notification{ID: newNoticeID(), CreatedAt: a.now(), EventType: kind, TaskID: e.TaskID,
		ExecutionID: e.ExecutionID, Severity: "info", Params: map[string]string{"taskName": doc.Metadata.Name}}
	if e.ExecutionID != "" {
		n.Params["executionId"] = e.ExecutionID
	}
	if url, ok := e.Payload["url"].(string); ok && url != "" {
		n.Params["url"] = url
	}
	if url, ok := e.Payload["pullRequestUrl"].(string); ok && url != "" {
		n.Params["url"] = url
	}
	if e.Harness != "" {
		n.Params["harness"] = e.Harness
	}
	if name := reasonParam[kind]; name != "" && e.Message != "" {
		// A message the daemon wrote is nested with its key, so the desktop translates it in place; the agent's words
		// have no key and are quoted as they are. Its params are trimmed like it, so a translated notice stays short.
		said := domain.Text{Message: trimTo(e.Message, 300), Key: e.MessageKey, Params: map[string]string{}}
		for k, v := range e.Params {
			said.Params[k] = trimTo(v, 300)
		}
		n.Params = domain.Text{Params: n.Params}.Nest(name, said).Params
	}
	if summary, _ := e.Payload["summary"].(string); kind == domain.EventExecutionCompleted && summary != "" {
		n.Params["summary"] = trimTo(summary, 300) // the agent's own summary
	}
	n.Title, n.Body = englishNotice(kind, doc.Metadata.Name, n.Params)
	if failureEvents[kind] {
		n.Severity = "error"
		if kind == domain.EventExecutionNeedsAttention || kind == domain.EventTestFailed {
			n.Severity = "warning"
		}
	}
	a.keepNotice(n)
}

// signInAttention are the sign-in and token events that pass the "failures and attention only" level: a sign-in that
// waits for the user, one that ended without signing the harness in, a token the harness rejected, and one that
// expires soon.
var signInAttention = map[string]bool{
	domain.EventHarnessSignInStarted: true, domain.EventHarnessSignInTimedOut: true, domain.EventHarnessSignInFailed: true,
	domain.EventHarnessTokenRejected: true, domain.EventHarnessTokenExpiring: true,
}

// tokenEvents are the events of a harness's long-lived token, whose notices follow a sign-in's.
var tokenEvents = map[string]bool{domain.EventHarnessTokenRejected: true, domain.EventHarnessTokenExpiring: true}

// notifySignIn creates the notice of a sign-in's or a token's event when the global level lets it through. Both
// concern a harness, not a task, so no task's choice of events applies.
func (a *App) notifySignIn(e domain.Event) {
	a.mu.Lock()
	level := a.settings.NotificationLevel
	a.mu.Unlock()
	if level == "none" || (level == "failures_and_attention" && !signInAttention[e.Type]) {
		return
	}
	name := e.Harness
	if ad, ok := a.adapters[e.Harness]; ok {
		name = ad.Name()
	}
	if entry, ok := e.Payload["entryName"].(string); ok && entry != "" {
		name = entry // a custom entry's sign-in names the entry, never what it assigns
	}
	n := Notification{ID: newNoticeID(), CreatedAt: a.now(), EventType: e.Type, Severity: "info",
		Params: map[string]string{"harness": e.Harness, "harnessName": name}}
	if e.Type != domain.EventHarnessSignInCompleted {
		n.Params = domain.Text{Params: n.Params}.Nest("reason", domain.Text{Message: trimTo(e.Message, 300),
			Key: e.MessageKey, Params: e.Params}).Params
	}
	switch e.Type {
	case domain.EventHarnessSignInStarted, domain.EventHarnessTokenExpiring:
		n.Severity = "warning"
	case domain.EventHarnessSignInTimedOut, domain.EventHarnessSignInFailed, domain.EventHarnessTokenRejected:
		n.Severity = "error"
	}
	n.Title, n.Body = englishNotice(e.Type, "", n.Params)
	a.keepNotice(n)
}

// notifyRunAgainLimit creates the notice that a task reached its run-again limit, whatever events the task chose to
// notify: the user learns that its runs again stopped. The global level still applies, and the notice passes "failures
// and attention only", since it asks the user to look.
func (a *App) notifyRunAgainLimit(e domain.Event) {
	a.mu.Lock()
	level := a.settings.NotificationLevel
	t := a.tasks[e.TaskID]
	var name string
	if t != nil {
		name = t.doc.Metadata.Name
	}
	a.mu.Unlock()
	if level == "none" || t == nil {
		return
	}
	n := Notification{ID: newNoticeID(), CreatedAt: a.now(), EventType: e.Type, TaskID: e.TaskID,
		ExecutionID: e.ExecutionID, Severity: "warning", Params: map[string]string{"taskName": name}}
	if e.ExecutionID != "" {
		n.Params["executionId"] = e.ExecutionID
	}
	if count := e.Params["count"]; count != "" {
		n.Params["count"] = count // the limit, as the event's text counts it
	}
	n.Title, n.Body = englishNotice(e.Type, name, n.Params)
	a.keepNotice(n)
}

// keepNotice records a notice, newest first, and announces it. The notices are saved off the caller's path, so an
// execution that ended leaves the running set without waiting for that save; what the API lists and publishes is the
// notices in memory, at once. Once Stop waits for those saves, an execution that outlived its wait saves in place: the
// save is counted under mu, so it is counted before Stop's wait or not at all.
func (a *App) keepNotice(n Notification) {
	a.mu.Lock()
	a.notifications = trimNotifications(append([]Notification{n}, a.notifications...))
	inPlace := a.noticesInPlace
	if !inPlace {
		a.noticeSaves.Go(a.saveNotifications)
	}
	a.mu.Unlock()
	if inPlace {
		a.saveNotifications()
	}
	payload, _ := toMap(n).(map[string]any)
	a.d.Events.Append(domain.Event{Type: domain.EventNotificationCreated, TaskID: n.TaskID, ExecutionID: n.ExecutionID,
		Timestamp: n.CreatedAt, Message: n.Title, Payload: payload})
}

func newNoticeID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "ntf-" + hex.EncodeToString(b[:])
}

// trimNotifications drops the oldest read notices of a newest-first list until it is back within maxNotifications. It
// stops when no read notice is left, so a list of unread notices stays above the cap and none is lost.
func trimNotifications(list []Notification) []Notification {
	excess := len(list) - maxNotifications
	if excess <= 0 {
		return list
	}
	drop := map[int]bool{}
	for i := len(list) - 1; i >= 0 && len(drop) < excess; i-- {
		if list[i].Read {
			drop[i] = true
		}
	}
	out := make([]Notification, 0, len(list)-len(drop))
	for i, n := range list {
		if !drop[i] {
			out = append(out, n)
		}
	}
	return out
}

// englishNotice is the en-US fallback; the desktop translates from eventType and params. A sign-in's notice names its
// harness, by harnessName, and no task.
func englishNotice(kind, task string, p map[string]string) (string, string) {
	switch kind {
	case domain.EventExecutionStarted:
		return "Execution started", task + " started."
	case domain.EventExecutionCompleted:
		return "Execution completed", task + " completed."
	case domain.EventExecutionFailed:
		return "Execution failed", task + " failed: " + p["error"]
	case domain.EventExecutionCancelled:
		return "Execution cancelled", task + " was cancelled."
	case domain.EventExecutionOutOfQuota:
		return "Out of quota", task + " ran out of quota: " + p["reason"]
	case domain.EventExecutionNeedsAttention:
		return "Needs your attention", task + " needs a human to act: " + p["reason"]
	case domain.EventPullRequestCreated:
		return "Draft pull request created", task + " opened " + p["url"]
	case domain.EventPullRequestUpdated:
		return "Draft pull request updated", task + " updated " + p["url"]
	case domain.EventTestFailed:
		return "Tests failed", task + ": tests failed and need review."
	case domain.EventHarnessUnavailable:
		return "Harness unavailable", task + ": " + p["reason"]
	case domain.EventHarnessNoAlternative:
		return "No harness available", task + ": " + p["reason"]
	case domain.EventApprovalRequested:
		return "Approval needed", task + " waits for your approval: " + p["command"]
	case domain.EventRunAgainLimitReached:
		return "Run-again limit reached", task + " ran again " + p["count"] + " times in a row and now waits for its schedule."
	case domain.EventHarnessSignInStarted:
		return "Sign in to " + p["harnessName"], p["harnessName"] + " is signed out. Approve the sign-in HarmFlow opened in your browser."
	case domain.EventHarnessSignInCompleted:
		return "Signed in again", p["harnessName"] + " is signed in again."
	case domain.EventHarnessSignInTimedOut:
		return "Sign-in not completed", p["reason"]
	case domain.EventHarnessSignInFailed:
		return "Sign-in stopped", p["reason"]
	case domain.EventHarnessTokenRejected:
		return p["harnessName"] + " token rejected", p["reason"]
	case domain.EventHarnessTokenExpiring:
		return p["harnessName"] + " token expiring", p["reason"]
	}
	return kind, task
}

func (a *App) loadNotifications() {
	var list []Notification
	ok, err := a.d.State.Load("notifications", &list)
	if err != nil {
		a.log.Printf("loading notifications: %v", err)
	}
	if ok {
		a.mu.Lock()
		a.notifications = list
		a.mu.Unlock()
	}
}

// saveNotifications writes the notices as they are now; a later save always writes a later list.
func (a *App) saveNotifications() {
	a.noticeMu.Lock()
	defer a.noticeMu.Unlock()
	a.mu.Lock()
	list := append([]Notification(nil), a.notifications...)
	a.mu.Unlock()
	if err := a.d.State.Save("notifications", list); err != nil {
		a.log.Printf("saving notifications: %v", err)
	}
}

// Notifications lists the notifications kept, newest first, only the unread ones when unreadOnly is set.
func (a *App) Notifications(unreadOnly bool) []Notification {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []Notification{}
	for _, n := range a.notifications {
		if unreadOnly && n.Read {
			continue
		}
		out = append(out, n)
	}
	return out
}

// MarkNotificationsRead marks the given notices read, or every notice when ids is nil.
func (a *App) MarkNotificationsRead(ids []string) {
	set := map[string]bool{}
	for _, id := range ids {
		set[id] = true
	}
	a.mu.Lock()
	for i := range a.notifications {
		if ids == nil || set[a.notifications[i].ID] {
			a.notifications[i].Read = true
		}
	}
	a.mu.Unlock()
	a.saveNotifications()
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
