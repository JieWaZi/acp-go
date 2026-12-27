package claude

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/claude/protocol"
)

func claudeSubagentSession() *session {
	c := &Client{}
	c.host.Observe = func(context.Context, agentclient.Scope, acp.SessionNotification) error { return nil }
	return &session{client: c, id: "session", open: true, changed: make(chan struct{}), tools: make(map[string]*toolRecord), nativeTasks: make(map[string]*taskRecord), current: &invocation{scope: agentclient.Scope{SessionID: "session", NativeInvocationID: "first", HostInvocationID: "host"}}}
}

func claudeSubagentFrames(t *testing.T, s *session, lines ...string) []acpmeta.Subagent {
	t.Helper()
	first := len(s.deliveries)
	for _, line := range lines {
		frame, err := protocol.DecodeMessage([]byte(line))
		if err != nil {
			t.Fatal(err)
		}
		s.receive(frame)
	}
	var children []acpmeta.Subagent
	for _, d := range s.deliveries[first:] {
		n := d.notification
		if n.Update.AgentMessageChunk != nil || n.Update.AgentThoughtChunk != nil || n.Update.UsageUpdate != nil {
			t.Fatalf("child leaked into root: %+v", n.Update)
		}
		if child, ok := acpmeta.ReadSubagent(n.Meta); ok {
			body, _ := json.Marshal(child)
			if strings.Contains(string(body), "private") || d.scope.NativeInvocationID != "first" {
				t.Fatalf("unsafe or misrouted: %+v %s", d.scope, body)
			}
			children = append(children, child)
		}
	}
	return children
}

func TestClaudeSubagentEarlyToolAndBackgroundResume(t *testing.T) {
	s := claudeSubagentSession()
	s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: "launch", Name: "Agent", Input: []byte(`{"subagent_type":"Explore","description":"check","prompt":"private"}`)})
	s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: "same", Name: "Bash"})
	children := claudeSubagentFrames(t, s,
		`{"type":"assistant","parent_tool_use_id":"launch","agent_id":"child","message":{"model":"haiku","usage":{"input_tokens":50},"content":[{"type":"text","text":"private reply"},{"type":"tool_use","id":"same","name":"Read","input":{"path":"private"}}]}}`,
		`{"type":"system","subtype":"task_started","task_type":"local_agent","is_backgrounded":true,"task_id":"child","run_id":"z","tool_use_id":"launch"}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"launch","content":"private launch receipt"}]},"tool_use_result":{"agentId":"child","status":"async_launched"}}`,
		`{"type":"user","parent_tool_use_id":"launch","message":{"content":[{"type":"tool_result","tool_use_id":"same","content":"private read"}]}}`,
		`{"type":"system","subtype":"task_progress","task_id":"child","run_id":"z","last_tool_name":"Grep","summary":"private interim"}`)
	if len(children) < 4 || children[0].ID != "child" || !children[0].ChildTool || children[0].Activity != "read" || children[0].ToolCallID != "launch" || children[0].Model != "haiku" ||
		children[1].RunID != "" || children[1].Role != "Explore" || children[len(children)-1].Activity != "Grep" {
		t.Fatalf("child activity: %+v", children)
	}
	for _, child := range children {
		if child.Status == "completed" || child.RunID != "" {
			t.Fatalf("launch receipt reported completion: %+v", child)
		}
	}
	if s.current.outcome.ObservedOutput || s.current.outcome.Turn.Usage != nil {
		t.Fatal("child counted as main output")
	}
	if root := s.permissionToolLocked(s.current, protocol.CanUseToolControlRequest{ToolUseID: "same", ToolName: "Bash"}); root != nil {
		t.Fatal("ambiguous permission selected an owner")
	}
	s.current = &invocation{scope: agentclient.Scope{SessionID: s.id, NativeInvocationID: "next"}}
	children = claudeSubagentFrames(t, s,
		`{"type":"system","subtype":"task_notification","task_id":"child","run_id":"z","status":"stopped"}`,
		`{"type":"system","subtype":"task_started","task_type":"local_agent","task_id":"child","run_id":"a","tool_use_id":"launch"}`,
		`{"type":"system","subtype":"task_notification","task_id":"child","run_id":"z","status":"failed"}`,
		`{"type":"system","subtype":"task_notification","task_id":"child","run_id":"a","status":"completed","summary":"verified"}`,
		`{"type":"system","subtype":"task_progress","task_id":"child","run_id":"a","last_tool_name":"Read"}`)
	if len(children) != 3 || children[0].Status != "cancelled" || children[1].RunID != "a" || children[1].Status != "running" || children[2].Status != "completed" || children[2].Result != "verified" {
		t.Fatalf("run identity: %+v", children)
	}
}

func TestClaudeSubagentRejectsNonagentsAndLinksNestedTask(t *testing.T) {
	s := claudeSubagentSession()
	for _, name := range []string{"Bash", "Monitor", "Task", "Agent"} {
		s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: name, Name: name})
	}
	children := claudeSubagentFrames(t, s,
		`{"type":"system","subtype":"task_started","task_id":"na","tool_use_id":"Bash","task_type":"local_bash"}`,
		`{"type":"system","subtype":"task_started","task_id":"na2","tool_use_id":"Monitor","task_type":"monitor"}`,
		`{"type":"system","subtype":"task_started","task_id":"shh","tool_use_id":"Agent","task_type":"local_agent","skip_transcript":true}`,
		`{"type":"system","subtype":"task_started","task_id":"alone","task_type":"local_agent"}`,
		`{"type":"system","subtype":"task_started","task_id":"agent","tool_use_id":"Task","task_type":"local_agent"}`,
		`{"type":"system","subtype":"task_started","task_id":"nested","parent_task_id":"agent","task_type":"local_agent","subagent_type":"Explore"}`,
		`{"type":"system","subtype":"task_progress","task_id":"unrelated","parent_task_id":"agent"}`)
	if len(children) != 2 || children[0].ID != "agent" || children[1].ID != "nested" || children[1].ParentID != "agent" || children[1].Role != "Explore" {
		t.Fatalf("agent classification: %+v", children)
	}
}

func TestClaudeSubagentForegroundResultRequiresStructuredIdentity(t *testing.T) {
	s := claudeSubagentSession()
	for _, id := range []string{"one", "two"} {
		s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: id, Name: "Agent"})
	}
	children := claudeSubagentFrames(t, s,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"one","content":"raw private"}]},"tool_use_result":{"agentId":"worker","status":"completed","resolvedModel":"fast","content":[{"type":"text","text":"finished"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"two","content":"agentId: private"}]}}`)
	if len(children) != 2 || children[0].ID != "worker" || children[0].Result != "finished" || children[0].Model != "fast" || children[0].Status != "completed" || !children[1].DelegationOnly || children[1].Status != "delegated" {
		t.Fatalf("foreground observations: %+v", children)
	}
}

func TestClaudeSubagentAsyncReceiptCanRouteNotificationButNotPermission(t *testing.T) {
	s := claudeSubagentSession()
	s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: "one", Name: "Agent"})
	children := claudeSubagentFrames(t, s,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"one","content":"raw private"}]},"tool_use_result":{"agentId":"async","status":"async_launched"}}`,
		`{"type":"system","subtype":"task_progress","task_id":"async","last_tool_name":"Read"}`)
	if len(children) != 2 || children[0].Status != "running" || children[1].Activity != "Read" {
		t.Fatalf("async launch: %+v", children)
	}
	if s.permissionToolLocked(s.current, protocol.CanUseToolControlRequest{AgentID: "async", ToolUseID: "unknown", ToolName: "Bash"}) != nil {
		t.Fatal("a result-only link granted authority")
	}
	s.current = nil
	children = claudeSubagentFrames(t, s, `{"type":"system","subtype":"task_notification","task_id":"async","status":"completed","summary":"ready"}`)
	if len(children) != 1 || children[0].Result != "ready" || children[0].ToolCallID != "one" {
		t.Fatalf("async result: %+v", children)
	}
}

func TestClaudeSubagentHiddenLaunchCannotSurfaceAsDelegation(t *testing.T) {
	s := claudeSubagentSession()
	s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: "hidden", Name: "Agent"})
	children := claudeSubagentFrames(t, s,
		`{"type":"system","subtype":"task_started","task_id":"hidden-task","tool_use_id":"hidden","task_type":"local_agent","ambient":true}`,
		`{"type":"assistant","parent_tool_use_id":"hidden","agent_id":"hidden-task","message":{"content":[{"type":"tool_use","id":"hidden-read","name":"Read"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"hidden","content":"private"}]}}`)
	if len(children) != 0 {
		t.Fatalf("hidden launch surfaced: %+v", children)
	}
	for _, d := range s.deliveries {
		if tool := d.notification.Update.ToolCall; tool != nil && tool.ToolCallId == "hidden-read" {
			t.Fatal("hidden activity surfaced as root tool")
		}
	}
}

func TestClaudeSubagentExplicitRelaunchChangesToolAndRejectsOldSidechain(t *testing.T) {
	s := claudeSubagentSession()
	for _, id := range []string{"old", "new"} {
		s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: id, Name: "Agent"})
	}
	children := claudeSubagentFrames(t, s,
		`{"type":"system","subtype":"task_started","task_id":"worker","run_id":"1","tool_use_id":"old","task_type":"local_agent"}`,
		`{"type":"system","subtype":"task_notification","task_id":"worker","run_id":"1","status":"completed"}`,
		`{"type":"system","subtype":"task_started","task_id":"worker","run_id":"2","tool_use_id":"new","task_type":"local_agent"}`,
		`{"type":"assistant","parent_tool_use_id":"old","agent_id":"worker","message":{"content":[{"type":"tool_use","id":"stale","name":"Read"}]}}`,
		`{"type":"system","subtype":"task_notification","task_id":"worker","run_id":"2","status":"failed"}`)
	if len(children) != 4 || children[2].RunID != "2" || children[2].ToolCallID != "new" || children[3].Status != "failed" || s.tools["stale"] != nil {
		t.Fatalf("relaunch: %+v", children)
	}
}

func TestClaudeSubagentDetailsPreserveTaskAndFailure(t *testing.T) {
	s := claudeSubagentSession()
	s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: "start", Name: "Agent", Input: []byte(`{"name":"Reader","description":"Audit files","prompt":"private"}`)})
	children := claudeSubagentFrames(t, s,
		`{"type":"system","subtype":"task_started","task_type":"local_agent","task_id":"worker","tool_use_id":"start"}`,
		`{"type":"system","subtype":"task_notification","task_id":"worker","status":"failed","summary":"No files found"}`)
	if len(children) != 2 || children[0].Name != "Reader" || children[0].Task != "Audit files" || children[1].Failure != "No files found" || children[1].Result != "" {
		t.Fatalf("bad task or failure: %+v", children)
	}
}

func TestClaudeSubagentMultiblockResult(t *testing.T) {
	s := claudeSubagentSession()
	s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: "one", Name: "Task", Input: []byte(`{"name":"Reader","description":"Audit files","prompt":"private"}`)})
	children := claudeSubagentFrames(t, s, `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"one","content":"private"}]},"tool_use_result":{"agentId":"worker","status":"completed","content":[{"type":"text","text":"line one"},{"type":"thinking","text":"private"},{"type":"text","text":"line two"}]}}`)
	if len(children) != 1 || children[0].Result != "line one\nline two" || children[0].Task != "Audit files" {
		t.Fatalf("missing child output %+v", children)
	}
}

func TestClaudeSubagentToolDetailsBeforeAndAfterTerminal(t *testing.T) {
	s := claudeSubagentSession()
	s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: "launch", Name: "Agent"})
	children := claudeSubagentFrames(t, s,
		`{"type":"system","subtype":"task_started","task_type":"local_agent","task_id":"child","tool_use_id":"launch"}`,
		`{"type":"assistant","parent_tool_use_id":"launch","agent_id":"child","message":{"content":[{"type":"tool_use","id":"edit","name":"Edit","input":{"file_path":"/private/main.go","new_string":"private"}}]}}`,
		`{"type":"user","parent_tool_use_id":"launch","message":{"content":[{"type":"tool_result","tool_use_id":"edit","is_error":true,"content":"private"}]}}`,
		`{"type":"system","subtype":"task_notification","task_id":"child","status":"completed","summary":"ok"}`)
	if len(children) != 4 || children[0].Operation != nil || children[3].Operation != nil || children[3].ChildTool {
		t.Fatalf("tool on unrelated frame %+v", children)
	}
	for i, status := range []string{"running", "failed"} {
		ch := children[i+1]
		if !ch.ChildTool || ch.Activity != "edit" || ch.Operation == nil || *ch.Operation != (acpmeta.SubagentOperation{ID: "edit", Kind: "edit", Status: status, File: "main.go"}) {
			t.Fatalf("bad operation %+v", ch.Operation)
		}
	}
}

func TestClaudeSubagentSuccessfulResultAfterTaskEnd(t *testing.T) {
	for _, status := range []string{"completed", "failed"} {
		s := claudeSubagentSession()
		s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: "launch", Name: "Agent"})
		claudeSubagentFrames(t, s,
			`{"type":"system","subtype":"task_started","task_id":"worker","tool_use_id":"launch","run_id":"t","task_type":"local_agent"}`,
			`{"type":"system","subtype":"task_updated","task_id":"worker","tool_use_id":"launch","run_id":"t","status":"`+status+`"}`)
		if s.nativeTasks["worker"].phase != taskEnded {
			t.Fatal("missing terminal receipt")
		}
		got := claudeSubagentFrames(t, s, `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"launch","content":"private"}]},"tool_use_result":{"agentId":"worker","status":"completed","content":[{"type":"text","text":"verified"}]}}`)
		if status == "failed" && len(got) != 0 || status == "completed" && (len(got) != 1 || got[0].Status != "completed" || got[0].Result != "verified" || got[0].RunID != "t") {
			t.Fatalf("late result after %s: %+v", status, got)
		}
	}
}

func TestClaudeSubagentRelaunchResultRequiresFreshDispatch(t *testing.T) {
	for _, dispatch := range []string{"old", "new"} {
		t.Run(dispatch, func(t *testing.T) {
			s := claudeSubagentSession()
			for _, id := range []string{"old", "new"} {
				s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: id, Name: "Agent"})
			}
			claudeSubagentFrames(t, s,
				`{"type":"system","subtype":"task_started","task_id":"worker","run_id":"1","tool_use_id":"old","task_type":"local_agent"}`,
				`{"type":"system","subtype":"task_notification","task_id":"worker","run_id":"1","status":"completed","summary":"first"}`,
				`{"type":"system","subtype":"task_started","task_id":"worker","run_id":"2","tool_use_id":"`+dispatch+`","task_type":"local_agent"}`)
			got := claudeSubagentFrames(t, s,
				`{"type":"system","subtype":"task_notification","task_id":"worker","run_id":"1","status":"failed","summary":"private"}`,
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"old"}]},"tool_use_result":{"agentId":"worker","status":"completed","content":[{"type":"text","text":"private"}]}}`)
			if len(got) != 0 {
				t.Fatalf("stale or ambiguous result settled a new run: %+v", got)
			}
			if dispatch == "new" {
				got = claudeSubagentFrames(t, s,
					`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"new"}]},"tool_use_result":{"agentId":"worker","status":"completed","content":[{"type":"text","text":"second"}]}}`)
				if len(got) != 1 || got[0].ID != "worker" || got[0].RunID != "2" || got[0].ToolCallID != "new" || got[0].Status != "completed" || got[0].Result != "second" {
					t.Fatalf("missing result for a fresh dispatch: %+v", got)
				}
			}
		})
	}
}

func TestClaudeSubagentPartialToolGainsFileWithoutRestart(t *testing.T) {
	s := claudeSubagentSession()
	s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: "launch", Name: "Agent"})
	claudeSubagentFrames(t, s, `{"type":"system","subtype":"task_started","task_id":"worker","tool_use_id":"launch","run_id":"r","task_type":"local_agent"}`)
	first := len(s.deliveries)
	const complete = `{"type":"assistant","parent_tool_use_id":"launch","agent_id":"worker","message":{"content":[{"type":"tool_use","id":"read","name":"Read","input":{"file_path":"/private/settings.go"}}]}}`
	got := claudeSubagentFrames(t, s,
		`{"type":"stream_event","parent_tool_use_id":"launch","agent_id":"worker","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"read","name":"Read","input":{}}}}`,
		`{"type":"assistant","parent_tool_use_id":"launch","agent_id":"worker","message":{"content":[{"type":"tool_use","id":"read","name":"Read","input":{"file_path":"https://private/untrusted"}}]}}`,
		complete, complete,
		`{"type":"user","parent_tool_use_id":"launch","message":{"content":[{"type":"tool_result","tool_use_id":"read","content":"private"}]}}`)
	if len(got) != 3 {
		t.Fatalf("expected start, file detail and result: %+v", got)
	}
	for i, want := range []acpmeta.SubagentOperation{
		{ID: "read", Kind: "read", Status: "running"},
		{ID: "read", Kind: "read", Status: "running", File: "settings.go"},
		{ID: "read", Kind: "read", Status: "completed", File: "settings.go"},
	} {
		child := got[i]
		if child.ID != "worker" || child.RunID != "r" || !child.ChildTool || child.Activity != "read" || child.Operation == nil || *child.Operation != want {
			t.Fatalf("snapshot %d: %+v operation %+v", i, child, child.Operation)
		}
	}
	starts := 0
	for _, d := range s.deliveries[first:] {
		if d.notification.Update.ToolCall != nil {
			starts++
		}
	}
	if starts != 1 || s.current.outcome.ObservedOutput {
		t.Fatalf("child tool restarted or appeared as main output: starts=%d", starts)
	}
}

func TestClaudeSubagentBackgroundRemovalLeavesOutcomeUnconfirmed(t *testing.T) {
	s := claudeSubagentSession()
	for _, id := range []string{"launch", "other"} {
		s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: id, Name: "Agent"})
	}
	claudeSubagentFrames(t, s,
		`{"type":"system","subtype":"task_started","task_id":"worker","tool_use_id":"launch","run_id":"r","task_type":"local_agent","is_backgrounded":true}`,
		`{"type":"system","subtype":"task_started","task_id":"settled","tool_use_id":"other","run_id":"s","task_type":"local_agent","is_backgrounded":true}`,
		`{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"worker","run_id":"r","task_type":"local_agent"},{"task_id":"settled","run_id":"s","task_type":"local_agent"}]}`,
		`{"type":"system","subtype":"task_notification","task_id":"settled","run_id":"s","status":"failed","summary":"not found"}`)
	s.current = nil
	const empty = `{"type":"system","subtype":"background_tasks_changed","tasks":[]}`
	got := claudeSubagentFrames(t, s, empty, empty)
	if len(got) != 1 || got[0].ID != "worker" || got[0].RunID != "r" || got[0].Status != "unknown" || got[0].Result != "" || got[0].Failure != "" {
		t.Fatalf("unexpected outcome after removal: %+v", got)
	}
	got = claudeSubagentFrames(t, s,
		`{"type":"system","subtype":"task_progress","task_id":"worker","run_id":"r","last_tool_name":"Read"}`,
		`{"type":"system","subtype":"task_notification","task_id":"worker","run_id":"r","status":"completed","summary":"verified"}`,
		empty)
	if len(got) != 1 || got[0].Status != "completed" || got[0].Result != "verified" || got[0].RunID != "r" {
		t.Fatalf("late outcome did not settle the original run: %+v", got)
	}
}

func TestClaudeSubagentParentOnlyToolCannotFollowRestart(t *testing.T) {
	for _, dispatch := range []string{"old", "new"} {
		t.Run(dispatch, func(t *testing.T) {
			s := claudeSubagentSession()
			for _, id := range []string{"old", "new"} {
				s.startToolLocked(toolOwner{scope: s.current.scope}, protocol.ContentBlock{ID: id, Name: "Agent"})
			}
			got := claudeSubagentFrames(t, s,
				`{"type":"system","subtype":"task_started","task_id":"worker","tool_use_id":"old","run_id":"r1","task_type":"local_agent"}`,
				`{"type":"stream_event","parent_tool_use_id":"old","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"read","name":"Read","input":{}}}}`,
				`{"type":"system","subtype":"task_notification","task_id":"worker","run_id":"r1","status":"completed"}`,
				`{"type":"system","subtype":"task_started","task_id":"worker","tool_use_id":"`+dispatch+`","run_id":"r2","task_type":"local_agent"}`)
			if len(got) != 4 || got[1].Operation == nil || got[1].RunID != "r1" || got[3].RunID != "r2" {
				t.Fatalf("missing initial operation or restart: %+v", got)
			}
			if s.permissionToolLocked(s.current, protocol.CanUseToolControlRequest{ToolUseID: "read", ToolName: "Read"}) != nil {
				t.Error("old parent-only tool could still request approval")
			}
			first := len(s.deliveries)
			got = claudeSubagentFrames(t, s,
				`{"type":"assistant","parent_tool_use_id":"old","message":{"content":[{"type":"tool_use","id":"read","name":"Read","input":{"file_path":"/tmp/stale.go"}}]}}`,
				`{"type":"tool_progress","tool_use_id":"read","parent_tool_use_id":"old","tool_name":"Read"}`,
				`{"type":"user","parent_tool_use_id":"old","message":{"content":[{"type":"tool_result","tool_use_id":"read","content":"private"}]}}`)
			if len(s.deliveries) != first {
				t.Fatalf("old tool surfaced on another run or the root: %+v", got)
			}
			if dispatch == "new" {
				got = claudeSubagentFrames(t, s,
					`{"type":"assistant","parent_tool_use_id":"new","message":{"content":[{"type":"tool_use","id":"read","name":"Read","input":{"file_path":"/tmp/current.go"}}]}}`)
				if len(got) != 1 || got[0].RunID != "r2" || got[0].Operation == nil || got[0].Operation.File != "current.go" {
					t.Fatalf("missing current parent-only tool: %+v", got)
				}
			}
		})
	}
}
