package claude

import (
	"testing"
	"time"

	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/claude/protocol"
)

func TestContextEstimateUsesLatestRootInput(t *testing.T) {
	inv := &invocation{}
	var s session
	for _, raw := range []string{
		`{"type":"assistant","message":{"id":"a","model":"claude","usage":{"input_tokens":12,"cache_read_input_tokens":50,"cache_creation_input_tokens":5,"output_tokens":42}}}`,
		`{"type":"assistant","message":{"id":"b","model":"claude","usage":{"input_tokens":10,"cache_read_input_tokens":30,"cache_creation_input_tokens":5,"output_tokens":90}}}`,
		`{"type":"assistant","message":{"id":"c","model":"claude","usage":{"input_tokens":0}}}`,
		`{"type":"assistant","parent_tool_use_id":"child","message":{"id":"d","model":"claude","usage":{"input_tokens":777}}}`,
	} {
		m, err := protocol.DecodeMessage([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		s.applyContextLocked(inv, m)
	}
	if n := inv.outcome.ContextUsage.UsedTokens; n == nil || *n != 45 || !inv.outcome.ContextUsage.Estimated {
		t.Fatalf("context used = %v", n)
	}
}

func TestLiveEstimateHasExplicitProvenance(t *testing.T) {
	inv := &invocation{}
	m, err := protocol.DecodeMessage([]byte(`{"type":"assistant","message":{"id":"a","model":"claude","usage":{"input_tokens":123}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var s session
	s.applyContextLocked(inv, m)
	window := int64(200000)
	inv.outcome.ContextUsage.WindowTokens = &window
	if usageUpdate(inv.outcome.ContextUsage).UsageUpdate.Meta["acp-go/context-estimated"] != true {
		t.Fatal("estimate looked like a measurement")
	}
}

func TestMainThreadWindowIgnoresSideChainAndMatchesCanonical(t *testing.T) {
	rows := map[string]protocol.ModelUsage{
		"opus":      {ContextWindow: 200000},
		"opus[1m]":  {ContextWindow: 1000000},
		"alias":     {ContextWindow: 300000, CanonicalModel: "sonnet"},
		"sidechain": {ContextWindow: 2000000},
	}
	for _, test := range []struct {
		// init is the model selected at launch.
		init string
		// response is the model in the main assistant response.
		response string
		// want is the effective context window.
		want int64
	}{{"opus[1m]", "opus", 1000000}, {"opus", "opus", 200000}, {"opus", "sonnet", 300000}, {"", "opus", 1000000}, {"", "custom[1m]", 1000000}} {
		if got := resultWindow(rows, test.init, test.response); got != test.want {
			t.Errorf("%+v: %d", test, got)
		}
	}
}

func TestExplicitContextZeroAndMaxFallback(t *testing.T) {
	m, err := protocol.DecodeMessage([]byte(`{"type":"assistant","message":{"id":"a","model":"claude","usage":{"input_tokens":123}},"context_usage":{"total_tokens":0,"max_tokens":200000}}`))
	if err != nil {
		t.Fatal(err)
	}
	inv := &invocation{}
	var s session
	s.applyContextLocked(inv, m)
	if u := inv.outcome.ContextUsage; u.Estimated || u.UsedTokens == nil || *u.UsedTokens != 0 || u.WindowTokens == nil || *u.WindowTokens != 200000 {
		t.Fatalf("explicit zero: %+v", u)
	}
}

func TestResultContextOverridesOnlyKnownFields(t *testing.T) {
	var s session
	inv := &invocation{}
	for _, raw := range []string{
		`{"type":"assistant","message":{"id":"a","usage":{"input_tokens":19}}}`,
		`{"type":"result","subtype":"success","context_usage":{"total_tokens":45,"raw_max_tokens":200000,"max_tokens":160000}}`,
		`{"type":"result","subtype":"success","context_usage":{"total_tokens":"unknown"}}`,
	} {
		m, err := protocol.DecodeMessage([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		s.applyContextLocked(inv, m)
	}
	got := inv.outcome.ContextUsage
	if got.Estimated || got.UsedTokens == nil || *got.UsedTokens != 45 || got.WindowTokens == nil || *got.WindowTokens != 200000 {
		t.Fatalf("context: %+v", got)
	}
}

func TestContextControlBudgetAndAvailability(t *testing.T) {
	s := &session{ctx: t.Context(), client: &Client{options: Options{ObservationTimeout: 10 * time.Millisecond}}}
	s.mu.Lock()
	defer s.mu.Unlock()
	summary := make(chan agentclient.ContextUsage, 1)
	start := time.Now()
	inv := &invocation{summary: summary, sealedAt: start}
	s.completeContextLocked(inv)
	if time.Since(start) > 250*time.Millisecond {
		t.Fatal("slow control held delivery")
	}
	used, window := int64(13), int64(100)
	summary <- agentclient.ContextUsage{UsedTokens: &used, WindowTokens: &window}
	if inv.outcome.ContextUsage.UsedTokens != nil {
		t.Fatal("late control changed receipt")
	}
	ready := &invocation{summary: summary, sealedAt: time.Now()}
	ready.outcome.Turn.Usage = &acpmeta.TurnUsage{}
	s.completeContextLocked(ready)
	if !ready.outcome.Turn.Usage.ContextKnown || ready.outcome.ContextUsage.UsedTokens != &used {
		t.Fatalf("availability: %+v", ready.outcome)
	}
}
