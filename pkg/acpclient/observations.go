package acpclient

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	agentclient "github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/skillcatalog"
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
	// owned transfers a freshly decoded frame with no shared session state.
	owned bool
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
		if !c.receiveContextReport(frame, "") {
			c.receivePrivateNotification(frame)
		}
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
		// Update retains fields whose absence matters to the normalized result.
		Update json.RawMessage `json:"update"`
	}
	if json.Unmarshal(frame.Params, &raw) != nil || raw.ID == "" {
		return
	}
	var discriminator struct {
		// Kind routes the bounded technical fold for recognized updates.
		Kind string `json:"sessionUpdate"`
		// ToolName is an optional provider extension on tool notifications.
		ToolName json.RawMessage `json:"name"`
		// ConfigOptions is the raw directory.
		ConfigOptions json.RawMessage `json:"configOptions"`
		// Status reports completion of an optional native compaction notification.
		Status string `json:"status"`
		// CompactionID correlates explicit reports, independent of usage estimates.
		CompactionID string `json:"compactionId"`
	}
	if json.Unmarshal(raw.Update, &discriminator) != nil {
		return
	}
	if discriminator.Kind == "compaction_update" {
		b := acpmeta.ContextCompaction{ID: discriminator.CompactionID, Status: discriminator.Status}
		switch b.Status {
		case "completed":
			b.Status = ""
		case acpmeta.CompactionRunning, acpmeta.CompactionFailed, acpmeta.CompactionCancelled:
		default:
			return
		}
		c.mu.Lock()
		c.recordCompactionLocked(c.sessions[raw.ID], b, len(frame.Params))
		c.mu.Unlock()
		return
	}
	if c.receiveContextReport(frame, discriminator.Kind) {
		return
	}
	update := receivedUpdate{sequence: frame.Sequence, size: len(frame.Params), id: raw.ID}
	if json.Unmarshal(frame.Params, &update.note) != nil {
		return
	}
	// The SDK version used here predates ACP's independent tool name. A
	// provider can replace a display title repeatedly during a single call.
	if len(discriminator.ToolName) > 0 && len(discriminator.ToolName) <= 258 {
		var meta *map[string]any
		if call := update.note.Update.ToolCall; call != nil {
			meta = &call.Meta
		} else if change := update.note.Update.ToolCallUpdate; change != nil {
			meta = &change.Meta
		}
		var rawName string
		if meta != nil && json.Unmarshal(discriminator.ToolName, &rawName) == nil && rawName != "" && !strings.ContainsAny(rawName, " \t\r\n\x00") {
			if name := c.opts.Protocol.ToolName; name != nil {
				rawName = name(rawName)
			}
			if *meta == nil {
				*meta = make(map[string]any)
			}
			(*meta)[acpmeta.ToolNameKey] = rawName
		}
	}
	if read := c.opts.Protocol.ReadCompaction; read != nil {
		if b, ok := read(update.note.Update, raw.Update); ok {
			c.mu.Lock()
			// Anonymous text has no native ID. A late background result can
			// only close a start observed on this session and this prompt.
			t := c.turn
			if update.note.Update.AgentMessageChunk == nil || b.Status == acpmeta.CompactionRunning ||
				t != nil && t.session.id == raw.ID && t.compactions[b.ID].Status == acpmeta.CompactionRunning {
				c.recordCompactionLocked(c.sessions[raw.ID], b, update.size)
			}
			c.mu.Unlock()
			return
		}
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
	if reader := c.opts.Protocol.Context; reader != nil && len(update.note.Meta) > 0 {
		if t := c.turn; t != nil && t.session == s && t.writing && !t.terminal {
			if used := reader.Used(update.note.Meta); used > 0 {
				c.applyContextReportLocked(t, ContextReport{Used: used}, true)
			}
		}
	}
	if sessionUpdate(update.note.Update) {
		c.enqueueLocked(nil, agentclient.Scope{SessionID: s.id}, update.note, update.size)
		return
	}
	t := c.turn
	if t == nil || t.session != s || !t.writing {
		return
	}
	if t.terminal {
		u := update.usage
		if t.reportReady == nil || t.cancelled || t.compacting > 0 || u == nil || u.Used == nil || *u.Used < 0 || u.Size == nil || *u.Size <= 0 || len(u.Meta) > 0 {
			return
		}
		c.foldTurnUpdateLocked(t, update)
		t.reportReceived()
		return
	}
	c.foldTurnUpdateLocked(t, update)
}

func (c *Client) applySessionUpdateLocked(s *session, update *receivedUpdate) bool {
	if commands := update.note.Update.AvailableCommandsUpdate; commands != nil && c.opts.Protocol.CompactCommand != nil {
		s.compactCommand = false
		for _, cmd := range commands.AvailableCommands {
			if cmd.Name == "compact" || cmd.Name == "/compact" {
				s.compactCommand = true
				break
			}
		}
		if s.commandsReady != nil {
			close(s.commandsReady)
			s.commandsReady = nil
		}
	}
	if commands := update.note.Update.AvailableCommandsUpdate; commands != nil && c.opts.Protocol.SkillDescription != nil {
		var catalog skillcatalog.Catalog
		for _, command := range commands.AvailableCommands {
			if description, ok := c.opts.Protocol.SkillDescription(command); ok {
				catalog.Add("/", strings.TrimPrefix(command.Name, "/"), description)
			}
		}
		s.skills = catalog.Skills()
	}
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

// consumeNotice recognizes provider-only reply chunks without retaining their
// potentially sensitive text. A later model output can supersede a retryable
// notice. Updates to earlier tools and usage are not evidence of a retry.
func (c *Client) consumeNotice(t *turn, u *acp.SessionUpdate) bool {
	profile := &c.opts.Protocol
	chunk := u.AgentMessageChunk
	if chunk != nil && chunk.Content.Text != nil {
		classify := profile.ClassifyText
		if chunk.MessageId != nil && *chunk.MessageId != "" && profile.ClassifyKeyedText != nil {
			classify = profile.ClassifyKeyedText
		}
		text := chunk.Content.Text.Text
		class := classify(c.version, text)
		switch class {
		case TextNoise:
			return true
		case TextAuthenticationLost:
			t.authLost = true
			return true
		case TextProviderRefusal:
			t.providerFailure = class
			return true
		case TextProviderFailure, TextProviderQuota, TextProviderNetwork:
			if !t.replyLineOpen || strings.HasPrefix(text, "\n") || strings.HasPrefix(text, "\r\n") || strings.HasSuffix(text, "\n") {
				if t.providerFailure != TextProviderRefusal {
					t.providerFailure = class
				}
				return true
			}
		}
		if text != "" {
			t.replyLineOpen = !strings.HasSuffix(text, "\n")
		}
	} else if u.ToolCall != nil || u.ToolCallUpdate != nil || u.AgentThoughtChunk != nil || u.UsageUpdate != nil || u.Plan != nil || u.UserMessageChunk != nil {
		t.replyLineOpen = false
	}
	if t.providerFailure != TextAnswer && t.providerFailure != TextProviderRefusal {
		thought := u.AgentThoughtChunk
		if u.ToolCall != nil || u.Plan != nil ||
			chunk != nil && (chunk.Content.Text == nil || strings.TrimSpace(chunk.Content.Text.Text) != "") ||
			thought != nil && (thought.Content.Text == nil || strings.TrimSpace(thought.Content.Text.Text) != "") {
			t.providerFailure = TextAnswer
		}
	}
	return false
}

func (c *Client) foldTurnUpdateLocked(t *turn, update receivedUpdate) {
	u := update.note.Update
	if c.opts.Protocol.ClassifyText != nil && c.consumeNotice(t, &u) {
		return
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
		used, size := nonnegative(update.usage.Used), nonnegative(update.usage.Size)
		// Credit-only frames (notably CodeBuddy generation and team costs)
		// report 0/0. Never pair that placeholder with a previous window.
		if update.usage.Size != nil && *update.usage.Size <= 0 {
			used = nil
		}
		if size != nil && *size > 0 {
			if adjust := c.opts.Protocol.WorkingWindow; adjust != nil {
				if model := modelOption(t.session.config.options); model != nil {
					n := adjust(string(model.CurrentValue), *size)
					size = &n
				}
			}
			if *size > 0 {
				t.session.contextWindow = size
				t.contextUsage.WindowTokens = size
			}
		}
		if (t.manualCompact || t.compacting > 0) && c.opts.Protocol.StaleCompactionUsage {
			// The summarizer's occupancy is stale even when the window or
			// attributable consumption information is still useful.
			used = nil
		}
		if used != nil {
			t.recordContextUsed(used)
		}
		if update.auxiliary != nil {
			t.usage.recordObservation(*update.auxiliary)
		}
		decoded, attributable := t.usage.recordMetadata(update.usage.Meta)
		t.associated = t.associated || attributable
		if sample := u.UsageUpdate; sample != nil {
			if decoded && !attributable {
				// Auxiliary counters survive in the outcome without being billed twice.
				delete(sample.Meta, "acp-go/turn-usage")
			}
			if used == nil || t.session.contextWindow == nil {
				if !attributable {
					return
				}
				if report, ok := acpmeta.ReadTurnUsage(sample.Meta); ok && report.ContextKnown {
					report.ContextKnown = false
					sample.Meta = acpmeta.WithTurnUsage(sample.Meta, report)
				}
			} else {
				sample.Size = int(*t.session.contextWindow)
				if sample.Meta == nil {
					sample.Meta = make(map[string]any)
				}
				sample.Meta[acpmeta.ContextEstimatedKey] = true
			}
		}
	}
	if !t.manualCompact && c.host.Observe != nil {
		// Live message and tool frames were decoded here. Only scalar IDs are
		// retained by the session, so the observer can own these payloads.
		owned := u.AgentMessageChunk != nil || u.AgentThoughtChunk != nil || u.ToolCall != nil || u.ToolCallUpdate != nil
		c.enqueueObservationLocked(observation{batch: t.delivery, scope: t.scope, update: update.note, size: update.size, owned: owned})
	}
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
				// Replay, configuration and reverse callbacks may share mutable
				// values with the session. Only detached wire payloads can move.
				note := o.update
				if !o.owned {
					note, err = clone(o.update)
				}
				if err != nil {
					err = errors.New("invalid ACP agent observation")
				} else if note.Update.ToolCall != nil || note.Update.ToolCallUpdate != nil {
					c.opts.Protocol.normalizeTool(&note.Update)
					if note.Update.ToolCall != nil || note.Update.ToolCallUpdate != nil {
						err = c.host.Observe(ctx, o.scope, note)
					}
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

// normalizeTool resolves terminal command evidence once, before observers
// split into live, historical and trace projections. In-flight exit codes can
// describe previous steps and must not terminate a running command.
func (p *Protocol) normalizeTool(update *acp.SessionUpdate) {
	if p.NormalizeTool != nil {
		p.NormalizeTool(update)
	}
	var status *acp.ToolCallStatus
	var output any
	if call := update.ToolCall; call != nil {
		status, output = &call.Status, call.RawOutput
	} else if change := update.ToolCallUpdate; change != nil {
		status, output = change.Status, change.RawOutput
	}
	if status == nil || *status != acp.ToolCallStatusCompleted {
		return
	}
	fields, _ := output.(map[string]any)
	if exit, ok := fields["exitCode"].(float64); ok && exit != 0 && math.Abs(exit) <= 1<<53-1 && math.Trunc(exit) == exit {
		*status = acp.ToolCallStatusFailed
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
