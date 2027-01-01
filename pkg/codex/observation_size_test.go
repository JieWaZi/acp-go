package codex

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/codex/protocol"
)

func TestLargeMCPTextStaysWithinOneObservation(t *testing.T) {
	const size = 2200000
	body := strings.Repeat("a", size)
	frame := `{"type":"mcpToolCall","server":"sample","tool":"fetch","id":"m","result":{"content":[{"type":"text","text":"` + body + `"}]}}`
	var item protocol.ThreadItem
	if err := json.Unmarshal([]byte(frame), &item); err != nil {
		t.Fatal(err)
	}
	call := toolCall(item, true)
	raw, err := json.Marshal(call.RawOutput)
	if err != nil || !strings.Contains(string(raw), body) {
		t.Fatal("lost native body")
	}
	encoded, err := json.Marshal(acp.SessionNotification{SessionId: "id", Update: acp.SessionUpdate{ToolCall: call}})
	if err != nil || len(encoded) > size+32768 || len(encoded) > maxEarlyBytes {
		t.Fatalf("result doubled to %d bytes, %v", len(encoded), err)
	}
}

func TestIndependentTerminalDeltaAndFinalText(t *testing.T) {
	for _, tc := range []struct {
		// name identifies the delivery contract.
		name string
		// separate selects the host retaining an independent output lane.
		separate bool
		// full requests cumulative snapshots even if the host supports deltas.
		full bool
		// aggregate is the provider's final body.
		aggregate string
		// keep indicates an authoritative final replacement.
		keep bool
	}{
		{"legacy", false, false, "first and last", true},
		{"snapshots", true, true, "first and last", true},
		{"identical", true, false, "first and last", false},
		{"corrected", true, false, "first and LOST", true},
		{"longer", true, false, "first and last!", true},
		{"shorter", true, false, "first", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{fullTerminalOutput: tc.full}
			c.options.SeparateTerminalOutput = tc.separate
			c.host.Observe = func(context.Context, agentclient.Scope, acp.SessionNotification) error { return nil }
			run := &turn{session: &session{id: "test"}, tools: map[string]toolState{}, updates: make(chan observation, 4)}
			item := protocol.ThreadItem{ID: "command", Type: "commandExecution", Command: pointer("example")}
			c.toolItemLocked(run, item, false)
			for _, part := range []string{"first ", "and last"} {
				c.emitToolOutputLocked(run, protocol.MethodCommandExecutionOutputDelta, turnEvent{ItemID: item.ID, Delta: part})
			}
			item.AggregatedOutput = &tc.aggregate
			item.ExitCode = pointer(int64(0))
			c.toolItemLocked(run, item, true)
			if len(run.updates) != 4 {
				t.Fatal("incomplete stream")
			}
			<-run.updates
			for _, want := range []string{"first ", "and last"} {
				change := (<-run.updates).notification.Update.ToolCallUpdate
				if tc.separate && !tc.full {
					if len(change.Content) != 0 || change.Meta["terminal_output_delta"].(map[string]any)["data"] != want {
						t.Fatalf("lost delta or sent duplicate: %+v", change)
					}
				} else if len(change.Content) != 1 {
					t.Fatal("legacy client lost output")
				}
			}
			final := (<-run.updates).notification.Update.ToolCallUpdate
			if final.RawOutput == nil || (len(final.Content) != 0) != tc.keep || tc.keep && final.Content[0].Content.Content.Text.Text != tc.aggregate {
				t.Fatalf("wrong terminal completion: %+v", final)
			}
			if run.tools[item.ID].streamed != nil {
				t.Fatal("completed stream retained state")
			}
		})
	}
}
