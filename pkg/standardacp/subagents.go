package standardacp

import (
	"encoding/json"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpclient"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

func openCodeChild(f acpclient.SubagentFrame) (acpclient.SubagentEvent, bool) {
	switch f.Method {
	case acp.ClientMethodSessionUpdate:
		value, marked := f.Meta["opencode/child-session"]
		if !marked {
			return acpclient.SubagentEvent{}, false
		}
		meta, _ := value.(map[string]any)
		id, _ := meta["id"].(string)
		parent, _ := meta["parentID"].(string)
		name, _ := meta["title"].(string)
		return acpclient.SubagentEvent{Root: f.SessionID, Parent: acp.SessionId(parent), Session: acp.SessionId(id), Agent: acpmeta.Subagent{ID: id, Name: name}, Announce: true, Update: f.Raw, Replay: f.Meta["isReplay"] == true}, true
	case "_opencode/session/child_update", "opencode/session/child_update":
	default:
		return acpclient.SubagentEvent{}, false
	}
	var msg struct {
		// Root ties nested updates to the explicit native root.
		Root acp.SessionId `json:"rootSessionId"`
		// Parent is the direct owner, not always the root.
		Parent acp.SessionId `json:"parentSessionId"`
		// Child is OpenCode's stable native child ID.
		Child acp.SessionId `json:"childSessionId"`
		// Type distinguishes lifecycle events from nested updates.
		Type string `json:"type"`
		// Title labels the child, independent of the child tool title.
		Title string `json:"title"`
		// Status has meaning only on a lifecycle event.
		Status string `json:"status"`
		// Update is a nested ACP update, never root evidence.
		Update json.RawMessage `json:"update"`
		// Meta identifies explicit replay.
		Meta map[string]any `json:"_meta"`
	}
	if json.Unmarshal(f.Raw, &msg) != nil || msg.Root == "" {
		return acpclient.SubagentEvent{}, true
	}
	event := acpclient.SubagentEvent{Root: msg.Root, Parent: msg.Parent, Session: msg.Child, Agent: acpmeta.Subagent{ID: string(msg.Child), Name: msg.Title}, Announce: true, Replay: msg.Meta["isReplay"] == true}
	switch msg.Type {
	case "status":
		switch msg.Status {
		case "created":
			event.Agent.Status = "starting"
		case "running", "completed", "failed":
			event.Agent.Status = msg.Status
		case "interrupted", "cancelled", "aborted":
			event.Agent.Status = "cancelled"
		default:
			return acpclient.SubagentEvent{}, true
		}
	case "update":
		if len(msg.Update) == 0 {
			return acpclient.SubagentEvent{}, true
		}
		event.Update = msg.Update
	default:
		return acpclient.SubagentEvent{}, true
	}
	return event, true
}

func grokChild(f acpclient.SubagentFrame) (acpclient.SubagentEvent, bool) {
	switch f.Method {
	case acp.ClientMethodSessionUpdate:
		if f.Kind != "subagent_spawned" && f.Kind != "subagent_finished" && f.Kind != "subagent_progress" {
			return acpclient.SubagentEvent{}, false
		}
	case "_x.ai/session_notification", "_x.ai/session/update", "x.ai/session_notification", "x.ai/session/update":
		var envelope struct {
			// Session names the parent session in the extension envelope.
			Session acp.SessionId `json:"sessionId"`
			// Update has the same shape as a direct session/update.
			Update json.RawMessage `json:"update"`
			// Meta carries the native replay flag.
			Meta map[string]any `json:"_meta"`
		}
		if json.Unmarshal(f.Raw, &envelope) != nil || envelope.Session == "" {
			return acpclient.SubagentEvent{}, true
		}
		f.Raw, f.SessionID, f.Meta = envelope.Update, envelope.Session, envelope.Meta
	default:
		return acpclient.SubagentEvent{}, false
	}
	var msg struct {
		// Kind is Grok's extension discriminator.
		Kind string `json:"sessionUpdate"`
		// ID is the stable subagent instance, independent of session or prompt IDs.
		ID string `json:"subagent_id"`
		// Child optionally identifies a separate native session.
		Child acp.SessionId `json:"child_session_id"`
		// Parent must agree with the notification.
		Parent acp.SessionId `json:"parent_session_id"`
		// Prompt binds subsequent observations to the same parent prompt when supplied.
		Prompt string `json:"parent_prompt_id"`
		// Role labels the selected subagent profile.
		Role string `json:"subagent_type"`
		// Status is authoritative only on a finished event.
		Status string `json:"status"`
		// Output is an explicit result, never the launch prompt.
		Output string `json:"output"`
	}
	if json.Unmarshal(f.Raw, &msg) != nil || msg.Parent != "" && msg.Parent != f.SessionID {
		return acpclient.SubagentEvent{}, true
	}
	a := acpmeta.Subagent{ID: msg.ID, Role: msg.Role, RunID: msg.Prompt}
	switch msg.Kind {
	case "subagent_spawned":
		a.Status = "starting"
	case "subagent_progress":
		a.Status = "running"
	case "subagent_finished":
		switch msg.Status {
		case "completed", "success":
			a.Status = "completed"
			if !strings.Contains(msg.Output, "<subagent_") {
				a.Result = msg.Output
			}
		case "failed", "error":
			a.Status = "failed"
		case "cancelled", "killed", "stopped":
			a.Status = "cancelled"
		default:
			return acpclient.SubagentEvent{}, true
		}
	default:
		return acpclient.SubagentEvent{}, false
	}
	return acpclient.SubagentEvent{Parent: f.SessionID, Session: msg.Child, Agent: a, Announce: msg.Kind == "subagent_spawned", Replay: f.Meta["isReplay"] == true}, true
}

func kimiChild(f acpclient.SubagentFrame) (acpclient.SubagentEvent, bool) {
	if f.Method != acp.ClientMethodSessionUpdate || f.Kind != "tool_call" || f.Version != kimiWireVersion && f.Version != "2.5.2" {
		return acpclient.SubagentEvent{}, false
	}
	var msg struct {
		// Args is available on the initial call, before later presentation changes.
		Args map[string]any `json:"rawInput"`
	}
	if json.Unmarshal(f.Raw, &msg) != nil {
		return acpclient.SubagentEvent{}, false
	}
	switch f.Title {
	case "Agent":
		if prompt, _ := msg.Args["prompt"].(string); strings.TrimSpace(prompt) != "" {
			return f.Delegation()
		}
	case "AgentSwarm":
		items, _ := msg.Args["items"].([]any)
		template, _ := msg.Args["prompt_template"].(string)
		resume, _ := msg.Args["resume_agent_ids"].(map[string]any)
		if len(resume) > 0 || len(items) > 0 && strings.Contains(template, "{{item}}") {
			return f.Delegation()
		}
	}
	return acpclient.SubagentEvent{}, false
}
