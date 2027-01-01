package codex_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
)

const toolHistoryItem = `{"id":"fn","type":"functionCallOutput","namespace":"local","name":"inspect","output":[{"type":"input_text","text":"ok"},{"type":"input_image","file_id":"photo"}]}`

var toolEvents = []struct {
	// method identifies the app-server lifecycle or progress notification.
	method string
	// params omits the thread and turn identities assigned by the fixture.
	params string
}{
	{"item/started", `{"item":{"id":"edit","type":"fileChange","status":"inProgress","changes":[]}}`},
	{"item/mcpToolCall/progress", `{"itemId":"edit","message":"not a file change"}`},
	{"item/commandExecution/outputDelta", `{"itemId":"edit","delta":"not a command"}`},
	{"item/fileChange/patchUpdated", `{"itemId":"edit","changes":[{"path":"added","kind":{"type":"add"},"diff":"new body"}]}`},
	{"item/completed", `{"item":{"id":"edit","type":"fileChange","status":"completed","changes":[{"path":"old","kind":{"type":"update","move_path":"new"},"diff":"@@ -1 +1 @@"}]}}`},
	{"item/fileChange/patchUpdated", `{"itemId":"edit","changes":[{"path":"late","kind":{"type":"delete"},"diff":"stale"}]}`},
	{"item/fileChange/outputDelta", `{"itemId":"edit","delta":"late"}`},
	{"thread/tokenUsage/updated", `{"tokenUsage":{"last":{"totalTokens":900},"total":{"totalTokens":1000}}}`},
	{"item/started", `{"item":{"id":"cmp","type":"contextCompaction"}}`},
	{"thread/tokenUsage/updated", `{"tokenUsage":{"last":{"totalTokens":120},"total":{"totalTokens":1000}}}`},
	{"item/completed", `{"item":{"id":"cmp","type":"contextCompaction"}}`},
	{"thread/compacted", `{}`},
	{"item/started", `{"item":{"id":"web","type":"webSearch","query":""}}`},
	{"item/completed", `{"item":{"id":"web","type":"webSearch","query":"","action":{"type":"openPage","url":"https://example.org"},"results":[{"title":"Title"}]}}`},
	{"item/completed", `{"item":{"id":"read","type":"commandExecution","command":"cat a","cwd":"/tmp","commandActions":[{"type":"read","command":"cat a","name":"a","path":"/tmp/a"}],"aggregatedOutput":"file","exitCode":0,"status":"completed"}}`},
	{"item/completed", `{"item":{"id":"pipe","type":"commandExecution","command":"cat a | rg x","cwd":"/tmp","commandActions":[{"type":"read","path":"/tmp/a"},{"type":"search","query":"x"}],"exitCode":1,"status":"completed"}}`},
	{"item/completed", `{"item":{"id":"mcp","type":"mcpToolCall","server":"test","tool":"get","arguments":{"x":1},"status":"failed","error":{"message":"denied"}}}`},
	{"item/mcpToolCall/progress", `{"itemId":"mcp","message":"late"}`},
	{"item/completed", `{"item":{"id":"dynamic","type":"dynamicToolCall","namespace":"demo","tool":"echo","arguments":{},"status":"completed","contentItems":[{"type":"inputText","text":"answer"}],"success":true}}`},
	{"item/completed", `{"item":{"id":"collab","type":"collabAgentToolCall","status":"interrupted","tool":"wait","receiverThreadIds":["child"],"agentsStates":{"child":{"status":"running"}}}}`},
	{"item/started", `{"item":{"id":"wait","type":"collabAgentToolCall","status":"inProgress","tool":"wait","receiverThreadIds":["first","second"]}}`},
	{"item/completed", `{"item":{"id":"wait","type":"collabAgentToolCall","status":"completed","tool":"wait","receiverThreadIds":["second"]}}`},
	{"item/completed", `{"item":{"id":"mcp-result","type":"mcpToolCall","server":"test","tool":"get","status":"completed","result":{"content":[{"type":"text","text":"evidence"},{"type":"image","data":"image"}]}}}`},
	{"item/completed", `{"item":{"id":"view","type":"imageView","path":"/tmp/p.png"}}`},
	{"item/completed", `{"item":{"id":"gen","type":"imageGeneration","result":"","fileId":"file-42","status":"completed"}}`},
	{"item/completed", `{"item":` + toolHistoryItem + `}`},
	{"item/completed", `{"item":` + toolHistoryItem + `}`},
	{"item/completed", `{"item":{"id":"str","type":"functionCallOutput","name":"stringOutput","output":"plain"}}`},
}

func TestCodexToolLifecycleAndHistory(t *testing.T) {
	boundaries := make(chan acpmeta.ContextCompaction, 8)
	calls := make(map[acp.ToolCallId]*acp.SessionUpdateToolCall)
	var changes []*acp.SessionToolCallUpdate
	var history *acp.SessionUpdateToolCall
	count := 0
	c, ctx, session, trace := newFixture(t, "tool_projection", agentclient.HostCallbacks{
		Observe: func(_ context.Context, scope agentclient.Scope, n acp.SessionNotification) error {
			if c, ok := acpmeta.ReadContextCompaction(n); ok {
				boundaries <- c
			}
			if call := n.Update.ToolCall; call != nil {
				if scope.NativeInvocationID == "" {
					history = call
				} else {
					count++
					calls[call.ToolCallId] = call
				}
			}
			if update := n.Update.ToolCallUpdate; update != nil {
				changes = append(changes, update)
			}
			return nil
		},
	})
	result := reserve(t, c, ctx, session, agentclient.PromptOptions{})()
	if len(boundaries) != 2 || (<-boundaries).Status != acpmeta.CompactionRunning {
		t.Fatalf("compaction count: %d", len(boundaries))
	}
	if boundary := <-boundaries; boundary.TokensBefore != 900 || boundary.TokensAfter != 120 {
		t.Fatalf("compaction sizes: %+v", boundary)
	}
	if result.Outcome == nil || result.Outcome.DeliveryError != nil || count != 13 || len(changes) != 4 {
		t.Fatalf("tool count = %d, updates = %d, outcome = %+v", count, len(changes), result.Outcome)
	}
	patch, move, page := changes[0], changes[1], changes[2]
	if patch.ToolCallId != "edit" || len(patch.Content) != 1 || patch.Content[0].Diff == nil ||
		patch.Content[0].Diff.NewText != "new body" || len(patch.Locations) != 1 || patch.Locations[0].Path != "added" {
		t.Fatalf("patch was not a structured update: %+v", patch)
	}
	if len(move.Locations) != 2 || move.Locations[1].Path != "new" || move.Status == nil || *move.Status != acp.ToolCallStatusCompleted {
		t.Fatalf("move = %+v", move)
	}
	if page.Kind == nil || *page.Kind != acp.ToolKindFetch || page.Title == nil || !strings.Contains(*page.Title, "example.org") || page.RawOutput == nil {
		t.Fatalf("completed web action = %+v", page)
	}
	if raw, err := json.Marshal(changes[3].RawInput); err != nil || !strings.Contains(string(raw), `"receiverThreadIds":["first","second"]`) {
		t.Fatalf("wait lost initial receivers: %s, %v", raw, err)
	}
	for id, text := range map[acp.ToolCallId]string{"dynamic": "answer", "mcp-result": "evidence", "fn": "ok", "str": "plain"} {
		call := calls[id]
		if call == nil || len(call.Content) != 1 || call.Content[0].Content == nil || call.Content[0].Content.Content.Text == nil ||
			call.Content[0].Content.Content.Text.Text != text {
			t.Fatalf("missing visible tool text: %+v", call)
		}
	}
	if read := calls["read"]; read == nil || read.Kind != acp.ToolKindRead || len(read.Locations) != 1 || read.Locations[0].Path != "/tmp/a" {
		t.Fatalf("read = %+v", read)
	}
	if pipe := calls["pipe"]; pipe == nil || pipe.Kind != acp.ToolKindExecute || pipe.Status != acp.ToolCallStatusFailed || pipe.RawOutput == nil {
		t.Fatalf("pipeline = %+v", pipe)
	}
	for id, marker := range map[acp.ToolCallId]string{
		"mcp": "denied", "dynamic": "answer", "collab": "interrupted", "gen": "file-42", "fn": "photo", "str": "plain",
	} {
		call := calls[id]
		if call == nil {
			t.Fatalf("missing %s", id)
		}
		raw, err := json.Marshal(call.RawOutput)
		if err != nil || !strings.Contains(string(raw), marker) {
			t.Fatalf("%s output = %s (%v)", id, raw, err)
		}
	}
	if calls["collab"].Status != acp.ToolCallStatusFailed || calls["mcp"].Status != acp.ToolCallStatusFailed {
		t.Fatal("interrupted collaboration or failed MCP tool reported success")
	}
	if view := calls["view"]; view == nil || view.Kind != acp.ToolKindRead || len(view.Locations) != 1 || view.Locations[0].Path != "/tmp/p.png" {
		t.Fatalf("image view = %+v", view)
	}
	if _, err := c.CloseSession(ctx, acp.CloseSessionRequest{SessionId: session}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.LoadSession(ctx, acp.LoadSessionRequest{SessionId: session, Cwd: filepath.Dir(trace)}); err != nil {
		t.Fatal(err)
	}
	if history == nil || history.ToolCallId != "fn" || history.Title != "local/inspect" || history.Status != acp.ToolCallStatusCompleted || history.RawOutput == nil {
		t.Fatalf("history = %+v", history)
	}
}

func TestCodexCompactionSizesBeforeAdmission(t *testing.T) {
	var boundaries []acpmeta.ContextCompaction
	c, ctx, session, _ := newFixture(t, "early_compaction", agentclient.HostCallbacks{
		Observe: func(_ context.Context, _ agentclient.Scope, n acp.SessionNotification) error {
			if b, ok := acpmeta.ReadContextCompaction(n); ok {
				boundaries = append(boundaries, b)
			}
			return nil
		},
	})
	for i := 0; i < 2; i++ {
		if r := reserve(t, c, ctx, session, agentclient.PromptOptions{})(); r.Outcome == nil || r.Outcome.DeliveryError != nil {
			t.Fatalf("turn %d: %+v", i, r)
		}
	}
	if len(boundaries) != 2 || boundaries[0].Status != acpmeta.CompactionRunning || boundaries[0].TokensBefore != 900 || boundaries[0].TokensAfter != 0 || boundaries[1].TokensBefore != 900 || boundaries[1].TokensAfter != 120 {
		t.Fatalf("early compaction: %+v", boundaries)
	}
}

func TestDistinctCompactionSizesInOneTurn(t *testing.T) {
	for _, mode := range []string{"multi_compaction", "late_multi_compaction"} {
		var boundaries []acpmeta.ContextCompaction
		c, ctx, session, _ := newFixture(t, mode, agentclient.HostCallbacks{Observe: func(_ context.Context, _ agentclient.Scope, n acp.SessionNotification) error {
			if b, ok := acpmeta.ReadContextCompaction(n); ok {
				boundaries = append(boundaries, b)
			}
			return nil
		}})
		for i := 0; i < 2; i++ {
			if r := reserve(t, c, ctx, session, agentclient.PromptOptions{})(); r.Outcome == nil || r.Outcome.DeliveryError != nil {
				t.Fatalf("%s: %+v", mode, r)
			}
		}
		if len(boundaries) != 4 || boundaries[0].ID != "cmp" || boundaries[1].ID != "cmp" || boundaries[2].ID != "cmp2" || boundaries[3].ID != "cmp2" || boundaries[1].TokensBefore != 900 || boundaries[1].TokensAfter != 120 || boundaries[3].TokensBefore != 150 || boundaries[3].TokensAfter != 60 || boundaries[2].Status != acpmeta.CompactionRunning {
			t.Errorf("%s: %+v", mode, boundaries)
		}
	}
}
