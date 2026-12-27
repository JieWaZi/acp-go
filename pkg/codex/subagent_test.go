package codex

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
)

func subagentTurn(t *testing.T) (*Client, *turn) {
	t.Helper()
	c, owner := newEarlyEvidenceOwner(t)
	c.host.Observe = func(context.Context, agentclient.Scope, acp.SessionNotification) error { return nil }
	owner.input.HostInvocationID = "host"
	c.bindTurnLocked(owner, "turn-1")
	return c, owner
}

func subagentItems(t *testing.T, owner *turn) []acpmeta.Subagent {
	t.Helper()
	var children []acpmeta.Subagent
	for len(owner.updates) > 0 {
		n := (<-owner.updates).notification
		if child, ok := acpmeta.ReadSubagent(n.Meta); ok {
			body, _ := json.Marshal(n)
			if strings.Contains(string(body), "private") {
				t.Fatalf("private payload forwarded: %s", body)
			}
			children = append(children, child)
		}
	}
	if owner.outcome.DeliveryError != nil {
		t.Fatal(owner.outcome.DeliveryError)
	}
	return children
}

func TestCodexSubagentPartialWaitAndActivity(t *testing.T) {
	c, owner := subagentTurn(t)
	for _, line := range []string{
		`{"type":"subAgentActivity","id":"activity","agentThreadId":"a","agentPath":"/root/check","kind":"started","model":"fast"}`,
		`{"type":"subAgentActivity","id":"self","agentThreadId":"thread-1","kind":"started"}`,
		`{"type":"subAgentActivity","id":"root","agentThreadId":"root-alias","agentPath":"/root","kind":"started"}`,
		`{"type":"collabAgentToolCall","id":"dispatch","tool":"spawnAgent","senderThreadId":"thread-1","receiverThreadIds":["b"],"agentsStates":{"b":{"status":"running"}},"prompt":"private input"}`,
		`{"type":"collabAgentToolCall","id":"wait","tool":"wait","senderThreadId":"thread-1","receiverThreadIds":["a","b","nope"],"agentsStates":{"a":{"status":"completed","message":"verified"},"nope":{"status":"notFound"},"unrelated":{"status":"completed"}}}`,
		`{"type":"subAgentActivity","id":"activity","agentThreadId":"a","agentPath":"/root/check","kind":"started"}`,
		`{"type":"collabAgentToolCall","id":"wrong","tool":"spawnAgent","senderThreadId":"other","receiverThreadIds":["foreign"]}`,
	} {
		c.receiveLocked("item/completed", []byte(`{"threadId":"thread-1","turnId":"turn-1","item":`+line+`}`))
	}
	children := subagentItems(t, owner)
	if len(children) != 3 || children[0].ID != "a" || children[0].Status != "starting" || children[0].Name != "check" || children[0].Model != "fast" ||
		children[1].ID != "b" || children[1].Status != "running" || children[1].ToolCallID != "dispatch" ||
		children[2].ID != "a" || children[2].Status != "completed" || children[2].Result != "verified" {
		t.Fatalf("per-target states = %+v", children)
	}
	if owner.tools["wait"] != acp.ToolCallStatusCompleted {
		t.Fatal("lost native audit tool")
	}
}

func TestCodexSubagentIsolatesNestedToolsAndLateResult(t *testing.T) {
	c, owner := subagentTurn(t)
	c.receiveLocked("item/completed", []byte(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"collabAgentToolCall","id":"launch","tool":"spawnAgent","receiverThreadIds":["child"]}}`))
	c.receiveLocked("turn/started", []byte(`{"threadId":"child","turn":{"id":"ct","status":"inProgress"}}`))
	c.receiveLocked("item/started", []byte(`{"threadId":"child","turnId":"ct","item":{"id":"launch","type":"commandExecution","command":"private args"}}`))
	c.receiveLocked("item/completed", []byte(`{"threadId":"child","turnId":"ct","item":{"id":"launch","type":"collabAgentToolCall","tool":"spawnAgent","senderThreadId":"child","receiverThreadIds":["nested"]}}`))
	c.receiveLocked("item/agentMessage/delta", []byte(`{"threadId":"child","turnId":"ct","delta":"private delta"}`))
	c.receiveLocked("item/reasoning/textDelta", []byte(`{"threadId":"child","turnId":"ct","delta":"private reasoning"}`))
	c.receiveLocked("thread/tokenUsage/updated", []byte(`{"threadId":"child","turnId":"ct","tokenUsage":{"total":{"inputTokens":32,"totalTokens":32}}}`))
	children := subagentItems(t, owner)
	if len(children) < 3 || children[len(children)-1].ParentID != "child" || children[len(children)-1].ID != "nested" {
		t.Fatalf("nested observations: %+v", children)
	}
	var activity bool
	for _, child := range children {
		activity = activity || child.Activity == "execute"
	}
	if !activity || owner.outcome.ObservedOutput || owner.outcome.Turn.Usage != nil || len(owner.tools) != 1 {
		t.Fatalf("child leaked into parent: %+v, %+v", children, owner.outcome)
	}
	done := make(chan struct{}, 1)
	c.host.Observe = func(_ context.Context, scope agentclient.Scope, n acp.SessionNotification) error {
		child, ok := acpmeta.ReadSubagent(n.Meta)
		if !ok || child.ID != "child" || child.Status != "completed" || child.Result != "summary" || scope.HostInvocationID != "host" || scope.NativeInvocationID != owner.outcome.Turn.InvocationID {
			t.Errorf("late update: %+v %+v", scope, child)
		}
		done <- struct{}{}
		return nil
	}
	close(owner.observerDone)
	owner.finishing = true
	owner.session.active = &turn{session: owner.session, input: agentclient.PromptSubmission{HostInvocationID: "next"}}
	c.mu.Lock()
	c.receiveLocked("turn/completed", []byte(`{"threadId":"child","turn":{"id":"ct","status":"completed","items":[{"id":"final","type":"agentMessage","phase":"final_answer","text":"summary"}]}}`))
	c.mu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("late child result missing")
	}
}

func TestCodexSubagentResumeAndSparseWaitReplay(t *testing.T) {
	c, owner := subagentTurn(t)
	item := func(method, line string) {
		c.receiveLocked(method, []byte(`{"threadId":"thread-1","turnId":"turn-1","item":`+line+`}`))
	}
	const launch = `{"type":"collabAgentToolCall","id":"spawn","tool":"spawnAgent","receiverThreadIds":["worker"],"agentsStates":{"worker":{"status":"running"}}}`
	const resume = `{"type":"collabAgentToolCall","id":"resume","tool":"resumeAgent","receiverThreadIds":["worker"],"agentsStates":{"worker":{"status":"running"}}}`
	item("item/completed", launch)
	item("item/started", `{"type":"collabAgentToolCall","id":"wait","tool":"wait","receiverThreadIds":["worker"]}`)
	item("item/completed", `{"type":"collabAgentToolCall","id":"wait","tool":"wait","receiverThreadIds":[],"agentsStates":{"worker":{"status":"completed","message":"v1"},"foreign":{"status":"completed"}}}`)
	item("item/completed", resume)
	item("item/completed", launch)
	item("item/completed", resume)
	children := subagentItems(t, owner)
	if len(children) != 3 || children[1].Status != "completed" || children[1].Result != "v1" || children[2].RunID != "resume" || children[2].Status != "running" || children[2].Result != "" || children[2].ToolCallID != "resume" {
		t.Fatalf("resume or replay ownership: %+v", children)
	}
}

func TestCodexSubagentAwaitingApprovalAndFinalItem(t *testing.T) {
	c, owner := subagentTurn(t)
	c.receiveLocked("item/completed", []byte(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"subAgentActivity","id":"start","agentThreadId":"worker","kind":"started"}}`))
	c.receiveLocked("turn/started", []byte(`{"threadId":"worker","turn":{"id":"ct","status":"inProgress"}}`))
	c.receiveLocked("thread/status/changed", []byte(`{"threadId":"worker","status":{"type":"active","activeFlags":["waitingOnApproval"]}}`))
	c.receiveLocked("item/completed", []byte(`{"threadId":"worker","turnId":"wrong","item":{"type":"agentMessage","phase":"final_answer","text":"private foreign"}}`))
	c.receiveLocked("item/completed", []byte(`{"threadId":"worker","turnId":"ct","item":{"type":"agentMessage","phase":"final_answer","text":"reviewed"}}`))
	c.receiveLocked("turn/completed", []byte(`{"threadId":"worker","turn":{"id":"ct","status":"completed"}}`))
	children := subagentItems(t, owner)
	if len(children) != 4 || children[2].Status != "waiting" || children[3].Status != "completed" || children[3].Result != "reviewed" {
		t.Fatalf("child state and final item: %+v", children)
	}
}

func TestCodexSubagentConfirmedSendInputStartsFreshRun(t *testing.T) {
	c, owner := subagentTurn(t)
	item := func(method, line string) {
		c.receiveLocked(method, []byte(`{"threadId":"thread-1","turnId":"turn-1","item":`+line+`}`))
	}
	const send = `{"type":"collabAgentToolCall","id":"send","tool":"sendInput","receiverThreadIds":["worker"],"agentsStates":{"worker":{"status":"running"}}}`
	item("item/completed", `{"type":"collabAgentToolCall","id":"spawn","tool":"spawnAgent","receiverThreadIds":["worker"]}`)
	c.receiveLocked("turn/started", []byte(`{"threadId":"worker","turn":{"id":"old","status":"inProgress"}}`))
	c.receiveLocked("turn/completed", []byte(`{"threadId":"worker","turn":{"id":"old","status":"completed","items":[{"type":"agentMessage","phase":"final_answer","text":"v1"}]}}`))
	subagentItems(t, owner)
	item("item/completed", `{"type":"collabAgentToolCall","id":"wait-old","tool":"wait","receiverThreadIds":["worker"],"agentsStates":{"worker":{"status":"running"}}}`)
	item("item/completed", `{"type":"collabAgentToolCall","id":"failed","tool":"sendInput","status":"failed","receiverThreadIds":["worker"],"agentsStates":{"worker":{"status":"running"}}}`)
	item("item/completed", `{"type":"collabAgentToolCall","id":"unconfirmed","tool":"sendInput","receiverThreadIds":["worker"]}`)
	item("item/started", send)
	if events := subagentItems(t, owner); len(events) != 0 {
		t.Fatalf("unconfirmed restart: %+v", events)
	}
	item("item/completed", send)
	c.receiveLocked("turn/started", []byte(`{"threadId":"worker","turn":{"id":"old","status":"inProgress"}}`))
	c.receiveLocked("turn/completed", []byte(`{"threadId":"worker","turn":{"id":"old","status":"failed"}}`))
	c.receiveLocked("turn/started", []byte(`{"threadId":"worker","turn":{"id":"new","status":"inProgress"}}`))
	item("item/completed", `{"type":"collabAgentToolCall","id":"steer","tool":"sendInput","receiverThreadIds":["worker"],"agentsStates":{"worker":{"status":"running"}}}`)
	c.receiveLocked("turn/completed", []byte(`{"threadId":"worker","turn":{"id":"new","status":"completed","items":[{"type":"agentMessage","phase":"final_answer","text":"v2"}]}}`))
	item("item/completed", send)
	events := subagentItems(t, owner)
	if len(events) != 2 || events[0].RunID != "send" || events[0].ToolCallID != "send" || events[0].Status != "running" || events[0].Result != "" ||
		events[1].RunID != "send" || events[1].Status != "completed" || events[1].Result != "v2" {
		t.Fatalf("sendInput observations: %+v", events)
	}
}

func TestCodexSubagentOperationDetailsAndFailure(t *testing.T) {
	c, owner := subagentTurn(t)
	c.receiveLocked("item/completed", []byte(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"collabAgentToolCall","id":"dispatch","tool":"spawnAgent","receiverThreadIds":["child"],"prompt":"private"}}`))
	c.receiveLocked("turn/started", []byte(`{"threadId":"child","turn":{"id":"ct","status":"inProgress"}}`))
	subagentItems(t, owner)
	const edit = `{"threadId":"child","turnId":"ct","item":{"id":"local","type":"fileChange","changes":[{"path":"/private/app.go","diff":"private"}]}}`
	c.receiveLocked("item/started", []byte(edit))
	c.receiveLocked("item/completed", []byte(edit))
	c.receiveLocked("item/completed", []byte(edit))
	c.receiveLocked("item/completed", []byte(`{"threadId":"child","turnId":"ct","item":{"id":"cmd","type":"commandExecution","command":"private","exitCode":1,"commandActions":[{"type":"read","path":"/private/README","command":"private"}]}}`))
	c.receiveLocked("turn/completed", []byte(`{"threadId":"child","turn":{"id":"ct","status":"failed","error":{"message":"limit reached","additionalDetails":"private"}}}`))
	got := subagentItems(t, owner)
	if len(got) != 4 || got[3].Status != "failed" || got[3].Failure != "limit reached" || got[3].Operation != nil {
		t.Fatalf("missing details %+v", got)
	}
	for i, want := range []acpmeta.SubagentOperation{
		{ID: "local", Kind: "edit", Status: "running", File: "app.go"},
		{ID: "local", Kind: "edit", Status: "completed", File: "app.go"},
		{ID: "cmd", Kind: "read", Status: "failed", File: "README"},
	} {
		if got[i].Operation == nil || *got[i].Operation != want {
			t.Fatalf("operation %d: %+v", i, got[i].Operation)
		}
	}
}

func TestCodexSubagentRecoveryFromTurnItems(t *testing.T) {
	c, owner := subagentTurn(t)
	c.receiveLocked("item/completed", []byte(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"collabAgentToolCall","id":"spawn","tool":"spawnAgent","receiverThreadIds":["child"]}}`))
	c.receiveLocked("turn/started", []byte(`{"threadId":"child","turn":{"id":"ct","status":"inProgress"}}`))
	subagentItems(t, owner)
	c.receiveLocked("turn/completed", []byte(`{"threadId":"child","turn":{"id":"ct","status":"completed","items":[{"type":"commandExecution","id":"read","status":"completed","command":"private","commandActions":[{"type":"read","path":"private/main.go"}]},{"type":"fileChange","id":"pending","status":"inProgress"},{"type":"agentMessage","phase":"final_answer","text":"reviewed"}]}}`))
	got := subagentItems(t, owner)
	if len(got) != 2 || got[0].Operation == nil || got[0].Operation.File != "main.go" || got[0].Operation.Status != "completed" || got[1].Result != "reviewed" || got[1].Operation != nil {
		t.Fatalf("bad recovered operations %+v", got)
	}
}

func TestCodexSubagentWaitBeforeChildTurnOutcome(t *testing.T) {
	c, owner := subagentTurn(t)
	c.receiveLocked("item/completed", []byte(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"collabAgentToolCall","id":"spawn","tool":"spawnAgent","receiverThreadIds":["child"]}}`))
	c.receiveLocked("turn/started", []byte(`{"threadId":"child","turn":{"id":"ct","status":"inProgress"}}`))
	c.receiveLocked("item/completed", []byte(`{"threadId":"child","turnId":"ct","item":{"type":"agentMessage","phase":"final_answer","text":"verified"}}`))
	subagentItems(t, owner)
	c.receiveLocked("item/completed", []byte(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"collabAgentToolCall","id":"wait","tool":"wait","receiverThreadIds":["child"],"agentsStates":{"child":{"status":"completed"}}}}`))
	c.receiveLocked("turn/completed", []byte(`{"threadId":"child","turn":{"id":"ct","status":"failed","items":[{"type":"commandExecution","id":"foreign","status":"failed"}]}}`))
	c.receiveLocked("turn/completed", []byte(`{"threadId":"child","turn":{"id":"wrong","status":"completed","items":[{"type":"commandExecution","id":"foreign","status":"completed"}]}}`))
	c.receiveLocked("turn/completed", []byte(`{"threadId":"child","turn":{"id":"ct","status":"completed","items":[{"type":"commandExecution","id":"only","status":"completed"}]}}`))
	c.receiveLocked("turn/completed", []byte(`{"threadId":"child","turn":{"id":"ct","status":"completed","items":[{"type":"commandExecution","id":"replay","status":"completed"}]}}`))
	got := subagentItems(t, owner)
	if len(got) != 2 || got[0].Result != "verified" || got[1].Operation == nil || got[1].Operation.ID != "only" || got[1].Status != "completed" || got[1].Result != "verified" {
		t.Fatalf("late tool or answer lost: %+v", got)
	}
}

func TestCodexSubagentNestedWaitUsesStartedTargets(t *testing.T) {
	c, owner := subagentTurn(t)
	c.receiveLocked("item/completed", []byte(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"collabAgentToolCall","id":"dispatch","tool":"spawnAgent","receiverThreadIds":["a"]}}`))
	c.receiveLocked("turn/started", []byte(`{"threadId":"a","turn":{"id":"ta","status":"inProgress"}}`))
	c.receiveLocked("item/completed", []byte(`{"threadId":"a","turnId":"ta","item":{"type":"collabAgentToolCall","id":"childdispatch","tool":"spawnAgent","senderThreadId":"a","receiverThreadIds":["b"],"agentsStates":{"b":{"status":"running"}}}}`))
	c.receiveLocked("item/started", []byte(`{"threadId":"a","turnId":"ta","item":{"type":"collabAgentToolCall","id":"wait-b","tool":"wait","senderThreadId":"a","receiverThreadIds":["b"]}}`))
	c.receiveLocked("item/completed", []byte(`{"threadId":"a","turnId":"ta","item":{"type":"collabAgentToolCall","id":"wait-b","tool":"wait","senderThreadId":"foreign","agentsStates":{"b":{"status":"failed"}}}}`))
	c.receiveLocked("item/completed", []byte(`{"threadId":"a","turnId":"ta","item":{"type":"collabAgentToolCall","id":"wait-b","tool":"wait","senderThreadId":"a","agentsStates":{"b":{"status":"completed","message":"done"}}}}`))
	for _, x := range subagentItems(t, owner) {
		if x.ParentID == "a" && x.ID == "b" && x.Status == "completed" && x.Result == "done" {
			return
		}
	}
	t.Fatal("nested completion missing")
}

func TestCodexSubagentNestedWaitAcrossResume(t *testing.T) {
	c, o := subagentTurn(t)
	c.receiveLocked("item/completed", []byte(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"collabAgentToolCall","id":"dispatch","tool":"spawnAgent","receiverThreadIds":["a"]}}`))
	c.receiveLocked("turn/started", []byte(`{"threadId":"a","turn":{"id":"ta","status":"inProgress"}}`))
	send := func(m, i string) {
		c.receiveLocked(m, []byte(`{"threadId":"a","turnId":"ta","item":{"type":"collabAgentToolCall","senderThreadId":"a",`+i+`}}`))
	}
	send("item/completed", `"id":"launch","tool":"spawnAgent","receiverThreadIds":["b"],"agentsStates":{"b":{"status":"running"}}`)
	send("item/started", `"id":"wait-old","tool":"wait","receiverThreadIds":["b"]`)
	send("item/started", `"id":"wait-explicit","tool":"wait","receiverThreadIds":["b"]`)
	send("item/completed", `"id":"prior","tool":"wait","receiverThreadIds":["b"],"agentsStates":{"b":{"status":"running"}}`)
	c.receiveLocked("turn/started", []byte(`{"threadId":"b","turn":{"id":"tb","status":"inProgress"}}`))
	c.receiveLocked("turn/completed", []byte(`{"threadId":"b","turn":{"id":"tb","status":"completed"}}`))
	send("item/completed", `"id":"resume","tool":"resumeAgent","receiverThreadIds":["b"],"agentsStates":{"b":{"status":"running"}}`)
	subagentItems(t, o)
	send("item/completed", `"id":"wait-old","tool":"wait","agentsStates":{"b":{"status":"completed","message":"old result"}}`)
	send("item/completed", `"id":"wait-explicit","tool":"wait","receiverThreadIds":["b"],"agentsStates":{"b":{"status":"completed","message":"repeated target"}}`)
	send("item/completed", `"id":"prior","tool":"wait","receiverThreadIds":["b"],"agentsStates":{"b":{"status":"failed"}}`)
	if got := subagentItems(t, o); len(got) != 0 {
		t.Fatalf("old wait settled new run: %+v", got)
	}
}

func TestCodexSubagentRootForeignCompletion(t *testing.T) {
	c, o := subagentTurn(t)
	send := func(m, i string) {
		c.receiveLocked(m, []byte(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"collabAgentToolCall",`+i+`}}`))
	}
	send("item/completed", `"id":"launch","tool":"spawnAgent","receiverThreadIds":["b"],"agentsStates":{"b":{"status":"running"}}`)
	send("item/started", `"id":"wait-old","tool":"wait","receiverThreadIds":["b"]`)
	subagentItems(t, o)
	send("item/completed", `"id":"wait-old","tool":"wait","senderThreadId":"foreign","agentsStates":{"b":{"status":"failed"}}`)
	send("item/completed", `"id":"wait-old","tool":"wait","senderThreadId":"thread-1","agentsStates":{"b":{"status":"completed","message":"real result"}}`)
	if got := subagentItems(t, o); len(got) != 1 || got[0].Result != "real result" {
		t.Fatalf("real wait lost: %+v", got)
	}
}
