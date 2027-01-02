package standardacp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/standardacp"
)

func TestManualCompactionRequiresNativeEvidence(t *testing.T) {
	const open = `[{"sessionUpdate":"session_info_update","_meta":{"opencode/compaction":{"status":"started","messageId":"cmp","reason":"manual"}}},{"sessionUpdate":"session_info_update","_meta":{"opencode/compaction":{"status":"%s","messageId":"cmp","reason":"manual"}}}]`
	for _, tc := range []struct {
		// name describes the native control's outcome.
		name string
		// provider selects the adapter used by the wire fixture.
		provider standardacp.Provider
		// command is advertised on this session.
		command string
		// updates precede the RPC result.
		updates string
		// status is the confirmed compaction state, empty when unsupported.
		status string
	}{
		{"open", standardacp.OpenCode, "compact", fmt.Sprintf(open, "completed"), acpmeta.NativeTurnCompleted},
		{"Grok confirmed", standardacp.Grok, "compact", `[{"sessionUpdate":"compaction_update","compactionId":"g-1","status":"in_progress"},{"sessionUpdate":"compaction_update","compactionId":"g-1","status":"completed"}]`, acpmeta.NativeTurnCompleted},
		{"Grok unsupported", standardacp.Grok, "other", "[]", ""},
		{"Grok ordinary reply", standardacp.Grok, "compact", `[{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}}]`, acpmeta.NativeTurnFailed},
		{"open failure despite end_turn", standardacp.OpenCode, "compact", fmt.Sprintf(open, "failed"), acpmeta.NativeTurnFailed},
		{"unconfirmed", standardacp.OpenCode, "compact", "[]", acpmeta.NativeTurnFailed},
		{"kimi", standardacp.Kimi, "compact", "[" + kimiCompactStart + "]", acpmeta.NativeTurnCompleted},
		{"antigravity", standardacp.Antigravity, "compact", `[{"sessionUpdate":"usage_update","used":330,"size":1000},{"sessionUpdate":"compaction_update","status":"completed","compactionId":"ok"}]`, acpmeta.NativeTurnCompleted},
		{"agy summary ledger", standardacp.Antigravity, "compact", `[{"sessionUpdate":"usage_update","used":432,"size":1048576,"_meta":{"antigravity":{"turnUsage":` + agyLedger + `}}}]`, acpmeta.NativeTurnCompleted},
		{"agy silent without usage", standardacp.Antigravity, "compact", "[]", acpmeta.NativeTurnFailed},
		{"custom agent", standardacp.Antigravity, "other", "[]", ""},
		{"missing", standardacp.Kimi, "other", "[]", ""},
		{"ordinary reply", standardacp.Antigravity, "compact", `[{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"model reply"}}]`, acpmeta.NativeTurnFailed},
		{"unsupported provider", standardacp.Gemini, "compact", "[]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			file := filepath.Join(cwd, "prompt")
			t.Setenv("STANDARD_ACP_COMMAND", tc.command)
			t.Setenv("STANDARD_ACP_COMMAND_LOG", file)
			t.Setenv("STANDARD_ACP_UPDATES", tc.updates)
			if tc.provider == standardacp.Antigravity {
				t.Setenv("STANDARD_ACP_AGY_VERSION", "1.6.7")
				if tc.name != "agy silent without usage" {
					t.Setenv("STANDARD_ACP_RESULT_USAGE", agyLedger)
				}
			}
			if tc.provider == standardacp.Kimi {
				t.Setenv("STANDARD_ACP_KIMI_VERSION", "2.7.3")
				t.Setenv("STANDARD_ACP_LATE_UPDATES", `[{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"`+kimiCompactResult+`"}}]`)
			}
			var visible int
			client, ctx := newFixtureClient(t, tc.provider, cwd, agentclient.HostCallbacks{Observe: func(_ context.Context, scope agentclient.Scope, n acp.SessionNotification) error {
				if scope.HostInvocationID != "" {
					visible++
				}
				return nil
			}})
			if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
				t.Fatal(err)
			}
			sess, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd, Meta: acpmeta.DeveloperInstructionsMetadata(acp.Ptr("private"))})
			if err != nil {
				t.Fatal(err)
			}
			params, _ := json.Marshal(acpmeta.CompactRequest{SessionID: string(sess.SessionId)})
			agent := agentclient.ACPAgent{Client: client}
			value, err := agent.HandleExtensionMethod(ctx, acpmeta.CompactMethod, params)
			prompt, readErr := os.ReadFile(file)
			if tc.status == "" {
				if err == nil || !os.IsNotExist(readErr) {
					t.Fatalf("unsupported command submitted: %q %v", prompt, err)
				}
				return
			}
			res, ok := value.(acpmeta.CompactResponse)
			if !ok || res.Status != tc.status || (err == nil) != (tc.status == acpmeta.NativeTurnCompleted) {
				t.Fatalf("response=%+v err=%v", res, err)
			}
			if string(prompt) != `[{"text":"/compact","type":"text"}]` || visible != 0 {
				t.Fatalf("not isolated: %s, visible %d", prompt, visible)
			}
			turn, ok := acpmeta.ReadNativeTurn(res.Meta)
			if !ok || turn.Status != res.Status || len(turn.ConsumedInputIDs) != 0 {
				t.Fatalf("incorrect command receipt: %+v", turn)
			}
			if res.Status == acpmeta.NativeTurnCompleted {
				if res.Compaction == nil || res.Compaction.Status != "" {
					t.Fatal("missing boundary")
				}
				if tc.provider == standardacp.Kimi && res.Compaction.TokensAfter != 14550 {
					t.Fatalf("late report lost: %+v", res.Compaction)
				}
				if tc.provider == standardacp.Antigravity && (res.Compaction.TokensBefore != 0 || res.Compaction.TokensAfter != 0) {
					t.Fatalf("stale usage accepted: %+v", res.Compaction)
				}
			} else if res.Compaction != nil {
				t.Fatalf("false success: %+v", res)
			}
		})
	}
}

func TestKimiVerifiedFork(t *testing.T) {
	for _, tc := range []struct {
		// version identifies the native Kimi release.
		version string
		// missing omits an advertised session capability.
		missing string
		// want reports whether we can safely fork and dispose of the child.
		want bool
	}{{"2.0.2", "", true}, {"2.7.3", "", true}, {"2.7.3", "close", false}, {"2.7.3", "fork", false}, {"2.8.0", "", false}} {
		t.Run(tc.version+tc.missing, func(t *testing.T) {
			t.Setenv("STANDARD_ACP_KIMI_VERSION", tc.version)
			t.Setenv("STANDARD_ACP_KIMI_MISSING", tc.missing)
			cwd := t.TempDir()
			client, ctx := newFixtureClient(t, standardacp.Kimi, cwd, agentclient.HostCallbacks{})
			init, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1})
			if err != nil {
				t.Fatal(err)
			}
			if got := init.AgentCapabilities.SessionCapabilities.Fork != nil; got != tc.want {
				t.Fatalf("fork=%v, want %v", got, tc.want)
			}
			if !tc.want {
				return
			}
			source, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
			if err != nil {
				t.Fatal(err)
			}
			child, err := client.UnstableForkSession(ctx, acp.UnstableForkSessionRequest{SessionId: source.SessionId, Cwd: cwd})
			if err != nil || child.SessionId != "forked" || child.SessionId == source.SessionId {
				t.Fatalf("fork %q: %v", child.SessionId, err)
			}
			if _, err = client.CloseSession(ctx, acp.CloseSessionRequest{SessionId: child.SessionId}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestKimiLateContext(t *testing.T) {
	for _, version := range []string{"2.7.3", "2.11.0", "2.0.2"} {
		t.Run(version, func(t *testing.T) {
			t.Setenv("STANDARD_ACP_KIMI_VERSION", version)
			t.Setenv("STANDARD_ACP_LATE_UPDATES", `[
				{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"late output"}},
				{"sessionUpdate":"usage_update","used":81,"size":128000},
				{"sessionUpdate":"usage_update","used":10,"size":20}]`)
			notes, out := replayNotifications(t, standardacp.Kimi, "[]")
			u := out.ContextUsage
			if version != "2.0.2" {
				if len(notes) != 1 || notes[0].Update.UsageUpdate == nil || notes[0].Update.UsageUpdate.Used != 81 || u.UsedTokens == nil || *u.UsedTokens != 81 || u.WindowTokens == nil || *u.WindowTokens != 128000 {
					t.Fatalf("late context: %+v; %d observations", u, len(notes))
				}
			} else if len(notes) != 0 || u.UsedTokens != nil {
				t.Fatalf("accepted unverified late usage: %+v", u)
			}
		})
	}
}

const kimiCompactStart = `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Context compaction started — it runs in the background and the compacted context applies once it finishes."}}`
const kimiCompactResult = `Compaction completed.\n- Messages compacted: 7\n- Tokens before: 14,007\n- Tokens after: 14,550`

func TestKimiManualCompactionJournal(t *testing.T) {
	const begin = `{"type":"full_compaction.begin","source":"manual","agentId":"main"}` + "\n"
	const call = `{"type":"usage.record","agentId":"main","model":"fixture","usageScope":"session","usage":{"inputOther":98,"output":13,"inputCacheRead":5,"inputCacheCreation":0}}` + "\n"
	const apply = `{"type":"context.apply_compaction","agentId":"main","tokensBefore":14007,"tokensAfter":14550}` + "\n"
	const done = `{"type":"full_compaction.complete","agentId":"main"}` + "\n"
	for name, events := range map[string]string{
		"matched":         call + begin + call + apply + done + call,
		"no completion":   begin + call + apply,
		"different sizes": begin + call + `{"type":"context.apply_compaction","agentId":"main","tokensBefore":14007,"tokensAfter":43}` + "\n" + done,
		"other prompt":    begin + `{"type":"turn.prompt","agentId":"main","turnId":2}` + "\n" + call + apply + done,
		"two attempts":    begin + call + apply + done + begin + call + apply + done,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("KIMI_CODE_HOME", t.TempDir())
			t.Setenv("STANDARD_ACP_KIMI_JOURNAL", "compact")
			t.Setenv("STANDARD_ACP_COMPACT_JOURNAL", events)
			t.Setenv("STANDARD_ACP_KIMI_VERSION", "2.7.3")
			t.Setenv("STANDARD_ACP_COMMAND", "compact")
			t.Setenv("STANDARD_ACP_UPDATES", "["+kimiCompactStart+"]")
			t.Setenv("STANDARD_ACP_LATE_UPDATES", `[{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"`+kimiCompactResult+`"}}]`)
			cwd := t.TempDir()
			client, ctx := newFixtureClient(t, standardacp.Kimi, cwd, agentclient.HostCallbacks{})
			if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
				t.Fatal(err)
			}
			sess, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
			if err != nil {
				t.Fatal(err)
			}
			control, ok := agentclient.Compactor(client)
			if !ok {
				t.Fatal("missing manual control")
			}
			res, err := control.Compact(ctx, acpmeta.CompactRequest{SessionID: string(sess.SessionId)})
			turn, ok := acpmeta.ReadNativeTurn(res.Meta)
			if err != nil || !ok || res.Compaction == nil {
				t.Fatalf("command failed: %+v %v", res, err)
			}
			u := turn.Usage
			if name != "matched" {
				if u != nil {
					t.Fatalf("attributed unrelated session consumption: %+v", u)
				}
				return
			}
			if u == nil || u.Coverage != "compaction" || u.InputTokens == nil || *u.InputTokens != 98 || u.OutputTokens == nil || *u.OutputTokens != 13 || u.CacheReadTokens == nil || *u.CacheReadTokens != 5 {
				t.Fatalf("lost measured summary consumption: %+v", u)
			}
		})
	}
}

func TestKimiBackgroundCompaction(t *testing.T) {
	for _, tc := range []struct {
		// text is the anonymous native report.
		text string
		// status is empty only on confirmed completion.
		status string
	}{{kimiCompactResult, ""}, {"Compaction cancelled.", acpmeta.CompactionCancelled}, {"Compaction failed: private", acpmeta.CompactionFailed}} {
		t.Run("status="+tc.status, func(t *testing.T) {
			t.Setenv("STANDARD_ACP_KIMI_VERSION", "2.7.3")
			t.Setenv("STANDARD_ACP_LATE_UPDATES", fmt.Sprintf(`[
				{"sessionUpdate":"agent_message_chunk","messageId":"ordinary","content":{"type":"text","text":"Compaction cancelled."}},
				{"sessionUpdate":"agent_message_chunk","_meta":{},"content":{"type":"text","text":"Compaction cancelled."}},
				{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}},
				{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Compaction cancelled."}}]`, tc.text))
			notes, out := replayNotifications(t, standardacp.Kimi, `[{"sessionUpdate":"usage_update","used":14001,"size":128000},`+kimiCompactStart+`]`)
			if len(notes) != 3 {
				t.Fatalf("expected context, start and result, got %d", len(notes))
			}
			start, ok := acpmeta.ReadContextCompaction(notes[1])
			end, done := acpmeta.ReadContextCompaction(notes[2])
			if !ok || !done || start.ID == "" || start.ID != end.ID || start.Status != acpmeta.CompactionRunning || end.Status != tc.status {
				t.Fatalf("start=%+v end=%+v", start, end)
			}
			if start.TokensBefore != 14001 || !start.EstimatedBefore {
				t.Fatalf("usage sample must be labeled as an estimate: %+v", start)
			}
			if tc.status == "" {
				if end.EstimatedBefore || end.TokensBefore != 14007 || end.TokensAfter != 14550 || out.ContextUsage.UsedTokens == nil || *out.ContextUsage.UsedTokens != 14550 || out.ContextUsage.Estimated {
					t.Fatalf("end=%+v context=%+v", end, out.ContextUsage)
				}
			} else if end.TokensAfter != 0 || out.ContextUsage.UsedTokens == nil || *out.ContextUsage.UsedTokens != 14001 {
				t.Fatalf("unsuccessful compaction changed usage: %+v", out.ContextUsage)
			}
		})
	}
}

func TestKimiUnownedCompactionReport(t *testing.T) {
	t.Setenv("STANDARD_ACP_KIMI_VERSION", "2.7.3")
	notes, out := replayNotifications(t, standardacp.Kimi, `[
		{"sessionUpdate":"usage_update","used":81,"size":128000},
		{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"`+kimiCompactResult+`"}},
		{"sessionUpdate":"agent_message_chunk","messageId":"ordinary","content":{"type":"text","text":"Compaction cancelled."}}]`)
	if len(notes) != 2 || notes[1].Update.AgentMessageChunk == nil || out.ContextUsage.UsedTokens == nil || *out.ContextUsage.UsedTokens != 81 {
		t.Fatalf("attributed a stray report to a new prompt: %d notes, %+v", len(notes), out.ContextUsage)
	}
}

func TestKimiCompactionStop(t *testing.T) {
	t.Setenv("STANDARD_ACP_KIMI_VERSION", "2.7.3")
	t.Setenv("STANDARD_ACP_UPDATES", "["+kimiCompactStart+"]")
	started := make(chan struct{}, 1)
	var end string
	cwd := t.TempDir()
	client, ctx := newFixtureClient(t, standardacp.Kimi, cwd, agentclient.HostCallbacks{Observe: func(_ context.Context, _ agentclient.Scope, n acp.SessionNotification) error {
		if b, ok := acpmeta.ReadContextCompaction(n); ok {
			if b.Status == acpmeta.CompactionRunning {
				started <- struct{}{}
			} else {
				end = b.Status
			}
		}
		return nil
	}})
	if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
		t.Fatal(err)
	}
	sess, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
	if err != nil {
		t.Fatal(err)
	}
	run := reserve(t, ctx, client, sess.SessionId, "/compact")
	finished := make(chan agentclient.PromptResult, 1)
	go func() { finished <- run() }()
	select {
	case <-started:
	case <-finished:
		t.Fatal("settled before native report")
	case <-time.After(2 * time.Second):
		t.Fatal("no progress")
	}
	if err = client.Cancel(acp.CancelNotification{SessionId: sess.SessionId}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
		if end != acpmeta.CompactionCancelled {
			t.Fatalf("stop ended as %q", end)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not release owner")
	}
}

func TestCompactionUsesOnlyPreStartSamples(t *testing.T) {
	const start = `{"sessionUpdate":"compaction_update","status":"in_progress","compactionId":"c"}`
	const usage = `{"sessionUpdate":"usage_update","used":210,"size":1000}`
	const end = `{"sessionUpdate":"compaction_update","status":"completed","compactionId":"c"}`
	for _, before := range []bool{true, false} {
		reports := start + "," + usage
		if before {
			reports = usage + "," + start
		}
		notes, _ := replayNotifications(t, standardacp.OpenCode, `[{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}},`+reports+","+end+"]")
		if len(notes) != 4 {
			t.Fatalf("received %d notes", len(notes))
		}
		done, ok := acpmeta.ReadContextCompaction(notes[3])
		if !ok || done.Status != "" || before && (done.TokensBefore != 210 || !done.EstimatedBefore) ||
			!before && (done.TokensBefore != 0 || done.EstimatedBefore) {
			t.Errorf("usage before start=%v, completion=%+v", before, done)
		}
	}
}

func TestOpenCodeManualCompactionMarker(t *testing.T) {
	for _, status := range []string{"completed", "failed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			marker := func(state, reason string) string {
				errType := "compaction.failed"
				if state == "cancelled" {
					state = "failed"
					errType = "aborted"
				}
				return fmt.Sprintf(`{"sessionUpdate":"session_info_update","_meta":{"opencode/compaction":{"status":%q,"reason":%q,"messageId":"op","error":{"type":%q,"message":"private"}}}}`, state, reason, errType)
			}
			notes, _ := replayNotifications(t, standardacp.OpenCode, `[
				{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}},`+marker("completed", "auto")+","+marker("started", "manual")+","+marker(status, "manual")+`,
				{"sessionUpdate":"compaction_update","compactionId":"op","status":"completed"}]`)
			if len(notes) != 3 {
				t.Fatalf("got %d notes", len(notes))
			}
			start, ok := acpmeta.ReadContextCompaction(notes[1])
			end, done := acpmeta.ReadContextCompaction(notes[2])
			want := status
			if want == "completed" {
				want = ""
			}
			if !ok || !done || start.ID != "op" || end.ID != "op" || start.Status != acpmeta.CompactionRunning || end.Status != want {
				t.Fatalf("start=%+v end=%+v", start, end)
			}
		})
	}
}

func TestOpenCodeNegotiatesAutomaticCompactionProgress(t *testing.T) {
	t.Setenv("STANDARD_ACP_REQUIRE_COMPACTION", "1")
	notes, out := replayNotifications(t, standardacp.OpenCode, `[
		{"sessionUpdate":"usage_update","used":245000,"size":260000},
		{"sessionUpdate":"compaction_update","compactionId":"auto-1","status":"in_progress"},
		{"sessionUpdate":"compaction_update","compactionId":"auto-1","status":"completed","summary":[{"type":"text","text":"not exposed"}]},
		{"sessionUpdate":"usage_update","used":31500,"size":260000},
		{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}
	]`)
	if len(notes) != 5 || out.ContextUsage.UsedTokens == nil || *out.ContextUsage.UsedTokens != 31500 {
		t.Fatalf("lost progress or fresh count: %d notes %+v", len(notes), out.ContextUsage)
	}
	start, ok := acpmeta.ReadContextCompaction(notes[1])
	done, end := acpmeta.ReadContextCompaction(notes[2])
	if !ok || !end || start.Status != acpmeta.CompactionRunning || done.Status != "" || done.TokensBefore != 245000 || done.ID != start.ID {
		t.Fatalf("invalid compaction progress: %+v %+v", start, done)
	}
}
