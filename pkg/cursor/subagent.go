package cursor

import (
	"encoding/json"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpclient"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

func cursorChild(f acpclient.SubagentFrame) (acpclient.SubagentEvent, bool) {
	if f.Method != acp.ClientMethodSessionUpdate || f.Kind != "subagent_spawned" && f.Kind != "subagent_state_update" {
		return acpclient.SubagentEvent{}, false
	}
	var update struct {
		// Session is unique to this run even if Cursor reuses its agent ID.
		Session acp.SessionId `json:"subagentSessionId"`
		// Name is the native display name. The task contains private instructions.
		Name string `json:"name"`
		// State is an explicit terminal or disconnection signal.
		State string `json:"state"`
	}
	if json.Unmarshal(f.Raw, &update) != nil {
		return acpclient.SubagentEvent{}, true
	}
	meta, _ := f.Meta["cursor"].(map[string]any)
	tool, _ := meta["toolCallId"].(string)
	model, _ := meta["model"].(string)
	a := acpmeta.Subagent{ID: string(update.Session), ToolCallID: tool, Name: update.Name, Model: model, Status: "starting"}
	if f.Kind == "subagent_state_update" {
		switch update.State {
		case "completed", "failed", "cancelled", "running":
			a.Status = update.State
		case "disconnected":
			a.Status = "unknown"
		default:
			return acpclient.SubagentEvent{}, true
		}
	}
	return acpclient.SubagentEvent{Parent: f.SessionID, Session: update.Session, Agent: a, Announce: f.Kind == "subagent_spawned"}, true
}
