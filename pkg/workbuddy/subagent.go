package workbuddy

import (
	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpclient"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

func workBuddyChild(f acpclient.SubagentFrame) (acpclient.SubagentEvent, bool) {
	if f.Method != acp.ClientMethodSessionUpdate {
		return acpclient.SubagentEvent{}, false
	}
	if parent, marked := f.Meta["codebuddy.ai/parentToolCallId"]; marked {
		id, _ := parent.(string)
		return acpclient.SubagentEvent{Parent: f.SessionID, Agent: acpmeta.Subagent{ID: id, DelegationOnly: true}, Update: f.Raw}, true
	}
	if f.Meta["codebuddy.ai/isSubagent"] == true && (f.Kind == "tool_call" || f.Kind == "tool_call_update") {
		return f.Delegation()
	}
	return acpclient.SubagentEvent{}, false
}
