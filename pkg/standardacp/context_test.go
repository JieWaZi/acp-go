package standardacp_test

import (
	"testing"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/standardacp"
)

func TestGrokContext(t *testing.T) {
	const seed = `{"method":"session/update","params":{"sessionId":"catalog-session","_meta":{"totalTokens":413},"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}}`
	const billed = `{"method":"session/update","params":{"sessionId":"catalog-session","_meta":{"totalTokens":0},"update":{"sessionUpdate":"response_completed","usage":{"input_tokens":400,"output_tokens":6,"cache_read_input_tokens":92,"cache_creation_input_tokens":2}}}}`
	const live = `{"method":"_x.ai/session/update","params":{"sessionId":"catalog-session","_meta":{"totalTokens":72},"update":{"sessionUpdate":"response_completed","usage":{"input_tokens":80000,"output_tokens":9999}}}}`
	const models = `{"method":"x.ai/models/update","params":{"currentModelId":"new","availableModels":[{"modelId":"old","_meta":{"totalContextTokens":22}},{"modelId":"new","_meta":{"totalContextTokens":96000,"contextWindow":97000}}]}}`
	const other = `{"method":"_x.ai/session_notification","params":{"sessionId":"other","_meta":{"totalTokens":91},"update":{"sessionUpdate":"response_completed"}}}`
	const progress = `{"method":"session/update","params":{"sessionId":"catalog-session","update":{"sessionUpdate":"compaction_update","status":"in_progress","compactionId":"compact"}}}`
	const done = `{"method":"session/update","params":{"sessionId":"catalog-session","update":{"sessionUpdate":"compaction_update","status":"completed","compactionId":"compact"}}}`
	const ledger = `{"totalTokens":100,"usage":{"inputTokens":500,"outputTokens":25,"cachedReadTokens":393,"cacheCreationTokens":7}}`
	for _, tc := range []struct {
		// name explains the native evidence.
		name string
		// packets is a sequence of raw JSON-RPC notifications.
		packets string
		// result is the terminal prompt's metadata.
		result string
		// used is the latest accepted occupancy, zero when unavailable.
		used int64
		// window is the model limit when a reading is present.
		window int64
		// emitted is the number of distinct live samples.
		emitted int
	}{
		{"ignore initial seed", seed, ledger, 0, 0, 0},
		{"billing fallback", billed, "", 494, 128000, 1},
		{"live takes precedence", live + "," + billed + "," + other, "", 72, 128000, 1},
		{"ignore cached billing after seed", seed + "," + billed, `{"totalTokens":0}`, 0, 0, 0},
		{"current model window", models + "," + live + "," + live, "", 72, 97000, 1},
		{"prompt occupancy distinct from ledger", billed, ledger, 100, 128000, 1},
		{"ignore summarizer usage", progress + "," + live + "," + done, "", 0, 0, 0},
		{"accept after completion", progress + "," + done + "," + live, "", 72, 128000, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STANDARD_ACP_PACKETS", "["+tc.packets+"]")
			t.Setenv("STANDARD_ACP_RESULT_META", tc.result)
			notes, out := replayNotifications(t, standardacp.Grok, `[]`)
			seen := 0
			for _, n := range notes {
				if u := n.Update.UsageUpdate; u != nil {
					seen++
					if u.Meta[acpmeta.ContextEstimatedKey] != true || u.Size <= 0 {
						t.Errorf("missing estimate metadata: %+v", u)
					}
				}
			}
			if seen != tc.emitted {
				t.Errorf("live samples %d, expected %d", seen, tc.emitted)
			}
			u := out.ContextUsage
			if tc.used == 0 {
				if u.UsedTokens != nil {
					t.Fatalf("unexpected context: %d", *u.UsedTokens)
				}
			} else if u.UsedTokens == nil || *u.UsedTokens != tc.used || u.WindowTokens == nil || *u.WindowTokens != tc.window || !u.Estimated {
				t.Fatalf("expected %d/%d estimated, got %+v", tc.used, tc.window, u)
			}
			if tc.result == ledger {
				usage := out.Turn.Usage
				if usage == nil || usage.InputTokens == nil || *usage.InputTokens != 100 || usage.OutputTokens == nil || *usage.OutputTokens != 25 || usage.ContextKnown != (tc.used > 0) {
					t.Fatalf("payment and context conflated: %+v", usage)
				}
			}
		})
	}
}

func TestPartialContextDoesNotEmitZero(t *testing.T) {
	notes, out := replayNotifications(t, standardacp.OpenCode, `[
	{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}},
	{"sessionUpdate":"usage_update","size":64000},
	{"sessionUpdate":"usage_update","used":100},
	{"sessionUpdate":"usage_update","size":64000,"used":null}]`)
	var samples []*acp.SessionUsageUpdate
	for _, note := range notes {
		if u := note.Update.UsageUpdate; u != nil {
			samples = append(samples, u)
		}
	}
	if len(samples) != 1 || samples[0].Used != 100 || samples[0].Size != 64000 || out.ContextUsage.UsedTokens == nil || *out.ContextUsage.UsedTokens != 100 {
		t.Fatalf("context samples=%+v outcome=%+v", samples, out.ContextUsage)
	}
}
