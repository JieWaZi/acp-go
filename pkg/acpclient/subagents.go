package acpclient

import (
	"encoding/json"
	"strconv"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
)

const maxChildren = 256

type childSession struct {
	// scope is fixed when the child is announced, including across parent turns.
	scope agentclient.Scope
	// sessionID is the separately addressed ACP session, if any.
	sessionID acp.SessionId
	// agent is the latest bounded evidence for this run.
	agent acpmeta.Subagent
	// runs distinguishes explicit resumption of an idle ACP session.
	runs int
	// tools retains terminal tombstones. Late progress cannot restore permission.
	tools map[string]acpmeta.SubagentOperation
	// restricted blocks reverse requests from children with different roots.
	restricted bool
}

// A provisional restore takes precedence over the previous generation. Never
// resolve an unknown child by falling back to the currently writing prompt.
func (c *Client) childOwnerLocked(id acp.SessionId) (*session, *childSession) {
	if id == "" {
		return nil, nil
	}
	var openingID acp.SessionId
	if p := c.opening; p != nil && p.started {
		openingID = p.session.id
		if openingID == id {
			return p.session, nil
		}
		if ch := p.session.childIDs[id]; ch != nil {
			return p.session, ch
		}
	}
	if s := c.sessions[id]; s != nil {
		return s, nil
	}
	for _, s := range c.sessions {
		if s.id != openingID {
			if ch := s.childIDs[id]; ch != nil {
				return s, ch
			}
		}
	}
	return nil, nil
}

func childTerminal(status string) bool {
	return status == "completed" || status == "cancelled" || status == "failed"
}

func (c *Client) observeChildLocked(s *session, ch *childSession, op *acpmeta.SubagentOperation, size int) {
	// Do not attach the previous operation to unrelated state or tool updates.
	agent := ch.agent
	agent.Operation = op
	note := acp.SessionNotification{SessionId: s.id, Meta: acpmeta.WithSubagent(nil, agent)}
	if p := c.opening; p != nil && p.session == s && p.replay {
		c.applyOpeningUpdate(p, receivedUpdate{id: s.id, note: note, size: size})
		return
	}
	if ch.scope.NativeInvocationID == "" {
		return
	}
	var batch *delivery
	if t := c.turn; t != nil && t.session == s && t.scope == ch.scope && !t.terminal {
		batch = t.delivery
	}
	c.enqueueLocked(batch, ch.scope, note, size)
}

func (c *Client) childScopeLocked(s *session, parent *childSession) (agentclient.Scope, bool) {
	if parent != nil {
		return parent.scope, true
	}
	if p := c.opening; p != nil && p.session == s && p.replay {
		return agentclient.Scope{SessionID: s.id}, true
	}
	if t := c.turn; t != nil && t.session == s && t.writing && !t.terminal {
		return t.scope, true
	}
	return agentclient.Scope{}, false
}

// applyChildLocked is called in native receive order. Parent ownership is
// immutable. An existing child keeps its first scope for background updates.
func (c *Client) applyChildLocked(event SubagentEvent, standard bool, raw json.RawMessage, size int) *childSession {
	a := event.Agent
	s, parent := c.childOwnerLocked(event.Parent)
	if s == nil || !validChildID(a.ID) || event.Root != "" && event.Root != s.id || event.Replay && (c.opening == nil || c.opening.session != s || !c.opening.replay) {
		return nil
	}
	if parent != nil {
		a.ParentID = parent.agent.ID
		// Only root tools enter the host tool ledger. A child-local launch ID
		// can collide with an unrelated root tool and must not be linked to it.
		a.ToolCallID = ""
	}
	if a.ID == a.ParentID || a.ID == string(s.id) || a.ToolCallID != "" && !validChildID(a.ToolCallID) || a.RunID != "" && !validChildID(a.RunID) {
		return nil
	}
	ch := s.children[a.ID]
	if event.Session != "" {
		if !validChildID(string(event.Session)) {
			return nil
		}
		if owner, existing := c.childOwnerLocked(event.Session); owner != nil && (owner != s || existing == nil || existing != ch) {
			return nil
		}
	}
	if ch == nil {
		if !event.Announce || len(s.children) >= maxChildren {
			return nil
		}
		scope, ok := c.childScopeLocked(s, parent)
		if !ok {
			return nil
		}
		if parent == nil && a.ToolCallID != "" {
			if owner := s.toolOwners[acp.ToolCallId(a.ToolCallID)]; owner != "" && owner != scope.NativeInvocationID {
				return nil
			}
		}
		ch = &childSession{scope: scope, sessionID: event.Session, runs: 1}
		if s.children == nil {
			s.children = make(map[string]*childSession)
		}
		s.children[a.ID] = ch
		if event.Session != "" {
			if s.childIDs == nil {
				s.childIDs = make(map[acp.SessionId]*childSession)
			}
			s.childIDs[event.Session] = ch
		}
	} else if ch.agent.ParentID != a.ParentID || event.Session != "" && event.Session != ch.sessionID ||
		a.RunID != "" && a.RunID != ch.agent.RunID || ch.agent.DelegationOnly != a.DelegationOnly {
		return nil
	}
	prev := ch.agent
	if standard && (prev.Status == "idle" || childTerminal(prev.Status)) && a.Status == "running" {
		scope, ok := c.childScopeLocked(s, parent)
		if !ok {
			return nil
		}
		ch.runs++
		ch.scope = scope
		ch.tools = nil
		ch.agent = acpmeta.Subagent{ID: a.ID, ParentID: a.ParentID, RunID: strconv.Itoa(ch.runs), Name: prev.Name, Role: prev.Role, Model: prev.Model}
	}
	if standard {
		ch.updateRoots(raw, s.cwd)
	}
	if ch.agent.ID == "" {
		ch.agent = acpmeta.Subagent{ID: a.ID, ParentID: a.ParentID, RunID: a.RunID, DelegationOnly: a.DelegationOnly, Status: "unknown"}
	}
	if a.Name != "" || a.ClearName {
		ch.agent.Name, ch.agent.ClearName = a.Name, a.ClearName
	}
	if a.Role != "" || a.ClearRole {
		ch.agent.Role, ch.agent.ClearRole = a.Role, a.ClearRole
	}
	if a.Task != "" {
		ch.agent.Task = a.Task
	}
	if a.Model != "" {
		ch.agent.Model = a.Model
	}
	if a.ToolCallID != "" && ch.agent.ToolCallID == "" {
		ch.agent.ToolCallID = a.ToolCallID
	}
	var op *acpmeta.SubagentOperation
	if !childTerminal(ch.agent.Status) {
		if a.Status != "" {
			ch.agent.Status = a.Status
		}
		if a.Activity != "" {
			ch.agent.Activity = a.Activity
		}
		if a.Failure != "" && (a.Status == "failed" || a.Status == "cancelled") {
			ch.agent.Failure = a.Failure
		}
		if a.Result != "" {
			ch.agent.Result = a.Result
		}
		if len(event.Update) > 0 {
			projected := SubagentFrame{Raw: event.Update}
			if json.Unmarshal(event.Update, &projected) == nil {
				op = ch.activity(projected)
			}
		}
	}
	ch.agent, _ = acpmeta.ReadSubagent(acpmeta.WithSubagent(nil, ch.agent))
	if (ch.agent != prev || op != nil) && !event.Dispatch {
		c.observeChildLocked(s, ch, op, size)
	}
	return ch
}

func (ch *childSession) updateRoots(raw json.RawMessage, root string) {
	var dirs struct {
		// Cwd must be inherited or exactly the configured root.
		Cwd string `json:"cwd"`
		// Additional reports any extra directory selected by the child.
		Additional []string `json:"additionalDirectories"`
	}
	if json.Unmarshal(raw, &dirs) != nil || dirs.Cwd != "" && dirs.Cwd != root || len(dirs.Additional) > 0 {
		ch.restricted = true
	}
}

func (ch *childSession) activity(f SubagentFrame) *acpmeta.SubagentOperation {
	if f.Kind == "config_option_update" {
		var opts []acp.SessionConfigOption
		if json.Unmarshal(f.ConfigOptions, &opts) == nil {
			if model := modelOption(opts); model != nil {
				ch.agent.Model = string(model.CurrentValue)
			}
		}
	}
	if f.Kind != "tool_call" && f.Kind != "tool_call_update" || !validChildID(f.ToolID) {
		return nil
	}
	previous, known := ch.tools[f.ToolID]
	if known && previous.Status != "running" || !known && len(ch.tools) >= 128 {
		return nil
	}
	op := previous
	switch f.Status {
	case "completed", "failed":
		op.Status = f.Status
	case "cancelled", "canceled":
		op.Status = "cancelled"
	default:
		if !known && f.Kind != "tool_call" {
			return nil
		}
		op.Status = "running"
	}
	op.ID = f.ToolID
	if kind := childOperation(f.ToolKind); kind != "" {
		op.Kind = kind
	}
	if op.Kind == "" {
		op.Kind = "other"
	}
	if op.File == "" {
		op.File = f.fileHint()
	}
	if ch.tools == nil {
		ch.tools = make(map[string]acpmeta.SubagentOperation)
	}
	ch.tools[f.ToolID] = op
	// An orphan terminal must fence later starts, but isn't proof of prior work.
	if previous == op || !known && f.Kind != "tool_call" {
		return nil
	}
	ch.agent.Activity = op.Kind
	return &op
}

func (c *Client) routeChildLocked(f SubagentFrame, event SubagentEvent, handled bool, size int) bool {
	if c.closed {
		return true
	}
	if f.Kind == "subagent_update" {
		c.applyChildLocked(f.standardAnnouncement(), true, f.Raw, size)
		return true
	}
	if handled && !event.Dispatch {
		c.applyChildLocked(event, false, nil, size)
		return true
	}
	if s, ch := c.childOwnerLocked(f.SessionID); ch != nil {
		prev := ch.agent
		if !childTerminal(prev.Status) {
			op := ch.activity(f)
			if ch.agent != prev || op != nil {
				c.observeChildLocked(s, ch, op, size)
			}
		}
		return true
	}
	return false
}

func (c *Client) linkSessionRefsLocked(t *turn, refs []acp.SessionId, toolID string, size int) {
	for _, id := range refs {
		ch := t.session.childIDs[id]
		if ch != nil && ch.scope == t.scope && ch.agent.ParentID == "" && ch.agent.ToolCallID == "" && validChildID(toolID) {
			ch.agent.ToolCallID = toolID
			c.observeChildLocked(t.session, ch, nil, size)
		}
	}
}

// A dispatch's success proves only that the tool returned. Keep its original
// update for normal tool audit and never infer a child terminal from it.
func (c *Client) attachDelegationLocked(t *turn, f SubagentFrame, event SubagentEvent, note *acp.SessionNotification) {
	ch := t.session.children[f.ToolID]
	if event.Dispatch && ch == nil && event.Agent.DelegationOnly && f.ToolID == event.Agent.ID {
		ch = c.applyChildLocked(event, false, nil, len(f.Raw))
	}
	if ch == nil || !ch.agent.DelegationOnly || ch.scope != t.scope {
		return
	}
	if f.Status == "failed" {
		ch.agent.Status = "failed"
	}
	note.Meta = acpmeta.WithSubagent(note.Meta, ch.agent)
}
