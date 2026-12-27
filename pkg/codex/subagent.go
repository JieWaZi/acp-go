package codex

import (
	"context"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/codex/protocol"
)

type subagentThread struct {
	// scope is frozen on dispatch, even when a later prompt waits on this child.
	scope agentclient.Scope
	// drained orders late delivery after all foreground observations.
	drained <-chan struct{}
	// turn is the confirmed native turn on the child thread.
	turn string
	// final is a bounded final-answer item pending matching turn completion.
	final string
	// latest holds a bounded snapshot for duplicate and stale progress suppression.
	latest acpmeta.Subagent
}

type childDelivery struct {
	// scope names the originating invocation.
	scope agentclient.Scope
	// drained closes after its turn observer exits.
	drained <-chan struct{}
	// notification carries only bounded status metadata.
	notification acp.SessionNotification
}

// Some wait completions omit the targets announced on item/started. Only
// consult states for receivers of this exact native tool on the bound turn.
func (t *turn) mergeReceivers(item *protocol.ThreadItem, complete bool) {
	if complete {
		item.ReceiverThreadIDS = append(t.collabReceivers[item.ID], item.ReceiverThreadIDS...)
		delete(t.collabReceivers, item.ID)
		return
	}
	if item.SenderThreadID != nil && *item.SenderThreadID != string(t.session.id) ||
		len(item.ID) > maxNativeIDBytes || len(item.ReceiverThreadIDS) > maxPendingUpdates || len(t.collabReceivers) >= maxPendingUpdates {
		return
	}
	if t.collabReceivers == nil {
		t.collabReceivers = make(map[string][]string)
	}
	for _, id := range item.ReceiverThreadIDS {
		if len(id) <= maxNativeIDBytes && len(t.collabReceivers[item.ID]) < maxPendingUpdates {
			t.collabReceivers[item.ID] = append(t.collabReceivers[item.ID], id)
		}
	}
}

func (c *Client) childThreadLocked(id string) (*session, *subagentThread) {
	if id != "" {
		for _, s := range c.sessions {
			if child := s.subagents[id]; child != nil {
				return s, child
			}
		}
	}
	return nil, nil
}

func (c *Client) observeSubagentsLocked(s *session, scope agentclient.Scope, drained <-chan struct{}, parent string, item protocol.ThreadItem, complete bool) {
	if c.host.Observe == nil || c.closing || s.closing || item.ID == "" || len(item.ID) > maxNativeIDBytes || len(item.ReceiverThreadIDS) > 2*maxPendingUpdates {
		return
	}
	register := func(id string, dispatch bool) *subagentThread {
		if id == "" || len(id) > maxNativeIDBytes || id == parent || c.sessions[acp.SessionId(id)] != nil {
			return nil
		}
		root, child := c.childThreadLocked(id)
		if child != nil {
			if root != s || dispatch && child.latest.ParentID != parent {
				return nil
			}
			if !dispatch || child.scope == scope && child.latest.ToolCallID == item.ID {
				return child
			}
			if child.scope == scope && !child.ended() && value(item.Tool) != "resumeAgent" {
				return child
			}
		} else if len(s.subagents) >= maxPendingUpdates {
			return nil
		}
		if s.subagents == nil {
			s.subagents = make(map[string]*subagentThread)
		}
		next := acpmeta.Subagent{ID: id, ParentID: parent}
		if child != nil {
			// A replay of the old turn must not claim the next dispatch before
			// its matching turn/started arrives.
			if child.turn != "" {
				c.rememberTurnLocked(acp.SessionId(id), child.turn)
			}
			next.Name, next.Role, next.Model = child.latest.Name, child.latest.Role, child.latest.Model
			next.RunID = item.ID
		}
		child = &subagentThread{scope: scope, drained: drained, latest: next}
		s.subagents[id] = child
		return child
	}
	if item.Type == protocol.SubAgentActivity {
		path := strings.Trim(value(item.AgentPath), "/")
		if path == "root" {
			return
		}
		var status string
		switch value(item.Kind) {
		case protocol.Started:
			status = "starting"
		case protocol.Interacted:
			status = "running"
		case protocol.KindInterrupted:
			status = "cancelled"
		default:
			return
		}
		child := register(value(item.AgentThreadID), false)
		if child == nil {
			return
		}
		next := child.latest
		if path != "" {
			next.Name = path[strings.LastIndex(path, "/")+1:]
		}
		if item.Model != nil {
			next.Model = *item.Model
		}
		next.Status = status
		c.publishChildLocked(s, child, next)
		return
	}
	sender := parent
	if sender == "" {
		sender = string(s.id)
	}
	if item.Type != protocol.CollabAgentToolCall || item.SenderThreadID != nil && *item.SenderThreadID != sender {
		return
	}
	tool := value(item.Tool)
	dispatch := tool == "spawnAgent" || tool == "resumeAgent"
	if !dispatch && tool != "wait" && tool != "sendInput" && tool != "closeAgent" {
		return
	}
	for _, id := range item.ReceiverThreadIDS {
		state := item.AgentsStates[id]
		if state.Status == protocol.FluffyNotFound {
			continue
		}
		status := map[protocol.AgentsStateStatus]string{
			protocol.PendingInit: "starting", protocol.Running: "running", protocol.PurpleCompleted: "completed",
			protocol.Errored: "failed", protocol.PurpleInterrupted: "cancelled", protocol.Shutdown: "cancelled",
		}[state.Status]
		// sendInput can steer a live child or start another run. Only a
		// successful dispatch and fresh per-target activity prove the latter.
		prior := s.subagents[id]
		restart := tool == "sendInput" && complete && (value(item.Status) == "" || value(item.Status) == "completed") &&
			prior != nil && prior.ended() && (state.Status == protocol.Running || state.Status == protocol.PendingInit)
		child := register(id, dispatch || restart)
		if child == nil {
			continue
		}
		next := child.latest
		if dispatch || restart {
			next.ToolCallID = item.ID
			if item.Model != nil {
				next.Model = *item.Model
			}
		}
		if status != "" {
			next.Status = status
		} else if next.Status == "" {
			next.Status = "unknown"
			if dispatch && value(item.Status) != "failed" {
				next.Status = "starting"
			}
		}
		if status == "completed" && state.Message != nil {
			next.Result = *state.Message
		}
		c.publishChildLocked(s, child, next)
	}
	if dispatch && complete && len(item.ReceiverThreadIDS) == 0 && parent == "" {
		status := "delegated"
		if value(item.Status) == "failed" {
			status = "failed"
		}
		c.deliverChildLocked(s, &subagentThread{scope: scope, drained: drained}, acpmeta.Subagent{ID: item.ID, ToolCallID: item.ID, Status: status, DelegationOnly: true})
	}
}

func (child *subagentThread) ended() bool {
	switch child.latest.Status {
	case "completed", "failed", "cancelled":
		return true
	}
	return false
}

func (c *Client) childStatusLocked(id string, status protocol.ThreadStatus) {
	s, child := c.childThreadLocked(id)
	if child == nil || c.sessions[acp.SessionId(id)] != nil || s.closing || c.closing || child.ended() || child.turn == "" {
		return
	}
	next := child.latest
	switch status.Type {
	case protocol.Active:
		next.Status = "running"
		for _, flag := range status.ActiveFlags {
			if flag == protocol.WaitingOnApproval || flag == protocol.WaitingOnUserInput {
				next.Status = "waiting"
			}
		}
	case protocol.Idle:
		// An idle thread does not establish a successful result.
		next.Status = "idle"
	default:
		return
	}
	c.publishChildLocked(s, child, next)
}

// Child thread traffic is never admitted as a main-thread message, usage,
// approval or turn. Only consume events for a previously announced descendant.
func (c *Client) receiveSubagentLocked(method string, event turnEvent) {
	s, child := c.childThreadLocked(string(event.ThreadID))
	if child == nil || s.closing || c.closing || child.ended() {
		return
	}
	next := child.latest
	switch method {
	case protocol.MethodTurnStarted:
		if event.Turn.Status != protocol.PurpleInProgress || len(event.Turn.ID) > maxNativeIDBytes ||
			c.seenTurnLocked(event.ThreadID, event.Turn.ID) || child.turn != "" && child.turn != event.Turn.ID {
			return
		}
		child.turn = event.Turn.ID
		next.Status = "running"
	case protocol.MethodItemStarted, protocol.MethodItemCompleted:
		if child.turn == "" || child.turn != event.TurnID {
			return
		}
		item := event.Item
		switch item.Type {
		case protocol.AgentMessage:
			if method == protocol.MethodItemCompleted && value(item.Phase) == "final_answer" {
				next.Result = value(item.Text)
				bounded, _ := acpmeta.ReadSubagent(acpmeta.WithSubagent(nil, next))
				child.final = strings.Clone(bounded.Result)
			}
			return
		case protocol.CollabAgentToolCall, protocol.SubAgentActivity:
			c.observeSubagentsLocked(s, child.scope, child.drained, next.ID, item, method == protocol.MethodItemCompleted)
			return
		case "commandExecution", "fileChange", "webSearch", "imageGeneration":
			next.Activity = string(item.Type)
		case "mcpToolCall", "dynamicToolCall":
			next.Activity = value(item.Tool)
		default:
			return
		}
		next.Status = "running"
	case protocol.MethodTurnCompleted:
		if child.turn == "" || child.turn != event.Turn.ID {
			return
		}
		switch event.Turn.Status {
		case protocol.FluffyCompleted:
			next.Status = "completed"
			next.Result = child.final
			child.final = ""
			for _, item := range event.Turn.Items {
				if item.Type == protocol.AgentMessage && value(item.Phase) == "final_answer" {
					next.Result = value(item.Text)
				}
			}
		case protocol.Failed:
			next.Status = "failed"
		case protocol.FluffyInterrupted:
			next.Status = "cancelled"
		default:
			return
		}
	default:
		return
	}
	c.publishChildLocked(s, child, next)
}

func (c *Client) publishChildLocked(s *session, child *subagentThread, next acpmeta.Subagent) {
	if child.ended() && next.Status != child.latest.Status || next.Status == "starting" && child.latest.Status == "running" {
		return
	}
	next, ok := acpmeta.ReadSubagent(acpmeta.WithSubagent(nil, next))
	if !ok || child.latest == next {
		return
	}
	child.latest = next
	c.deliverChildLocked(s, child, next)
}

func (c *Client) deliverChildLocked(s *session, child *subagentThread, next acpmeta.Subagent) {
	update := acp.SessionUpdate{SessionInfoUpdate: &acp.SessionSessionInfoUpdate{SessionUpdate: "session_info_update"}}
	meta := acpmeta.WithSubagent(nil, next)
	if t := s.active; t != nil && t.outcome.Turn.InvocationID == child.scope.NativeInvocationID && !t.finishing {
		c.queueLocked(t, update, meta)
		return
	}
	if len(s.lateChildren) >= maxPendingUpdates {
		return
	}
	s.lateChildren = append(s.lateChildren, childDelivery{scope: child.scope, drained: child.drained, notification: acp.SessionNotification{SessionId: s.id, Update: update, Meta: meta}})
	if len(s.lateChildren) == 1 {
		c.interactions.Add(1)
		go c.observeLateChildren(s)
	}
}

func (c *Client) observeLateChildren(s *session) {
	defer c.interactions.Done()
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(s.lateChildren) > 0 && c.sessions[s.id] == s && !s.closing && !c.closing {
		item := s.lateChildren[0]
		c.mu.Unlock()
		select {
		case <-item.drained:
		case <-c.life.Done():
			c.mu.Lock()
			return
		}
		c.mu.Lock()
		if c.sessions[s.id] != s || s.closing || c.closing {
			return
		}
		c.mu.Unlock()
		ctx, cancel := context.WithTimeout(c.life, controlTimeout)
		err := c.host.Observe(ctx, item.scope, item.notification)
		cancel()
		c.mu.Lock()
		s.lateChildren[0] = childDelivery{}
		s.lateChildren = s.lateChildren[1:]
		if err != nil {
			s.lateChildren = nil
			return
		}
	}
}
