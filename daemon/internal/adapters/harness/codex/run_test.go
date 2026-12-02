package codex

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/harmflow/harmflow-app/daemon/internal/domain"
	"github.com/harmflow/harmflow-app/daemon/internal/ports"
)

// started is a parser whose thread and turn started, as Codex's app server answers them.
func started(t *testing.T) (*parser, *stdinRecorder) {
	t.Helper()
	p := &parser{thread: map[string]any{"cwd": "/w"}, turn: map[string]any{"input": []map[string]any{{"type": "text", "text": "do it"}}}}
	in := begun(t, p)
	feed(p, `{"id":1,"result":{}}`, `{"id":2,"result":{"thread":{"id":"th-1"},"approvalPolicy":"on-request"}}`,
		`{"id":3,"result":{"turn":{"id":"turn-1"}}}`)
	return p, in
}

// harmflow-app#465: the attempt says hello, starts the thread with the task's settings, then the turn with the
// instructions, each once the server answered the request before it.
func TestConversationOpensTheSession(t *testing.T) {
	p := &parser{thread: map[string]any{"cwd": "/w", "approvalPolicy": "never"},
		turn: map[string]any{"input": []map[string]any{{"type": "text", "text": "do it"}}}}
	in := begun(t, p)
	if m := in.sent(t, "initialize"); m["id"] != float64(1) {
		t.Errorf("initialize = %v, want id 1", m)
	}
	feed(p, `{"id":1,"result":{}}`)
	in.sent(t, "initialized")
	if params, _ := in.sent(t, "thread/start")["params"].(map[string]any); params["cwd"] != "/w" {
		t.Errorf("thread/start params %v, want the task's settings", params)
	}
	events := feed(p, `{"id":2,"result":{"thread":{"id":"th-1"},"model":"gpt-x","reasoningEffort":"high","approvalPolicy":"never"}}`)
	if len(events) != 1 || events[0].Kind != ports.HarnessStarted || events[0].SessionID != "th-1" ||
		events[0].Model != "gpt-x" || events[0].Effort != "high" {
		t.Errorf("thread start = %+v, want the session, its model and effort", events)
	}
	params, _ := in.sent(t, "turn/start")["params"].(map[string]any)
	if params["threadId"] != "th-1" || params["input"] == nil {
		t.Errorf("turn/start params %v, want the thread and the instructions", params)
	}
	// The turn's end closes the server's stdin, which ends it.
	feed(p, `{"method":"turn/completed","params":{"turn":{"status":"completed"}}}`)
	if !in.closed {
		t.Errorf("stdin closed after turn/completed = %t, want true", in.closed)
	}
	if end := p.Finish(0, "", false, false); end.Class != domain.ClassNone || end.SessionID != "th-1" {
		t.Errorf("Finish = %+v, want a success of session th-1", end)
	}
}

// A turn of a module's session takes up the thread an earlier turn kept: thread/resume names it, with the request's
// settings and without the ephemeral flag a resumed thread keeps, and the turn then starts on it.
func TestConversationResumesAKeptThread(t *testing.T) {
	p := &parser{resume: "th-kept", thread: map[string]any{"cwd": "/s", "approvalPolicy": "never", "ephemeral": false},
		turn: map[string]any{"input": []map[string]any{{"type": "text", "text": "and then?"}}}}
	in := begun(t, p)
	feed(p, `{"id":1,"result":{}}`)
	in.sent(t, "initialized")
	params, _ := in.sent(t, "thread/resume")["params"].(map[string]any)
	if params["threadId"] != "th-kept" || params["cwd"] != "/s" || params["approvalPolicy"] != "never" {
		t.Errorf("thread/resume params %v, want the kept thread with the request's settings", params)
	}
	if _, set := params["ephemeral"]; set {
		t.Errorf("thread/resume params %v, want no ephemeral flag", params)
	}
	events := feed(p, `{"id":2,"result":{"thread":{"id":"th-kept"}}}`)
	if len(events) != 1 || events[0].Kind != ports.HarnessStarted || events[0].SessionID != "th-kept" {
		t.Errorf("thread resume = %+v, want the kept session", events)
	}
	if turn, _ := in.sent(t, "turn/start")["params"].(map[string]any); turn["threadId"] != "th-kept" {
		t.Errorf("turn/start params %v, want the kept thread", turn)
	}
}

// A request that fails to start the thread ends the attempt with the server's own error.
func TestConversationThatCannotStart(t *testing.T) {
	p := &parser{}
	in := begun(t, p)
	feed(p, `{"id":1,"error":{"code":-1,"message":"Not logged in"}}`)
	if !in.closed {
		t.Errorf("stdin closed after the error of thread/start = %t, want true", in.closed)
	}
	if end := p.Finish(1, "", false, false); end.Class != domain.ClassHarnessUnavailable || !end.SignedOut {
		t.Errorf("Finish = %+v, want a signed-out harness", end)
	}
}

// A turn that ends without completing ends the attempt with Codex's own error when it gave one, unkeyed, and else with
// the daemon's text for how it ended, which carries a key.
func TestTurnEndingWithoutCompleting(t *testing.T) {
	tests := []struct {
		name, line, wantKey, wantMessage string
	}{
		{"interrupted", `{"method":"turn/completed","params":{"turn":{"status":"interrupted"}}}`,
			"codex_turn_interrupted", "the turn was interrupted"},
		{"failed with no error", `{"method":"turn/completed","params":{"turn":{"status":"failed"}}}`,
			"codex_turn_failed", "the turn failed"},
		{"failed with Codex's error", `{"method":"turn/completed","params":{"turn":{"status":"failed","error":{"message":"stream disconnected"}}}}`,
			"", "stream disconnected"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, _ := started(t)
			feed(p, tt.line)
			end := p.Finish(0, "", false, false)
			if end.Error.Key != tt.wantKey || end.Error.Message != tt.wantMessage {
				t.Errorf("Finish(0) error = %q %q, want %q %q", end.Error.Key, end.Error.Message, tt.wantKey,
					tt.wantMessage)
			}
		})
	}
}

// harmflow-app#465: an approval request waits for the owner, named in full; HarmFlow sends exactly the decision the
// owner gave, in Codex's words, and the request waits no more.
func TestApprovalRequestWaitsForTheOwner(t *testing.T) {
	for _, c := range []struct {
		decision domain.ApprovalDecision
		want     string
	}{
		{domain.ApprovalAccept, "accept"},
		{domain.ApprovalAcceptForSession, "acceptForSession"},
		{domain.ApprovalDecline, "decline"},
	} {
		t.Run(string(c.decision), func(t *testing.T) {
			p, in := started(t)
			events := feed(p, `{"id":7,"method":"item/commandExecution/requestApproval","params":{"itemId":"i1",`+
				`"threadId":"th-1","turnId":"turn-1","startedAtMs":1,"command":"/bin/zsh -lc 'curl https://example.com'",`+
				`"cwd":"/w","reason":"needs the network","networkApprovalContext":{"host":"example.com","protocol":"https"}}}`)
			want := domain.ApprovalRequest{ID: "7", Kind: domain.ApprovalCommand, Command: "curl https://example.com",
				Cwd: "/w", Reason: "needs the network", NetworkHost: "example.com"}
			if len(events) != 1 || events[0].Kind != ports.HarnessApprovalRequested || events[0].Approval == nil ||
				!approvalEqual(*events[0].Approval, want) {
				t.Fatalf("request = %+v, want one approval requested %+v", events, want)
			}
			if got := p.Pending(); len(got) != 1 || got[0].ID != "7" {
				t.Fatalf("Pending() = %+v, want request 7", got)
			}
			if err := p.Answer("7", c.decision); err != nil {
				t.Fatal(err)
			}
			answer := in.sent(t, "7")
			if result, _ := answer["result"].(map[string]any); result["decision"] != c.want {
				t.Errorf("answer = %v, want the decision %q", answer, c.want)
			}
			if len(p.Pending()) != 0 {
				t.Errorf("Pending() = %+v after the answer, want none", p.Pending())
			}
			if err := p.Answer("7", c.decision); err == nil {
				t.Errorf("second Answer(7, %s) = nil, want an error", c.decision)
			}
		})
	}
}

func approvalEqual(a, b domain.ApprovalRequest) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.Command == b.Command && a.Cwd == b.Cwd && a.Reason == b.Reason &&
		a.NetworkHost == b.NetworkHost && slices.Equal(a.Paths, b.Paths) && a.Network == b.Network
}

// A file change names the files of the change Codex started, and more permissions are granted back as Codex asked,
// for the turn or for the session, or not at all.
func TestApprovalOfFilesAndPermissions(t *testing.T) {
	p, in := started(t)
	feed(p, `{"method":"item/started","params":{"item":{"id":"fc","type":"fileChange","status":"inProgress",`+
		`"changes":[{"path":"/etc/hosts","kind":{"type":"update"},"diff":""}]}}}`)
	events := feed(p, `{"id":"r-1","method":"item/fileChange/requestApproval","params":{"itemId":"fc","threadId":"th-1",`+
		`"turnId":"turn-1","startedAtMs":1,"reason":"outside the workspace"}}`)
	if len(events) != 1 || events[0].Approval.Kind != domain.ApprovalFileChange ||
		!slices.Equal(events[0].Approval.Paths, []string{"/etc/hosts"}) || events[0].Approval.ID != "r-1" {
		t.Errorf("file change request = %+v, want /etc/hosts", events)
	}
	if err := p.Answer("r-1", domain.ApprovalDecline); err != nil {
		t.Fatal(err)
	}
	if r, _ := in.sent(t, "r-1")["result"].(map[string]any); r["decision"] != "decline" {
		t.Errorf("file change answer = %v, want decline", r)
	}

	asked := `{"fileSystem":{"write":["/out"]},"network":{"enabled":true}}`
	for _, c := range []struct {
		decision    domain.ApprovalDecision
		wantScope   string
		wantGranted string
	}{
		{domain.ApprovalAccept, "turn", asked},
		{domain.ApprovalAcceptForSession, "session", asked},
		{domain.ApprovalDecline, "", "{}"},
	} {
		t.Run(string(c.decision), func(t *testing.T) {
			events := feed(p, `{"id":9,"method":"item/permissions/requestApproval","params":{"itemId":"x",`+
				`"threadId":"th-1","turnId":"turn-1","startedAtMs":1,"cwd":"/w","permissions":`+asked+`}}`)
			if len(events) != 1 || !events[0].Approval.Network ||
				!slices.Equal(events[0].Approval.Paths, []string{"/out"}) {
				t.Fatalf("permissions request = %+v, want /out and the network", events)
			}
			if err := p.Answer("9", c.decision); err != nil {
				t.Fatal(err)
			}
			result, _ := in.sent(t, "9")["result"].(map[string]any)
			scope, _ := result["scope"].(string)
			granted, _ := json.Marshal(result["permissions"])
			if scope != c.wantScope || string(granted) != c.wantGranted {
				t.Errorf("Answer(9, %s) sent scope %q, permissions %s; want scope %q, permissions %s", c.decision, scope,
					granted, c.wantScope, c.wantGranted)
			}
		})
	}
}

// harmflow-app#465: HarmFlow never answers a request by itself. A request Codex resolved on its own, or one whose turn
// ended, waits no more and is withdrawn; a request HarmFlow has no answer for is refused, and is no approval.
func TestApprovalWithdrawnAndOtherRequests(t *testing.T) {
	p, in := started(t)
	feed(p, `{"id":4,"method":"item/commandExecution/requestApproval","params":{"itemId":"a","command":"ls"}}`,
		`{"id":5,"method":"item/commandExecution/requestApproval","params":{"itemId":"b","command":"pwd"}}`)
	events := feed(p, `{"method":"serverRequest/resolved","params":{"threadId":"th-1","requestId":4}}`)
	if len(events) != 1 || events[0].Kind != ports.HarnessApprovalWithdrawn || events[0].Approval.ID != "4" {
		t.Errorf("resolved = %+v, want request 4 withdrawn", events)
	}
	events = feed(p, `{"method":"turn/completed","params":{"turn":{"status":"interrupted"}}}`)
	if len(events) != 1 || events[0].Kind != ports.HarnessApprovalWithdrawn || events[0].Approval.ID != "5" ||
		len(p.Pending()) != 0 {
		t.Errorf("turn end = %+v, pending %+v; want request 5 withdrawn and none pending", events, p.Pending())
	}
	if events := feed(p, `{"id":6,"method":"item/tool/requestUserInput","params":{}}`); len(events) != 0 {
		t.Errorf("a request for input = %+v, want no event", events)
	}
	if reply := in.sent(t, "6"); reply["error"] == nil {
		t.Errorf("reply to item/tool/requestUserInput = %v, want an error", reply)
	}
	if err := p.Answer("4", "cancel"); err == nil {
		t.Error("Answer(4, cancel) = nil, want an error")
	}
}

// harmflow-app#465: Codex's automatic review of an approval is recorded, its start and its outcome, and HarmFlow
// answers nothing for it.
func TestAutoReviewIsRecorded(t *testing.T) {
	p, in := started(t)
	before := len(in.lines)
	events := feed(p, `{"method":"item/autoApprovalReview/started","params":{"reviewId":"rv","threadId":"th-1",`+
		`"turnId":"turn-1","startedAtMs":1,"action":{"type":"command","command":"rm -rf build","cwd":"/w","source":"shell"},`+
		`"review":{"status":"inProgress"}}}`,
		`{"method":"item/autoApprovalReview/completed","params":{"reviewId":"rv","threadId":"th-1","turnId":"turn-1",`+
			`"startedAtMs":1,"completedAtMs":2,"decisionSource":"agent","action":{"type":"command","command":"rm -rf build",`+
			`"cwd":"/w","source":"shell"},"review":{"status":"denied","riskLevel":"high","rationale":"deletes files"}}}`)
	if len(events) != 2 || events[0].Kind != ports.HarnessAutoReviewStarted || events[1].Kind != ports.HarnessAutoReviewCompleted ||
		events[1].Review.Status != "denied" || events[1].Review.Risk != "high" || events[1].Review.Command != "rm -rf build" {
		t.Errorf("auto review = %+v, want its start and its denial", events)
	}
	if len(in.lines) != before {
		t.Errorf("the parser wrote %q for an automatic review, want nothing", in.lines[before:])
	}
}
