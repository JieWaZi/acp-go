package acpclient

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
)

func childTestClient(t *testing.T) *Client {
	t.Helper()
	s := &session{id: "r", cwd: "/work"}
	c := &Client{ctx: t.Context(), sessions: map[acp.SessionId]*session{"r": s, "other": {id: "other"}}, observe: make(chan observation, maxObservation)}
	c.turn = &turn{scope: agentclient.Scope{SessionID: "r", HostInvocationID: "one", NativeInvocationID: "invoke-1"}, writing: true, session: s, interactions: t.Context(), delivery: newDelivery(t.Context()), expectsAnswer: true}
	c.host.Observe = func(context.Context, agentclient.Scope, acp.SessionNotification) error { return nil }
	return c
}

func ingestChildFrame(c *Client, id, update string) {
	c.receive(acp.ReceiveNotification{Method: acp.ClientMethodSessionUpdate, Params: json.RawMessage(`{"sessionId":"` + id + `","update":` + update + `}`)})
}

func takeChild(t *testing.T, c *Client) (acpmeta.Subagent, observation) {
	t.Helper()
	select {
	case o := <-c.observe:
		agent, ok := acpmeta.ReadSubagent(o.update.Meta)
		if !ok || o.update.SessionId != "r" || o.scope.SessionID != "r" || o.update.Update != (acp.SessionUpdate{}) {
			t.Fatalf("unexpected child projection: %+v", o)
		}
		return agent, o
	default:
		t.Fatal("missing child projection")
		return acpmeta.Subagent{}, observation{}
	}
}

func TestSubagentStandardScopeIsolationAndLateCompletion(t *testing.T) {
	c := childTestClient(t)
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"a","title":"Reader","description":"research"}`)
	a, o := takeChild(t, c)
	if a.ID != "a" || a.Name != "Reader" || a.Role != "research" || a.Status != "unknown" || o.scope.HostInvocationID != "one" || o.batch != c.turn.delivery {
		t.Fatalf("announcement: %+v %+v", a, o.scope)
	}
	for _, raw := range []string{
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"private"}}`,
		`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"private"}}`,
		`{"sessionUpdate":"usage_update","used":111,"size":234}`,
		`{"sessionUpdate":"plan","entries":[]}`,
		`{"sessionUpdate":"config_option_update","configOptions":[]}`,
	} {
		ingestChildFrame(c, "a", raw)
	}
	ingestChildFrame(c, "r", `{"sessionUpdate":"session_message_chunk","content":{"type":"text","text":"private"}}`)
	ingestChildFrame(c, "r", `{"sessionUpdate":"session_message","content":[]}`)
	ingestChildFrame(c, "r", `{"sessionUpdate":"_unknown_extension","content":{"type":"text","text":"private"}}`)
	ingestChildFrame(c, "a", `{"sessionUpdate":"tool_call","toolCallId":"same","kind":"read","title":"Read /private/path"}`)
	a, _ = takeChild(t, c)
	if a.Activity != "read" || c.turn.answered || c.turn.reasoned || c.turn.associated || c.turn.session.contextUsed != nil || len(c.turn.session.toolOwners) > 0 || len(c.observe) != 0 {
		t.Fatalf("child activity contaminated root: %+v", a)
	}
	ingestChildFrame(c, "r", `{"sessionUpdate":"tool_call","toolCallId":"same","kind":"read","title":"Read","content":[{"type":"session","sessionId":"a"}]}`)
	if len(c.observe) != 2 {
		t.Fatalf("missing parent tool or its session reference: %d", len(c.observe))
	}
	parent := <-c.observe
	if parent.update.Update.ToolCall == nil || !c.turn.answered || parent.update.Update.ToolCall.ToolCallId != "same" || len(parent.update.Update.ToolCall.Content) != 0 {
		t.Fatalf("parent tool lost: %#v", parent.update)
	}
	a, _ = takeChild(t, c)
	if a.ToolCallID != "same" {
		t.Fatalf("unlinked reference: %+v", a)
	}
	ingestChildFrame(c, "a", `{"sessionUpdate":"subagent_update","sessionId":"b","state":{"state":"running"}}`)
	b, _ := takeChild(t, c)
	if b.ParentID != "a" || b.ID != "b" || b.Status != "running" {
		t.Fatalf("nested child: %+v", b)
	}
	for _, pair := range [][2]string{{"r", "other"}, {"r", "b"}, {"b", "r"}, {"b", "a"}, {"other", "a"}, {"unannounced", "bad"}} {
		ingestChildFrame(c, pair[0], `{"sessionUpdate":"subagent_update","sessionId":"`+pair[1]+`","title":"bad"}`)
	}
	if len(c.observe) != 0 {
		t.Fatal("accepted cross-root, cycle or changed parent")
	}
	c.turn = &turn{writing: true, session: c.sessions["r"], scope: agentclient.Scope{SessionID: "r", HostInvocationID: "two", NativeInvocationID: "invoke-2"}, delivery: newDelivery(t.Context())}
	ingestChildFrame(c, "a", `{"sessionUpdate":"subagent_update","sessionId":"b","state":{"state":"idle","stopReason":"error"}}`)
	b, o = takeChild(t, c)
	if b.Status != "failed" || o.scope.HostInvocationID != "one" || o.batch != nil {
		t.Fatalf("late completion reattributed: %+v %+v", b, o.scope)
	}
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"a","state":{"state":"idle"},"title":null}`)
	a, _ = takeChild(t, c)
	if a.Status != "idle" || a.Name != "" || a.Role != "research" {
		t.Fatalf("bad patch or inferred success: %+v", a)
	}
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"a","state":{"state":"running"}}`)
	a, o = takeChild(t, c)
	if a.Status != "running" || a.RunID == "" || o.scope.HostInvocationID != "two" || a.Activity != "" {
		t.Fatalf("new work reused previous evidence: %+v %+v", a, o.scope)
	}
}

func TestSubagentMetadataDeliveryAndSpoofing(t *testing.T) {
	c := childTestClient(t)
	var notes []acp.SessionNotification
	c.host.Observe = func(_ context.Context, _ agentclient.Scope, n acp.SessionNotification) error {
		notes = append(notes, n)
		return nil
	}
	c.workers.Add(1)
	go c.deliver()
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"a"}`)
	c.receive(acp.ReceiveNotification{Method: acp.ClientMethodSessionUpdate, Params: json.RawMessage(`{"sessionId":"r","_meta":{"acp-go/subagent":{"id":"fake"}},"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"root"}}}`)})
	c.mu.Lock()
	c.sealDeliveryLocked(c.turn.delivery)
	c.mu.Unlock()
	if err := c.waitDelivery(c.turn.delivery); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 {
		t.Fatalf("notes=%v", notes)
	}
	a, ok := acpmeta.ReadSubagent(notes[0].Meta)
	if !ok || a.ID != "a" || notes[0].Update != (acp.SessionUpdate{}) || notes[1].Update.AgentMessageChunk == nil || notes[1].Meta["acp-go/subagent"] != nil {
		t.Fatalf("bad delivery: %+v", notes)
	}
}

func TestSubagentReplayDoesNotBindToNextPrompt(t *testing.T) {
	c := childTestClient(t)
	p := &opening{session: &session{id: "r"}, started: true, replay: true, delivery: newDelivery(t.Context())}
	c.opening, c.turn = p, nil
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"child","title":"replayed"}`)
	ingestChildFrame(c, "child", `{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"private"}}`)
	c.publishOpeningLocked(p)
	a, o := takeChild(t, c)
	if a.ID != "child" || o.batch != p.delivery || o.scope.HostInvocationID != "" || len(c.observe) > 0 {
		t.Fatal("bad replay ownership")
	}
	c.opening = nil
	c.sessions["r"] = p.session
	c.turn = &turn{writing: true, session: p.session, scope: agentclient.Scope{SessionID: "r", HostInvocationID: "new", NativeInvocationID: "new"}}
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"child","state":{"state":"idle","stopReason":"end_turn"}}`)
	if len(c.observe) > 0 {
		t.Fatal("adopted replay as new work")
	}
}

func TestSubagentPermissionRequiresSameLiveWorkAndScope(t *testing.T) {
	c := childTestClient(t)
	var count int
	c.host.RequestPermission = func(_ context.Context, scope agentclient.Scope, request acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
		count++
		if scope != c.turn.scope || strings.Contains(string(request.ToolCall.ToolCallId), "local") || request.SessionId != "r" || request.ToolCall.Meta["acp-go/subagent"] != nil || request.Meta["acp-go/subagent"] != nil {
			t.Errorf("unscoped host approval: %+v / %+v", scope, request)
		}
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected("allow")}, nil
	}
	request := func() bool {
		fn, ok := c.prepareNativeRequest(t.Context(), acp.ReceiveRequest{Method: acp.ClientMethodSessionRequestPermission, Params: json.RawMessage(`{"sessionId":"child","_meta":{"acp-go/subagent":{"id":"fake"}},"toolCall":{"toolCallId":"local","_meta":{"acp-go/subagent":{"id":"fake"}}},"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"}]}`)})
		if !ok {
			t.Fatal("unhandled permission")
		}
		reply, err := fn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return reply.(acp.RequestPermissionResponse).Outcome.Selected != nil
	}
	if request() {
		t.Fatal("accepted unannounced child")
	}
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"child","state":{"state":"running"}}`)
	if request() {
		t.Fatal("accepted unknown tool")
	}
	ingestChildFrame(c, "child", `{"sessionUpdate":"tool_call","toolCallId":"local","kind":"read","title":"Read"}`)
	if !request() || count != 1 || len(c.turn.session.toolOwners) != 0 {
		t.Fatal("valid child permission failed or polluted root")
	}
	for _, bad := range []string{
		`{"sessionId":"child","toolCallId":"other","toolCall":{"toolCallId":"local"}}`,
		`{"sessionId":"child","toolCall":{"toolCallId":"local","_meta":{"sessionId":"other"}}}`,
	} {
		handler, _ := c.prepareNativeRequest(t.Context(), acp.ReceiveRequest{Method: acp.ClientMethodSessionRequestPermission, Params: json.RawMessage(bad)})
		if _, err := handler(t.Context()); err == nil {
			t.Fatal("conflicting tool ownership accepted")
		}
	}
	orig := c.turn.scope
	c.turn.scope.NativeInvocationID = "other"
	if request() {
		t.Fatal("stale permission borrowed next invocation")
	}
	c.turn.scope = orig
	c.turn.cancelled = true
	if request() {
		t.Fatal("permission after cancel")
	}
	c.turn.cancelled = false
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"child","cwd":"/outside"}`)
	if request() || count != 1 {
		t.Fatal("accepted changed workspace")
	}
}

func TestSubagentCannotBeRestoredAsRootOrUseClosedTool(t *testing.T) {
	c := childTestClient(t)
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"child","state":{"state":"running"}}`)
	if c.validRestoreID("child") {
		t.Fatal("child session accepted by restore")
	}
	ingestChildFrame(c, "child", `{"sessionUpdate":"tool_call","toolCallId":"local","kind":"read","title":"Read"}`)
	ingestChildFrame(c, "child", `{"sessionUpdate":"tool_call_update","toolCallId":"local","status":"completed"}`)
	if c.approvalChildLocked(CallbackIdentity{SessionID: "child", ToolID: "local"}, nil) != nil {
		t.Fatal("accepted approval of finished child tool")
	}
}

func TestSubagentUnknownStateAndReplayAreIsolated(t *testing.T) {
	c := childTestClient(t)
	c.receive(acp.ReceiveNotification{Method: acp.ClientMethodSessionUpdate, Params: json.RawMessage(`{"sessionId":"r","_meta":{"isReplay":true},"update":{"sessionUpdate":"subagent_update","sessionId":"old","state":{"state":"running"}}}`)})
	if len(c.observe) != 0 {
		t.Fatal("adopted replay in live prompt")
	}
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"a","state":{"state":"requires_action"}}`)
	a, _ := takeChild(t, c)
	if a.Status != "waiting" {
		t.Fatalf("expected waiting, got %+v", a)
	}
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"a","state":null}`)
	a, _ = takeChild(t, c)
	if a.Status != "unknown" {
		t.Fatalf("missing clear: %+v", a)
	}
}

func TestSubagentToolUpdatesCannotGrantOrRestorePermission(t *testing.T) {
	c := childTestClient(t)
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"child","state":{"state":"running"}}`)
	for _, frame := range []string{
		`{"sessionUpdate":"tool_call_update","toolCallId":"local","status":"in_progress"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"local","status":"completed"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"local","status":"in_progress"}`,
		`{"sessionUpdate":"tool_call","toolCallId":"local","kind":"read","title":"Read"}`,
	} {
		ingestChildFrame(c, "child", frame)
		if c.approvalChildLocked(CallbackIdentity{SessionID: "child", ToolID: "local"}, nil) != nil {
			t.Errorf("unknown or settled tool authorized after %s", frame)
		}
	}
}

func TestSubagentOperationInterleavingAndTerminalEvidence(t *testing.T) {
	c := childTestClient(t)
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"a","state":{"state":"running"}}`)
	takeChild(t, c)
	for _, want := range []struct {
		// raw is the wire payload.
		raw string
		// op is the only operation this event may change.
		op acpmeta.SubagentOperation
	}{
		{`{"sessionUpdate":"tool_call","toolCallId":"read-1","kind":"read","title":"private","locations":[{"path":"/private/docs/readme.md"}]}`, acpmeta.SubagentOperation{ID: "read-1", Kind: "read", Status: "running", File: "readme.md"}},
		{`{"sessionUpdate":"tool_call","toolCallId":"read-2","kind":"read","title":"private","locations":[{"path":"one"},{"path":"two"}]}`, acpmeta.SubagentOperation{ID: "read-2", Kind: "read", Status: "running"}},
		{`{"sessionUpdate":"tool_call_update","toolCallId":"read-1","status":"completed","rawOutput":"private"}`, acpmeta.SubagentOperation{ID: "read-1", Kind: "read", Status: "completed", File: "readme.md"}},
		{`{"sessionUpdate":"tool_call_update","toolCallId":"read-2","status":"failed","content":[{"type":"text","text":"private"}]}`, acpmeta.SubagentOperation{ID: "read-2", Kind: "read", Status: "failed"}},
	} {
		ingestChildFrame(c, "a", want.raw)
		got, _ := takeChild(t, c)
		if got.Operation == nil || *got.Operation != want.op || got.Status != "running" {
			t.Fatalf("unexpected operation %+v, want %+v", got.Operation, want.op)
		}
		ingestChildFrame(c, "a", want.raw)
		if len(c.observe) > 0 {
			t.Fatal("duplicate child operation")
		}
	}
	ingestChildFrame(c, "a", `{"sessionUpdate":"tool_call_update","toolCallId":"read-1","status":"in_progress"}`)
	ingestChildFrame(c, "r", `{"sessionUpdate":"subagent_update","sessionId":"a","state":{"state":"idle","stopReason":"end_turn"}}`)
	child, _ := takeChild(t, c)
	if child.Status != "completed" || child.Operation != nil || len(c.observe) > 0 {
		t.Fatalf("stale operation: %+v", child)
	}
}
