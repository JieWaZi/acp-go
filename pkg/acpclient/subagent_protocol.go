package acpclient

import (
	"encoding/json"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

// SubagentFrame retains the original discriminator before the SDK's permissive
// union decoder can reinterpret an extension as a message or session title.
type SubagentFrame struct {
	// Method is the exact notification method.
	Method string `json:"-"`
	// SessionID names the outer session on session/update.
	SessionID acp.SessionId `json:"-"`
	// Raw contains the update object or the private method's params.
	Raw json.RawMessage `json:"-"`
	// Version is the version verified during initialization.
	Version string `json:"-"`
	// Kind is the native session update discriminator.
	Kind string `json:"sessionUpdate"`
	// Meta is attached to the native update, not the notification.
	Meta map[string]any `json:"_meta"`
	// ToolID is scoped to the session sending the update.
	ToolID string `json:"toolCallId"`
	// ToolKind is the standard operation category, without arguments.
	ToolKind string `json:"kind"`
	// Title may identify an exact initial tool name on some providers.
	Title string `json:"title"`
	// Status belongs to the native tool or compaction, never to its child.
	Status string `json:"status"`
	// ConfigOptions preserves absence in standard configuration patches.
	ConfigOptions json.RawMessage `json:"configOptions"`
}

// SubagentEvent is a vendor observation, not a grant of access to the child.
type SubagentEvent struct {
	// Root is optional corroborating root identity.
	Root acp.SessionId
	// Parent is the session making the announcement.
	Parent acp.SessionId
	// Session identifies a child that has its own ACP notification stream.
	Session acp.SessionId
	// Agent contains only displayable evidence and association keys.
	Agent acpmeta.Subagent
	// Announce allows creation after the parent has been verified.
	Announce bool
	// Replay prohibits adopting historical work into a live invocation.
	Replay bool
	// Dispatch keeps the original root tool alongside its delegation metadata.
	Dispatch bool
	// Update is a projected child session/update, isolated from the main fold.
	Update json.RawMessage
}

func (f SubagentFrame) standardAnnouncement() SubagentEvent {
	var fields map[string]json.RawMessage
	if json.Unmarshal(f.Raw, &fields) != nil {
		return SubagentEvent{}
	}
	var agent acpmeta.Subagent
	if json.Unmarshal(fields["sessionId"], &agent.ID) != nil {
		return SubagentEvent{}
	}
	if title, ok := fields["title"]; ok {
		if json.Unmarshal(title, &agent.Name) != nil {
			return SubagentEvent{}
		}
		agent.ClearName = agent.Name == ""
	}
	if desc, ok := fields["description"]; ok {
		if json.Unmarshal(desc, &agent.Role) != nil {
			return SubagentEvent{}
		}
		agent.ClearRole = agent.Role == ""
	}
	if raw, ok := fields["state"]; ok {
		var state struct {
			// State describes foreground work, independent of the parent's terminal.
			State string `json:"state"`
			// StopReason can prove an outcome for an idle child.
			StopReason string `json:"stopReason"`
		}
		if json.Unmarshal(raw, &state) != nil {
			return SubagentEvent{}
		}
		agent.Status = "unknown"
		switch state.State {
		case "running":
			agent.Status = "running"
		case "requires_action":
			agent.Status = "waiting"
		case "idle":
			agent.Status = "idle"
			switch state.StopReason {
			case "end_turn":
				agent.Status = "completed"
			case "error", "refusal":
				agent.Status = "failed"
			case "cancelled":
				agent.Status = "cancelled"
			}
		}
	}
	return SubagentEvent{Parent: f.SessionID, Session: acp.SessionId(agent.ID), Agent: agent, Announce: true}
}

// Tool references are display links only. Remove the unsupported content
// variant before decoding, preserving all other content in its original order.
func stripSessionReferences(raw json.RawMessage) (json.RawMessage, []acp.SessionId) {
	var fields map[string]json.RawMessage
	var content []json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(fields["content"], &content) != nil {
		return raw, nil
	}
	var ids []acp.SessionId
	keep := content[:0]
	for _, item := range content {
		var ref struct {
			// Type discriminates an ACP session reference.
			Type string `json:"type"`
			// ID is never sufficient evidence to register a session.
			ID acp.SessionId `json:"sessionId"`
		}
		if json.Unmarshal(item, &ref) == nil && ref.Type == "session" {
			if len(ids) < maxChildren {
				ids = append(ids, ref.ID)
			}
		} else {
			keep = append(keep, item)
		}
	}
	if len(keep) == len(content) {
		return raw, nil
	}
	fields["content"], _ = json.Marshal(keep)
	cleaned, _ := json.Marshal(fields)
	return cleaned, ids
}

func validChildID(id string) bool {
	return id != "" && len(id) <= 512 && strings.TrimSpace(id) == id && !strings.ContainsAny(id, "\r\n\x00")
}

// Limit activity to protocol operation names. Tool titles can include commands,
// filenames, argument previews and arbitrary model-generated instructions.
func childOperation(kind string) string {
	switch kind {
	case "read", "edit", "delete", "move", "search", "execute", "think", "fetch", "switch_mode":
		return kind
	}
	return ""
}

// File hints come only from a single ACP tool location, not a command, title or prompt.
func (f SubagentFrame) fileHint() string {
	var update struct {
		// Locations are explicit paths published by the native tool.
		Locations []acp.ToolCallLocation `json:"locations"`
	}
	if json.Unmarshal(f.Raw, &update) != nil || len(update.Locations) != 1 {
		return ""
	}
	return acpmeta.SubagentFile(update.Locations[0].Path)
}

// The installed SDK's generated ClientCapabilities predates ACP v1 subagents.
// Preserve its exact JSON (including vendor extensions) and add the standard
// capability only for direct clients with the scoped observation path enabled.
type childInitialize acp.InitializeRequest

func (r childInitialize) MarshalJSON() ([]byte, error) {
	encoded, err := json.Marshal(acp.InitializeRequest(r))
	if err != nil {
		return nil, err
	}
	var fields, caps map[string]json.RawMessage
	if err = json.Unmarshal(encoded, &fields); err != nil {
		return nil, err
	}
	if err = json.Unmarshal(fields["clientCapabilities"], &caps); err != nil {
		return nil, err
	}
	caps["subagents"] = json.RawMessage("{}")
	fields["clientCapabilities"], err = json.Marshal(caps)
	if err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

// Delegation recognizes an attested dispatch tool, independently of evidence
// that a separate agent is running. Only structured labels leave raw input.
func (f SubagentFrame) Delegation() (SubagentEvent, bool) {
	var params struct {
		// Input contains optional labels and private instructions.
		Input struct {
			// Description is the launcher's short user-facing summary.
			Description string `json:"description"`
			// Role is the requested agent type.
			Role string `json:"subagent_type"`
			// Name is the configured target, independent of task instructions.
			Name string `json:"name"`
			// Model is the requested child model.
			Model string `json:"model"`
		} `json:"rawInput"`
	}
	_ = json.Unmarshal(f.Raw, &params)
	a := acpmeta.Subagent{ID: f.ToolID, ToolCallID: f.ToolID, DelegationOnly: true, Status: "delegated", Task: params.Input.Description, Role: params.Input.Role, Name: params.Input.Name, Model: params.Input.Model}
	return SubagentEvent{Parent: f.SessionID, Agent: a, Announce: true, Dispatch: true}, true
}
