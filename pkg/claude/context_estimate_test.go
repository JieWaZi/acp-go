package claude

import (
	"testing"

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
