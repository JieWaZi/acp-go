package pi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	agentclient "github.com/JieWaZi/acp-go/pkg/agentclient"
)

func TestNativeFailureRetainsReportedReason(t *testing.T) {
	for _, detail := range []string{"quota exceeded for this account", "invalid api key", "provider returned an unexpected refusal"} {
		var reported *acp.RequestError
		if !errors.As(nativeFailure(detail), &reported) || reported.Message != detail {
			t.Fatalf("native reason replaced: %v", reported)
		}
	}
}

func fixtureClient(t *testing.T, host agentclient.HostCallbacks) (*Client, context.Context, acp.NewSessionResponse) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	t.Cleanup(cancel)
	dir := t.TempDir()
	client, err := NewClient(ctx, fixtureOptions(t, dir), host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 4*time.Second)
		defer stop()
		if err := client.Close(cleanup); err != nil {
			t.Error(err)
		}
	})
	if _, err = client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber}); err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: dir, McpServers: []acp.McpServer{}})
	if err != nil {
		t.Fatal(err)
	}
	return client, ctx, session
}

func fixtureOptions(t *testing.T, dir string) Options {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Options{
		Executable: executable, PrefixArgs: []string{"-test.run=^TestPiRPCFixture$", "--"},
		Environment:      append(os.Environ(), "ACP_PI_NEXT_FIXTURE=1", "PI_CODING_AGENT_DIR="+dir),
		WorkingDirectory: dir, PermissionMode: "full-access",
	}
}

type publicHost struct {
	// Client supplies unused SDK callbacks for the public wire fixture.
	acp.Client
}

func (publicHost) SessionUpdate(context.Context, acp.SessionNotification) error { return nil }

func TestPublicACPPreservesHandledAndTerminalUsage(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	agent, err := agentclient.NewACPAgent(func(host agentclient.HostCallbacks) (agentclient.Client, error) {
		return NewClient(ctx, fixtureOptions(t, dir), host)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := agent.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	toAgent, fromClient := io.Pipe()
	toClient, fromAgent := io.Pipe()
	defer toAgent.Close()
	defer fromClient.Close()
	defer toClient.Close()
	defer fromAgent.Close()
	peer := acp.NewClientSideConnection(publicHost{}, fromClient, toClient)
	_ = acp.NewAgentSideConnectionWithBinder(agent, fromAgent, toAgent, agent.SetAgentConnection)
	capabilities, err := peer.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1, ClientCapabilities: acp.ClientCapabilities{Meta: map[string]any{acpmeta.NativeTurnReceiptsCapability: true}}})
	if err != nil || capabilities.AgentInfo == nil || acpmeta.RuntimeVersion(capabilities.AgentInfo.Meta) != "0.85.1" || capabilities.Meta[acpmeta.NativeTurnReceiptsCapability] != acpmeta.NativeTurnReceiptsMethod {
		t.Fatalf("Pi native receipt negotiation: %+v %v", capabilities, err)
	}
	session, err := peer.NewSession(ctx, acp.NewSessionRequest{Cwd: dir, McpServers: []acp.McpServer{}})
	if err != nil {
		t.Fatal(err)
	}
	prompt := func(text string) acpmeta.NativeTurn {
		t.Helper()
		got, err := peer.Prompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(text)}})
		turn, ok := acpmeta.ReadNativeTurn(got.Meta)
		if err != nil || !ok || got.StopReason != acp.StopReasonEndTurn || turn.Status != "completed" || len(turn.ConsumedInputIDs) != 1 || got.UserMessageId != nil {
			t.Fatalf("public prompt %q: %+v %v", text, got, err)
		}
		return turn
	}
	handled := prompt("/handled")
	if handled.Usage != nil || handled.NativeTurnID != nil {
		t.Fatalf("handled extension command invented model evidence: %+v", handled)
	}
	answered := prompt("second")
	if answered.Usage == nil || answered.Usage.InputTokens == nil || *answered.Usage.InputTokens != 2 {
		t.Fatalf("public usage: %+v", answered.Usage)
	}
	raw, err := peer.CallExtension(ctx, acpmeta.NativeTurnReceiptsMethod, acpmeta.NativeTurnReceiptsRequest{SessionID: string(session.SessionId), AckInvocationIDs: []string{handled.InvocationID}})
	var page acpmeta.NativeTurnReceiptsResponse
	if err != nil || json.Unmarshal(raw, &page) != nil || len(page.Receipts) != 1 || page.Receipts[0].Turn.InvocationID != answered.InvocationID {
		t.Fatalf("public receipt: %s %v", raw, err)
	}
	raw, err = peer.CallExtension(ctx, acpmeta.CompactMethod, acpmeta.CompactRequest{SessionID: string(session.SessionId)})
	var compact acpmeta.CompactResponse
	if err != nil || json.Unmarshal(raw, &compact) != nil || compact.Compaction == nil || strings.Contains(string(raw), "private") {
		t.Fatalf("public compact: %s %v", raw, err)
	}
	control, ok := acpmeta.ReadNativeTurn(compact.Meta)
	if !ok || control.InvocationID == "" || control.InvocationID == answered.InvocationID || control.Usage == nil || control.Usage.InputTokens == nil || *control.Usage.InputTokens != 12 {
		t.Fatalf("missing compact consumption: %+v", control)
	}
	for _, ack := range []string{answered.InvocationID, control.InvocationID} {
		raw, err = peer.CallExtension(ctx, acpmeta.NativeTurnReceiptsMethod, acpmeta.NativeTurnReceiptsRequest{SessionID: string(session.SessionId), AckInvocationIDs: []string{ack}})
		page = acpmeta.NativeTurnReceiptsResponse{}
		if err != nil || json.Unmarshal(raw, &page) != nil || strings.Contains(string(raw), "private") {
			t.Fatalf("invalid public receipt: %s %v", raw, err)
		}
		if ack == answered.InvocationID && (len(page.Receipts) != 1 || page.Receipts[0].Turn.InvocationID != control.InvocationID) ||
			ack == control.InvocationID && len(page.Receipts) != 0 {
			t.Fatalf("lost or duplicated compact receipt: %s", raw)
		}
	}
	if _, err := peer.UnstableDeleteSession(ctx, acp.UnstableDeleteSessionRequest{SessionId: session.SessionId}); err != nil {
		t.Fatalf("public Pi history deletion: %v", err)
	}
	if _, err := os.Stat(string(session.SessionId)); !os.IsNotExist(err) {
		t.Fatalf("native history still exists: %v", err)
	}
}

func TestResumeAndClonePreserveTheNativeFile(t *testing.T) {
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
	id := session.SessionId
	if !filepath.IsAbs(string(id)) {
		t.Fatal("missing exact native path")
	}
	cwd := client.options.WorkingDirectory
	if _, err := client.CloseSession(ctx, acp.CloseSessionRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	// A previously stored UUID remains resumable when its exact file and cwd match.
	if _, err := client.ResumeSession(ctx, acp.ResumeSessionRequest{SessionId: "native", Cwd: cwd}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CloseSession(ctx, acp.CloseSessionRequest{SessionId: "native"}); err != nil {
		t.Fatal(err)
	}
	receipt := t.TempDir()
	request := acp.UnstableForkSessionRequest{SessionId: id, Cwd: cwd, Meta: map[string]any{"forkReceiptDirectory": receipt}}
	fork, err := client.UnstableForkSession(ctx, request)
	if err != nil || fork.SessionId == id || !filepath.IsAbs(string(fork.SessionId)) {
		t.Fatalf("fork: %+v %v", fork, err)
	}
	request.Meta["reconcileOnly"] = true
	got, err := client.UnstableForkSession(ctx, request)
	if err != nil || got.SessionId != fork.SessionId {
		t.Fatalf("fork receipt: %+v %v", got, err)
	}
	if _, err := os.Stat(string(id)); err != nil {
		t.Fatalf("source did not survive: %v", err)
	}
}

func TestManagedBridgeKeepsMCPValuesOutOfSource(t *testing.T) {
	ctx := context.Background()
	options := fixtureOptions(t, t.TempDir())
	options.MCPModulePath = filepath.Join(options.WorkingDirectory, "bridge.js")
	client, err := NewClient(ctx, options, agentclient.HostCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	secret := "fixture-bearer-do-not-embed"
	instructions := "developer instructions"
	config, err := openResources(options.WorkingDirectory, nil, nil, []acp.McpServer{{Http: &acp.McpServerHttpInline{
		Name: "fixture", Url: "https://example.test/mcp", Headers: []acp.HttpHeader{{Name: "Authorization", Value: secret}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	config.instructions = &instructions
	dir, args, env, err := client.prepareResources(options.WorkingDirectory, config)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	source, err := os.ReadFile(filepath.Join(dir, "extension.ts"))
	if err != nil || strings.Contains(string(source), secret) || len(env) != 1 || !strings.Contains(env[0], secret) {
		t.Fatalf("incorrect bridge value placement: %v", err)
	}
	if len(args) < 2 || args[0] != "--append-system-prompt" {
		t.Fatalf("instruction arguments: %v", args)
	}
	got, err := os.ReadFile(args[1])
	if err != nil || string(got) != instructions {
		t.Fatalf("instruction file %q, %v", got, err)
	}
}

func TestMixedContentAndEditPatch(t *testing.T) {
	raw := json.RawMessage(`[{"type":"text","text":"one"},{"type":"thinking","thinking":"internal","text":"private"},{"type":"toolCall","name":"edit","id":"call"},{"type":"text","text":"two"}]`)
	if got := messageText(raw); got != "onetwo" || len(messageContent(raw)) != 2 {
		t.Errorf("mixed message %q", got)
	}
	e := &turnEvents{session: &session{id: "session"}, outcome: &agentclient.NativeOutcome{}, tools: make(map[acp.ToolCallId]bool), delivery: make(chan observed, 4)}
	for _, line := range []string{
		`{"type":"agent_start"}`,
		`{"type":"tool_execution_start","toolName":"edit","toolCallId":"edit-1","args":{"path":"code.go"}}`,
		`{"type":"tool_execution_end","toolName":"edit","toolCallId":"edit-1","result":{"content":[{"type":"text","text":"done"}],"details":{"patch":"@@ -1 +1 @@\n-a\n+b","private":"skip"}}}`,
	} {
		if e.apply([]byte(line)) {
			t.Fatalf("rejected %s", line)
		}
	}
	if len(e.delivery) != 2 {
		t.Fatalf("got %d updates", len(e.delivery))
	}
	<-e.delivery
	update := (<-e.delivery).notification.Update.ToolCallUpdate
	fields, _ := update.RawOutput.(map[string]any)
	if len(fields) != 1 || fields["patch"] != "@@ -1 +1 @@\n-a\n+b" || len(update.Content) != 1 {
		t.Fatalf("edit result %+v", update)
	}
}

func TestPiCompactionCountsAndContext(t *testing.T) {
	var boundaries []acpmeta.ContextCompaction
	var live []*acp.SessionUsageUpdate
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{Observe: func(_ context.Context, _ agentclient.Scope, note acp.SessionNotification) error {
		if b, ok := acpmeta.ReadContextCompaction(note); ok {
			boundaries = append(boundaries, b)
		}
		if u := note.Update.UsageUpdate; u != nil {
			live = append(live, u)
		}
		return nil
	}})
	res, err := client.Compact(ctx, acpmeta.CompactRequest{SessionID: string(session.SessionId)})
	if err != nil || res.Compaction == nil || res.Compaction.TokensBefore != 181 || res.Compaction.TokensAfter != 31 {
		t.Errorf("manual response: %+v %v", res, err)
	}
	turn, ok := acpmeta.ReadNativeTurn(res.Meta)
	if !ok || turn.InvocationID == "" || turn.Status != acpmeta.NativeTurnCompleted || len(turn.ConsumedInputIDs) != 0 ||
		turn.Usage == nil || !turn.Usage.Complete || turn.Usage.InputTokens == nil || *turn.Usage.InputTokens != 12 ||
		turn.Usage.OutputTokens == nil || *turn.Usage.OutputTokens != 7 || turn.Usage.ReasoningTokens == nil || *turn.Usage.ReasoningTokens != 2 ||
		turn.Usage.CacheReadTokens == nil || *turn.Usage.CacheReadTokens != 4 {
		t.Errorf("manual compaction has its own consumption: %+v", turn.Usage)
	}
	for _, prompt := range []string{"auto", "before-start", "cancelled-compact", "failed-compact", "unfinished-compact"} {
		boundaries, live = nil, nil
		run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(prompt)}}, agentclient.PromptOptions{})
		if err != nil {
			t.Fatal(err)
		}
		out := run().Outcome
		wantInput, wantOutput, wantReasoning := int64(70), int64(2), int64(1)
		if prompt == "auto" || prompt == "before-start" {
			wantInput, wantOutput, wantReasoning = 82, 9, 3
		}
		if out == nil || out.Turn.Status != acpmeta.NativeTurnCompleted || out.Turn.Usage == nil ||
			out.Turn.Usage.InputTokens == nil || *out.Turn.Usage.InputTokens != wantInput || out.Turn.Usage.OutputTokens == nil ||
			*out.Turn.Usage.OutputTokens != wantOutput || out.Turn.Usage.ReasoningTokens == nil || *out.Turn.Usage.ReasoningTokens != wantReasoning {
			t.Fatalf("invalid settlement %s: %+v", prompt, out)
		}
		if len(boundaries) != 2 || boundaries[0].ID == "" || boundaries[0].ID != boundaries[1].ID || boundaries[0].Status != acpmeta.CompactionRunning {
			t.Errorf("%s: no paired compaction: %+v", prompt, boundaries)
			continue
		}
		// The last request occupies 70 input + 5 cached + 2 written + 2 output.
		if prompt == "auto" && (boundaries[0].TokensBefore != 79 || !boundaries[0].EstimatedBefore) {
			t.Errorf("missing estimated pre-compaction sample: %+v", boundaries[0])
		}
		end := boundaries[1]
		switch prompt {
		case "cancelled-compact", "failed-compact", "unfinished-compact":
			want := acpmeta.CompactionCancelled
			if prompt == "failed-compact" || prompt == "unfinished-compact" {
				want = acpmeta.CompactionFailed
			}
			if end.Status != want || end.TokensAfter != 0 {
				t.Errorf("%s: invented compaction: %+v", prompt, end)
			}
		default:
			if end.Status != "" || end.EstimatedBefore || end.TokensBefore != 181 || end.TokensAfter != 31 {
				t.Errorf("%s: missing size: %+v", prompt, end)
			}
		}
		usage := out.ContextUsage
		if usage.UsedTokens == nil || usage.WindowTokens == nil || *usage.WindowTokens != 200 || len(live) < 2 || live[0].Used != 79 || live[0].Meta[acpmeta.ContextEstimatedKey] != true {
			t.Errorf("%s: live usage %v, final %+v", prompt, live, usage)
			continue
		}
		last := live[len(live)-1]
		if prompt == "auto" {
			if *usage.UsedTokens != 31 || !usage.Estimated || last.Used != 31 || last.Meta[acpmeta.ContextEstimatedKey] != true {
				t.Errorf("lost compacted estimate: %+v %+v", usage, last)
			}
		} else if *usage.UsedTokens != 90 || usage.Estimated || last.Used != 90 || last.Meta[acpmeta.ContextEstimatedKey] == true {
			t.Errorf("%s: trusted reading lost: %+v", prompt, last)
		}
	}
}

func TestPromptWaitsForSettlementAndReportsOnlyInvocationUsage(t *testing.T) {
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
	for _, tc := range []struct {
		// prompt selects the native fixture branch.
		prompt string
		// text is the native terminal answer.
		text string
		// input is the measured uncached input for this invocation.
		input int64
	}{{"first", "second attempt", 9}, {"second", "done", 2}} {
		run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(tc.prompt)}}, agentclient.PromptOptions{})
		if err != nil {
			t.Fatal(err)
		}
		got := run()
		if got.Receipt.Admission != agentclient.AdmissionConfirmed || got.Outcome == nil || got.Outcome.Turn.Status != "completed" || got.Outcome.NativeFailure != nil || got.Outcome.FinalMessage == nil || got.Outcome.FinalMessage.Text != tc.text {
			t.Fatalf("prompt %q settled incorrectly: %+v / %+v", tc.prompt, got, got.Outcome)
		}
		usage := got.Outcome.Turn.Usage
		if usage == nil || usage.InputTokens == nil || *usage.InputTokens != tc.input || usage.CacheReadTokens != nil || !usage.Complete {
			t.Fatalf("prompt %q usage: %+v", tc.prompt, usage)
		}
	}
}

func TestRejectedAndCancelledPromptsKeepTheirNativeEvidence(t *testing.T) {
	started := make(chan struct{}, 1)
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{Observe: func(_ context.Context, _ agentclient.Scope, _ acp.SessionNotification) error {
		select {
		case started <- struct{}{}:
		default:
		}
		return nil
	}})
	reserve := func(prompt string) func() agentclient.PromptResult {
		run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(prompt)}}, agentclient.PromptOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	rejected := reserve("reject")()
	if rejected.Receipt.Admission != agentclient.AdmissionNotAccepted || rejected.Receipt.Submission != agentclient.SubmissionSent || rejected.Receipt.OperationError == nil || rejected.Outcome != nil {
		t.Fatalf("rejected prompt: %+v", rejected)
	}
	done := make(chan agentclient.PromptResult, 1)
	run := reserve("cancel")
	go func() { done <- run() }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := client.Cancel(acp.CancelNotification{SessionId: session.SessionId}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.Outcome == nil || got.Outcome.Turn.Status != "cancelled" || got.Outcome.Turn.Usage != nil {
			t.Fatalf("cancelled prompt: %+v / %+v", got, got.Outcome)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	got := reserve("second")()
	if got.Outcome == nil || got.Outcome.FinalMessage == nil || got.Outcome.FinalMessage.Text != "done" {
		t.Fatalf("late events contaminated next prompt: %+v", got.Outcome)
	}
}

func TestNativeModelAndThinkingUseObservedMenus(t *testing.T) {
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
	if len(session.ConfigOptions) != 2 || session.ConfigOptions[0].Select.CurrentValue != "test/alpha" {
		t.Fatalf("initial configuration: %+v", session.ConfigOptions)
	}
	set := func(id, value string) (acp.SetSessionConfigOptionResponse, error) {
		return client.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
			SessionId: session.SessionId, ConfigId: acp.SessionConfigId(id), Value: acp.SessionConfigValueId(value),
		}})
	}
	if _, err := set("reasoning", "max"); err == nil {
		t.Fatal("accepted unsupported thinking level")
	}
	got, err := set("model", "other/lab/beta")
	if err != nil || len(got.ConfigOptions) != 2 || got.ConfigOptions[0].Select.CurrentValue != "other/lab/beta" {
		t.Fatalf("set model: %+v %v", got, err)
	}
	got, err = set("reasoning", "max")
	if err != nil || got.ConfigOptions[1].Select.CurrentValue != "max" {
		t.Fatalf("set thinking: %+v %v", got, err)
	}
}

func TestProcessExitKeepsUnknownTerminalUsage(t *testing.T) {
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
	run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("exit")}}, agentclient.PromptOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := run()
	if got.Receipt.Admission != agentclient.AdmissionConfirmed || got.Outcome == nil || got.Outcome.Turn.Status != "" || got.Outcome.Turn.Usage != nil || got.Outcome.OperationError == nil {
		t.Fatalf("native process exit: %+v / %+v", got, got.Outcome)
	}
	if _, err := client.CloseSession(ctx, acp.CloseSessionRequest{SessionId: session.SessionId}); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestReceiptReaderSurvivesIdleAndDrainsAfterClose(t *testing.T) {
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
	request := acpmeta.NativeTurnReceiptsRequest{SessionID: string(session.SessionId)}
	idle, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if page, err := client.ReadNativeOutcomes(idle, request, true); !errors.Is(err, context.DeadlineExceeded) || len(page.Outcomes) != 0 {
		t.Fatalf("idle receipt reader returned before native owner closed: %+v %v", page, err)
	}
	if _, err := client.CloseSession(ctx, acp.CloseSessionRequest{SessionId: session.SessionId}); err != nil {
		t.Fatal(err)
	}
	if page, err := client.ReadNativeOutcomes(ctx, request, false); err != nil || len(page.Outcomes) != 0 {
		t.Fatalf("closed session's empty receipt drain: %+v %v", page, err)
	}
}

func TestUnknownUsageComponentPreservesObservedSubtotal(t *testing.T) {
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
	run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("partial")}}, agentclient.PromptOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := run()
	if got.Outcome == nil {
		t.Fatalf("partial prompt: %+v", got)
	}
	usage := got.Outcome.Turn.Usage
	if usage == nil || usage.Complete || usage.Coverage != "assistant_messages" || len(usage.Observations) != 0 ||
		usage.CacheReadTokens == nil || *usage.CacheReadTokens != 5 || usage.CacheWriteTokens == nil || *usage.CacheWriteTokens != 0 ||
		usage.InputTokens == nil || *usage.InputTokens != 7 || usage.OutputTokens == nil || *usage.OutputTokens != 3 {
		t.Fatalf("partial primary usage: %+v", usage)
	}
	model := usage.Models["test/alpha"]
	if model.CacheReadTokens == nil || *model.CacheReadTokens != 5 || model.CacheWriteTokens == nil || *model.CacheWriteTokens != 0 {
		t.Fatalf("partial model usage: %+v", usage.Models)
	}
}

func TestContinuationCanOnlySubmitOnce(t *testing.T) {
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
	reserve := func() func() agentclient.PromptResult {
		t.Helper()
		run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("second")}}, agentclient.PromptOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	first := reserve()
	if got := first(); got.Outcome == nil {
		t.Fatalf("first prompt: %+v", got)
	}
	second := reserve()
	if got := first(); got.Receipt.Submission != agentclient.SubmissionNotSent || got.Receipt.OperationError == nil || got.Outcome != nil {
		t.Fatalf("duplicate continuation attempted to submit: %+v", got)
	}
	if _, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("third")}}, agentclient.PromptOptions{}); err == nil {
		t.Fatal("duplicate continuation released another reservation")
	}
	if got := second(); got.Outcome == nil || got.Outcome.Turn.Status != "completed" {
		t.Fatalf("duplicate continuation disturbed current reservation: %+v", got)
	}
}

func TestTerminalEventsRemainAuthoritativeWhenACKIsLost(t *testing.T) {
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
	run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("lost-ack")}}, agentclient.PromptOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := run()
	if got.Receipt.Admission != agentclient.AdmissionConfirmed || got.Receipt.OperationError != nil || got.Outcome == nil ||
		got.Outcome.Turn.Status != "completed" || got.Outcome.OperationError != nil ||
		got.Outcome.Turn.Usage == nil || got.Outcome.Turn.Usage.InputTokens == nil || *got.Outcome.Turn.Usage.InputTokens != 7 {
		t.Fatalf("terminal preceding absent ACK: %+v / %+v", got, got.Outcome)
	}
}

func TestLegacyCancelRetiresProcessWithoutInventingSettlement(t *testing.T) {
	observed := make(chan struct{}, 1)
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{Observe: func(context.Context, agentclient.Scope, acp.SessionNotification) error {
		select {
		case observed <- struct{}{}:
		default:
		}
		return nil
	}})
	run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("legacy-cancel")}}, agentclient.PromptOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan agentclient.PromptResult, 1)
	go func() { done <- run() }()
	select {
	case <-observed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := client.Cancel(acp.CancelNotification{SessionId: session.SessionId}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.Outcome == nil || got.Outcome.Turn.Status != "" || got.Outcome.OperationError == nil || got.Outcome.Turn.Usage != nil {
			t.Fatalf("unproven legacy cancellation: %+v / %+v", got, got.Outcome)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("second")}}, agentclient.PromptOptions{}); err == nil {
		t.Fatal("closed legacy owner accepted another prompt")
	}
	if _, err := client.CloseSession(ctx, acp.CloseSessionRequest{SessionId: session.SessionId}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ResumeSession(ctx, acp.ResumeSessionRequest{SessionId: session.SessionId, Cwd: client.options.WorkingDirectory}); err != nil {
		t.Fatal(err)
	}
}

func TestPromptConsumesLongStreamBeforeAcknowledgment(t *testing.T) {
	for _, prompt := range []string{"preack-stream", "preack-stream-long"} {
		t.Run(prompt, func(t *testing.T) {
			client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
			run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(prompt)}}, agentclient.PromptOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got := run()
			if got.Receipt.Submission != agentclient.SubmissionSent || got.Receipt.Admission != agentclient.AdmissionConfirmed ||
				got.Receipt.OperationError != nil || got.Outcome == nil || got.Outcome.Turn.Status != acpmeta.NativeTurnCompleted ||
				got.Outcome.OperationError != nil || got.Outcome.Turn.Usage == nil || got.Outcome.Turn.Usage.InputTokens == nil ||
				*got.Outcome.Turn.Usage.InputTokens != 7 {
				t.Fatalf("pre-ACK stream lost its terminal evidence: %+v / %+v", got.Receipt, got.Outcome)
			}
		})
	}
}

func TestPromptObservesAndCancelsWithoutAcknowledgment(t *testing.T) {
	for _, prompt := range []string{"preack-gated", "preack-cancel"} {
		t.Run(prompt, func(t *testing.T) {
			observed := make(chan struct{}, 1)
			client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{Observe: func(context.Context, agentclient.Scope, acp.SessionNotification) error {
				select {
				case observed <- struct{}{}:
				default:
				}
				return nil
			}})
			reserve := func(text string) func() agentclient.PromptResult {
				t.Helper()
				run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(text)}}, agentclient.PromptOptions{})
				if err != nil {
					t.Fatal(err)
				}
				return run
			}
			done := make(chan agentclient.PromptResult, 1)
			run := reserve(prompt)
			go func() { done <- run() }()
			deadline := time.NewTimer(time.Second)
			defer deadline.Stop()
			select {
			case <-observed:
			case <-deadline.C:
				t.Fatal("native output was blocked behind the missing prompt ACK")
			}
			want := acpmeta.NativeTurnCompleted
			if prompt == "preack-cancel" {
				want = acpmeta.NativeTurnCancelled
				if err := client.Cancel(acp.CancelNotification{SessionId: session.SessionId}); err != nil {
					t.Fatal(err)
				}
			} else {
				s, err := client.session(session.SessionId)
				if err != nil {
					t.Fatal(err)
				}
				if err := s.rpc.call(ctx, "release_prompt", nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case got := <-done:
				if got.Receipt.Admission != agentclient.AdmissionConfirmed || got.Receipt.OperationError != nil ||
					got.Outcome == nil || got.Outcome.Turn.Status != want || got.Outcome.OperationError != nil {
					t.Fatalf("missing ACK changed native settlement: %+v / %+v", got.Receipt, got.Outcome)
				}
			case <-deadline.C:
				t.Fatal("native terminal waited for the missing prompt ACK")
			}
			got := reserve("second")()
			if got.Outcome == nil || got.Outcome.Turn.Status != acpmeta.NativeTurnCompleted || got.Outcome.FinalMessage == nil ||
				got.Outcome.FinalMessage.Text != "done" || got.Outcome.Turn.Usage == nil || got.Outcome.Turn.Usage.InputTokens == nil ||
				*got.Outcome.Turn.Usage.InputTokens != 2 || got.Receipt.OperationError != nil {
				t.Fatalf("late ACK or records contaminated the next invocation: %+v / %+v", got.Receipt, got.Outcome)
			}
		})
	}
}

func TestPromptKeepsNativeEvidenceWhenAcknowledgmentRejects(t *testing.T) {
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
	run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("preack-reject")}}, agentclient.PromptOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := run()
	if got.Receipt.Admission != agentclient.AdmissionConfirmed || got.Receipt.OperationError == nil || got.Outcome == nil ||
		got.Outcome.Turn.Status != acpmeta.NativeTurnCompleted || got.Outcome.Turn.Usage == nil || got.Outcome.Turn.Usage.InputTokens == nil || *got.Outcome.Turn.Usage.InputTokens != 7 {
		t.Fatalf("rejection erased observed native work: %+v / %+v", got.Receipt, got.Outcome)
	}
}

func TestPromptKeepsUsageWithoutAcknowledgmentOrSettlement(t *testing.T) {
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
	run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("preack-exit")}}, agentclient.PromptOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := run()
	if got.Receipt.Admission != agentclient.AdmissionConfirmed || got.Outcome == nil || got.Outcome.Turn.Status != "" ||
		got.Outcome.OperationError == nil || got.Outcome.Turn.Usage == nil || got.Outcome.Turn.Usage.Complete ||
		got.Outcome.Turn.Usage.InputTokens == nil || *got.Outcome.Turn.Usage.InputTokens != 7 {
		t.Fatalf("disconnect erased measured usage or invented settlement: %+v / %+v", got.Receipt, got.Outcome)
	}
}

func TestPromptObservationOverflowKeepsNativeTerminal(t *testing.T) {
	for _, tc := range []struct {
		// prompt chooses settlement before or through the cancellation controls.
		prompt string
		// want is the terminal reported by the native fixture.
		want string
	}{
		{"preack-gated-overflow", acpmeta.NativeTurnCompleted},
		{"preack-gated-overflow-cancel", acpmeta.NativeTurnCancelled},
	} {
		t.Run(tc.prompt, func(t *testing.T) {
			observed := make(chan struct{}, 1)
			release := make(chan struct{})
			client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{Observe: func(context.Context, agentclient.Scope, acp.SessionNotification) error {
				select {
				case observed <- struct{}{}:
				default:
				}
				<-release
				return nil
			}})
			defer close(release)
			run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(tc.prompt)}}, agentclient.PromptOptions{})
			if err != nil {
				t.Fatal(err)
			}
			s, err := client.session(session.SessionId)
			if err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			target := s.turn
			s.mu.Unlock()
			done := make(chan agentclient.PromptResult, 1)
			go func() { done <- run() }()
			select {
			case <-observed:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if err := s.rpc.call(ctx, "release_prompt", nil, nil); err != nil {
				t.Fatalf("blocked observer prevented a control response: %v", err)
			}
			select {
			case <-target.ctx.Done():
			case <-ctx.Done():
				t.Fatal("observer overflow did not interrupt delivery")
			}
			// The callback deliberately remains blocked through settlement. Its bounded
			// delivery timeout cannot erase the reader's terminal or block queue cleanup.
			select {
			case got := <-done:
				if got.Receipt.Admission != agentclient.AdmissionConfirmed || got.Receipt.OperationError != nil || got.Outcome == nil ||
					got.Outcome.Turn.Status != tc.want || got.Outcome.OperationError != nil || got.Outcome.DeliveryError == nil ||
					got.Outcome.Turn.Usage == nil || got.Outcome.Turn.Usage.InputTokens == nil || *got.Outcome.Turn.Usage.InputTokens != 7 {
					t.Fatalf("observer overflow changed native settlement: %+v / %+v", got.Receipt, got.Outcome)
				}
			case <-ctx.Done():
				t.Fatal("blocked observer prevented bounded prompt settlement")
			}
		})
	}
}

func TestPromptCloseBeforeAcknowledgmentKeepsObservedWork(t *testing.T) {
	observed := make(chan struct{}, 1)
	release := make(chan struct{})
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{Observe: func(context.Context, agentclient.Scope, acp.SessionNotification) error {
		select {
		case observed <- struct{}{}:
		default:
		}
		<-release
		return nil
	}})
	defer close(release)
	run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("preack-gated")}}, agentclient.PromptOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan agentclient.PromptResult, 1)
	go func() { done <- run() }()
	select {
	case <-observed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := client.CloseSession(ctx, acp.CloseSessionRequest{SessionId: session.SessionId}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.Receipt.Submission != agentclient.SubmissionSent || got.Receipt.Admission != agentclient.AdmissionConfirmed ||
			got.Outcome == nil || got.Outcome.Turn.Status != "" || !got.Outcome.ObservedOutput || got.Outcome.OperationError == nil || got.Outcome.DeliveryError == nil {
			t.Fatalf("close lost execution evidence or invented a terminal: %+v / %+v", got.Receipt, got.Outcome)
		}
	case <-ctx.Done():
		t.Fatal("close left the missing ACK waiter running")
	}
}

func TestPromptWithoutAcknowledgmentOrNativeEvidenceStaysUnknown(t *testing.T) {
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
	run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("preack-unknown-exit")}}, agentclient.PromptOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := run()
	if got.Receipt.Submission != agentclient.SubmissionSent || got.Receipt.Admission != agentclient.AdmissionUnknown ||
		got.Receipt.OperationError == nil || got.Outcome != nil {
		t.Fatalf("disconnect invented native acceptance: %+v / %+v", got.Receipt, got.Outcome)
	}
}

func TestPromptCancelledBeforeSubmissionStaysUnsent(t *testing.T) {
	client, ctx, session := fixtureClient(t, agentclient.HostCallbacks{})
	lifetime, cancel := context.WithCancel(ctx)
	run, err := client.ReservePrompt(lifetime, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("second")}}, agentclient.PromptOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	got := run()
	if got.Receipt.Submission != agentclient.SubmissionNotSent || got.Receipt.Admission != agentclient.AdmissionNotAccepted ||
		!errors.Is(got.Receipt.OperationError, context.Canceled) || got.Outcome != nil {
		t.Fatalf("pre-submit cancellation invented native work: %+v", got)
	}
}

func TestPiRPCFixture(t *testing.T) {
	if expected := os.Getenv("PI_FIXTURE_PLUGIN"); expected != "" {
		i := slices.Index(os.Args, "--extension")
		if slices.Contains(os.Args, "--version") {
			if i >= 0 {
				os.Exit(85)
			}
		} else if i < 0 || i+1 >= len(os.Args) || os.Args[i+1] != expected {
			os.Exit(86)
		}
	}
	if os.Getenv("ACP_PI_NEXT_FIXTURE") != "1" {
		return
	}
	if containsArg("--version") {
		fmt.Fprintln(os.Stdout, "0.85.1")
		os.Exit(0)
	}
	root := os.Getenv("PI_CODING_AGENT_DIR")
	sessionDir := filepath.Join(root, "sessions")
	_ = os.MkdirAll(sessionDir, 0700)
	sessionFile := filepath.Join(sessionDir, "native.jsonl")
	sessionID := "native"
	if existing := argValue("--session"); existing != "" {
		item, err := sessionHeader(existing)
		if err != nil {
			os.Exit(10)
		}
		sessionFile, sessionID = existing, item.ID
	}
	model := map[string]any{"provider": "test", "id": "alpha", "name": "Alpha", "contextWindow": 200}
	beta := map[string]any{"provider": "other", "id": "lab/beta", "name": "Beta"}
	level := "off"
	if !containsArg("--no-session") && argValue("--session") == "" {
		cwd, _ := os.Getwd()
		header, _ := json.Marshal(map[string]any{"type": "session", "id": "native", "cwd": cwd})
		_ = os.WriteFile(sessionFile, append(header, '\n'), 0600)
	}
	out := json.NewEncoder(os.Stdout)
	event := func(typ string, fields map[string]any) {
		if fields == nil {
			fields = map[string]any{}
		}
		fields["type"] = typ
		if err := out.Encode(fields); err != nil {
			os.Exit(2)
		}
	}
	message := func(text, reason string, input int64) {
		event("message_end", map[string]any{"message": map[string]any{"role": "assistant", "provider": model["provider"], "model": model["id"], "stopReason": reason, "errorMessage": "temporary retry", "content": []any{map[string]any{"type": "text", "text": text}}, "usage": map[string]any{"input": input, "output": 1}}})
	}
	if containsArg("--extension") {
		event("extension_ui_request", map[string]any{"method": "setStatus", "statusKey": "acp-go.extension-ready", "statusText": "ready"})
	}
	cleared, legacy := false, false
	var contextTokens any = 90
	compactResult := map[string]any{"tokensBefore": 181, "estimatedTokensAfter": 31, "summary": "private",
		"usage": map[string]any{"input": 12, "output": 7, "cacheRead": 4, "cacheWrite": 0, "reasoning": 2, "totalTokens": 23}}
	latePromptID := ""
	pendingBurst, pendingCancellation := false, false
	scan := bufio.NewScanner(os.Stdin)
	for scan.Scan() {
		var request map[string]any
		if json.Unmarshal(scan.Bytes(), &request) != nil {
			os.Exit(3)
		}
		typ := request["type"].(string)
		respond := func(success bool, data any) {
			event("response", map[string]any{"id": request["id"], "command": typ, "success": success, "data": data, "error": "fixture rejection"})
		}
		switch typ {
		case "get_state":
			respond(true, map[string]any{"sessionFile": sessionFile, "sessionId": sessionID, "model": model, "thinkingLevel": level})
		case "get_available_models":
			respond(true, map[string]any{"models": []any{map[string]any{"provider": "test", "id": "alpha", "name": "Alpha"}, beta}})
		case "get_available_thinking_levels":
			levels := []string{"off", "high"}
			if model["provider"] == "other" {
				levels = append(levels, "max")
			}
			respond(true, map[string]any{"levels": levels})
		case "set_model":
			if request["provider"] != "other" || request["modelId"] != "lab/beta" {
				respond(false, nil)
				continue
			}
			model, level = beta, "off"
			respond(true, model)
		case "set_thinking_level":
			level = request["level"].(string)
			respond(true, nil)
		case "compact":
			respond(true, compactResult)
		case "get_session_stats":
			respond(true, map[string]any{"tokens": map[string]any{"input": 9999}, "contextUsage": map[string]any{"tokens": contextTokens, "contextWindow": 200}})
		case "get_commands":
			respond(true, map[string]any{"commands": []any{}})
		case "clone":
			sessionFile, sessionID = filepath.Join(sessionDir, "clone.jsonl"), "clone"
			cwd, _ := os.Getwd()
			data, _ := json.Marshal(map[string]any{"type": "session", "id": sessionID, "cwd": cwd})
			if os.WriteFile(sessionFile, append(data, '\n'), 0600) != nil {
				os.Exit(11)
			}
			respond(true, map[string]any{"cancelled": false})
		case "release_prompt":
			if pendingBurst {
				for range 300 {
					event("message_update", map[string]any{"assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "x"}})
				}
				pendingBurst = false
			}
			message("released before ACK", "stop", 7)
			if pendingCancellation {
				pendingCancellation = false
				respond(true, nil)
				continue
			}
			event("agent_settled", map[string]any{"aborted": false})
			respond(true, nil)
		case "prompt":
			prompt := request["message"].(string)
			if prompt == "auto" || prompt == "before-start" || prompt == "cancelled-compact" || prompt == "failed-compact" || prompt == "unfinished-compact" {
				contextTokens = 90
				respond(true, map[string]any{"disposition": "started"})
				compact := func(prefix string) {
					event(prefix+"compaction_start", nil)
					if prompt == "unfinished-compact" {
						return
					}
					switch prompt {
					case "cancelled-compact":
						event(prefix+"compaction_end", map[string]any{"aborted": true})
					case "failed-compact":
						event(prefix+"compaction_end", map[string]any{"errorMessage": "failed"})
					default:
						event(prefix+"compaction_end", map[string]any{"result": compactResult, "aborted": false})
					}
				}
				if prompt == "before-start" {
					compact("")
				}
				event("agent_start", nil)
				event("message_end", map[string]any{"message": map[string]any{"role": "assistant", "provider": "test", "model": "alpha", "stopReason": "stop", "content": "answer", "usage": map[string]any{"input": 70, "output": 2, "reasoning": 1, "cacheRead": 5, "cacheWrite": 2}}})
				event("agent_end", nil)
				if prompt != "before-start" {
					compact("auto_")
				}
				if prompt == "auto" {
					contextTokens = nil
				}
				event("agent_settled", map[string]any{"aborted": false})
				continue
			}
			if latePromptID != "" {
				event("response", map[string]any{"id": latePromptID, "command": "prompt", "success": true, "data": map[string]any{"disposition": "handled"}})
				message("late previous invocation", "stop", 500)
				latePromptID = ""
			}
			if strings.HasPrefix(prompt, "preack-") {
				if prompt == "preack-unknown-exit" {
					os.Exit(20)
				}
				event("agent_start", nil)
				if prompt == "preack-gated" || prompt == "preack-cancel" || strings.HasPrefix(prompt, "preack-gated-overflow") {
					pendingBurst = strings.HasPrefix(prompt, "preack-gated-overflow")
					pendingCancellation = prompt == "preack-gated-overflow-cancel"
					latePromptID = request["id"].(string)
					event("message_update", map[string]any{"assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "working before ACK"}})
					continue
				}
				if strings.HasPrefix(prompt, "preack-stream") {
					deltas := 300
					if prompt == "preack-stream-long" {
						deltas = 4096
					}
					for range deltas {
						event("message_update", map[string]any{"assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "x"}})
					}
				}
				message("native terminal before ACK", "stop", 7)
				if prompt == "preack-exit" {
					os.Exit(19)
				}
				if prompt == "preack-reject" {
					respond(false, nil)
				} else {
					event("agent_settled", map[string]any{"aborted": false})
					respond(true, map[string]any{"disposition": "started"})
					continue
				}
				event("agent_settled", map[string]any{"aborted": false})
				continue
			}
			if prompt == "/handled" {
				respond(true, map[string]any{"disposition": "handled"})
				continue
			}
			if prompt == "reject" {
				respond(false, nil)
				continue
			}
			if prompt == "lost-ack" {
				event("agent_start", nil)
				message("native terminal before ACK", "stop", 7)
				event("agent_settled", map[string]any{"aborted": false})
				os.Exit(18)
			}
			respond(true, map[string]any{"disposition": "started"})
			event("agent_start", nil)
			if prompt == "exit" {
				os.Exit(17)
			}
			if prompt == "cancel" || prompt == "legacy-cancel" {
				legacy = prompt == "legacy-cancel"
				event("message_update", map[string]any{"assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "working"}})
				continue
			}
			if prompt == "partial" {
				event("message_end", map[string]any{"message": map[string]any{
					"role": "assistant", "provider": "test", "model": "alpha", "stopReason": "toolUse",
					"usage": map[string]any{"input": 1, "output": 1, "cacheRead": 3, "cacheWrite": 0},
				}})
				message("next tool", "toolUse", 2)
				event("message_end", map[string]any{"message": map[string]any{
					"role": "assistant", "provider": "test", "model": "alpha", "stopReason": "stop",
					"usage": map[string]any{"input": 4, "output": 1, "cacheRead": 2},
				}})
			} else if prompt == "first" {
				message("retry output", "error", 4)
				event("agent_end", map[string]any{"willRetry": true})
				event("agent_start", nil)
				message("second attempt", "stop", 5)
			} else {
				message("done", "stop", 2)
			}
			event("agent_end", map[string]any{"willRetry": false})
			event("agent_settled", map[string]any{"aborted": false})
		case "clear_queue":
			if legacy {
				respond(false, nil)
				continue
			}
			cleared = true
			respond(true, map[string]any{"steering": []string{}, "followUp": []string{}})
		case "abort":
			if !cleared {
				os.Exit(4)
			}
			event("agent_settled", map[string]any{"aborted": true})
			message("late", "stop", 500)
			respond(true, nil)
		default:
			fmt.Fprintln(os.Stderr, "unexpected Pi RPC fixture request", strings.TrimSpace(typ))
			respond(false, nil)
		}
	}
	os.Exit(0)
}

func containsArg(value string) bool {
	for _, arg := range os.Args {
		if arg == value {
			return true
		}
	}
	return false
}

func argValue(flag string) string {
	for i, arg := range os.Args {
		if arg == flag && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	return ""
}

func TestPiLoadsLocalSkillPackageDuringRPCOnly(t *testing.T) {
	dir := t.TempDir()
	plugin, _ := filepath.EvalSymlinks(t.TempDir())
	options := fixtureOptions(t, dir)
	options.PluginDirectories = []string{plugin}
	options.Environment = append(options.Environment, "PI_FIXTURE_PLUGIN="+plugin)
	client, err := NewClient(t.Context(), options, agentclient.HostCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	if _, err = client.Initialize(t.Context(), acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err = client.NewSession(t.Context(), acp.NewSessionRequest{Cwd: dir}); err != nil {
		t.Fatal(err)
	}
}

func TestToolEventsKeepNativeKindAndLateArguments(t *testing.T) {
	for name, kind := range map[string]acp.ToolKind{"bash": acp.ToolKindExecute, "edit": acp.ToolKindEdit, "write": acp.ToolKindEdit, "grep": acp.ToolKindSearch, "ls": acp.ToolKindSearch, "find": acp.ToolKindSearch, "read": acp.ToolKindRead, "ext": acp.ToolKindOther} {
		t.Run(name, func(t *testing.T) {
			e := &turnEvents{session: &session{id: "s"}, outcome: &agentclient.NativeOutcome{}, tools: make(map[acp.ToolCallId]bool), delivery: make(chan observed, 4)}
			for _, line := range []string{
				`{"type":"agent_start"}`,
				`{"type":"tool_execution_start","toolName":"` + name + `","toolCallId":"t"}`,
				`{"type":"tool_execution_update","toolName":"` + name + `","toolCallId":"t","args":{"command":"pwd"},"partialResult":{"content":[{"type":"text","text":"one"}]}}`,
				`{"type":"tool_execution_end","toolName":"` + name + `","toolCallId":"t","args":{"command":"pwd"},"result":{"content":[{"type":"text","text":"one two"}]}}`,
			} {
				if e.apply([]byte(line)) {
					t.Fatalf("rejected %s", line)
				}
			}
			if len(e.delivery) != 3 {
				t.Fatalf("%d events", len(e.delivery))
			}
			start := (<-e.delivery).notification.Update.ToolCall
			mid := (<-e.delivery).notification.Update.ToolCallUpdate
			end := (<-e.delivery).notification.Update.ToolCallUpdate
			args, _ := json.Marshal(mid.RawInput)
			if start.Kind != kind || string(args) != `{"command":"pwd"}` || len(end.Content) != 1 || end.Content[0].Content.Content.Text.Text != "one two" {
				t.Fatalf("kind=%s arguments=%s final=%+v", start.Kind, args, end.Content)
			}
		})
	}
}
