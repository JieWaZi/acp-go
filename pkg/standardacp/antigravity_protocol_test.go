package standardacp_test

import (
	"context"
	"encoding/json"
	"errors"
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
	const executor = "\n⚠ agent executor error: generating and executing: Error 400, Message: private details\n"
	const quota = "⚠ 5-hour third-party usage limit reached. Resets in 2h."
	for _, tc := range []struct {
		// name identifies this frame and its ownership.
		name string
		// line contains one complete ACP reply chunk.
		line string
		// keyed means the chunk belongs to a named agent step.
		keyed bool
		// recovered supplies a genuine later answer after the notice.
		recovered bool
		// kind is a safe public failure classification when known.
		kind string
	}{
		{"executor", executor, true, false, ""},
		{"recovered executor", executor, true, true, ""},
		{"quota", quota, false, false, "quota_exhausted"},
		{"framed quota", "\r\n" + quota + "\r\n", true, false, "quota_exhausted"},
		{"recovered quota", "\n" + quota + "\n", true, true, ""},
		{"quota through executor", "\n⚠ agent executor error: Error 429, Status: RESOURCE_EXHAUSTED\n", true, false, "quota_exhausted"},
		{"verification", "\n⚠ Verification Required\n", true, false, ""},
		{"transport", "\n⚠ There was a network issue connecting to the server, please try again.\n", true, false, "network_error"},
		{"cloud", "\n⚠ PERMISSION_DENIED (code 403): private details\n", true, false, ""},
		{"request", "\n⚠ request failed (code 500): private details\n", true, false, ""},
		{"disk", "\n⚠ agent executor error: disk quota exceeded\n", true, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := func(text string) map[string]any {
				return map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}}
			}
			events := []map[string]any{msg(tc.line)}
			if tc.keyed {
				events[0]["messageId"] = "step-7"
			}
			events = append(events,
				map[string]any{"sessionUpdate": "usage_update", "used": 77, "size": 512000},
				map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "earlier", "status": "completed"},
			)
			if tc.recovered {
				events = append(events, msg("recovered"))
			}
			raw, err := json.Marshal(events)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("STANDARD_ACP_UPDATES", string(raw))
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
			if tc.recovered {
				if out == nil || out.NativeFailure != nil || text.String() != "recovered" {
					t.Errorf("recovery: %+v %q", out, text.String())
				}
			} else if out == nil || out.Turn.Status != acpmeta.NativeTurnFailed || out.NativeFailure == nil || strings.Contains(out.NativeFailure.Error(), "private details") || text.Len() != 0 {
				t.Errorf("failure: %+v %q", out, text.String())
			} else {
				var native *acp.RequestError
				if !errors.As(out.NativeFailure, &native) {
					t.Fatalf("missing native failure: %v", out.NativeFailure)
				}
				fields, _ := native.Data.(map[string]any)
				if got, _ := fields["classification"].(string); got != tc.kind {
					t.Errorf("classification %q, want %q", got, tc.kind)
				}
			}
		})
	}
}

func TestAntigravityRetryAfterProvisionalNotice(t *testing.T) {
	for _, next := range []string{
		`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"trying another tool"}}`,
		`{"sessionUpdate":"tool_call","toolCallId":"retry","kind":"read","title":"Read","status":"completed"}`,
		`{"sessionUpdate":"plan","entries":[{"content":"plan","status":"pending","priority":"medium"}]}`,
	} {
		_, out := replayUpdates(t, standardacp.Antigravity, `[{"sessionUpdate":"agent_message_chunk","messageId":"step-1","content":{"type":"text","text":"\n⚠ agent executor error: failed\n"}},`+next+`]`)
		if out.Turn.Status != acpmeta.NativeTurnCompleted {
			t.Fatalf("real model output should clear provisional notice: %v", out)
		}
	}
}

func TestAntigravityQuotedNoticesRemainAnswers(t *testing.T) {
	const frame = `[{"sessionUpdate":"agent_message_chunk","messageId":"step-4","content":{"type":"text","text":"⚠ Individual quota reached."}},
	{"sessionUpdate":"agent_message_chunk","messageId":"step-5","content":{"type":"text","text":"⚠ agent executor error: sample"}},
	{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"⚠ Your app got RESOURCE_EXHAUSTED; retry in 1m."}},
	{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"⚠ Weekly quota reached.\nQuoted message."}},
	{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Individual quota reached."}},
	{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Example notice: "}},
	{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"⚠ Individual quota reached."}},
	{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\n⚠ limit reached.\n"}},
	{"sessionUpdate":"agent_message_chunk","messageId":"step-8","content":{"type":"text","text":"\n⚠agent executor error: example\n"}}]`
	updates, _ := replayUpdates(t, standardacp.Antigravity, frame)
	count := 0
	for _, u := range updates {
		if u.AgentMessageChunk != nil {
			count++
		}
	}
	if count != 9 {
		t.Fatalf("kept %d of 9 answer chunks", count)
	}
}
