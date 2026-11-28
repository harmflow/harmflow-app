package domain

import "time"

// Event types of contracts/schemas/event.schema.json.
const (
	EventDaemonStarted           = "daemon.started"
	EventDaemonStopping          = "daemon.stopping"
	EventTaskCreated             = "task.created"
	EventTaskUpdated             = "task.updated"
	EventTaskDeleted             = "task.deleted"
	EventTaskChangedExternally   = "task.changed_externally"
	EventTaskInvalid             = "task.invalid"
	EventTemplateCreated         = "template.created"
	EventTemplateUpdated         = "template.updated"
	EventTemplateDeleted         = "template.deleted"
	EventTemplateChanged         = "template.changed_externally"
	EventTemplateInvalid         = "template.invalid"
	EventFiringQueued            = "firing.queued"
	EventFiringCoalesced         = "firing.coalesced"
	EventFiringSkipped           = "firing.skipped"
	EventFiringMissed            = "firing.missed"
	EventExecutionCreated        = "execution.created"
	EventExecutionStarted        = "execution.started"
	EventExecutionStatusChanged  = "execution.status_changed"
	EventExecutionCancelRequest  = "execution.cancel_requested"
	EventExecutionCompleted      = "execution.completed"
	EventExecutionNoWork         = "execution.no_work"
	EventExecutionOutOfQuota     = "execution.out_of_quota"
	EventExecutionFailed         = "execution.failed"
	EventExecutionCancelled      = "execution.cancelled"
	EventExecutionInterrupted    = "execution.interrupted"
	EventExecutionNeedsAttention = "execution.needs_attention"
	EventRunAgainLimitReached    = "execution.run_again_limit_reached"
	EventHarnessStarted          = "harness.started"
	EventHarnessMessage          = "harness.message"
	EventHarnessOutput           = "harness.output"
	EventHarnessExited           = "harness.exited"
	EventHarnessQuotaExhausted   = "harness.quota_exhausted"
	EventHarnessRateLimited      = "harness.rate_limited"
	EventHarnessNetworkWaiting   = "harness.network_waiting"
	// The harness asked the owner to approve a command, a change of files, or more permissions; the owner answered it,
	// or the time limit declined it; the harness withdrew it; its own automatic review started or ended one.
	EventApprovalRequested      = "approval.requested"
	EventApprovalAnswered       = "approval.answered"
	EventApprovalWithdrawn      = "approval.withdrawn"
	EventAutoReviewStarted      = "approval.auto_review_started"
	EventAutoReviewCompleted    = "approval.auto_review_completed"
	EventHarnessUnavailable     = "harness.unavailable"
	EventHarnessSwitched        = "harness.switched"
	EventHarnessNoAlternative   = "harness.no_alternative"
	EventHarnessVersionUntested = "harness.version_untested"
	EventHarnessChecked         = "harness.checked"
	EventHarnessSignInStarted   = "harness.sign_in_started"
	EventHarnessSignInCompleted = "harness.sign_in_completed"
	EventHarnessSignInTimedOut  = "harness.sign_in_timed_out"
	EventHarnessSignInFailed    = "harness.sign_in_failed"
	EventHarnessTokenRejected   = "harness.token_rejected"
	EventHarnessTokenExpiring   = "harness.token_expiring"
	EventScriptStarted          = "script.started"
	EventScriptOutput           = "script.output"
	EventScriptExited           = "script.exited"
	EventToolStarted            = "tool.started"
	EventToolCompleted          = "tool.completed"
	EventStepStarted            = "step.started"
	EventWorkItemSelected       = "work_item.selected"
	EventWorkItemConflicting    = "work_item.conflicting_activity"
	EventWorkspaceChanged       = "workspace.changed"
	EventTestStarted            = "test.started"
	EventTestCompleted          = "test.completed"
	EventTestFailed             = "test.failed"
	EventPullRequestCreated     = "pull_request.created"
	EventPullRequestUpdated     = "pull_request.updated"
	EventPolicyUnenforced       = "policy.unenforced"
	EventRepositoryUnprotected  = "repository.unprotected"
	EventNotificationCreated    = "notification.created"
	EventProcessEnded           = "process.ended"
)

// Severity is how much an event matters, as an event's severity in contracts/schemas/event.schema.json names it.
type Severity string

// The severities of an event, from the least to the most severe.
const (
	SeverityDebug   Severity = "debug"
	SeverityInfo    Severity = "info"
	SeverityWarning Severity = "warning"
	SeverityError   Severity = "error"
)

// EventSchemaVersion is the schemaVersion of every event, the const of contracts/schemas/event.schema.json.
const EventSchemaVersion = "1"

// Event is a normalized event. Agent text and tool output keep their original language; the dashboard translates the
// label of Type, and a message the daemon wrote from its MessageKey and Params.
type Event struct {
	ID            int64             `json:"id"`
	SchemaVersion string            `json:"schemaVersion"`
	Timestamp     time.Time         `json:"timestamp"`
	TaskID        string            `json:"taskId,omitempty"`
	ExecutionID   string            `json:"executionId,omitempty"`
	WorkItemID    string            `json:"workItemId,omitempty"`
	Attempt       int               `json:"attempt,omitempty"`
	Harness       string            `json:"harness,omitempty"`
	Type          string            `json:"type"`
	Severity      Severity          `json:"severity"`
	Message       string            `json:"message,omitempty"`
	MessageKey    string            `json:"messageKey,omitempty"`
	Params        map[string]string `json:"params,omitempty"`
	Payload       map[string]any    `json:"payload,omitempty"`
}

// Says gives the event a text as its message.
func (e Event) Says(t Text) Event {
	e.Message, e.MessageKey, e.Params = t.Message, t.Key, t.Params
	return e
}

// ErrorPayload puts a text in a payload as its error, as a schedule preview carries one: error is the en-US text.
func ErrorPayload(p map[string]any, t Text) map[string]any {
	p["error"] = t.Message
	if t.Key != "" {
		p["errorKey"], p["errorParams"] = t.Key, t.Params
	}
	return p
}

// TerminalEventFor maps a terminal status to the event that announces it.
func TerminalEventFor(s ExecutionStatus) string {
	switch s {
	case StatusCompleted:
		return EventExecutionCompleted
	case StatusNoWork:
		return EventExecutionNoWork
	case StatusOutOfQuota:
		return EventExecutionOutOfQuota
	case StatusCancelled:
		return EventExecutionCancelled
	case StatusInterrupted:
		return EventExecutionInterrupted
	case StatusNeedsAttention:
		return EventExecutionNeedsAttention
	default:
		return EventExecutionFailed
	}
}
