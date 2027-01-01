package claude_test

import (
	"context"
	"testing"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	agentclient "github.com/JieWaZi/acp-go/pkg/agentclient"
)

func TestClaudeToolStreamAndResults(t *testing.T) {
	boundaries := make(chan acpmeta.ContextCompaction, 8)
	updates := make(chan acp.SessionUpdate, 16)
	client, _, ctx := startMode(t, agentclient.HostCallbacks{Observe: func(_ context.Context, _ agentclient.Scope, n acp.SessionNotification) error {
		if c, ok := acpmeta.ReadContextCompaction(n); ok {
			boundaries <- c
		}
		if n.Update.ToolCall != nil || n.Update.ToolCallUpdate != nil {
			updates <- n.Update
		}
		return nil
	}}, "tool-projection", nil)
	result := receive(t, ctx, launchPrompt(t, client, ctx, "edit"))
	if len(boundaries) != 2 {
		t.Fatalf("compaction count: %d", len(boundaries))
	}
	if start := <-boundaries; start.Status != acpmeta.CompactionRunning || start.TokensBefore != 820 || !start.EstimatedBefore {
		t.Fatalf("expected last input estimate at start: %+v", start)
	}
	if boundary := <-boundaries; boundary.EstimatedBefore || boundary.TokensBefore != 900 || boundary.TokensAfter != 120 {
		t.Fatalf("compaction sizes: %+v", boundary)
	}
	if result.Outcome == nil || result.Outcome.OperationError != nil {
		t.Fatalf("prompt = %+v", result)
	}
	starts := map[acp.ToolCallId]*acp.SessionUpdateToolCall{}
	finished := map[acp.ToolCallId]*acp.SessionToolCallUpdate{}
	var refresh *acp.SessionToolCallUpdate
	for len(updates) > 0 {
		event := <-updates
		if call := event.ToolCall; call != nil {
			if starts[call.ToolCallId] != nil {
				t.Fatalf("duplicate start for %q", call.ToolCallId)
			}
			starts[call.ToolCallId] = call
		} else if update := event.ToolCallUpdate; update.Status == nil {
			refresh = update
		} else {
			finished[update.ToolCallId] = update
		}
	}
	if len(starts) != 7 || len(finished) != 7 || starts["edit"] == nil || finished["edit"] == nil {
		t.Fatalf("starts=%v finished=%v", starts, finished)
	}
	if refresh == nil || refresh.ToolCallId != "edit" || len(refresh.Locations) != 1 || refresh.Locations[0].Path != "/tmp/a" || refresh.RawInput.(map[string]any)["old_string"] != "a" {
		t.Fatalf("assembled tool input = %+v", refresh)
	}
	if read := starts["read"]; read == nil || len(read.Locations) != 1 || read.Locations[0].Line == nil || *read.Locations[0].Line != 7 {
		t.Fatalf("read = %+v", read)
	}
	if grep := starts["grep"]; grep == nil || len(grep.Locations) != 1 || grep.Locations[0].Path != "/tmp" {
		t.Fatalf("grep = %+v", grep)
	}
	edit := finished["edit"]
	if len(edit.Locations) != 2 || len(edit.Content) != 2 || *edit.Locations[0].Line != 7 || *edit.Locations[1].Line != 15 ||
		*edit.Content[0].Diff.OldText != "keep\na" || edit.Content[0].Diff.NewText != "keep\nb" || edit.Content[1].Diff.OldText != nil || edit.Content[1].Diff.NewText != "new" {
		t.Fatalf("edit = %+v", edit)
	}
	if hits, ok := finished["lookup"].RawOutput.([]any); !ok || len(hits) != 1 || hits[0].(map[string]any)["url"] != "https://example.org/docs" || *finished["lookup"].Status != acp.ToolCallStatusCompleted {
		t.Fatalf("missing search result: %+v", finished["lookup"])
	}
	if refs := finished["tools"].Content; len(refs) != 2 || refs[0].Content.Content.Text.Text != "Read" || refs[1].Content.Content.Text.Text != "ready" {
		t.Fatalf("tool reference missing: %+v", refs)
	}
	if starts["server"].Kind != acp.ToolKindFetch || *finished["server"].Status != acp.ToolCallStatusFailed {
		t.Fatalf("server error = %+v", finished["server"])
	}
	if finished["mcp"].RawOutput != "found" || finished["read"].RawOutput != "read result" || finished["grep"].RawOutput != "grep error" || *finished["grep"].Status != acp.ToolCallStatusFailed {
		t.Fatalf("results = %+v", finished)
	}
}

func TestContextControlReachesTerminalReceipt(t *testing.T) {
	client, _, ctx := startMode(t, agentclient.HostCallbacks{Observe: func(context.Context, agentclient.Scope, acp.SessionNotification) error { return nil }}, "tool-projection", nil)
	result := receive(t, ctx, launchPrompt(t, client, ctx, "edit"))
	if result.Outcome == nil {
		t.Fatal("missing receipt")
	}
	u := result.Outcome.ContextUsage
	if u.UsedTokens == nil || *u.UsedTokens != 17 || u.WindowTokens == nil || *u.WindowTokens != 1000 || u.Estimated {
		t.Fatalf("missing native context receipt: %+v", u)
	}
}
