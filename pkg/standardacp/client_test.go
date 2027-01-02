package standardacp_test

import (
	"bufio"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpclient"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	agentclient "github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/standardacp"
)

func TestGeminiVerifiedLegacyModelAcknowledgement(t *testing.T) {
	for _, version := range []string{"0.62.0", "0.65.0", "0.67.0", "99.0.0"} {
		t.Run(version, func(t *testing.T) {
			t.Setenv("STANDARD_ACP_GEMINI_VERSION", version)
			cwd := t.TempDir()
			client, ctx := newFixtureClient(t, standardacp.Gemini, cwd, agentclient.HostCallbacks{})
			if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
				t.Fatal(err)
			}
			session, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
				SessionId: session.SessionId, ConfigId: "model", Value: "fixture/alternate",
			}})
			if err != nil || len(result.ConfigOptions) != 1 || result.ConfigOptions[0].Select.CurrentValue != "fixture/alternate" {
				t.Fatalf("accepted native model change was not confirmed: %+v %v", result, err)
			}
		})
	}
}

func TestGeminiVerifiedPromptUsagePreservesNativeBreakdown(t *testing.T) {
	for _, tc := range []struct {
		// name identifies the native prompt usage shape.
		name string
		// version selects the native contract established by initialization.
		version string
		// raw is the per-prompt standard ACP usage payload.
		raw string
		// input is the expected uncached input, or nil when unproven.
		input *int64
		// output includes the native thought count when its semantics are verified.
		output int64
		// read is the cache-read subset, or nil when unproven.
		read *int64
		// reasoning is the output subset, or nil when unproven.
		reasoning *int64
	}{
		{name: "0.67 flash lite native breakdown", version: "0.67.0", raw: `{"inputTokens":23,"outputTokens":6,"totalTokens":29,"cachedReadTokens":4,"thoughtTokens":3}`,
			input: acp.Ptr(int64(19)), output: 9, read: acp.Ptr(int64(4)), reasoning: acp.Ptr(int64(3))},
		{name: "flash lite native breakdown", version: "0.65.0", raw: `{"inputTokens":23,"outputTokens":6,"totalTokens":29,"cachedReadTokens":4,"thoughtTokens":3}`,
			input: acp.Ptr(int64(19)), output: 9, read: acp.Ptr(int64(4)), reasoning: acp.Ptr(int64(3))},
		{name: "positive only optional counters omitted", version: "0.65.0", raw: `{"inputTokens":23,"outputTokens":6,"totalTokens":29}`,
			input: acp.Ptr(int64(23)), output: 6, read: acp.Ptr(int64(0)), reasoning: acp.Ptr(int64(0))},
		{name: "explicit optional zero", version: "0.65.0", raw: `{"inputTokens":23,"outputTokens":6,"totalTokens":29,"cachedReadTokens":0,"thoughtTokens":0}`,
			input: acp.Ptr(int64(23)), output: 6, read: acp.Ptr(int64(0)), reasoning: acp.Ptr(int64(0))},
		{name: "cache exceeds input", version: "0.65.0", raw: `{"inputTokens":23,"outputTokens":6,"totalTokens":29,"cachedReadTokens":24}`, output: 6},
		{name: "negative thought count", version: "0.65.0", raw: `{"inputTokens":23,"outputTokens":6,"totalTokens":29,"thoughtTokens":-1}`, output: 6},
		{name: "thought is excluded from native total", version: "0.65.0", raw: `{"inputTokens":23,"outputTokens":6,"totalTokens":32,"thoughtTokens":3}`, output: 6},
		{name: "unknown version", version: "99.0.0", raw: `{"inputTokens":23,"outputTokens":6,"totalTokens":29,"cachedReadTokens":4,"thoughtTokens":3}`, input: acp.Ptr(int64(19)), output: 9, read: acp.Ptr(int64(4)), reasoning: acp.Ptr(int64(3))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STANDARD_ACP_GEMINI_VERSION", tc.version)
			t.Setenv("STANDARD_ACP_GEMINI_USAGE", tc.raw)
			t.Setenv("STANDARD_ACP_GEMINI_OUTPUT_ONLY_QUOTA", "1")
			cwd := t.TempDir()
			client, ctx := newFixtureClient(t, standardacp.Gemini, cwd, agentclient.HostCallbacks{})
			if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
				t.Fatal(err)
			}
			session, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
				SessionId: session.SessionId, ConfigId: "model", Value: "fixture/alternate",
			}}); err != nil {
				t.Fatal(err)
			}
			for _, input := range []string{"first", "second"} {
				result := reserve(t, ctx, client, session.SessionId, input)()
				if result.Outcome == nil || result.Outcome.Turn.Usage == nil {
					t.Fatalf("missing native prompt usage: %+v", result)
				}
				u := result.Outcome.Turn.Usage
				if u.OutputTokens == nil || *u.OutputTokens != tc.output || u.Complete || u.CacheWriteTokens != nil {
					t.Fatalf("unexpected per-prompt output or coverage: %+v", u)
				}
				for _, pair := range [][2]*int64{{u.InputTokens, tc.input}, {u.CacheReadTokens, tc.read}, {u.ReasoningTokens, tc.reasoning}} {
					if (pair[0] == nil) != (pair[1] == nil) || pair[0] != nil && *pair[0] != *pair[1] {
						t.Fatalf("native prompt breakdown was lost or accumulated: %+v", u)
					}
				}
			}
		})
	}
}

func TestGemini065PromptUsageAttributesOnlyMatchingSingleModel(t *testing.T) {
	for _, tc := range []struct {
		// name describes the native model attribution evidence.
		name string
		// models contains the native per-model input and candidate counters.
		models string
		// canonical indicates a single model exactly accounts for the raw ledger.
		canonical bool
		// outputs are the expected model outputs after attribution.
		outputs map[string]int64
	}{
		{name: "matching single model", models: `[{"model":"native/flash-lite","token_count":{"input_tokens":23,"output_tokens":6}}]`,
			canonical: true, outputs: map[string]int64{"native/flash-lite": 9}},
		{name: "single model input mismatch", models: `[{"model":"native/flash-lite","token_count":{"input_tokens":22,"output_tokens":6}}]`,
			outputs: map[string]int64{"native/flash-lite": 6}},
		{name: "single model output mismatch", models: `[{"model":"native/flash-lite","token_count":{"input_tokens":23,"output_tokens":5}}]`,
			outputs: map[string]int64{"native/flash-lite": 5}},
		{name: "multiple models", models: `[{"model":"native/first","token_count":{"input_tokens":20,"output_tokens":4}},{"model":"native/second","token_count":{"input_tokens":3,"output_tokens":2}}]`,
			outputs: map[string]int64{"native/first": 4, "native/second": 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STANDARD_ACP_GEMINI_VERSION", "0.65.0")
			t.Setenv("STANDARD_ACP_GEMINI_USAGE", `{"inputTokens":23,"outputTokens":6,"totalTokens":29,"cachedReadTokens":4,"thoughtTokens":3}`)
			t.Setenv("STANDARD_ACP_GEMINI_MODEL_QUOTA", tc.models)
			cwd := t.TempDir()
			client, ctx := newFixtureClient(t, standardacp.Gemini, cwd, agentclient.HostCallbacks{})
			if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
				t.Fatal(err)
			}
			session, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
				SessionId: session.SessionId, ConfigId: "model", Value: "fixture/alternate",
			}}); err != nil {
				t.Fatal(err)
			}
			result := reserve(t, ctx, client, session.SessionId, "model-usage")()
			if result.Outcome == nil || result.Outcome.Turn.Usage == nil {
				t.Fatalf("missing native usage: %+v", result)
			}
			u := result.Outcome.Turn.Usage
			if u.InputTokens == nil || *u.InputTokens != 19 || u.OutputTokens == nil || *u.OutputTokens != 9 || len(u.Models) != len(tc.outputs) || u.Complete {
				t.Fatalf("model attribution changed primary counters: %+v", u)
			}
			for model, output := range tc.outputs {
				counts := u.Models[model]
				if counts.OutputTokens == nil || *counts.OutputTokens != output || counts.CacheWriteTokens != nil {
					t.Fatalf("incorrect model output: %+v", counts)
				}
				if tc.canonical {
					if u.Model != model || counts.InputTokens == nil || *counts.InputTokens != 19 || counts.CacheReadTokens == nil || *counts.CacheReadTokens != 4 || counts.ReasoningTokens == nil || *counts.ReasoningTokens != 3 {
						t.Fatalf("matching native model lost normalized counters: %+v", u)
					}
				} else if u.Model != "" || counts.InputTokens != nil || counts.CacheReadTokens != nil || counts.ReasoningTokens != nil {
					t.Fatalf("unproven model allocation: %+v", u)
				}
			}
		})
	}
}

func TestProfileErrorReceipts(t *testing.T) {
	for _, tc := range []struct {
		// name describes the native refusal or the lookalike.
		name string
		// provider determines the dialect that owns the error.
		provider standardacp.Provider
		// frame is the error object of a failed prompt.
		frame string
		// kind is the classification passed to the host.
		kind string
	}{
		{"Gemini sign-in", standardacp.Gemini, `{"code":401,"message":"Unauthorized"}`, "authentication_failed"},
		{"Gemini throttled", standardacp.Gemini, `{"code":429,"message":"Too Many Requests"}`, "rate_limit"},
		{"Gemini other denial", standardacp.Gemini, `{"code":403,"message":"Permission denied"}`, ""},
		{"Grok limited", standardacp.Grok, `{"code":-32003,"message":"Rate limited"}`, "rate_limit"},
		{"Grok allowance", standardacp.Grok, `{"code":-32003,"message":"Request failed","data":{"message":"subscription:free-usage-exhausted","credential":"private-details"}}`, "quota_exhausted"},
		{"Grok balance", standardacp.Grok, `{"code":-32603,"message":"Request failed (402): Grok Build usage balance exhausted"}`, "quota_exhausted"},
		{"Grok balance status", standardacp.Grok, `{"code":-32603,"message":"Request failed","data":{"http_status":402,"message":"usage balance exhausted","credential":"private-details"}}`, "quota_exhausted"},
		{"Grok contradictory status", standardacp.Grok, `{"code":-32603,"message":"Request failed (402): Grok Build usage balance exhausted","data":{"http_status":500}}`, ""},
		{"Grok unverified balance", standardacp.Grok, `{"code":-32603,"message":"Grok Build usage balance exhausted"}`, ""},
		{"Antigravity cloud quota", standardacp.Antigravity, `{"code":-32603,"message":"Internal error","data":{"details":"Cloud Code Assist API error (429): {\"error\":{\"status\":\"RESOURCE_EXHAUSTED\"}}","credential":"private-details"}}`, "quota_exhausted"},
		{"Antigravity disk", standardacp.Antigravity, `{"code":-32603,"message":"disc quota exceeded"}`, ""},
		{"isolated code", standardacp.Gemini, `{"code":-32003,"message":"subscription:free-usage-exhausted"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STANDARD_ACP_PEER_ERROR", tc.frame)
			cwd := t.TempDir()
			client, ctx := newFixtureClient(t, tc.provider, cwd, agentclient.HostCallbacks{})
			if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
				t.Fatal(err)
			}
			session, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
			if err != nil {
				t.Fatal(err)
			}
			run := reserve(t, ctx, client, session.SessionId, "native-rejection")()
			failure := run.Receipt.OperationError
			if run.Outcome != nil {
				failure = errors.Join(failure, run.Outcome.OperationError, run.Outcome.NativeFailure)
				if run.Outcome.Turn.Status == acpmeta.NativeTurnCompleted {
					t.Fatal("rejected request completed")
				}
			}
			var native *acp.RequestError
			if !errors.As(failure, &native) {
				t.Fatalf("missing native error: %v", failure)
			}
			fields, _ := native.Data.(map[string]any)
			if kind, _ := fields["classification"].(string); kind != tc.kind || fields["credential"] != nil || strings.Contains(native.Error(), "private-details") {
				t.Errorf("classification %q, want %q", kind, tc.kind)
			}
		})
	}
}

func TestOpenCodePromptFailureKeepsSafeClassification(t *testing.T) {
	for _, scenario := range []struct {
		// name selects the native refusal emitted by the fixture.
		name string
		// kind is the expected public classification, or empty when unknown.
		kind string
	}{{"quota", "quota_exhausted"}, {"rate-limit", "rate_limit"}, {"unknown", ""}} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv("STANDARD_ACP_OPENCODE_ERROR", scenario.name)
			cwd := t.TempDir()
			client, ctx := newFixtureClient(t, standardacp.OpenCode, cwd, agentclient.HostCallbacks{})
			if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
				t.Fatal(err)
			}
			session, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
			if err != nil {
				t.Fatal(err)
			}
			result := reserve(t, ctx, client, session.SessionId, "provider-error")()
			var native *acp.RequestError
			failure := result.Receipt.OperationError
			if result.Outcome != nil {
				failure = errors.Join(failure, result.Outcome.OperationError, result.Outcome.NativeFailure)
			}
			if !errors.As(failure, &native) {
				t.Fatalf("prompt refusal lost: %+v", result)
			}
			data, _ := native.Data.(map[string]any)
			if kind, _ := data["classification"].(string); kind != scenario.kind || native.Message != "Internal error: Free usage limit reached" || strings.Contains(native.Error(), "private-provider-detail") {
				t.Fatalf("unsafe or missing classification: %+v", native)
			}
		})
	}
}

func TestStandardNativeLifecycle(t *testing.T) {
	for _, provider := range []standardacp.Provider{standardacp.Kimi, standardacp.Gemini, standardacp.Grok, standardacp.OpenCode} {
		t.Run(string(provider), func(t *testing.T) {
			cwd, ready := t.TempDir(), make(chan struct{}, 1)
			client, ctx := newFixtureClient(t, provider, cwd, agentclient.HostCallbacks{
				Observe: func(_ context.Context, scope agentclient.Scope, _ acp.SessionNotification) error {
					if scope.HostInvocationID == "cancel" {
						select {
						case ready <- struct{}{}:
						default:
						}
					}
					return nil
				},
			})
			initialized, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1})
			wantVersion := "1.2.3"
			if provider == standardacp.OpenCode {
				wantVersion = "1.18.34"
			} else if provider == standardacp.Gemini {
				wantVersion = "0.62.0"
			}
			if err != nil || initialized.AgentInfo == nil || acpmeta.RuntimeVersion(initialized.AgentInfo.Meta) != wantVersion {
				t.Fatalf("initialize: %#v %v", initialized, err)
			}
			catalog, err := client.ReadModels(ctx)
			if err != nil || catalog.Options.Ungrouped == nil || len(*catalog.Options.Ungrouped) != 2 {
				t.Fatalf("native catalog: %#v %v", catalog, err)
			}
			if provider == standardacp.Grok {
				options, ok := acpmeta.ReadModelConfigCatalog((*catalog.Options.Ungrouped)[1].Meta)
				if !ok || len(options.Options) != 1 || options.Options[0].Select.Id != "reasoning_effort" ||
					options.Options[0].Select.CurrentValue != "deliberate" {
					t.Fatalf("Grok model-specific reasoning: %#v", options)
				}
			}
			session, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
			if err != nil || session.SessionId != "chat-session" {
				t.Fatalf("new: %#v %v", session, err)
			}
			set, err := client.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
				SessionId: session.SessionId, ConfigId: "model", Value: "fixture/alternate",
			}})
			if err != nil || len(set.ConfigOptions) != 1 || set.ConfigOptions[0].Select.CurrentValue != "fixture/alternate" {
				t.Fatalf("set model: %#v %v", set, err)
			}
			for _, id := range []string{"first", "second"} {
				result := reserve(t, ctx, client, session.SessionId, id)()
				if result.Outcome == nil || result.Outcome.StopReason == nil || *result.Outcome.StopReason != acp.StopReasonEndTurn ||
					result.Outcome.NativeFailure != nil || result.Receipt.OperationError != nil || !result.Outcome.ObservedOutput {
					t.Fatalf("%s: %#v", id, result)
				}
				usage := result.Outcome.Turn.Usage
				if provider == standardacp.OpenCode {
					if usage == nil || usage.InputTokens == nil || *usage.InputTokens != 16 || usage.OutputTokens == nil ||
						*usage.OutputTokens != 7 || usage.Complete || usage.Coverage != "observed_requests" {
						t.Fatalf("OpenCode last assistant request usage: %#v", usage)
					}
				} else if provider != standardacp.Gemini && (usage == nil || !slices.ContainsFunc(usage.Observations, func(o acpmeta.UsageObservation) bool { return o.Coverage == "unknown" })) {
					t.Fatalf("unattributed native usage: %#v", usage)
				}
				if provider == standardacp.Grok && (usage.InputTokens == nil || *usage.InputTokens != 10 || usage.OutputTokens == nil || *usage.OutputTokens != 7 || !usage.Complete) {
					t.Fatalf("Grok prompt ledger: %#v", usage)
				}
				if provider == standardacp.Gemini && (usage.InputTokens == nil || *usage.InputTokens != 16 || usage.OutputTokens == nil || *usage.OutputTokens != 4 || usage.Complete) {
					t.Fatalf("Gemini request usage: %#v", usage)
				}
			}
			run := reserve(t, ctx, client, session.SessionId, "cancel")
			done := make(chan agentclient.PromptResult, 1)
			go func() { done <- run() }()
			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if err := client.Cancel(acp.CancelNotification{SessionId: session.SessionId}); err != nil {
				t.Fatal(err)
			}
			select {
			case result := <-done:
				if result.Outcome == nil || result.Outcome.StopReason == nil || *result.Outcome.StopReason != acp.StopReasonCancelled {
					t.Fatalf("cancel: %#v", result)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if provider == standardacp.Gemini {
				if _, err := client.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
					SessionId: session.SessionId, ConfigId: "model", Value: "fixture/default",
				}}); err != nil {
					t.Fatal(err)
				}
				restored := reserve(t, ctx, client, session.SessionId, "return-default")()
				if restored.Outcome == nil || restored.Outcome.OperationError != nil || restored.Outcome.NativeFailure != nil {
					t.Fatalf("legacy session could not switch back to its opening model: %#v", restored)
				}
				if _, err := client.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
					SessionId: session.SessionId, ConfigId: "model", Value: "fixture/alternate",
				}}); err != nil {
					t.Fatal(err)
				}
			}
			loaded, err := client.LoadSession(ctx, acp.LoadSessionRequest{SessionId: session.SessionId, Cwd: cwd})
			if err != nil || len(loaded.ConfigOptions) != 1 || loaded.ConfigOptions[0].Select.CurrentValue != "fixture/alternate" {
				t.Fatalf("load: %#v %v", loaded, err)
			}
		})
	}
}

func TestStandardACPWireProjectsGrokNativeUsage(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	adapter, err := agentclient.NewACPAgent(func(host agentclient.HostCallbacks) (agentclient.Client, error) {
		return standardacp.NewClient(ctx, standardacp.Options{
			Provider: standardacp.Grok, Executable: executable, PrefixArgs: []string{"-test.run=^TestStandardACPProcess$", "--"},
			WorkingDirectory: cwd, PermissionMode: "auto", Environment: append(os.Environ(), "STANDARD_ACP_FIXTURE=grok"),
		}, host)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close(ctx)
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	acp.NewAgentSideConnectionWithBinder(adapter, left, left, adapter.SetAgentConnection)
	peer := acp.NewClientSideConnection(&wireObserver{}, right, right)
	if _, err := peer.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.CallExtension(ctx, acpmeta.ModelCatalogMethod, struct{}{}); err != nil {
		t.Fatal(err)
	}
	session, err := peer.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd, McpServers: []acp.McpServer{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
		SessionId: session.SessionId, ConfigId: "model", Value: "fixture/alternate",
	}}); err != nil {
		t.Fatal(err)
	}
	result, err := peer.Prompt(ctx, acp.PromptRequest{SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock("hello")}})
	turn, known := acpmeta.ReadNativeTurn(result.Meta)
	if err != nil || result.StopReason != acp.StopReasonEndTurn || !known || turn.Usage == nil ||
		turn.Usage.InputTokens == nil || *turn.Usage.InputTokens != 10 {
		t.Fatalf("wire native receipt: %#v %#v %v", result, turn, err)
	}
}

type wireObserver struct {
	// Client supplies the unused reverse protocol methods.
	acp.Client
}

func (*wireObserver) SessionUpdate(context.Context, acp.SessionNotification) error { return nil }

func TestStandardACPRestoreDistinguishesMissingResources(t *testing.T) {
	cwd := t.TempDir()
	client, ctx := newFixtureClient(t, standardacp.OpenCode, cwd, agentclient.HostCallbacks{})
	if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		// id selects the fixture's precise native load refusal.
		id acp.SessionId
		// wantMissing requires evidence that the requested session was missing.
		wantMissing bool
	}{{"gone", true}, {"missing-resource", false}, {"wrong-session", false}} {
		_, err := client.LoadSession(ctx, acp.LoadSessionRequest{SessionId: test.id, Cwd: cwd})
		var native *acp.RequestError
		if !errors.As(err, &native) {
			t.Fatalf("%s: %v", test.id, err)
		}
		data, _ := native.Data.(map[string]any)
		if (data["classification"] == "session_missing") != test.wantMissing || (!test.wantMissing && native.Code == -32002) {
			t.Fatalf("%s: %#v", test.id, native)
		}
	}
}

func TestGeminiRestoreRequiresExactNativeSession(t *testing.T) {
	t.Setenv("STANDARD_ACP_GEMINI_UNVERIFIED_LOAD", "1")
	cwd := t.TempDir()
	client, ctx := newFixtureClient(t, standardacp.Gemini, cwd, agentclient.HostCallbacks{})
	if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []acp.SessionId{"latest", "1", " another-session "} {
		_, err := client.LoadSession(ctx, acp.LoadSessionRequest{SessionId: id, Cwd: cwd})
		var native *acp.RequestError
		if !errors.As(err, &native) || native.Code != -32602 {
			t.Fatalf("accepted ambiguous session alias %q: %v", id, err)
		}
	}
	_, err := client.LoadSession(ctx, acp.LoadSessionRequest{SessionId: "native-previous", Cwd: cwd})
	var native *acp.RequestError
	if !errors.As(err, &native) {
		t.Fatalf("unverified load: %v", err)
	}
	data, _ := native.Data.(map[string]any)
	if data["classification"] != "session_restore_unverified" {
		t.Fatalf("unverified load: %v", err)
	}
}

func TestGeminiDefaultedZeroQuotaRemainsUnknown(t *testing.T) {
	t.Setenv("STANDARD_ACP_GEMINI_ZERO_QUOTA", "1")
	t.Setenv("STANDARD_ACP_GEMINI_USAGE", `{"inputTokens":0,"outputTokens":0,"totalTokens":0}`)
	cwd := t.TempDir()
	client, ctx := newFixtureClient(t, standardacp.Gemini, cwd, agentclient.HostCallbacks{})
	if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
		SessionId: session.SessionId, ConfigId: "model", Value: "fixture/alternate",
	}}); err != nil {
		t.Fatal(err)
	}
	result := reserve(t, ctx, client, session.SessionId, "defaulted-zero")()
	if result.Outcome == nil || result.Outcome.Turn.Usage == nil || result.Outcome.Turn.Usage.OutputTokens != nil {
		t.Fatalf("Gemini's defaulted zero must not become measured output: %#v", result.Outcome)
	}
}

func TestOpenCodeRestoreRecovery(t *testing.T) {
	for _, mode := range []string{"startup", "listed", "missing", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("STANDARD_ACP_OPENCODE_RESTORE", mode)
			cwd := t.TempDir()
			client, ctx := newFixtureClient(t, standardacp.OpenCode, cwd, agentclient.HostCallbacks{})
			if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
				t.Fatal(err)
			}
			result, err := client.ResumeSession(ctx, acp.ResumeSessionRequest{SessionId: "recover", Cwd: cwd})
			if mode == "missing" {
				var native *acp.RequestError
				if !errors.As(err, &native) {
					t.Fatalf("missing error: %v", err)
				}
				data, _ := native.Data.(map[string]any)
				if data["classification"] != "session_missing" {
					t.Fatalf("missing proof: %v", err)
				}
			} else if err != nil || len(result.ConfigOptions) != 1 {
				t.Fatalf("restored session: %#v %v", result, err)
			}
		})
	}
}

func TestOpenCodeMCPDirectoryKeepsOneOwnerPerProcess(t *testing.T) {
	cwd := t.TempDir()
	server := func(token string) []acp.McpServer {
		var servers []acp.McpServer
		raw, _ := json.Marshal([]map[string]any{{"type": "http", "name": "managed", "url": "http://127.0.0.1:1/mcp",
			"headers": []map[string]string{{"name": "Authorization", "value": token}}}})
		if err := json.Unmarshal(raw, &servers); err != nil {
			t.Fatal(err)
		}
		return servers
	}
	first, firstCtx := newFixtureClient(t, standardacp.OpenCode, cwd, agentclient.HostCallbacks{})
	second, secondCtx := newFixtureClient(t, standardacp.OpenCode, cwd, agentclient.HostCallbacks{})
	for _, initialize := range []func() error{
		func() error {
			_, err := first.Initialize(firstCtx, acp.InitializeRequest{ProtocolVersion: 1})
			return err
		},
		func() error {
			_, err := second.Initialize(secondCtx, acp.InitializeRequest{ProtocolVersion: 1})
			return err
		},
	} {
		if err := initialize(); err != nil {
			t.Fatal(err)
		}
	}
	session, err := first.NewSession(firstCtx, acp.NewSessionRequest{Cwd: cwd, McpServers: server("first")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.NewSession(secondCtx, acp.NewSessionRequest{Cwd: cwd, McpServers: server("second")}); err != nil {
		t.Fatalf("process-private MCP namespace: %v", err)
	}
	assertConflict := func(servers []acp.McpServer) {
		t.Helper()
		_, err := first.NewSession(firstCtx, acp.NewSessionRequest{Cwd: cwd, McpServers: servers})
		var native *acp.RequestError
		if !errors.As(err, &native) || native.Code != -32602 {
			t.Fatalf("directory MCP namespace reused by another native session: %v", err)
		}
	}
	assertConflict(server("second"))
	if _, err := first.LoadSession(firstCtx, acp.LoadSessionRequest{SessionId: session.SessionId, Cwd: cwd, McpServers: server("first")}); err != nil {
		t.Fatalf("same session and unchanged MCP route: %v", err)
	}
	if _, err := first.CloseSession(firstCtx, acp.CloseSessionRequest{SessionId: session.SessionId}); err != nil {
		t.Fatal(err)
	}
	assertConflict(nil)
}

func TestOpenCodeEmptyAnswer(t *testing.T) {
	cwd := t.TempDir()
	client, ctx := newFixtureClient(t, standardacp.OpenCode, cwd, agentclient.HostCallbacks{})
	if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
		SessionId: session.SessionId, ConfigId: "model", Value: "fixture/alternate",
	}}); err != nil {
		t.Fatal(err)
	}
	for _, prompt := range []string{"empty-answer", "thought-only", "/compact"} {
		result := reserve(t, ctx, client, session.SessionId, prompt)()
		if result.Outcome == nil || result.Outcome.OperationError != nil ||
			(result.Outcome.NativeFailure == nil) != (prompt == "/compact") {
			t.Fatalf("%s: %#v", prompt, result)
		}
		if prompt != "/compact" && result.Outcome.Turn.Status != acpmeta.NativeTurnFailed {
			t.Fatalf("%s published a successful native turn: %#v", prompt, result.Outcome)
		}
	}
}

func TestKimiLegacyModelAppliedBeforeConfigWrite(t *testing.T) {
	for _, failure := range []string{"write", "ambiguous"} {
		t.Run(failure, func(t *testing.T) {
			t.Setenv("STANDARD_ACP_KIMI_LEGACY", failure)
			t.Setenv("KIMI_SHARE_DIR", t.TempDir())
			cwd := t.TempDir()
			client, ctx := newFixtureClient(t, standardacp.Kimi, cwd, agentclient.HostCallbacks{})
			if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
				t.Fatal(err)
			}
			session, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
			if err != nil {
				t.Fatal(err)
			}
			set := func(id string) (acp.SetSessionConfigOptionResponse, error) {
				return client.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
					SessionId: session.SessionId, ConfigId: "model", Value: acp.SessionConfigValueId(id),
				}})
			}
			response, err := set("fixture/alternate")
			if failure == "ambiguous" {
				if err == nil {
					t.Fatal("ambiguous config failure was accepted")
				}
				if _, err := set("fixture/default"); !errors.Is(err, acpclient.ErrRestartRequired) {
					t.Fatalf("uncertain session remained usable: %v", err)
				}
				return
			}
			if err != nil || response.Meta["acp-go/model-acknowledgement"] != "fixture/alternate" ||
				response.Meta["acp-go/model-persistence"] != "unconfirmed" || len(response.ConfigOptions) != 1 ||
				response.ConfigOptions[0].Select.CurrentValue != "fixture/alternate" {
				t.Fatalf("setter receipt: %#v %v", response, err)
			}
			result := reserve(t, ctx, client, session.SessionId, "alternate")()
			if result.Outcome == nil || result.Outcome.OperationError != nil || result.Outcome.NativeFailure != nil {
				t.Fatalf("selected model not usable: %#v", result)
			}
			usage := result.Outcome.Turn.Usage
			if usage == nil || usage.InputTokens == nil || *usage.InputTokens != 7 || usage.OutputTokens == nil ||
				*usage.OutputTokens != 5 || usage.Complete || usage.Source != "kimi.python.wire.status" {
				t.Fatalf("Python Kimi per-request usage: %#v", usage)
			}
			if _, err := set("fixture/default"); err == nil {
				t.Fatal("Kimi acknowledged a no-op reversion to its opening model")
			}
		})
	}
}

func TestKimiNativeJournalAndOpeningMode(t *testing.T) {
	for _, mode := range []string{"failed", "unverified"} {
		t.Run(mode, func(t *testing.T) { checkKimiNativeJournal(t, mode) })
	}
}

func TestKimiOpeningModeUsesAdvertisedSetter(t *testing.T) {
	for _, menu := range []string{"legacy", "modern", "unconfirmed"} {
		t.Run(menu, func(t *testing.T) {
			t.Setenv("STANDARD_ACP_KIMI_MODE_MENU", menu)
			cwd := t.TempDir()
			client, ctx := newFixtureClient(t, standardacp.Kimi, cwd, agentclient.HostCallbacks{}, "auto")
			if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
				t.Fatal(err)
			}
			catalog, err := client.ReadModels(ctx)
			if err != nil || !slices.ContainsFunc(catalog.Modes, func(mode acp.SessionMode) bool { return mode.Id == "auto" }) {
				t.Fatalf("catalog did not advertise auto: %#v %v", catalog.Modes, err)
			}
			opened, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
			if menu == "unconfirmed" {
				if err == nil || !strings.Contains(err.Error(), "did not confirm the requested setting") || opened.Modes != nil {
					t.Fatalf("published an unconfirmed opening mode: %#v %v", opened.Modes, err)
				}
				return
			}
			if err != nil || opened.Modes == nil || opened.Modes.CurrentModeId != "auto" {
				t.Fatalf("opening mode did not take effect: %#v %v", opened.Modes, err)
			}
			loaded, err := client.LoadSession(ctx, acp.LoadSessionRequest{SessionId: opened.SessionId, Cwd: cwd})
			if err != nil || loaded.Modes == nil || loaded.Modes.CurrentModeId != "auto" {
				t.Fatalf("restored mode did not take effect: %#v %v", loaded.Modes, err)
			}
		})
	}
}

func checkKimiNativeJournal(t *testing.T, journalMode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cwd, home := t.TempDir(), t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	client, err := standardacp.NewClient(ctx, standardacp.Options{
		Provider: standardacp.Kimi, Executable: executable, PrefixArgs: []string{"-test.run=^TestStandardACPProcess$", "--"},
		WorkingDirectory: cwd, PermissionMode: "auto",
		Environment: append(os.Environ(), "STANDARD_ACP_FIXTURE=kimi", "STANDARD_ACP_KIMI_JOURNAL="+journalMode, "KIMI_CODE_HOME="+home),
	}, agentclient.HostCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		closeCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		if err := client.Close(closeCtx); err != nil {
			t.Error(err)
		}
	}()
	if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
	if err != nil || session.Modes == nil || session.Modes.CurrentModeId != "auto" {
		t.Fatalf("Kimi opening mode: %#v %v", session, err)
	}
	for _, id := range []string{"first", "second"} {
		result := reserve(t, ctx, client, session.SessionId, id)()
		if journalMode == "unverified" {
			if result.Outcome == nil || result.Outcome.Turn.Status != "" || result.Outcome.StopReason != nil ||
				result.Outcome.NativeFailure != nil || result.Outcome.OperationError == nil ||
				result.Receipt.Admission != agentclient.AdmissionConfirmed || result.Outcome.Turn.Usage == nil {
				t.Fatalf("unverified terminal: %#v", result)
			}
			break
		}
		if result.Outcome == nil || result.Outcome.Turn.Status != acpmeta.NativeTurnFailed ||
			result.Outcome.NativeFailure == nil || result.Outcome.OperationError != nil {
			t.Fatalf("%s native failure: %#v", id, result)
		}
		usage := result.Outcome.Turn.Usage
		if usage == nil || usage.InputTokens == nil || *usage.InputTokens != 7 || usage.OutputTokens == nil || *usage.OutputTokens != 5 {
			t.Fatalf("%s journal usage: %#v", id, usage)
		}
	}
}

func newFixtureClient(t *testing.T, provider standardacp.Provider, cwd string, host agentclient.HostCallbacks, permissionMode ...string) (*acpclient.Client, context.Context) {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 12*time.Second)
	t.Cleanup(stop)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	environment := append(os.Environ(), "STANDARD_ACP_FIXTURE="+string(provider))
	mode := ""
	if provider == standardacp.Grok {
		mode = "auto"
	}
	if len(permissionMode) != 0 {
		mode = permissionMode[0]
	}
	client, err := standardacp.NewClient(ctx, standardacp.Options{
		Provider: provider, Executable: executable, PrefixArgs: []string{"-test.run=^TestStandardACPProcess$", "--"},
		Environment: environment, WorkingDirectory: cwd, PermissionMode: mode,
	}, host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := client.Close(closeCtx); err != nil {
			t.Error(err)
		}
	})
	return client, ctx
}

func reserve(t *testing.T, ctx context.Context, client agentclient.Client, session acp.SessionId, id string) func() agentclient.PromptResult {
	t.Helper()
	run, err := client.ReservePrompt(ctx, acp.PromptRequest{SessionId: session, Prompt: []acp.ContentBlock{acp.TextBlock(id)}}, agentclient.PromptOptions{HostInvocationID: id})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func TestAntigravityLaunchDirectories(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(t.TempDir(), "shared directory")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	opts := standardacp.Options{
		Provider: standardacp.Antigravity, Executable: executable, PrefixArgs: []string{"-test.run=^TestStandardACPProcess$", "--"},
		WorkingDirectory: t.TempDir(), AdditionalDirectories: []string{"relative"},
		PermissionMode: "full-access", Environment: append(os.Environ(), "STANDARD_ACP_FIXTURE=antigravity", "AGY_FIXTURE_DIRECTORY="+directory),
	}
	if _, err := standardacp.NewClient(t.Context(), opts, agentclient.HostCallbacks{}); err == nil {
		t.Fatal("accepted relative directory")
	}
	opts.AdditionalDirectories[0] = directory
	client, err := standardacp.NewClient(t.Context(), opts, agentclient.HostCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(t.Context())
	opts.AdditionalDirectories[0] = "mutated"
	if _, err := client.Initialize(t.Context(), acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
		t.Fatal(err)
	}
}

func TestAntigravityNativeSession(t *testing.T) {
	cwd := t.TempDir()
	updates := make(chan acp.SessionUpdate, 4)
	client, ctx := newFixtureClient(t, standardacp.Antigravity, cwd, agentclient.HostCallbacks{
		Observe: func(_ context.Context, scope agentclient.Scope, n acp.SessionNotification) error {
			if scope.HostInvocationID == "tools" && (n.Update.ToolCall != nil || n.Update.ToolCallUpdate != nil) {
				updates <- n.Update
			}
			return nil
		},
	}, "auto")
	if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
		t.Fatal(err)
	}
	catalog, err := client.ReadModels(ctx)
	if err != nil || catalog.Options.Ungrouped == nil || len(*catalog.Options.Ungrouped) != 2 {
		t.Fatalf("catalog: %+v %v", catalog, err)
	}
	s, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
	if err != nil || s.Modes == nil || s.Modes.CurrentModeId != "auto" || len(s.ConfigOptions) != 3 {
		t.Fatalf("new: %+v %v", s, err)
	}
	for _, selection := range [][2]string{{"model", "fixture/alternate"}, {"thought_level", "high"}} {
		_, err := client.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{SessionId: s.SessionId, ConfigId: acp.SessionConfigId(selection[0]), Value: acp.SessionConfigValueId(selection[1])}})
		if err != nil {
			t.Fatal(err)
		}
	}
	result := reserve(t, ctx, client, s.SessionId, "tools")()
	if result.Outcome == nil || result.Outcome.OperationError != nil || result.Outcome.NativeFailure != nil {
		t.Fatalf("tool result: %+v", result)
	}
	next := func() acp.SessionUpdate {
		t.Helper()
		select {
		case update := <-updates:
			return update
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return acp.SessionUpdate{}
		}
	}
	read, done := next().ToolCall, next().ToolCallUpdate
	if read == nil || done == nil || read.ToolCallId != "read" || done.ToolCallId != read.ToolCallId {
		t.Fatalf("unexpected read sequence: %+v %+v", read, done)
	}
	if args, ok := read.RawInput.(map[string]any); !ok || args["file_path"] != "/tmp/data" {
		t.Fatalf("read input: %+v", read.RawInput)
	}
	cmd, finish := next().ToolCall, next().ToolCallUpdate
	if cmd == nil || finish == nil || cmd.ToolCallId != "cmd" || finish.ToolCallId != cmd.ToolCallId {
		t.Fatalf("unexpected command sequence: %+v %+v", cmd, finish)
	}
	if args, ok := cmd.RawInput.(map[string]any); !ok || args["command"] != "pwd" || args["cwd"] != "/tmp" {
		t.Fatalf("command input: %+v", cmd.RawInput)
	}
	if result, ok := finish.RawOutput.(map[string]any); !ok || result["stdout"] != "/tmp" || result["exitCode"] != float64(0) {
		t.Fatalf("command output: %+v", finish.RawOutput)
	}
	resumed, err := client.ResumeSession(ctx, acp.ResumeSessionRequest{Cwd: cwd, SessionId: s.SessionId})
	if err != nil || resumed.Modes == nil || resumed.Modes.CurrentModeId != "auto" {
		t.Fatalf("resume: %+v %v", resumed, err)
	}
	loaded, err := client.LoadSession(ctx, acp.LoadSessionRequest{Cwd: cwd, SessionId: s.SessionId})
	if err != nil || loaded.Modes == nil || loaded.Modes.CurrentModeId != "auto" {
		t.Fatalf("load: %+v %v", loaded, err)
	}
	_, err = client.LoadSession(ctx, acp.LoadSessionRequest{Cwd: cwd, SessionId: "gone"})
	var native *acp.RequestError
	if !errors.As(err, &native) {
		t.Fatalf("missing: %v", err)
	}
	data, _ := native.Data.(map[string]any)
	if data["classification"] != "session_missing" {
		t.Fatalf("missing: %v", err)
	}
}

// replayUpdates drives the published adapter with wire-shaped native notifications.
func replayUpdates(t *testing.T, provider standardacp.Provider, updates string) ([]acp.SessionUpdate, *agentclient.NativeOutcome) {
	t.Helper()
	notes, outcome := replayNotifications(t, provider, updates)
	received := make([]acp.SessionUpdate, len(notes))
	for i, note := range notes {
		received[i] = note.Update
	}
	return received, outcome
}

func replayNotifications(t *testing.T, provider standardacp.Provider, updates string) ([]acp.SessionNotification, *agentclient.NativeOutcome) {
	t.Helper()
	t.Setenv("STANDARD_ACP_UPDATES", updates)
	cwd := t.TempDir()
	var received []acp.SessionNotification
	client, ctx := newFixtureClient(t, provider, cwd, agentclient.HostCallbacks{
		Observe: func(_ context.Context, scope agentclient.Scope, note acp.SessionNotification) error {
			if scope.HostInvocationID == "replay" {
				received = append(received, note)
			}
			return nil
		},
	})
	if _, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1}); err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd})
	if err != nil {
		t.Fatal(err)
	}
	result := reserve(t, ctx, client, session.SessionId, "replay")()
	if result.Outcome == nil || result.Outcome.NativeFailure != nil || result.Receipt.OperationError != nil {
		t.Fatalf("replay: %+v %+v", result.Outcome, result.Receipt)
	}
	return received, result.Outcome
}

func TestGeminiToolIdentityAndTitleArguments(t *testing.T) {
	updates, _ := replayUpdates(t, standardacp.Gemini, `[
	{"sessionUpdate":"tool_call","kind":"search","toolCallId":"google_web_search__id1","title":"Searching the web for: \"news\"","status":"in_progress","content":[]},
	{"sessionUpdate":"tool_call_update","kind":"search","toolCallId":"google_web_search__id1","title":"Searching the web for: \"news\"","status":"completed","content":[{"type":"content","content":{"type":"text","text":"Search results for \"news\" returned."}}]},
	{"sessionUpdate":"tool_call","kind":"search","toolCallId":"grep_search__id2","title":"'beta' within src"},
	{"sessionUpdate":"tool_call","kind":"search","toolCallId":"glob__id3","title":"'*.go'"},
	{"sessionUpdate":"tool_call","kind":"execute","toolCallId":"run_shell_command__id4","title":"go test ./pkg"},
	{"sessionUpdate":"tool_call","kind":"fetch","toolCallId":"web_fetch__id5","title":"Processing URLs and instructions from prompt: \"Read https://example.org/\""},
	{"sessionUpdate":"tool_call","kind":"search","toolCallId":"google_web_search__id6","title":"Searching the web for: \"label\"","rawInput":{"query":"authoritative"}},
	{"sessionUpdate":"tool_call","kind":"search","toolCallId":"mcp__google_web_search__x","title":"Searching the web for: \"other\""},
	{"sessionUpdate":"tool_call","kind":"other","toolCallId":"google_web_search__id7","title":"Searching the web for: \"other\""},
	{"sessionUpdate":"tool_call","kind":"search","toolCallId":"google_web_search__id8","title":"Custom display title"},
	{"sessionUpdate":"tool_call","kind":"fetch","toolCallId":"web_fetch__id9","title":"Processing URLs and instructions from prompt: \"Read https://example.org/...\""},
	{"sessionUpdate":"tool_call","kind":"search","toolCallId":"list_directory__id10","title":"src"},
	{"sessionUpdate":"tool_call","kind":"search","toolCallId":"list_directory__id11","title":"src/.../pkg"},
	{"sessionUpdate":"tool_call_update","kind":"search","toolCallId":"google_web_search__id6","title":"Searching the web for: \"label\"","status":"completed"},
	{"sessionUpdate":"tool_call","kind":"search","toolCallId":"grep_search__id12","title":"'don\\'t' within src"},
	{"sessionUpdate":"tool_call","kind":"search","toolCallId":"google_web_search__id13","title":"Searching the web for: \"nested\"","_meta":{"is_mcp_tool_call":true}},
	{"sessionUpdate":"tool_call","kind":"search","toolCallId":"google_web_search-1798768591575-1","title":"Searching the web for: \"version 2\""},
	{"sessionUpdate":"tool_call","kind":"execute","toolCallId":"run_shell_command-1798768591576-10","title":"git status"},
	{"sessionUpdate":"tool_call","kind":"execute","toolCallId":"run_shell_command-not-a-call","title":"private"},
	{"sessionUpdate":"tool_call","kind":"fetch","name":"web_fetch","toolCallId":"opaque","title":"Fetching content from: https://example.org/"},
	{"sessionUpdate":"tool_call","kind":"search","toolCallId":"google_web_search-1798768591575-2","title":"Searching the web for: \"nested\"","_meta":{"gemini-cli":{"mcp":{"server_name":"related","tool_name":"google_web_search"}}}}
	]`)
	want := []struct {
		// name is the verified builtin identity, if present.
		name string
		// input is a single argument recovered from a complete native title or a structured input.
		input string
	}{
		{"web_search", `{"query":"news"}`}, {"web_search", "null"},
		{"grep", `{"pattern":"beta"}`}, {"glob", `{"pattern":"*.go"}`},
		{"command", `{"command":"go test ./pkg"}`}, {"web_fetch", `{"prompt":"Read https://example.org/"}`},
		{"web_search", `{"query":"authoritative"}`}, {"", "null"}, {"", "null"},
		{"web_search", "null"}, {"web_fetch", "null"}, {"list", `{"path":"src"}`},
		{"list", "null"}, {"web_search", "null"}, {"grep", "null"}, {"", "null"},
		{"web_search", `{"query":"version 2"}`}, {"command", `{"command":"git status"}`}, {"", "null"},
		{"web_fetch", `{"url":"https://example.org/"}`}, {"", "null"},
	}
	i := 0
	for _, u := range updates {
		var fields any
		var meta map[string]any
		if start := u.ToolCall; start != nil {
			meta, fields = start.Meta, start.RawInput
		} else if end := u.ToolCallUpdate; end != nil {
			meta, fields = end.Meta, end.RawInput
			if end.ToolCallId == "google_web_search__id1" && (len(end.Content) != 1 || end.Content[0].Content == nil) {
				t.Fatal("native content lost")
			}
		} else {
			continue
		}
		got, err := json.Marshal(fields)
		if i >= len(want) || err != nil || acpmeta.ToolName(meta) != want[i].name || string(got) != want[i].input {
			t.Errorf("event %d: name=%q input=%s", i, acpmeta.ToolName(meta), got)
		}
		i++
	}
	if i != len(want) {
		t.Errorf("only %d tool events", i)
	}
}

func TestAntigravityToolAliases(t *testing.T) {
	updates, _ := replayUpdates(t, standardacp.Antigravity, `[
	{"sessionUpdate":"tool_call","toolCallId":"a","kind":"read","name":"view_file","title":"View","rawInput":{"AbsolutePath":"a.ts"}},
	{"sessionUpdate":"tool_call","toolCallId":"b","kind":"search","name":"list_dir","title":"List","rawInput":{"DirectoryPath":"src"}},
	{"sessionUpdate":"tool_call","toolCallId":"c","kind":"search","name":"grep_search","title":"Search","rawInput":{"SearchPath":"src","Query":"term"}},
	{"sessionUpdate":"tool_call","toolCallId":"d","kind":"search","name":"find_by_name","title":"Find","rawInput":{"SearchDirectory":"src","Pattern":"*.ts"}},
	{"sessionUpdate":"tool_call","toolCallId":"e","kind":"fetch","name":"read_url_content","title":"Fetch","rawInput":{"Url":"https://example.org/"}},
	{"sessionUpdate":"tool_call","toolCallId":"f","kind":"edit","name":"write_to_file","title":"Write","rawInput":{"TargetFile":"b.ts","CodeContent":"a"}},
	{"sessionUpdate":"tool_call","toolCallId":"g","kind":"edit","name":"multi_replace_file_content","title":"Edit","rawInput":{"TargetFile":"a.ts","ReplacementChunks":[]}}
	]`)
	var got []string
	for _, u := range updates {
		if call := u.ToolCall; call != nil {
			name := acpmeta.ToolName(call.Meta)
			got = append(got, name)
			if name == "list" || name == "grep" || name == "glob" {
				if fields, _ := call.RawInput.(map[string]any); fields["path"] != "src" {
					t.Errorf("missing search scope: %v", fields)
				}
			}
		}
	}
	if !slices.Equal(got, []string{"read_file", "list", "grep", "glob", "web_fetch", "write", "edit"}) {
		t.Fatalf("operation names: %v", got)
	}
}

func TestCommandStatusUsesTerminalEvidence(t *testing.T) {
	for _, provider := range []standardacp.Provider{standardacp.OpenCode, standardacp.Grok, standardacp.Antigravity} {
		t.Run(string(provider), func(t *testing.T) {
			raw := map[standardacp.Provider]string{
				standardacp.OpenCode:    `{"metadata":{"exit":7,"output":"error","trace":"keep"}}`,
				standardacp.Grok:        `{"type":"Bash","exit_code":7,"stdout":"error"}`,
				standardacp.Antigravity: `{"combined_output":"error","exit_code":7}`,
			}[provider]
			got, _ := replayUpdates(t, provider, `[
    {"sessionUpdate":"tool_call","toolCallId":"a","title":"Bash","kind":"execute","status":"in_progress","rawOutput":`+raw+`},
    {"sessionUpdate":"tool_call_update","toolCallId":"a","status":"completed","rawOutput":`+raw+`},
    {"sessionUpdate":"tool_call","toolCallId":"b","title":"Bash","kind":"execute","status":"completed","rawOutput":`+raw+`},
    {"sessionUpdate":"tool_call_update","toolCallId":"b","status":"completed","rawOutput":{"exitCode":0,"metadata":{"exit":9}}},
    {"sessionUpdate":"tool_call_update","toolCallId":"c","status":"completed","rawOutput":{"exitCode":0.5}},
    {"sessionUpdate":"tool_call_update","toolCallId":"d","status":"failed","rawOutput":{"exitCode":0}}
   ]`)
			if len(got) != 6 || got[0].ToolCall.Status != acp.ToolCallStatusInProgress || *got[1].ToolCallUpdate.Status != acp.ToolCallStatusFailed ||
				got[2].ToolCall.Status != acp.ToolCallStatusFailed || *got[3].ToolCallUpdate.Status != acp.ToolCallStatusCompleted ||
				*got[4].ToolCallUpdate.Status != acp.ToolCallStatusCompleted || *got[5].ToolCallUpdate.Status != acp.ToolCallStatusFailed {
				raw, _ := json.Marshal(got)
				t.Fatalf("incorrect command state: %s", raw)
			}
			out := got[1].ToolCallUpdate.RawOutput.(map[string]any)
			if out["stdout"] != "error" || out["exitCode"] != float64(7) {
				t.Errorf("missing command fields: %+v", out)
			}
			if provider == standardacp.OpenCode {
				meta := out["metadata"].(map[string]any)
				if meta["trace"] != "keep" || meta["output"] != nil {
					t.Errorf("lost unrelated metadata or duplicated output: %+v", meta)
				}
			}
		})
	}
}

func TestLiveToolDistinguishesExplicitClear(t *testing.T) {
	updates, _ := replayUpdates(t, standardacp.OpenCode, `[
		{"sessionUpdate":"tool_call","toolCallId":"x","title":"Read","status":"in_progress","locations":[{"path":"a"}]},
		{"sessionUpdate":"tool_call_update","toolCallId":"x","status":"in_progress"},
		{"sessionUpdate":"tool_call_update","toolCallId":"x","status":"completed","locations":[],"content":[]}]`)
	if len(updates) != 3 || updates[1].ToolCallUpdate.Locations != nil || updates[1].ToolCallUpdate.Content != nil ||
		updates[2].ToolCallUpdate.Locations == nil || updates[2].ToolCallUpdate.Content == nil {
		t.Fatal("live tool update lost the distinction between absent and empty lists")
	}
}

func TestGrokNativeToolIdentity(t *testing.T) {
	got, _ := replayUpdates(t, standardacp.Grok, `[
	{"sessionUpdate":"tool_call","toolCallId":"a","title":"Searching…","kind":"search","rawInput":{"query":"ACP"},"_meta":{"x.ai/tool":{"name":"web_search"}}},
	{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"completed","_meta":{"x.ai/tool":{"name":"web_search"}}}]`)
	if len(got) != 2 || got[0].ToolCall.Title != "Searching…" || got[0].ToolCall.Meta["acp-go/tool-name"] != "web_search" || got[1].ToolCallUpdate.Meta["acp-go/tool-name"] != "web_search" {
		t.Fatalf("lost provider identity: %+v", got)
	}
}

func TestKimiArgumentsAreNotOutput(t *testing.T) {
	got, _ := replayUpdates(t, standardacp.Kimi, `[
  {"sessionUpdate":"tool_call","toolCallId":"a","title":"Bash","kind":"execute","status":"in_progress","content":[{"type":"content","content":{"type":"text","text":"{\"command\":"}}]},
  {"sessionUpdate":"tool_call_update","toolCallId":"a","status":"in_progress","content":[{"type":"content","content":{"type":"text","text":"exit"}},{"type":"diff","path":"a","newText":"data"}]},
  {"sessionUpdate":"tool_call_update","toolCallId":"a","status":"in_progress","rawInput":{"command":"exit 7"}},
  {"sessionUpdate":"tool_call_update","toolCallId":"a","status":"failed","rawOutput":"probe\nCommand failed with exit code: 7.","content":[{"type":"content","content":{"type":"text","text":"probe\nCommand failed with exit code: 7."}},{"type":"content","content":{"type":"text","text":"keep"}}]},
  {"sessionUpdate":"tool_call_update","toolCallId":"b","status":"completed","rawOutput":"Command executed successfully."},
  {"sessionUpdate":"tool_call_update","toolCallId":"c","status":"completed","rawOutput":"the literal\nCommand failed with exit code: 7."}
 ]`)
	if len(got) != 6 || got[0].ToolCall.Status != acp.ToolCallStatusPending || len(got[0].ToolCall.Content) != 0 ||
		len(got[1].ToolCallUpdate.Content) != 1 || got[1].ToolCallUpdate.Content[0].Diff == nil || *got[2].ToolCallUpdate.Status != acp.ToolCallStatusInProgress {
		t.Fatal("argument frames must not be displayed as execution or output")
	}
	failed := got[3].ToolCallUpdate
	out, _ := failed.RawOutput.(map[string]any)
	if fmt.Sprint(out["exitCode"]) != "7" || out["stdout"] != "probe" || len(failed.Content) != 1 || failed.Content[0].Content.Content.Text.Text != "keep" {
		t.Fatalf("failed command: %+v", failed)
	}
	silent, _ := got[4].ToolCallUpdate.RawOutput.(map[string]any)
	if fmt.Sprint(silent["exitCode"]) != "0" || silent["stdout"] != "" || got[5].ToolCallUpdate.RawOutput != "the literal\nCommand failed with exit code: 7." {
		t.Fatal("incorrect success handling")
	}
}

func TestStandardACPProcess(t *testing.T) {
	provider := os.Getenv("STANDARD_ACP_FIXTURE")
	if provider == "" {
		return
	}
	journalMode := os.Getenv("STANDARD_ACP_KIMI_JOURNAL")
	restoreMode := os.Getenv("STANDARD_ACP_OPENCODE_RESTORE")
	journal := journalMode != ""
	kimiLegacy := os.Getenv("STANDARD_ACP_KIMI_LEGACY")
	kimiModeMenu := os.Getenv("STANDARD_ACP_KIMI_MODE_MENU")
	kimiModernMode := kimiModeMenu == "modern" || kimiModeMenu == "unconfirmed"
	version := "1.2.3"
	if agy := os.Getenv("STANDARD_ACP_AGY_VERSION"); agy != "" {
		version = agy
	}
	kimiVersion := os.Getenv("STANDARD_ACP_KIMI_VERSION")
	if kimiVersion != "" {
		version = kimiVersion
	}
	if provider == "gemini" {
		version = "0.62.0"
		if selected := os.Getenv("STANDARD_ACP_GEMINI_VERSION"); selected != "" {
			version = selected
		}
	}
	if provider == "opencode" {
		version = "1.18.34"
		if restoreMode == "startup" {
			version = "2.1.1"
		} else if restoreMode != "" {
			version = "1.19.3"
		}
	}
	if journal && kimiVersion == "" {
		version = "2.0.2"
	} else if kimiLegacy != "" {
		version = "1.52.0"
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	wantArgs := map[string][]string{"antigravity": {"acp", "--process-per-session"}, "kimi": {"acp"}, "gemini": {"--acp"}, "grok": {"--no-auto-update", "agent", "stdio"}, "opencode": {"acp"}}
	if dir := os.Getenv("AGY_FIXTURE_DIRECTORY"); dir != "" {
		wantArgs["antigravity"] = append(wantArgs["antigravity"], "--dangerously-skip-permissions", "--add-dir", dir)
	}
	if !slices.Equal(args, wantArgs[provider]) {
		os.Exit(41)
	}
	name := map[string]string{"antigravity": "Antigravity ACP Server", "kimi": "Kimi Code CLI", "gemini": "gemini-cli", "opencode": "OpenCode"}[provider]
	type jsonObject = map[string]any
	out := json.NewEncoder(os.Stdout)
	s := bufio.NewScanner(os.Stdin)
	model := "fixture/default"
	var pending json.RawMessage
	nextSession := 0
	restoreCalls := 0
	mode := "default"
	thoughtLevel := "low"
	var wire string
	authenticated := provider != "grok"
	options := func() []any {
		result := []any{jsonObject{"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": model, "options": []any{
			jsonObject{"value": "fixture/default", "name": "Default"}, jsonObject{"value": "fixture/alternate", "name": "Alternate"},
		}}}
		if provider == "antigravity" {
			result = append(result,
				jsonObject{"id": "thought_level", "name": "Effort", "category": "thought_level", "type": "select", "currentValue": thoughtLevel, "options": []any{jsonObject{"value": "low", "name": "Low"}, jsonObject{"value": "high", "name": "High"}}},
				jsonObject{"id": "mode", "name": "Mode", "category": "mode", "type": "select", "currentValue": mode, "options": []any{jsonObject{"value": "default", "name": "Default"}, jsonObject{"value": "auto", "name": "Auto"}}},
			)
		}
		if kimiModernMode {
			result = append(result, jsonObject{"id": "permission", "name": "Permission", "category": "mode", "type": "select", "currentValue": mode, "options": []any{
				jsonObject{"value": "default", "name": "Default"}, jsonObject{"value": "auto", "name": "Auto"},
			}})
		}
		return result
	}
	legacy := func() jsonObject {
		return jsonObject{"currentModelId": model, "availableModels": []any{
			jsonObject{"modelId": "fixture/default", "name": "Default", "_meta": jsonObject{"totalContextTokens": 128000}}, jsonObject{"modelId": "fixture/alternate", "name": "Alternate",
				"_meta": jsonObject{"supportsReasoningEffort": true, "reasoningEfforts": []any{
					jsonObject{"id": "deliberate", "value": "high", "label": "Deliberate", "default": true},
				}}},
		}}
	}
	usage := jsonObject{"inputTokens": 16, "outputTokens": 4, "totalTokens": 20}
	if provider == "opencode" {
		usage = jsonObject{"inputTokens": 16, "outputTokens": 4, "thoughtTokens": 3, "cachedReadTokens": 2, "totalTokens": 25}
	}
	sendUpdates := func(session any, raw string) {
		var updates []json.RawMessage
		if json.Unmarshal([]byte(raw), &updates) != nil {
			os.Exit(90)
		}
		for _, update := range updates {
			_ = out.Encode(jsonObject{"jsonrpc": "2.0", "method": "session/update", "params": jsonObject{"sessionId": session, "update": update}})
		}
	}
	for s.Scan() {
		var request struct {
			// ID is the original JSON-RPC identifier.
			ID json.RawMessage
			// Method selects the child fixture's native operation.
			Method string
			// Params retains the request body for protocol assertions.
			Params jsonObject
		}
		if json.Unmarshal(s.Bytes(), &request) != nil {
			os.Exit(42)
		}
		response := jsonObject{"jsonrpc": "2.0", "id": request.ID}
		result := jsonObject{}
		switch request.Method {
		case "initialize":
			if provider == "opencode" && os.Getenv("STANDARD_ACP_REQUIRE_COMPACTION") == "1" {
				client, _ := request.Params["clientCapabilities"].(jsonObject)
				session, _ := client["session"].(jsonObject)
				if _, ok := session["compaction"].(jsonObject); !ok {
					os.Exit(94)
				}
			}
			result = jsonObject{"protocolVersion": 1, "agentCapabilities": jsonObject{"loadSession": true,
				"sessionCapabilities": jsonObject{"close": jsonObject{}, "list": jsonObject{}, "resume": jsonObject{}},
				"mcpCapabilities":     jsonObject{"http": true}},
			}
			if kimiVersion != "" {
				caps := result["agentCapabilities"].(jsonObject)["sessionCapabilities"].(jsonObject)
				if os.Getenv("STANDARD_ACP_KIMI_MISSING") != "fork" {
					caps["fork"] = jsonObject{}
				}
				if os.Getenv("STANDARD_ACP_KIMI_MISSING") == "close" {
					delete(caps, "close")
				}
			}
			if provider == "grok" {
				result["_meta"] = jsonObject{"grokShell": true, "x.ai/pluginDirs": os.Getenv("GROK_PLUGIN_FIXTURE_DIR") != "", "agentVersion": version, "defaultAuthMethodId": "xai.api_key"}
				result["authMethods"] = []any{jsonObject{"id": "xai.api_key", "name": "API key"}, jsonObject{"id": "grok.com", "name": "Interactive"}}
			} else {
				result["agentInfo"] = jsonObject{"name": name, "version": version}
			}
		case "authenticate":
			if provider != "grok" || request.Params["methodId"] != "xai.api_key" {
				os.Exit(48)
			}
			authenticated = true
		case "session/list":
			switch restoreMode {
			case "listed":
				if request.Params["cursor"] == nil {
					result["sessions"], result["nextCursor"] = []any{}, "second"
				} else {
					result["sessions"] = []any{jsonObject{"sessionId": "recover", "cwd": request.Params["cwd"]}}
				}
			case "missing":
				result["sessions"] = []any{}
			case "incomplete":
				result["nextCursor"] = "untrustworthy"
			default:
				os.Exit(54)
			}
		case "session/new", "session/load", "session/resume":
			if directory := os.Getenv("GROK_PLUGIN_FIXTURE_DIR"); directory != "" {
				meta, _ := request.Params["_meta"].(map[string]any)
				dirs, _ := meta["pluginDirs"].([]any)
				if len(dirs) != 1 || dirs[0] != directory {
					os.Exit(76)
				}
			}

			if request.Method == "session/resume" && restoreMode != "" {
				restoreCalls++
				if restoreCalls == 1 {
					if restoreMode == "startup" {
						response["error"] = jsonObject{"code": -32603, "message": "Internal error: Internal service failure",
							"data": jsonObject{"errorName": "ServiceUnavailableError"}}
					} else {
						response["error"] = jsonObject{"code": -32603, "message": "Internal error: OpenCode service failure"}
					}
					_ = out.Encode(response)
					continue
				}
			}
			switch request.Params["sessionId"] {
			case "gone":
				response["error"] = jsonObject{"code": -32602, "message": "Invalid params: session not found: gone",
					"data": jsonObject{"sessionId": "gone"}}
				if provider == "antigravity" {
					response["error"] = jsonObject{"code": -32002, "message": "Session not found: gone"}
				}
				_ = out.Encode(response)
				continue
			case "missing-resource", "wrong-session":
				response["error"] = jsonObject{"code": -32002, "message": "Resource not found",
					"data": jsonObject{"uri": "fixture/unrelated"}}
				_ = out.Encode(response)
				continue
			}
			if !authenticated {
				os.Exit(49)
			}
			if provider == "grok" {
				meta, _ := request.Params["_meta"].(jsonObject)
				if request.Method == "session/load" || nextSession > 0 {
					if meta["autoMode"] != true || meta["yoloMode"] != false {
						os.Exit(43)
					}
				}
			}
			if cwd, _ := request.Params["cwd"].(string); !filepath.IsAbs(cwd) {
				os.Exit(44)
			}
			if request.Method == "session/new" {
				id := "catalog-session"
				if nextSession > 0 {
					id = "chat-session"
				}
				result["sessionId"] = id
				nextSession++
				if kimiLegacy != "" {
					workspace, _ := request.Params["cwd"].(string)
					directory := filepath.Join(os.Getenv("KIMI_SHARE_DIR"), "sessions", fmt.Sprintf("%x", md5.Sum([]byte(workspace))), id)
					wire = filepath.Join(directory, "wire.jsonl")
					if os.MkdirAll(directory, 0700) != nil || os.WriteFile(wire, []byte(`{"message":{"type":"StatusUpdate","payload":{"token_usage":{"input_other":90,"output":90}}}}`+"\n"), 0600) != nil {
						os.Exit(55)
					}
				}
				if journal {
					home := os.Getenv("KIMI_CODE_HOME")
					dir := filepath.Join(home, "sessions", id)
					wire = filepath.Join(dir, "agents", "main", "wire.jsonl")
					index, _ := json.Marshal(jsonObject{"sessionId": id, "sessionDir": dir, "workDir": request.Params["cwd"]})
					if os.MkdirAll(filepath.Dir(wire), 0700) != nil ||
						os.WriteFile(filepath.Join(home, "session_index.jsonl"), append(index, '\n'), 0600) != nil ||
						os.WriteFile(wire, []byte(`{"type":"usage.record","usageScope":"turn","usage":{"inputOther":90,"output":90}}`+"\n"), 0600) != nil {
						os.Exit(50)
					}
				}
			} else if os.Getenv("STANDARD_ACP_GEMINI_UNVERIFIED_LOAD") == "" {
				result["sessionId"] = request.Params["sessionId"]
			}
			if kimiModeMenu != "" || provider == "antigravity" {
				mode = "default"
			}
			if (journal && request.Method == "session/new") || kimiModeMenu == "legacy" || provider == "antigravity" {
				result["modes"] = jsonObject{"currentModeId": mode, "availableModes": []any{
					jsonObject{"id": "default", "name": "Default"}, jsonObject{"id": "auto", "name": "Auto"},
				}}
			}
			if provider == "gemini" || kimiLegacy != "" {
				result["models"] = legacy()
			} else {
				result["configOptions"] = options()
				if provider == "grok" {
					result["models"] = legacy()
				}
			}
		case "session/set_mode":
			if kimiModernMode || kimiModeMenu == "legacy" && (request.Params["sessionId"] != "chat-session" || request.Params["modeId"] != "auto") {
				os.Exit(56)
			}
			mode, _ = request.Params["modeId"].(string)
		case "session/set_model":
			model, _ = request.Params["modelId"].(string)
			if kimiLegacy != "" && model == "fixture/alternate" {
				path := filepath.Join(os.Getenv("KIMI_SHARE_DIR"), "config.toml")
				detail := "could not read config.toml"
				if kimiLegacy == "write" {
					detail = "[Errno 13] Permission denied: '" + path + "'"
				}
				response["error"] = jsonObject{"code": -32603, "message": "Internal error", "data": jsonObject{"details": detail}}
			}
		case "session/set_config_option":
			if provider == "antigravity" && request.Params["configId"] == "mode" {
				mode, _ = request.Params["value"].(string)
				_ = out.Encode(jsonObject{"jsonrpc": "2.0", "method": "session/update", "params": jsonObject{
					"sessionId": request.Params["sessionId"], "update": jsonObject{"sessionUpdate": "current_mode_update", "currentModeId": mode},
				}})
			} else if provider == "antigravity" && request.Params["configId"] == "thought_level" {
				thoughtLevel, _ = request.Params["value"].(string)
			} else if request.Params["configId"] == "permission" {
				if request.Params["sessionId"] != "chat-session" || request.Params["value"] != "auto" {
					os.Exit(57)
				}
				if kimiModeMenu == "modern" {
					mode, _ = request.Params["value"].(string)
				}
			} else {
				model, _ = request.Params["value"].(string)
			}
			result["configOptions"] = options()
		case "session/fork":
			result = jsonObject{"sessionId": "forked", "configOptions": options()}
		case "session/close":
		case "session/prompt":
			if path := os.Getenv("STANDARD_ACP_COMMAND_LOG"); path != "" {
				body, _ := json.Marshal(request.Params["prompt"])
				if os.WriteFile(path, body, 0600) != nil {
					os.Exit(94)
				}
			}
			if raw := os.Getenv("STANDARD_ACP_UPDATES"); raw != "" {
				sendUpdates(request.Params["sessionId"], raw)
				if packets := os.Getenv("STANDARD_ACP_PACKETS"); packets != "" {
					var notifications []jsonObject
					if json.Unmarshal([]byte(packets), &notifications) != nil {
						os.Exit(91)
					}
					for _, n := range notifications {
						n["jsonrpc"] = "2.0"
						_ = out.Encode(n)
					}
				}
				result = jsonObject{"stopReason": "end_turn"}
				if raw := os.Getenv("STANDARD_ACP_RESULT_USAGE"); raw != "" {
					result["usage"] = json.RawMessage(raw)
				}
				if meta := os.Getenv("STANDARD_ACP_RESULT_META"); meta != "" {
					result["_meta"] = json.RawMessage(meta)
				}
				break
			}
			if failure := os.Getenv("STANDARD_ACP_PEER_ERROR"); failure != "" {
				response["error"] = json.RawMessage(failure)
				break
			}
			if failure := os.Getenv("STANDARD_ACP_OPENCODE_ERROR"); provider == "opencode" && failure != "" {
				response["error"] = jsonObject{"code": -32603, "message": "Internal error: Free usage limit reached", "data": jsonObject{"errorName": "provider." + failure, "credential": "private-provider-detail"}}
				break
			}
			if journal {
				if mode != "auto" {
					os.Exit(51)
				}
				f, err := os.OpenFile(wire, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					os.Exit(52)
				}
				events := `{"type":"turn.prompt","agentId":"main","turnId":0}` + "\n" +
					`{"type":"usage.record","agentId":"main","model":"fixture/default","usageScope":"turn","usage":{"inputOther":7,"output":5}}` + "\n"
				if journalMode != "unverified" {
					events += `{"type":"turn.ended","agentId":"main","turnId":0,"reason":"failed","error":{"code":"provider.rate_limit"}}` + "\n"
				}
				_, err = f.WriteString(events)
				if err != nil || f.Close() != nil {
					os.Exit(53)
				}
			} else {
				if kimiLegacy != "" {
					file, err := os.OpenFile(wire, os.O_APPEND|os.O_WRONLY, 0600)
					if err != nil {
						os.Exit(56)
					}
					_, err = file.WriteString(`{"message":{"type":"TurnBegin","payload":{"user_input":"example"}}}` + "\n" +
						`{"message":{"type":"StatusUpdate","payload":{"message_id":"step-1","token_usage":{"input_other":7,"output":5,"input_cache_read":3,"input_cache_creation":2}}}}` + "\n" +
						`{"message":{"type":"TurnEnd","payload":{}}}` + "\n")
					if err != nil || file.Close() != nil {
						os.Exit(57)
					}
				}
				expected := "fixture/alternate"
				if strings.Contains(s.Text(), `"text":"return-default"`) {
					expected = "fixture/default"
				}
				if model != expected {
					os.Exit(45)
				}
			}
			if provider == "antigravity" {
				if mode != "auto" || thoughtLevel != "high" || os.Getenv("AGY_CLI_DISABLE_AUTO_UPDATE") != "true" {
					os.Exit(78)
				}
				for _, update := range []jsonObject{
					{"sessionUpdate": "tool_call", "toolCallId": "read", "kind": "read", "title": "Read", "status": "in_progress", "rawInput": jsonObject{"AbsolutePath": "/tmp/data"}},
					{"sessionUpdate": "tool_call_update", "toolCallId": "read", "status": "completed"},
					{"sessionUpdate": "tool_call", "toolCallId": "cmd", "title": "Run", "kind": "execute", "status": "in_progress", "rawInput": jsonObject{"CommandLine": "pwd", "WorkingDirectory": "/tmp"}},
					{"sessionUpdate": "tool_call_update", "toolCallId": "cmd", "status": "completed", "rawOutput": jsonObject{"combined_output": "/tmp", "exit_code": 0}},
				} {
					_ = out.Encode(jsonObject{"jsonrpc": "2.0", "method": "session/update", "params": jsonObject{"sessionId": request.Params["sessionId"], "update": update}})
				}
			}
			line := s.Text()
			if !strings.Contains(line, `"text":"empty-answer"`) && !strings.Contains(line, `"text":"/compact"`) {
				kind := "agent_message_chunk"
				if strings.Contains(line, `"text":"thought-only"`) {
					kind = "agent_thought_chunk"
				}
				_ = out.Encode(jsonObject{"jsonrpc": "2.0", "method": "session/update", "params": jsonObject{
					"sessionId": request.Params["sessionId"], "update": jsonObject{"sessionUpdate": kind,
						"content": jsonObject{"type": "text", "text": "fixture answer"}},
				}})
			}
			if strings.Contains(s.Text(), `"text":"cancel"`) {
				pending = slices.Clone(request.ID)
				continue
			}
			result = jsonObject{"stopReason": "end_turn", "usage": usage}
			if provider == "grok" {
				result["_meta"] = jsonObject{"usage": jsonObject{"inputTokens": 16, "outputTokens": 7, "cachedReadTokens": 4,
					"cacheCreationTokens": 2, "reasoningTokens": 3, "modelCalls": 1}}
			}
			if provider == "gemini" {
				if raw := os.Getenv("STANDARD_ACP_GEMINI_USAGE"); raw != "" {
					if err := json.Unmarshal([]byte(raw), &usage); err != nil {
						os.Exit(56)
					}
					result["usage"] = usage
				}
				input, output := 23, 6
				if os.Getenv("STANDARD_ACP_GEMINI_ZERO_QUOTA") != "" {
					input, output = 0, 0
				}
				result["_meta"] = jsonObject{"quota": jsonObject{"token_count": jsonObject{"input_tokens": input, "output_tokens": output}}}
				if os.Getenv("STANDARD_ACP_GEMINI_OUTPUT_ONLY_QUOTA") != "" {
					result["_meta"] = jsonObject{"quota": jsonObject{"token_count": jsonObject{"output_tokens": output},
						"model_usage": []any{jsonObject{"model": "native/flash-lite", "token_count": jsonObject{"input_tokens": input, "output_tokens": output}}}}}
				}
				if raw := os.Getenv("STANDARD_ACP_GEMINI_MODEL_QUOTA"); raw != "" {
					var models []any
					if err := json.Unmarshal([]byte(raw), &models); err != nil {
						os.Exit(57)
					}
					result["_meta"] = jsonObject{"quota": jsonObject{"token_count": jsonObject{"input_tokens": input, "output_tokens": output}, "model_usage": models}}
				}
			}
		case "session/cancel":
			if pending == nil {
				os.Exit(46)
			}
			response["id"], pending = pending, nil
			result = jsonObject{"stopReason": "cancelled"}
		default:
			response["error"] = jsonObject{"code": -32601, "message": "Method not found"}
		}
		if _, failed := response["error"]; !failed {
			response["result"] = result
		}
		if out.Encode(response) != nil {
			os.Exit(47)
		}
		if command := os.Getenv("STANDARD_ACP_COMMAND"); request.Method == "session/new" && command != "" {
			sendUpdates(result["sessionId"], fmt.Sprintf(`[{"sessionUpdate":"available_commands_update","availableCommands":[{"name":%q,"description":"native command"}]}]`, command))
		}
		if raw := os.Getenv("STANDARD_ACP_LATE_UPDATES"); request.Method == "session/prompt" && raw != "" {
			if data := os.Getenv("STANDARD_ACP_COMPACT_JOURNAL"); data != "" {
				f, err := os.OpenFile(wire, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					os.Exit(95)
				}
				if _, err := f.WriteString(data); err != nil || f.Close() != nil {
					os.Exit(96)
				}
			}
			sendUpdates("not-this-session", raw)
			sendUpdates(request.Params["sessionId"], raw)
		}
	}
	os.Exit(0)
}

func TestGrokSessionPluginDirectoryRequiresNativeCapability(t *testing.T) {
	for _, supported := range []bool{false, true} {
		cwd := t.TempDir()
		directory, _ := filepath.EvalSymlinks(t.TempDir())
		env := append(os.Environ(), "STANDARD_ACP_FIXTURE=grok")
		if supported {
			env = append(env, "GROK_PLUGIN_FIXTURE_DIR="+directory)
		}
		client, err := standardacp.NewClient(t.Context(), standardacp.Options{Provider: standardacp.Grok, Executable: os.Args[0], PrefixArgs: []string{"-test.run=^TestStandardACPProcess$", "--"}, WorkingDirectory: cwd, Environment: env, PermissionMode: "auto", PluginDirectories: []string{directory}}, agentclient.HostCallbacks{})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close(context.Background())
		_, err = client.Initialize(t.Context(), acp.InitializeRequest{ProtocolVersion: 1})
		if !supported {
			if err == nil {
				t.Fatal("native peer did not advertise session plugin directories")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.NewSession(t.Context(), acp.NewSessionRequest{Cwd: cwd}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNativeToolNameIsSeparateFromChangingTitle(t *testing.T) {
	for _, provider := range []standardacp.Provider{standardacp.Kimi, standardacp.OpenCode, standardacp.Gemini, standardacp.Grok} {
		t.Run(string(provider), func(t *testing.T) {
			got, _ := replayUpdates(t, provider, `[
				{"sessionUpdate":"tool_call","toolCallId":"a","name":"websearch","kind":"search","title":"Looking up documentation","status":"pending"},
				{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"in_progress","title":"Looking up docs","rawInput":{"query":"release"}},
				{"sessionUpdate":"tool_call_update","toolCallId":"a","name":"websearch","title":"3 sources","status":"completed"},
				{"sessionUpdate":"tool_call","toolCallId":"b","name":"not an identifier","title":"Other","status":"pending"}
			]`)
			if len(got) != 4 || acpmeta.ToolName(got[0].ToolCall.Meta) != "websearch" || acpmeta.ToolName(got[1].ToolCallUpdate.Meta) != "" || acpmeta.ToolName(got[2].ToolCallUpdate.Meta) != "websearch" || acpmeta.ToolName(got[3].ToolCall.Meta) != "" {
				t.Fatalf("lost or invented native tool name: %+v", got)
			}
		})
	}
}

func TestKimiPendingFragmentsWithSupplementaryOutput(t *testing.T) {
	got, _ := replayUpdates(t, standardacp.Kimi, `[
		{"sessionUpdate":"tool_call","toolCallId":"a","title":"Bash","kind":"execute","status":"in_progress","rawOutput":{},"content":[{"type":"content","content":{"type":"text","text":"{\"command\":"}}]},
		{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"in_progress","rawInput":{"command":"pwd"},"rawOutput":"early","content":[{"type":"content","content":{"type":"text","text":"pwd"}}]}
	]`)
	if len(got) != 2 || got[0].ToolCall.Status != acp.ToolCallStatusPending || len(got[0].ToolCall.Content) != 0 || *got[1].ToolCallUpdate.Status != acp.ToolCallStatusInProgress || len(got[1].ToolCallUpdate.Content) != 0 || got[1].ToolCallUpdate.RawOutput != "early" {
		t.Fatal("argument fragments leaked through when rawOutput was present")
	}
}

func TestKimiBuiltinSurvivesProgressTitle(t *testing.T) {
	got, _ := replayUpdates(t, standardacp.Kimi, `[
		{"sessionUpdate":"tool_call","toolCallId":"0:g","title":"Grep","kind":"read","status":"pending"},
		{"sessionUpdate":"tool_call_update","toolCallId":"0:g","title":"Searching for 'token'","kind":"read","status":"in_progress","rawInput":{"pattern":"token"}},
		{"sessionUpdate":"tool_call_update","toolCallId":"0:g","status":"completed","rawOutput":"sample.txt"},
		{"sessionUpdate":"tool_call","toolCallId":"0:f","title":"FetchURL","kind":"other","status":"pending"},
		{"sessionUpdate":"tool_call","toolCallId":"0:p","title":"sample.txt","kind":"read","status":"pending"},
		{"sessionUpdate":"tool_call","toolCallId":"0:m","title":"Grep","name":"mcp__my__Grep","kind":"other","status":"pending"}
	]`)
	if len(got) != 6 || acpmeta.ToolName(got[0].ToolCall.Meta) != "Grep" || acpmeta.ToolName(got[1].ToolCallUpdate.Meta) != "" ||
		acpmeta.ToolName(got[3].ToolCall.Meta) != "FetchURL" || acpmeta.ToolName(got[4].ToolCall.Meta) != "" ||
		acpmeta.ToolName(got[5].ToolCall.Meta) != "mcp__my__Grep" {
		t.Fatalf("lost Kimi builtin or inferred a name from an unrelated label: %+v", got)
	}
}

func TestOpenCodeDuplicateCommandOutput(t *testing.T) {
	got, _ := replayUpdates(t, standardacp.OpenCode, `[
		{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"completed","rawOutput":{"stdout":"body","output":"body","metadata":{"exit":0,"output":"body","duration":8}}},
		{"sessionUpdate":"tool_call_update","toolCallId":"b","status":"completed","rawOutput":{"stdout":"body","output":"another","metadata":{"output":"different"}}}
	]`)
	first := got[0].ToolCallUpdate.RawOutput.(map[string]any)
	meta := first["metadata"].(map[string]any)
	second := got[1].ToolCallUpdate.RawOutput.(map[string]any)
	if first["stdout"] != "body" || first["exitCode"] != float64(0) || meta["duration"] != float64(8) || first["output"] != nil || meta["output"] != nil || second["output"] != "another" || second["metadata"].(map[string]any)["output"] != "different" {
		t.Fatalf("incorrect handling of repeated output: %v, %v", first, second)
	}
}
