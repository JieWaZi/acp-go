package standardacp_test

import (
	"context"
	"strings"
	"testing"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/standardacp"
)

const agyLedger = `{"inputTokens":360,"outputTokens":32,"cachedReadTokens":40,"cachedWriteTokens":0,"thoughtTokens":12,"totalTokens":432}`

func TestAntigravityLiveLedgerAndCommand(t *testing.T) {
	t.Setenv("STANDARD_ACP_AGY_VERSION", "1.6.7")
	t.Setenv("STANDARD_ACP_RESULT_USAGE", agyLedger)
	notes, out := replayNotifications(t, standardacp.Antigravity, `[
	{"sessionUpdate":"usage_update","used":108,"size":1048576,"_meta":{"antigravity":{"turnUsage":{"inputTokens":90,"outputTokens":8,"cachedReadTokens":10,"cachedWriteTokens":0,"thoughtTokens":3,"totalTokens":108}}}},
	{"sessionUpdate":"tool_call","toolCallId":"q","name":"search_web","status":"in_progress","title":"\"example topic\" on Web","kind":"search","rawInput":{"query":"example topic"}},
	{"sessionUpdate":"tool_call_update","toolCallId":"q","name":"search_web","status":"completed","title":"\"example topic\" on Web","kind":"search","rawInput":{"query":"example topic"}},
	{"sessionUpdate":"tool_call_update","toolCallId":"t","name":"run_command","status":"completed","kind":"execute","rawOutput":{"output":"Command exited with code 7.\n\nCommand output:\nerror","exit_code":7},"content":[{"type":"content","content":{"type":"text","text":"Command exited with code 7.\n\nCommand output:\nerror"}}]},
	{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\n⚠ Model produced invalid output.\n"}},
	{"sessionUpdate":"agent_message_chunk","messageId":"step-4","content":{"type":"text","text":"good reply"}},
	{"sessionUpdate":"usage_update","used":324,"size":1048576,"_meta":{"antigravity":{"turnUsage":`+agyLedger+`}}}]`)
	if len(notes) != 6 {
		t.Fatalf("retry notice was rendered or sample lost: %d notes", len(notes))
	}
	if acpmeta.ToolName(notes[1].Update.ToolCall.Meta) != "web_search" || acpmeta.ToolName(notes[2].Update.ToolCallUpdate.Meta) != "web_search" {
		t.Error("lost native web search")
	}
	tool := notes[3].Update.ToolCallUpdate
	fields := tool.RawOutput.(map[string]any)
	if len(tool.Content) != 0 || fields["stdout"] != "Command exited with code 7.\n\nCommand output:\nerror" || fields["output"] != nil || *tool.Status != acp.ToolCallStatusFailed {
		t.Errorf("command receipt=%+v", tool)
	}
	if notes[4].Update.AgentMessageChunk.Content.Text.Text != "good reply" {
		t.Error("answer corrupted")
	}
	live, ok := acpmeta.ReadTurnUsage(notes[5].Update.UsageUpdate.Meta)
	if !ok || live.InputTokens == nil || *live.InputTokens != 360 || !live.ContextKnown || live.Complete {
		t.Errorf("live usage=%+v", live)
	}
	u := out.Turn.Usage
	if u == nil || u.InputTokens == nil || *u.InputTokens != 360 || *u.OutputTokens != 32 || *u.ReasoningTokens != 12 || *u.CacheReadTokens != 40 || *u.CacheWriteTokens != 0 || !u.Complete || !u.ContextKnown || len(u.Observations) != 0 {
		t.Errorf("ledger=%+v", u)
	}
	if out.ContextUsage.UsedTokens == nil || *out.ContextUsage.UsedTokens != 324 {
		t.Errorf("used billing as occupancy: %+v", out.ContextUsage)
	}
}

func TestAntigravityFailureNotice(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		suffix := ""
		if recovered {
			suffix = `,{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"recovered"}}`
		}
		t.Setenv("STANDARD_ACP_UPDATES", `[{"sessionUpdate":"agent_message_chunk","messageId":"step-7","content":{"type":"text","text":"\n⚠ agent executor error: generating and executing: Error 400, Message: private details\n"}}`+suffix+`]`)
		cwd := t.TempDir()
		var text strings.Builder
		client, ctx := newFixtureClient(t, standardacp.Antigravity, cwd, agentclient.HostCallbacks{Observe: func(_ context.Context, _ agentclient.Scope, n acp.SessionNotification) error {
			if chunk := n.Update.AgentMessageChunk; chunk != nil {
				text.WriteString(chunk.Content.Text.Text)
			}
			return nil
		}})
		if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
			t.Fatal(err)
		}
		s, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
		if err != nil {
			t.Fatal(err)
		}
		out := reserve(t, ctx, client, s.SessionId, "test")().Outcome
		if recovered {
			if out == nil || out.NativeFailure != nil || text.String() != "recovered" {
				t.Errorf("recovery: %+v %q", out, text.String())
			}
		} else if out == nil || out.Turn.Status != acpmeta.NativeTurnFailed || out.NativeFailure == nil || strings.Contains(out.NativeFailure.Error(), "private details") || text.Len() != 0 {
			t.Errorf("failure: %+v %q", out, text.String())
		}
	}
}
