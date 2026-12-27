package acpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	agentclient "github.com/JieWaZi/acp-go/pkg/agentclient"
)

const (
	deliveryTimeout        = 500 * time.Millisecond
	compactionContextRatio = 0.6
)

type delivery struct {
	// ctx and cancel bound callbacks and stop abandoned observations.
	ctx    context.Context
	cancel context.CancelFunc
	// done signals the end of all admitted observations after sealing.
	done chan struct{}
	// pending counts queued and currently delivered observations.
	pending int
	// sealed prevents adding later frames to this invocation or replay.
	sealed bool
	// err retains the first failure or capacity loss independently of native facts.
	err error
}

type observation struct {
	// batch is nil for standalone session-level observations.
	batch *delivery
	// scope is fixed before handing the observation to another goroutine.
	scope agentclient.Scope
	// update is the typed ACP event.
	update acp.SessionNotification
	// action optionally delivers a captured reverse notification.
	action func(context.Context) error
	// size accounts for the native frame associated with the event.
	size int
}

type receivedUpdate struct {
	// sequence is the native SDK reader's receive order.
	sequence uint64
	// size is the bytes charged while the frame is retained.
	size int
	// id is the exact native target rather than the most recent active session.
	id acp.SessionId
	// config preserves absent fields in native config_option_update.
	config json.RawMessage
	// usage retains context and consumption field presence before SDK projection.
	usage *usageUpdate
	// auxiliary retains an optional vendor sample separate from consumption.
	auxiliary *acpmeta.UsageObservation
	// note contains the standard observation, including the typed payload.
	note acp.SessionNotification
}

type usageUpdate struct {
	// Used and Size are independent context evidence.
	Used *int64 `json:"used"`
	Size *int64 `json:"size"`
	// Meta can carry explicitly scoped invocation counters.
	Meta map[string]any `json:"_meta"`
}

func newDelivery(parent context.Context) *delivery {
	ctx, cancel := context.WithCancel(parent)
	return &delivery{ctx: ctx, cancel: cancel, done: make(chan struct{})}
}

func (c *Client) receive(frame acp.ReceiveNotification) {
	if frame.Method != acp.ClientMethodSessionUpdate {
		c.receivePrivateNotification(frame)
		return
	}
	if len(frame.Params) > maxOpeningBytes {
		var oversized struct {
			// ID identifies the recipient without retaining the large update.
			ID acp.SessionId `json:"sessionId"`
		}
		if json.Unmarshal(frame.Params, &oversized) == nil && oversized.ID != "" {
			c.mu.Lock()
			if t := c.turn; t != nil && t.session.id == oversized.ID && t.writing && !t.terminal {
				c.failDeliveryLocked(t.delivery, errDeliveryLimit)
			}
			if p := c.opening; p != nil && p.started && p.session.id == oversized.ID {
				p.overflow = true
			}
			c.mu.Unlock()
		}
		return
	}
	var raw struct {
		// ID identifies the exact native session.
		ID acp.SessionId `json:"sessionId"`
		// Meta captures replay markers before the SDK discards unknown variants.
		Meta map[string]any `json:"_meta"`
		// Update retains fields whose absence matters to the normalized result.
		Update json.RawMessage `json:"update"`
	}
	if json.Unmarshal(frame.Params, &raw) != nil || raw.ID == "" {
		return
	}
	discriminator := SubagentFrame{Method: frame.Method, SessionID: raw.ID, Raw: raw.Update}
	if json.Unmarshal(raw.Update, &discriminator) != nil {
		return
	}
	c.mu.Lock()
	if (raw.Meta["isReplay"] == true || discriminator.Meta["isReplay"] == true) && (c.opening == nil || !c.opening.replay) {
		c.mu.Unlock()
		return
	}
	discriminator.Version = c.verifiedNativeVersion()
	var event SubagentEvent
	var handled bool
	if read := c.opts.Protocol.ReadSubagent; read != nil && c.peer == nil {
		event, handled = read(discriminator)
	}
	consumed := c.routeChildLocked(discriminator, event, handled, len(frame.Params))
	c.mu.Unlock()
	if consumed {
		return
	}
	// The pinned SDK falls back to structurally similar variants for unknown updates.
	switch discriminator.Kind {
	case "user_message_chunk", "agent_message_chunk", "agent_thought_chunk", "tool_call", "tool_call_update", "plan", "plan_update", "plan_removed", "available_commands_update", "current_mode_update", "config_option_update", "session_info_update", "usage_update", "compaction_update":
	default:
		return
	}
	if discriminator.Kind == "compaction_update" {
		if discriminator.Status != "completed" {
			return
		}
		c.mu.Lock()
		if s := c.sessions[raw.ID]; s != nil && !c.closed {
			s.instructionEpoch++
			s.instructionPrompts = 0
		}
		c.mu.Unlock()
		return
	}
	update := receivedUpdate{sequence: frame.Sequence, size: len(frame.Params), id: raw.ID}
	var refs []acp.SessionId
	if (discriminator.Kind == "tool_call" || discriminator.Kind == "tool_call_update") && bytes.Contains(raw.Update, []byte("sessionId")) {
		raw.Update, refs = stripSessionReferences(raw.Update)
	}
	if json.Unmarshal(raw.Update, &update.note.Update) != nil {
		return
	}
	// A native peer cannot assert an adapter-owned normalized projection.
	delete(raw.Meta, "acp-go/subagent")
	update.note.SessionId, update.note.Meta = raw.ID, raw.Meta
	if call := update.note.Update.ToolCall; call != nil {
		delete(call.Meta, "acp-go/subagent")
	}
	if call := update.note.Update.ToolCallUpdate; call != nil {
		delete(call.Meta, "acp-go/subagent")
	}
	switch discriminator.Kind {
	case "config_option_update":
		update.config = discriminator.ConfigOptions
	case "usage_update":
		var usage usageUpdate
		if json.Unmarshal(raw.Update, &usage) == nil {
			update.usage = &usage
			if normalize := c.opts.Protocol.NormalizeUsage; normalize != nil && update.note.Update.UsageUpdate != nil {
				update.auxiliary = normalize(update.note.Update.UsageUpdate)
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if p := c.opening; p != nil && p.started {
		if p.session.id == update.id {
			c.applyOpeningUpdate(p, update)
			return
		}
		if p.session.id == "" && c.sessions[update.id] == nil && update.id != p.source {
			if update.note.Update.ConfigOptionUpdate != nil || update.note.Update.CurrentModeUpdate != nil ||
				update.note.Update.AvailableCommandsUpdate != nil || update.note.Update.SessionInfoUpdate != nil {
				c.retainOpeningUpdate(p, update)
			}
			return
		}
	}
	s := c.sessions[update.id]
	if s == nil {
		return
	}
	if !c.applySessionUpdateLocked(s, &update) {
		return
	}
	if sessionUpdate(update.note.Update) {
		c.enqueueLocked(nil, agentclient.Scope{SessionID: s.id}, update.note, update.size)
		return
	}
	t := c.turn
	if t == nil || t.session != s || !t.writing || t.terminal {
		return
	}
	if event.Dispatch || discriminator.Kind == "tool_call_update" {
		c.attachDelegationLocked(t, discriminator, event, &update.note)
	}
	c.foldTurnUpdateLocked(t, update)
	if len(refs) > 0 && t.session.toolOwners[acp.ToolCallId(discriminator.ToolID)] == t.scope.NativeInvocationID {
		c.linkSessionRefsLocked(t, refs, discriminator.ToolID, update.size)
	}
}

func (c *Client) applySessionUpdateLocked(s *session, update *receivedUpdate) bool {
	if update.note.Update.ConfigOptionUpdate != nil {
		if !present(update.config) || c.applyConfigurationLocked(s, update.config, nil, update.sequence) != nil {
			return false
		}
		config := *update.note.Update.ConfigOptionUpdate
		config.ConfigOptions = s.config.options
		update.note.Update.ConfigOptionUpdate = &config
	}
	if mode := update.note.Update.CurrentModeUpdate; mode != nil && s.modes != nil {
		modes := *s.modes
		modes.CurrentModeId = mode.CurrentModeId
		s.modes = &modes
	}
	return true
}

func sessionUpdate(u acp.SessionUpdate) bool {
	return u.ConfigOptionUpdate != nil || u.CurrentModeUpdate != nil || u.AvailableCommandsUpdate != nil || u.SessionInfoUpdate != nil
}

func (c *Client) retainOpeningUpdate(p *opening, update receivedUpdate) {
	if len(p.pending)+len(p.observations) >= maxOpeningFrames || p.bytes+update.size > maxOpeningBytes {
		p.overflow = true
		return
	}
	p.pending = append(p.pending, update)
	p.bytes += update.size
}

func (c *Client) applyOpeningUpdate(p *opening, update receivedUpdate) {
	if !c.applySessionUpdateLocked(p.session, &update) {
		return
	}
	u := update.note.Update
	if p.replay && (u.UserMessageChunk != nil || u.AgentMessageChunk != nil || u.AgentThoughtChunk != nil || u.ToolCall != nil) {
		p.restoredHistory = true
	}
	if p.continuation {
		// The setup response already carries the folded settings. Replayed
		// content belongs to the native session and serves as restore evidence.
		return
	}
	if p.replay || sessionUpdate(u) {
		if len(p.observations) >= maxOpeningFrames || p.observationBytes+update.size > maxOpeningBytes {
			p.overflow = true
			return
		}
		p.observations = append(p.observations, update)
		p.observationBytes += update.size
	}
}

func (c *Client) publishOpeningLocked(p *opening) {
	// The caller can immediately issue a setter when the first advertised
	// config observation runs. A replay keeps its admission until drained.
	configPublished := false
	for _, update := range p.observations {
		if update.note.Update.ConfigOptionUpdate != nil {
			if configPublished {
				continue
			}
			configPublished = true
			config := *update.note.Update.ConfigOptionUpdate
			config.ConfigOptions = p.session.config.options
			update.note.Update.ConfigOptionUpdate = &config
		}
		batch := p.delivery
		if !p.replay {
			batch = nil
		}
		c.enqueueLocked(batch, agentclient.Scope{SessionID: p.session.id}, update.note, update.size)
	}
}

func (c *Client) foldTurnUpdateLocked(t *turn, update receivedUpdate) {
	u := update.note.Update
	if classify := c.opts.Protocol.ClassifyText; classify != nil && u.AgentMessageChunk != nil && u.AgentMessageChunk.Content.Text != nil {
		switch classify(c.version, u.AgentMessageChunk.Content.Text.Text) {
		case TextNoise:
			return
		case TextAuthenticationLost:
			t.authLost = true
			return
		}
	}
	if u.ToolCall != nil && !rememberTool(t, u.ToolCall.ToolCallId) ||
		u.ToolCallUpdate != nil && !rememberTool(t, u.ToolCallUpdate.ToolCallId) {
		return
	}
	if t.expectsAnswer {
		if u.ToolCall != nil || u.ToolCallUpdate != nil ||
			u.AgentMessageChunk != nil && (u.AgentMessageChunk.Content.Text == nil || strings.TrimSpace(u.AgentMessageChunk.Content.Text.Text) != "") {
			t.answered = true
		}
		if u.AgentThoughtChunk != nil && u.AgentThoughtChunk.Content.Text != nil && strings.TrimSpace(u.AgentThoughtChunk.Content.Text.Text) != "" {
			t.reasoned = true
		}
	}
	if u.AgentMessageChunk != nil || u.AgentThoughtChunk != nil || u.ToolCall != nil || u.ToolCallUpdate != nil ||
		u.Plan != nil || u.PlanUpdate != nil || u.PlanRemoved != nil {
		t.associated, t.observedOutput = true, true
	}
	if update.usage != nil {
		if used := nonnegative(update.usage.Used); used != nil {
			if previous := t.session.contextUsed; previous != nil && float64(*used) < float64(*previous)*compactionContextRatio {
				t.session.instructionEpoch++
				t.session.instructionPrompts = 0
			}
			t.session.contextUsed = used
			t.contextUsage.UsedTokens = used
		}
		if size := nonnegative(update.usage.Size); size != nil && *size > 0 {
			t.contextUsage.WindowTokens = size
		}
		if update.auxiliary != nil {
			t.usage.recordObservation(*update.auxiliary)
		}
		decoded, attributable := t.usage.recordMetadata(update.usage.Meta)
		t.associated = t.associated || attributable
		if decoded && !attributable && u.UsageUpdate != nil {
			// The host treats TurnUsage metadata as an invocation snapshot. Keep
			// the auxiliary evidence in the terminal result and project only
			// the standard context update when both fields are actually present.
			used, size := nonnegative(update.usage.Used), nonnegative(update.usage.Size)
			if used == nil || size == nil || *size == 0 {
				return
			}
			delete(u.UsageUpdate.Meta, "acp-go/turn-usage")
		}
	}
	c.enqueueLocked(t.delivery, t.scope, update.note, update.size)
}

func (c *Client) enqueueLocked(batch *delivery, scope agentclient.Scope, update acp.SessionNotification, size int) {
	if c.host.Observe == nil {
		return
	}
	c.enqueueObservationLocked(observation{batch: batch, scope: scope, update: update, size: size})
}

func (c *Client) enqueueActionLocked(batch *delivery, scope agentclient.Scope, size int, action func(context.Context) error) {
	c.enqueueObservationLocked(observation{batch: batch, scope: scope, size: size, action: action})
}

func (c *Client) enqueueObservationLocked(o observation) {
	batch, size := o.batch, o.size
	if batch != nil && (batch.err != nil || batch.sealed) {
		return
	}
	if c.observeBytes+size > maxObservationBytes || len(c.observe) >= cap(c.observe) {
		if batch != nil {
			c.failDeliveryLocked(batch, errDeliveryLimit)
		}
		return
	}
	if batch != nil {
		batch.pending++
	}
	c.observeBytes += size
	c.observe <- o
}

func (c *Client) sealDeliveryLocked(batch *delivery) {
	batch.sealed = true
	if batch.pending == 0 {
		close(batch.done)
	}
}

func (c *Client) failDeliveryLocked(batch *delivery, err error) {
	if batch.err == nil {
		batch.err = err
		batch.cancel()
	}
}

func (c *Client) deliver() {
	defer c.workers.Done()
	for {
		select {
		case <-c.ctx.Done():
			return
		case o := <-c.observe:
			ctx := c.ctx
			if o.batch != nil {
				ctx = o.batch.ctx
			}
			var err error
			if ctx.Err() == nil && o.action != nil {
				err = o.action(ctx)
			} else if ctx.Err() == nil {
				// Callers own their projection and may change it. No mutable
				// config value is shared with the native session directory.
				note, cloneErr := cloneObservation(o.update)
				if cloneErr != nil {
					err = errors.New("invalid ACP agent observation")
				} else {
					err = c.host.Observe(ctx, o.scope, note)
				}
			}
			c.mu.Lock()
			c.observeBytes -= o.size
			if o.batch != nil {
				if err != nil {
					c.failDeliveryLocked(o.batch, err)
				}
				o.batch.pending--
				if o.batch.pending == 0 && o.batch.sealed {
					close(o.batch.done)
				}
			}
			c.mu.Unlock()
		}
	}
}

func (c *Client) waitDelivery(batch *delivery) error {
	wait, cancel := context.WithTimeout(c.ctx, deliveryTimeout)
	defer cancel()
	select {
	case <-batch.done:
	case <-batch.ctx.Done():
	case <-wait.Done():
		c.mu.Lock()
		c.failDeliveryLocked(batch, wait.Err())
		c.mu.Unlock()
	}
	c.mu.Lock()
	err := batch.err
	if err == nil {
		err = batch.ctx.Err()
	}
	c.mu.Unlock()
	return err
}

// The pinned SDK cannot JSON-encode an empty union. Child snapshots contain
// only immutable values and a fresh metadata map, with no SDK variant to clone.
func cloneObservation(note acp.SessionNotification) (acp.SessionNotification, error) {
	if note.Update == (acp.SessionUpdate{}) {
		if agent, ok := acpmeta.ReadSubagent(note.Meta); ok {
			return acp.SessionNotification{SessionId: note.SessionId, Meta: acpmeta.WithSubagent(nil, agent)}, nil
		}
	}
	return clone(note)
}
