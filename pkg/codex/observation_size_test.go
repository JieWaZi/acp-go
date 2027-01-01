package codex

import (
	"encoding/json"
	"strings"
	"testing"

	acp "github.com/JieWaZi/acp-go-sdk"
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
