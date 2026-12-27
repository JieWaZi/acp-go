package qoder

import (
	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpclient"
)

func qoderChild(f acpclient.SubagentFrame) (acpclient.SubagentEvent, bool) {
	meta, _ := f.Meta["qoder"].(map[string]any)
	if f.Method == acp.ClientMethodSessionUpdate && (f.Kind == "tool_call" || f.Kind == "tool_call_update") && meta["toolName"] == "Agent" {
		return f.Delegation()
	}
	return acpclient.SubagentEvent{}, false
}
