package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"math"
	"net/url"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	agentclient "github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/codex/protocol"
)

type turnEvent struct {
	// ThreadID names the subscribed native thread.
	ThreadID acp.SessionId `json:"threadId"`
	// TurnID names the native execution on ordinary item notifications.
	TurnID string `json:"turnId"`
	// Turn carries the execution identity and status on lifecycle notifications.
	Turn protocol.TurnElement `json:"turn"`
	// Item carries the native item on lifecycle notifications.
	Item protocol.ThreadItem `json:"item"`
	// Unprompted identifies a provider-origin start when the native server marks it.
	Unprompted bool `json:"unprompted"`
	// ItemID binds streamed fragments to the item lifecycle.
	ItemID string `json:"itemId"`
	// Delta is an incremental text or tool-output fragment.
	Delta string `json:"delta"`
}

func (c *Client) receiveLocked(method string, raw json.RawMessage) {
	switch method {
	case "thread/settings/updated":
		var event protocol.ThreadSettingsUpdatedNotification
		if json.Unmarshal(raw, &event) == nil {
			if s := c.sessions[acp.SessionId(event.ThreadID)]; s != nil {
				s.observe("thread_settings_updated", event.ThreadSettings.Model, event.ThreadSettings.Effort, event.ThreadSettings.ServiceTier)
				if t := s.active; t != nil && t.writing && !t.finishing && t.outcome.Turn.Status == "" &&
					t.model == "" && t.outcome.Turn.Usage == nil && value(t.request.Model) == event.ThreadSettings.Model {
					t.model = event.ThreadSettings.Model
					for _, candidate := range t.earlyTurns {
						if candidate.usage.model == "" && candidate.usage.usage == nil {
							candidate.usage.model = t.model
						}
					}
				}
			}
		}
		return
	case protocol.MethodMCPServerStartupStatusUpdated:
		c.captureMCPStartupLocked(raw)
		return
	case "serverRequest/resolved":
		c.completeURLLocked(raw)
		return
	case "account/login/completed":
		c.captureLoginLocked(raw)
		return
	case "account/updated":
		if c.logoutDone != nil {
			close(c.logoutDone)
			c.logoutDone = nil
		}
		return
	}
	var event turnEvent
	if json.Unmarshal(raw, &event) != nil {
		return
	}
	if method == protocol.MethodTurnStarted || method == protocol.MethodTurnCompleted {
		// Lifecycle identity belongs to the native Turn payload. A redundant
		// envelope ID must agree before input admission or candidate capture.
		if event.Turn.ID == "" || event.TurnID != "" && event.TurnID != event.Turn.ID {
			return
		}
	}
	s := c.sessions[event.ThreadID]
	if s == nil {
		return
	}
	t := s.active
	if (method == protocol.MethodItemStarted || method == protocol.MethodItemCompleted) && event.Item.Type == protocol.UserMessage && event.TurnID != "" {
		// Observation delivery can be fenced before committed controls settle.
		// Their exact input evidence remains writable on the original turn
		// until the control settles, including while the next turn runs.
		if t != nil && (!t.finishing || t.steerPending > 0) && value(t.outcome.Turn.NativeTurnID) == event.TurnID {
			recordSteeredItem(t, event.Item)
		} else {
			for previous := range s.draining {
				if previous.steerPending > 0 && value(previous.outcome.Turn.NativeTurnID) == event.TurnID {
					recordSteeredItem(previous, event.Item)
					return
				}
			}
		}
	}
	if method == protocol.MethodTurnStarted && (t == nil || !t.writing || t.outcome.Turn.Status != "") {
		if started := c.startAutonomousLocked(s, event); started != nil {
			t = started
		}
	}
	if s.resumeUsagePending && method == protocol.MethodThreadTokenUsageUpdated &&
		(t == nil || !t.writing || c.seenTurnLocked(s.id, event.TurnID)) {
		s.resumeUsagePending = false
		var update tokenUsageEvent
		if event.TurnID != "" && json.Unmarshal(raw, &update) == nil && update.Usage.Last != nil &&
			s.restoreUsageLocked(&tokenCheckpoint{total: update.Usage.Total, used: value(update.Usage.Last.Context)}) {
			return
		}
	}
	if t == nil || !t.writing || t.finishing || t.outcome.Turn.Status != "" {
		if method == protocol.MethodThreadTokenUsageUpdated {
			s.usageCheckpoint = nil
			if t != nil && t.outcome.Turn.Status == "" && !t.finishing {
				t.breakUsageContinuity()
			}
		}
		return
	}
	id := event.TurnID
	if id == "" {
		id = event.Turn.ID
	}
	if id == "" && method == "thread/compacted" {
		id = value(t.outcome.Turn.NativeTurnID)
	}
	if id == "" {
		return
	}
	if t.outcome.Turn.NativeTurnID == nil {
		if c.seenTurnLocked(s.id, id) {
			if method == protocol.MethodThreadTokenUsageUpdated {
				t.earlyUsageID = id
				t.earlyUsageClosed = true
				t.breakUsageContinuity()
			}
			return
		}
		canConfirm := method == protocol.MethodItemStarted || method == protocol.MethodItemCompleted || method == protocol.MethodTurnStarted || method == protocol.MethodTurnCompleted
		if canConfirm && confirmsInput(t, event) || t.compact && method == protocol.MethodTurnStarted && !event.Unprompted {
			c.bindTurnLocked(t, id)
		} else {
			c.retainEarlyLocked(t, method, raw, event, id)
			return
		}
	}
	if value(t.outcome.Turn.NativeTurnID) != id || t.outcome.Turn.Status != "" {
		if method == protocol.MethodThreadTokenUsageUpdated && t.outcome.Turn.Status == "" {
			t.breakUsageContinuity()
		}
		return
	}
	switch method {
	case "turn/started":
		for _, item := range event.Turn.Items {
			c.receiveItemLocked(t, item, false)
		}
	case "turn/completed":
		c.captureTerminalLocked(t, event.Turn)
	case "thread/compacted":
		c.observeCompactionLocked(t, protocol.ThreadItem{}, true)
	case "thread/tokenUsage/updated":
		var update tokenUsageEvent
		if json.Unmarshal(raw, &update) == nil {
			c.captureUsageLocked(t, update.Usage)
		}
	case "model/rerouted":
		var reroute protocol.ModelReroutedNotification
		if json.Unmarshal(raw, &reroute) == nil && reroute.ToModel != "" {
			t.turnUsage.reroute(reroute.ToModel)
		}
	case "item/started", "item/completed":
		c.receiveItemLocked(t, event.Item, method == "item/completed")
	case "item/agentMessage/delta":
		c.streamMessageLocked(t, event.ItemID, event.Delta)
	case "item/reasoning/textDelta", "item/reasoning/summaryTextDelta":
		c.queueLocked(t, acp.UpdateAgentThoughtText(event.Delta), nil)
	case protocol.MethodCommandExecutionOutputDelta, "item/fileChange/outputDelta":
		c.emitToolOutputLocked(t, method, event)
	case protocol.MethodFileChangePatchUpdated:
		var patch protocol.FileChangePatchUpdatedNotification
		if event.ItemID != "" && json.Unmarshal(raw, &patch) == nil && patch.Changes != nil {
			c.toolItemLocked(t, protocol.ThreadItem{ID: patch.ItemID, Type: "fileChange", Changes: patch.Changes}, false)
		}
	case protocol.MethodMCPToolCallProgress:
		var progress protocol.MCPToolCallProgressNotification
		state := t.tools[event.ItemID]
		if !state.complete && state.itemType == "mcpToolCall" && json.Unmarshal(raw, &progress) == nil && progress.Message != "" {
			c.queueLocked(t, acp.UpdateToolCall(acp.ToolCallId(progress.ItemID), acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(progress.Message))})), nil)
		}

	case "turn/plan/updated":
		var plan protocol.TurnPlanUpdatedNotification
		if json.Unmarshal(raw, &plan) == nil {
			c.queueLocked(t, planUpdate(plan.Plan), nil)
		}
	}
}

// messagePrefix compares the full native body with all emitted deltas without
// retaining a second transcript.
type messagePrefix struct {
	// size is the streamed byte count, capped above the maximum native body.
	size int
	// digest identifies the streamed prefix while it could still match.
	digest hash.Hash
}

func (c *Client) streamMessageLocked(t *turn, id, delta string) {
	if _, complete := t.completedMessages[id]; complete {
		return
	}
	t.outcome.ObservedOutput = true
	if c.host.Observe == nil || t.outcome.DeliveryError != nil {
		return
	}
	if delta != "" {
		prefix := t.streamed[id]
		if prefix == nil {
			if len(t.streamed) == maxPendingUpdates {
				t.outcome.DeliveryError = errObservationBudget
				return
			}
			prefix = &messagePrefix{digest: sha256.New()}
			t.streamed[id] = prefix
		}
		prefix.appendDelta(delta)
	}
	c.queueLocked(t, agentMessage(id, delta, acpmeta.MessagePhaseUnknown, false, nil), nil)
}

func (p *messagePrefix) appendDelta(delta string) {
	p.size = min(p.size+len(delta), maxFrameBytes+1)
	if p.size <= maxFrameBytes {
		_, _ = p.digest.Write([]byte(delta))
	}
}

func (p *messagePrefix) matches(text string) bool {
	if len(text) < p.size {
		return false
	}
	expected := sha256.Sum256([]byte(text[:p.size]))
	var actual [sha256.Size]byte
	return bytes.Equal(expected[:], p.digest.Sum(actual[:0]))
}

func messageMeta(id, phase string, complete bool, replacement *string) map[string]any {
	meta := map[string]any{"message_id": id}
	source := acpmeta.MessageSourceNativeMessage
	if phase != acpmeta.MessagePhaseUnknown {
		source = acpmeta.MessageSourceNativePhase
	}
	return acpmeta.WithMessageInfo(meta, acpmeta.MessageInfo{Phase: phase, Complete: complete, Source: source, ReplacementText: replacement})
}

// observeCompaction folds both canonical item events and the legacy anonymous
// confirmation. The returned copy freezes the sizes at that point in wire order.
func (t *turnUsage) observeCompaction(item protocol.ThreadItem, complete bool) *acpmeta.ContextCompaction {
	id := item.ID
	if len(id) > 512 {
		return nil
	}
	if id == "" {
		if t.compaction != nil {
			id = t.compaction.ID
		} else if len(t.compactions) > 0 {
			return nil
		}
	}
	if t.compactions == nil {
		t.compactions = make(map[string]*acpmeta.ContextCompaction)
	}
	boundary := t.compactions[id]
	if boundary != nil && (boundary.Status != acpmeta.CompactionRunning || !complete) {
		return nil
	}
	if boundary == nil {
		if len(t.compactions) >= 128 {
			return nil
		}
		// Old servers can also send an anonymous confirmation immediately
		// before the same item's terminal frame, without sending item/started.
		if complete && id != "" && t.compactions[""] != nil {
			t.compactions[id] = t.compactions[""]
			delete(t.compactions, "")
			return nil
		}
		boundary = &acpmeta.ContextCompaction{ID: id, Status: acpmeta.CompactionRunning}
		t.compactions[id] = boundary
		if !complete {
			boundary.TokensBefore = value(t.contextUsage.UsedTokens)
			if t.contextUsage.UsedTokens == nil && t.previous != nil && !t.previous.disputed {
				boundary.TokensBefore = t.previous.used
			}
			t.compaction = boundary
		}
	}
	if complete {
		if t.compaction == boundary {
			t.compaction = nil
		}
		switch value(item.Status) {
		case "", "completed":
			boundary.Status = ""
			if boundary.TokensAfter == 0 {
				t.contextUsage.UsedTokens = nil
			}
			if t.previous != nil {
				// Keep billing continuity even when the reset is first observed
				// on the next turn. Never mutate another candidate's checkpoint.
				checkpoint := *t.previous
				checkpoint.used = value(t.contextUsage.UsedTokens)
				checkpoint.resetPending = true
				t.previous = &checkpoint
			}
		case "cancelled", "interrupted":
			boundary.Status = acpmeta.CompactionCancelled
			boundary.TokensAfter = 0
		default:
			boundary.Status = acpmeta.CompactionFailed
			boundary.TokensAfter = 0
		}
	}
	snapshot := *boundary
	return &snapshot
}

func (c *Client) observeCompactionLocked(t *turn, item protocol.ThreadItem, complete bool) {
	old := t.previous
	if notice := t.observeCompaction(item, complete); notice != nil {
		if old != t.previous && t.session.usageCheckpoint == old {
			t.session.usageCheckpoint = t.previous
		}
		c.syncUsageLocked(t, false)
		c.publishCompactionLocked(t, notice)
	}
}

func (c *Client) publishCompactionLocked(t *turn, notice *acpmeta.ContextCompaction) {
	if t.compact {
		if notice.Status == "" {
			t.outcome.Compaction = notice
		}
		return
	}
	note := notice.Notification(t.session.id)
	c.queueLocked(t, note.Update, note.Meta)
}

func (c *Client) receiveItemLocked(t *turn, item protocol.ThreadItem, complete bool) {
	if item.ID == "" {
		return
	}
	switch item.Type {
	case "contextCompaction":
		c.observeCompactionLocked(t, item, complete)
	case "userMessage":
		if id := value(item.ClientID); id != "" {
			if _, steered := t.steerInputs[id]; steered {
				consumeInput(t, id)
			}
		}
	case "agentMessage":
		if !complete || item.Text == nil {
			return
		}
		if _, sent := t.completedMessages[item.ID]; sent {
			return
		}
		t.completedMessages[item.ID] = struct{}{}
		phase := acpmeta.MessagePhaseUnknown
		switch value(item.Phase) {
		case "commentary", "partial_answer":
			phase = acpmeta.MessagePhaseCommentary
		case "final_answer":
			phase = acpmeta.MessagePhaseFinal
		}
		if phase == acpmeta.MessagePhaseFinal {
			t.outcome.FinalMessage = &agentclient.FinalMessage{ID: item.ID, Text: *item.Text}
		} else if phase == acpmeta.MessagePhaseUnknown {
			t.finalCandidate = &agentclient.FinalMessage{ID: item.ID, Text: *item.Text}
		}
		t.outcome.ObservedOutput = true
		text := *item.Text
		var replacement *string
		if prefix := t.streamed[item.ID]; prefix != nil {
			delete(t.streamed, item.ID)
			if prefix.matches(text) {
				text = text[prefix.size:]
			} else {
				// A full body belongs only in the replacement field. Legacy
				// consumers treat the standard content block as an append.
				replacement = item.Text
				text = ""
			}
		}
		c.queueLocked(t, agentMessage(item.ID, text, phase, true, replacement), nil)
	default:
		c.toolItemLocked(t, item, complete)
	}
}

func (c *Client) captureTerminalLocked(t *turn, native protocol.TurnElement) {
	if native.ID == "" || native.ID != value(t.outcome.Turn.NativeTurnID) || t.outcome.Turn.Status != "" || t.finishing {
		return
	}
	switch native.Status {
	case protocol.FluffyCompleted:
		t.outcome.Turn.Status = acpmeta.NativeTurnCompleted
		t.outcome.StopReason = pointer(acp.StopReasonEndTurn)
	case protocol.FluffyInterrupted:
		t.outcome.Turn.Status = acpmeta.NativeTurnCancelled
		t.outcome.StopReason = pointer(acp.StopReasonCancelled)
	case protocol.Failed:
		t.outcome.Turn.Status = acpmeta.NativeTurnFailed
		t.outcome.NativeFailure = errors.New("Codex reported a failed turn")
		if native.Error != nil && native.Error.Message != "" {
			if message := agentclient.NativeFailureMessage(safeDiagnostic(native.Error.Message)); message != "" {
				t.outcome.NativeFailure = immutableNativeError(&acp.RequestError{Code: -32603, Message: message})
			}
		}
	default:
		return
	}
	for _, item := range native.Items {
		c.receiveItemLocked(t, item, true)
	}
	if t.compact && t.outcome.Turn.Status == acpmeta.NativeTurnCompleted && t.outcome.Compaction == nil {
		t.outcome.OperationError = errors.New("Codex did not confirm manual compaction")
	}
	t.nativeStatus = string(native.Status)
	if t.consumed == nil && t.contextUsage.UsedTokens == nil && (t.previous == nil || !t.previous.disputed && !t.previous.resetPending) {
		t.session.usageCheckpoint = nil
	}
	c.orderOutcomeLocked(t)
	t.outcome.Turn.TerminalEventID = pointer(native.ID)
	if usage := t.outcome.Turn.Usage; usage != nil {
		usage.Complete = !t.usageGap && native.Status == protocol.FluffyCompleted
	}
	if t.outcome.Turn.Status == acpmeta.NativeTurnCompleted {
		if c.forkMode == acpmeta.ForkTurn {
			t.outcome.ForkPosition = native.ID
		}
		if t.outcome.FinalMessage == nil {
			t.outcome.FinalMessage = t.finalCandidate
		}
	}
	close(t.terminal)
	t.stopNative(errTerminal)
}

type observation struct {
	// turnReady marks admission of the original host turn.
	turnReady bool
	// notification is the independent ACP observation.
	notification acp.SessionNotification
	// bytes is the retained size charged to this owner until delivery returns.
	bytes int
}

func (c *Client) queueLocked(t *turn, update acp.SessionUpdate, meta map[string]any) {
	if c.host.Observe == nil || t.finishing || t.outcome.DeliveryError != nil {
		return
	}
	notification := acp.SessionNotification{SessionId: t.session.id, Update: update, Meta: meta}
	encoded, err := json.Marshal(notification)
	if err != nil {
		t.outcome.DeliveryError = err
		return
	}
	if t.observationBytes+len(encoded) > maxEarlyBytes {
		t.outcome.DeliveryError = errObservationBudget
		return
	}
	select {
	case t.updates <- observation{notification: notification, bytes: len(encoded)}:
		t.observationBytes += len(encoded)
	default:
		t.outcome.DeliveryError = errObservationBudget
	}
}

func (c *Client) observeTurn(t *turn) {
	defer close(t.observerDone)
	scope := agentclient.Scope{SessionID: t.session.id, HostInvocationID: t.input.HostInvocationID, NativeInvocationID: t.outcome.Turn.InvocationID}
	for {
		select {
		case <-t.observeCtx.Done():
			c.mu.Lock()
			if t.observationBytes > 0 && t.outcome.DeliveryError == nil {
				t.outcome.DeliveryError = context.Cause(t.observeCtx)
			}
			c.mu.Unlock()
			return
		case event, ok := <-t.updates:
			if !ok {
				return
			}
			if event.turnReady {
				c.mu.Lock()
				observer := c.turnReady
				ready := c.steerTargetLocked(t, value(t.outcome.Turn.NativeTurnID))
				c.mu.Unlock()
				if observer != nil && ready {
					observer(t.observeCtx, scope)
				}
				continue
			}
			err := c.host.Observe(t.observeCtx, scope, event.notification)
			c.mu.Lock()
			t.observationBytes -= event.bytes
			if err != nil && t.outcome.DeliveryError == nil {
				t.outcome.DeliveryError = err
			}
			c.mu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

type tokenUsageEvent struct {
	// Usage is the native cumulative and last-request evidence.
	Usage tokenSnapshot `json:"tokenUsage"`
}

type tokenSnapshot struct {
	// Total is the cumulative session counter.
	Total *tokenCounters `json:"total"`
	// Last is the most recent native request only.
	Last *tokenCounters `json:"last"`
	// Window is the native context limit for this observation.
	Window *int64 `json:"modelContextWindow"`
}

type tokenCounters struct {
	// Input includes cache reads and writes.
	Input *int64 `json:"inputTokens"`
	// Read is the cache-read subset of input.
	Read *int64 `json:"cachedInputTokens"`
	// Write is the cache-write subset when reported.
	Write *int64 `json:"cacheWriteInputTokens"`
	// Output includes reasoning.
	Output *int64 `json:"outputTokens"`
	// Reasoning is the separately reported output subset.
	Reasoning *int64 `json:"reasoningOutputTokens"`
	// Context is the provider's total tokens for the latest context.
	Context *int64 `json:"totalTokens"`
}

// UnmarshalJSON distinguishes an omitted cache-write default from invalid null.
func (c *tokenCounters) UnmarshalJSON(data []byte) error {
	type fields tokenCounters
	var value tokenCounters
	wire := struct {
		// fields decodes the remaining native counters with their original presence.
		*fields
		// Write retains the optional counter's JSON value before applying its default.
		Write json.RawMessage `json:"cacheWriteInputTokens"`
	}{fields: (*fields)(&value)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if bytes.Equal(bytes.TrimSpace(wire.Write), []byte("null")) {
		return errors.New("Codex cache-write tokens must not be null")
	}
	if len(wire.Write) > 0 {
		if err := json.Unmarshal(wire.Write, &value.Write); err != nil {
			return err
		}
	}
	*c = value
	return nil
}

// cacheWriteCount supplies the native v0.163 default for arithmetic and proof.
// Write itself retains whether the producer reported the field.
func (c *tokenCounters) cacheWriteCount() *int64 {
	if c.Write == nil {
		return pointer(int64(0))
	}
	return c.Write
}

type tokenCheckpoint struct {
	// resetPending allows a single proven counter restart after confirmed compaction.
	resetPending bool
	// used is the reported occupancy at this checkpoint, never a billing delta.
	used int64
	// total is the highest accepted cumulative sample for this boundary.
	total *tokenCounters
	// disputed means a regression left an interval requiring last-request proof.
	disputed bool
}

// turnUsage folds native accounting evidence without publishing or changing
// session ownership. Unconfirmed candidates and a bound turn use this one rule.
type turnUsage struct {
	// fresh allows full coverage only when the first request matches all thread counters.
	fresh bool
	// compaction collects context sizes only between the start and completion.
	compaction *acpmeta.ContextCompaction
	// compactions keeps a bounded per-item ledger to deduplicate completion replays.
	compactions map[string]*acpmeta.ContextCompaction
	// model is the observed model, possibly superseded by reroute evidence.
	model string
	// rerouted means one model cannot describe all observed consumption.
	rerouted bool
	// previous is the cumulative floor used for delta accounting.
	previous *tokenCheckpoint
	// consumed is the sum of deltas supported by turn attribution.
	consumed *acpmeta.ModelUsage
	// usageGap records an unscoped observation or a missing start baseline.
	usageGap bool
	// usageOnlyLast means the attributed sum is proven to be one request.
	usageOnlyLast bool
	// usageHigh preserves the total-token floor across a lost boundary.
	usageHigh *int64
	// usage is the latest attributed consumption, independent of observation delivery.
	usage *acpmeta.TurnUsage
	// contextUsage is the latest native context occupancy, separate from consumption.
	contextUsage agentclient.ContextUsage
}

func (t *turnUsage) reroute(model string) {
	if t.model != model {
		t.contextUsage = agentclient.ContextUsage{}
	}
	t.rerouted = t.rerouted || t.usage != nil && t.model != model
	t.model = model
	if t.rerouted && t.usage != nil {
		t.usage.Model = ""
	}
}

func (t *turn) breakUsageContinuity() {
	t.turnUsage.breakUsageContinuity()
	t.session.usageCheckpoint = nil
	for _, candidate := range t.earlyTurns {
		if candidate.terminal == nil {
			candidate.usage.breakUsageContinuity()
		}
	}
}

// Codex restates the previous turn immediately after thread/resume. Preserve
// the starting size and cumulative floor without emitting or charging a request.
func (s *session) restoreUsageLocked(prior *tokenCheckpoint) bool {
	if prior == nil || prior.disputed || prior.used <= 0 || !validRequestTotals(prior.total) {
		return false
	}
	s.usageCheckpoint = prior
	if t := s.active; t != nil {
		t.previous = prior
		t.usageGap = false
		t.usageHigh = prior.total.Context
	}
	return true
}

func (c *Client) captureUsageLocked(t *turn, snapshot tokenSnapshot) {
	previous := t.usage
	oldContext := t.contextUsage
	t.turnUsage.capture(snapshot)
	t.session.usageCheckpoint = t.previous
	c.syncUsageLocked(t, previous != t.usage || value(oldContext.UsedTokens) != value(t.contextUsage.UsedTokens) || value(oldContext.WindowTokens) != value(t.contextUsage.WindowTokens))
}

func (t *turnUsage) checkpoint(total *tokenCounters, disputed bool) {
	t.previous = &tokenCheckpoint{total: total, disputed: disputed, used: value(t.contextUsage.UsedTokens)}
	if t.usageHigh == nil || *total.Context > *t.usageHigh {
		t.usageHigh = total.Context
	}
}

func (t *turnUsage) breakUsageContinuity() {
	t.fresh = false
	t.previous = nil
	t.markUsageGap()
}

func (t *turnUsage) markUsageGap() {
	t.usageGap = true
	if t.consumed != nil && t.usage != nil {
		t.usage.Coverage = t.usageCoverage()
	}
}

func (t *turnUsage) usageCoverage() string {
	if !t.usageGap {
		return "observed_turn"
	}
	if t.usageOnlyLast {
		return "last_request"
	}
	return "observed_requests"
}

func (t *turnUsage) capture(snapshot tokenSnapshot) {
	// A summarization request can consume tokens; only a restatement with
	// the same cumulative count proves the resulting context occupancy.
	if boundary := t.compaction; boundary != nil && snapshot.Last != nil && value(snapshot.Last.Context) > 0 {
		boundary.TokensAfter = 0
		if t.previous != nil && !t.previous.disputed && snapshot.Total != nil && snapshot.Total.Context != nil && value(t.previous.total.Context) == *snapshot.Total.Context {
			boundary.TokensAfter = value(snapshot.Last.Context)
		}
	}
	last, total := snapshot.Last, snapshot.Total
	if last != nil && value(last.Context) > 0 {
		t.contextUsage.UsedTokens = last.Context
	}
	// The model window can arrive independently of the occupancy. A
	// reroute clears both, so a partial update cannot inherit a foreign limit.
	if value(snapshot.Window) > 0 {
		t.contextUsage.WindowTokens = snapshot.Window
	}
	if last != nil && last.Context != nil && *last.Context <= 0 && (total == nil || value(total.Context) <= 0) {
		return
	}
	if total == nil || nonnegative(total.Context) == nil {
		t.breakUsageContinuity()
		t.publishLastRequest(last)
		return
	}
	var delta tokenCounters
	switch {
	case t.previous != nil:
		before := t.previous.total
		// Codex restates occupancy after compaction with unchanged cumulative spend.
		// Do not manufacture a zero-cost request or invalidate a complete baseline.
		if value(total.Context) == value(before.Context) && !t.previous.disputed {
			pending := t.previous.resetPending
			t.checkpoint(before, false)
			t.previous.resetPending = pending
			return
		}
		if t.previous.resetPending && value(total.Context) < value(before.Context) && validRequestTotals(last) && value(last.Context) > 0 && matchesLastRequest(*total, last) {
			// A confirmed compact may reset the cumulative epoch. Only a full
			// matching request can establish the new baseline.
			delta = *last
			t.usageHigh = nil
			break
		}
		if countersRegressed(total, before) {
			// A lower report is not a new counter epoch. Keep the high
			// water mark and avoid charging the disputed interval.
			t.markUsageGap()
			t.checkpoint(before, true)
			t.publishLastRequest(last)
			return
		}
		var comparable bool
		delta, comparable = subtractCounters(total, before)
		if t.previous.disputed {
			if !comparable || value(delta.Context) <= 0 {
				return
			}
			if !matchesLastRequest(delta, last) {
				// This advance provides a new floor, but not a proven
				// turn delta. The next matching request can resume accounting.
				t.checkpoint(total, true)
				t.publishLastRequest(last)
				return
			}
		}
		// The cumulative ledger can advance for work outside this request.
		// Keep only a fully reported last request when the advance exceeds it.
		if last != nil && value(last.Context) > 0 && value(delta.Context) > value(last.Context) && validRequestTotals(last) {
			delta = *last
			t.markUsageGap()
		}
		t.usageGap = t.usageGap || !comparable
	case last != nil:
		if t.usageHigh != nil && (*total.Context <= *t.usageHigh || *total.Context-*t.usageHigh < value(last.Context)) {
			return
		}
		delta = *last
		t.usageGap = !(t.fresh && matchesLastRequest(*total, last))
		t.fresh = false
	default:
		return
	}
	t.checkpoint(total, false)
	if t.consumed == nil {
		t.usageOnlyLast = matchesLastRequest(delta, last)
	} else if value(delta.Context) > 0 {
		t.usageOnlyLast = false
	}
	counters := intervalConsumption(delta)
	t.usageGap = t.usageGap || counters.InputTokens == nil
	t.consumed = addConsumption(t.consumed, counters)
	t.publish(*t.consumed, t.usageCoverage())
}

func (t *turnUsage) publishLastRequest(last *tokenCounters) {
	// Standalone request evidence is useful until an attributable sum exists.
	// It never participates in that sum or replaces existing evidence.
	if t.usage == nil && last != nil {
		t.publish(intervalConsumption(*last), "last_request")
	}
}

func validRequestTotals(last *tokenCounters) bool {
	if last == nil || last.Context == nil || last.Input == nil || last.Output == nil || *last.Output < 0 || *last.Output > *last.Context || *last.Input != *last.Context-*last.Output {
		return false
	}
	return intervalConsumption(*last).InputTokens != nil
}

func matchesLastRequest(delta tokenCounters, last *tokenCounters) bool {
	if last == nil {
		return false
	}
	equal := func(a, b *int64) bool {
		return nonnegative(a) != nil && nonnegative(b) != nil && *a == *b
	}
	return equal(delta.Context, last.Context) && equal(delta.Input, last.Input) &&
		equal(delta.Read, last.Read) && equal(delta.cacheWriteCount(), last.cacheWriteCount()) &&
		equal(delta.Output, last.Output) && equal(delta.Reasoning, last.Reasoning)
}

func (t *turnUsage) publish(counters acpmeta.ModelUsage, coverage string) {
	model := t.model
	if t.rerouted {
		model = ""
	}

	t.usage = &acpmeta.TurnUsage{InputTokens: counters.InputTokens, CacheReadTokens: counters.CacheReadTokens, CacheWriteTokens: counters.CacheWriteTokens,
		OutputTokens: counters.OutputTokens, ReasoningTokens: counters.ReasoningTokens, Model: model,
		Source: "codex/thread/tokenUsage/updated", Coverage: coverage, ContextKnown: t.contextUsage.UsedTokens != nil && t.contextUsage.WindowTokens != nil}
}

func (c *Client) syncUsageLocked(t *turn, publish bool) {
	t.outcome.ContextUsage = t.contextUsage
	t.outcome.Turn.Usage = t.usage
	if t.usage != nil {
		t.usage.ContextKnown = t.contextUsage.UsedTokens != nil && t.contextUsage.WindowTokens != nil
	}
	if !publish || t.usage == nil && (t.contextUsage.UsedTokens == nil || t.contextUsage.WindowTokens == nil) {
		return
	}

	update := &acp.SessionUsageUpdate{SessionUpdate: "usage_update"}
	if t.usage != nil {
		update.Meta = acpmeta.WithTurnUsage(nil, *t.usage)
	}
	used, window := t.contextUsage.UsedTokens, t.contextUsage.WindowTokens
	if used != nil && window != nil && *used <= math.MaxInt && *window <= math.MaxInt {
		update.Used, update.Size = int(*used), int(*window)
	}
	c.queueLocked(t, acp.SessionUpdate{UsageUpdate: update}, nil)
}

func nonnegative(n *int64) *int64 {
	if n == nil || *n < 0 {
		return nil
	}
	return n
}

func countersRegressed(end, start *tokenCounters) bool {
	regressed := func(a, b *int64) bool { return nonnegative(a) != nil && nonnegative(b) != nil && *a < *b }
	return regressed(end.Context, start.Context) || regressed(end.Input, start.Input) || regressed(end.Read, start.Read) ||
		regressed(end.cacheWriteCount(), start.cacheWriteCount()) || regressed(end.Output, start.Output) || regressed(end.Reasoning, start.Reasoning)
}

func subtractCounters(end, start *tokenCounters) (tokenCounters, bool) {
	valid := true
	subtract := func(a, b *int64) *int64 {
		if nonnegative(a) == nil || nonnegative(b) == nil || *a < *b {
			valid = false
			return nil
		}
		return pointer(*a - *b)
	}
	input := subtract(end.Input, start.Input)
	write := subtract(end.cacheWriteCount(), start.cacheWriteCount())
	if write == nil {
		// An invalid cache-write delta cannot decompose the inclusive input delta.
		input = nil
	}
	if end.Write == nil {
		write = nil
	}
	result := tokenCounters{Input: input, Read: subtract(end.Read, start.Read), Write: write,
		Output: subtract(end.Output, start.Output), Reasoning: subtract(end.Reasoning, start.Reasoning), Context: subtract(end.Context, start.Context)}
	return result, valid
}

// intervalConsumption splits inclusive input using evidence from the same interval.
func intervalConsumption(counters tokenCounters) acpmeta.ModelUsage {
	var input *int64
	total, read, write := nonnegative(counters.Input), nonnegative(counters.Read), nonnegative(counters.cacheWriteCount())
	if total != nil && read != nil && write != nil && *read <= *total && *write <= *total-*read {
		input = pointer(*total - *read - *write)
	}
	return acpmeta.ModelUsage{InputTokens: input, CacheReadTokens: read, CacheWriteTokens: write,
		OutputTokens: nonnegative(counters.Output), ReasoningTokens: nonnegative(counters.Reasoning)}
}

func addConsumption(previous *acpmeta.ModelUsage, delta acpmeta.ModelUsage) *acpmeta.ModelUsage {
	if previous == nil {
		return &delta
	}
	add := func(old, change *int64) *int64 {
		if change == nil || value(old) > math.MaxInt64-*change {
			return old
		}
		return pointer(value(old) + *change)
	}
	return &acpmeta.ModelUsage{
		InputTokens: add(previous.InputTokens, delta.InputTokens), CacheReadTokens: add(previous.CacheReadTokens, delta.CacheReadTokens),
		CacheWriteTokens: add(previous.CacheWriteTokens, delta.CacheWriteTokens), OutputTokens: add(previous.OutputTokens, delta.OutputTokens),
		ReasoningTokens: add(previous.ReasoningTokens, delta.ReasoningTokens),
	}
}

func encodePrompt(blocks []acp.ContentBlock) ([]protocol.InputElement, error) {
	if len(blocks) == 0 {
		return nil, acp.NewInvalidParams("prompt is empty")
	}
	input := make([]protocol.InputElement, 0, len(blocks))
	text := func(s string) protocol.InputElement {
		return protocol.InputElement{Type: protocol.UserInputTypeText, Text: &s}
	}
	for _, block := range blocks {
		if err := block.Validate(); err != nil {
			return nil, acp.NewInvalidParams(err.Error())
		}
		switch {
		case block.Text != nil:
			input = append(input, text(block.Text.Text))
		case block.Image != nil:
			image := "data:" + block.Image.MimeType + ";base64," + block.Image.Data
			if address, err := url.Parse(value(block.Image.Uri)); err == nil && (address.Scheme == "https" || address.Scheme == "http") && address.Host != "" {
				image = address.String()
			}
			input = append(input, protocol.InputElement{Type: protocol.UserInputTypeImage, URL: &image})
		case block.ResourceLink != nil:
			input = append(input, text(fmt.Sprintf("[@%s](%s)", block.ResourceLink.Name, block.ResourceLink.Uri)))
		case block.Resource != nil && block.Resource.Resource.TextResourceContents != nil:
			r := block.Resource.Resource.TextResourceContents
			input = append(input, text(fmt.Sprintf("<context ref=%q>\n%s\n</context>", r.Uri, r.Text)))
		case block.Resource != nil && block.Resource.Resource.BlobResourceContents != nil:
			r := block.Resource.Resource.BlobResourceContents
			mime := value(r.MimeType)
			if strings.HasPrefix(mime, "image/") {
				image := "data:" + mime + ";base64," + r.Blob
				input = append(input, protocol.InputElement{Type: protocol.UserInputTypeImage, URL: &image})
			} else {
				input = append(input, text(fmt.Sprintf("<context ref=%q mimeType=%q encoding=\"base64\">\n%s\n</context>", r.Uri, mime, r.Blob)))
			}
		default:
			return nil, acp.NewInvalidParams("unsupported Codex prompt content")
		}
	}
	return input, nil
}

func planUpdate(steps []protocol.PlanElement) acp.SessionUpdate {
	entries := make([]acp.PlanEntry, 0, len(steps))
	for _, step := range steps {
		status := acp.PlanEntryStatusPending
		switch step.Status {
		case "inProgress":
			status = acp.PlanEntryStatusInProgress
		case "completed":
			status = acp.PlanEntryStatusCompleted
		}
		entries = append(entries, acp.PlanEntry{Content: step.Step, Priority: acp.PlanEntryPriorityMedium, Status: status})
	}
	return acp.UpdatePlan(entries...)
}

func confirmsInput(t *turn, event turnEvent) bool {
	if t.input.NativeInputID == nil {
		return false
	}
	matches := func(item protocol.ThreadItem) bool {
		return item.Type == protocol.UserMessage && value(item.ClientID) == *t.input.NativeInputID
	}
	if matches(event.Item) {
		return true
	}
	for _, item := range event.Turn.Items {
		if matches(item) {
			return true
		}
	}
	return false
}

func (c *Client) retainEarlyLocked(t *turn, method string, raw json.RawMessage, event turnEvent, id string) {
	if len(id) > maxNativeIDBytes {
		if method == protocol.MethodThreadTokenUsageUpdated {
			t.breakUsageContinuity()
			t.earlyUsageID, t.earlyUsageClosed = "", true
		}
		if t.outcome.DeliveryError == nil {
			t.outcome.DeliveryError = errObservationBudget
		}
		return
	}
	var notice *acpmeta.ContextCompaction
	candidate := t.earlyTurns[id]
	// Fold sizes in wire order alongside usage. Only the correlated item's
	// normal replay publishes a notice, in order with the surrounding text.
	boundary := event.Item.Type == "contextCompaction" && event.Item.ID != "" &&
		(method == protocol.MethodItemStarted || method == protocol.MethodItemCompleted)
	if boundary || method == protocol.MethodThreadCompacted || method == protocol.MethodTurnStarted ||
		method == protocol.MethodTurnCompleted || method == protocol.MethodThreadTokenUsageUpdated || method == protocol.MethodModelRerouted {
		if method == protocol.MethodThreadTokenUsageUpdated {
			// A foreign cumulative sample breaks every other candidate's boundary.
			// Completed evidence is immutable, just as it is after correlation.
			for otherID, other := range t.earlyTurns {
				if otherID != id && other.terminal == nil {
					other.usage.breakUsageContinuity()
				}
			}
		}
		if candidate == nil {
			if t.earlyTurns == nil {
				t.earlyTurns = make(map[string]*earlyTurn)
			}
			if len(t.earlyTurns) < maxPendingUpdates {
				candidate = &earlyTurn{usage: t.turnUsage}
				if t.earlyUsageID != "" && t.earlyUsageID != id || t.earlyUsageClosed {
					candidate.usage.breakUsageContinuity()
				}
				t.earlyTurns[id] = candidate
			}
		}
		if method == protocol.MethodThreadTokenUsageUpdated {
			t.earlyUsageID = id
			t.earlyUsageClosed = candidate == nil || candidate.terminal != nil
		}
		if candidate == nil {
			if t.outcome.DeliveryError == nil {
				t.outcome.DeliveryError = errObservationBudget
			}
			return
		}
		if candidate.terminal != nil {
			return
		}
		switch method {
		case protocol.MethodItemStarted, protocol.MethodItemCompleted, protocol.MethodThreadCompacted:
			notice = candidate.usage.observeCompaction(event.Item, method != protocol.MethodItemStarted)
			if notice == nil {
				return
			}
		case protocol.MethodThreadTokenUsageUpdated:
			var update tokenUsageEvent
			if json.Unmarshal(raw, &update) == nil {
				candidate.usage.capture(update.Usage)
			}
			return
		case protocol.MethodModelRerouted:
			var reroute protocol.ModelReroutedNotification
			if json.Unmarshal(raw, &reroute) == nil && reroute.ToModel != "" {
				if len(reroute.ToModel) > maxNativeIDBytes {
					candidate.modelUnavailable = true
					reroute.ToModel = ""
				}
				candidate.usage.reroute(reroute.ToModel)
			}
			return
		case protocol.MethodTurnCompleted:
			switch event.Turn.Status {
			case protocol.FluffyCompleted, protocol.FluffyInterrupted, protocol.Failed:
				terminal := protocol.TurnElement{ID: event.Turn.ID, Status: event.Turn.Status}
				if event.Turn.Error != nil {
					terminal.Error = &protocol.Error{Message: agentclient.NativeFailureMessage(safeDiagnostic(event.Turn.Error.Message))}
				}
				candidate.terminal = &terminal
			}
		}
	} else if candidate != nil && candidate.terminal != nil {
		return
	}
	// Items and deltas have a separate bounded delivery backlog. A full
	// backlog cannot erase folded usage, reroutes or a received native status.
	if t.earlyBytes+len(raw) > maxEarlyBytes || len(t.early) >= maxPendingUpdates {
		if t.outcome.DeliveryError == nil {
			t.outcome.DeliveryError = errObservationBudget
		}
		return
	}
	t.earlyBytes += len(raw)
	if notice != nil {
		raw = nil
	}
	t.early = append(t.early, earlyFrame{method: method, turnID: id, params: raw, compaction: notice})
}

func agentMessage(id, text, phase string, complete bool, replacement *string) acp.SessionUpdate {
	update := acp.UpdateAgentMessageText(text)
	update.AgentMessageChunk.MessageId = pointer(id)
	update.AgentMessageChunk.Meta = messageMeta(id, phase, complete, replacement)
	return update
}

func (c *Client) emitToolOutputLocked(t *turn, method string, event turnEvent) {
	state := t.tools[event.ItemID]
	if state.complete || event.Delta == "" ||
		method == protocol.MethodCommandExecutionOutputDelta && state.itemType != "commandExecution" ||
		method == "item/fileChange/outputDelta" && state.itemType != "fileChange" {
		return
	}
	key := "terminal_output_delta"
	if c.fullTerminalOutput {
		key = "terminal_output"
		previous := state.output
		if len(previous)+len(event.Delta) > maxEarlyBytes {
			return
		}
		event.Delta = previous + event.Delta
		state.output = event.Delta
		t.tools[event.ItemID] = state
	}
	update := acp.UpdateToolCall(acp.ToolCallId(event.ItemID))
	if c.options.SeparateTerminalOutput && !c.fullTerminalOutput {
		// The host persists an independent stream. Keep only the digest needed
		// to recognize a byte-identical final command body.
		if state.itemType == "commandExecution" {
			if state.streamed == nil {
				state.streamed = &messagePrefix{digest: sha256.New()}
				t.tools[event.ItemID] = state
			}
			state.streamed.appendDelta(event.Delta)
		}
	} else {
		update.ToolCallUpdate.Content = []acp.ToolCallContent{acp.ToolContent(acp.TextBlock(event.Delta))}
	}
	update.ToolCallUpdate.Meta = map[string]any{key: map[string]any{"terminal_id": event.ItemID, "data": event.Delta}}
	c.queueLocked(t, update, nil)
}

func (c *Client) captureMCPStartupLocked(raw json.RawMessage) {
	var status protocol.MCPServerStatusUpdatedNotification
	if json.Unmarshal(raw, &status) != nil || status.ThreadID == nil || status.Name == "" || c.host.Observe == nil ||
		status.Status != protocol.PurpleFailed && status.Status != protocol.Cancelled {
		return
	}
	s := c.sessions[acp.SessionId(*status.ThreadID)]
	if s == nil || s.closing || c.closing || c.interactionCount >= maxNativeInteractions {
		return
	}
	reported, expected := s.mcpServers[status.Name]
	if !expected || reported {
		return
	}
	s.mcpServers[status.Name] = true
	detail := safeDiagnostic(value(status.Error))
	if detail == "" {
		detail = "Codex could not start the MCP server"
	}
	update := acp.StartToolCall(acp.ToolCallId("mcp_startup."+url.QueryEscape(status.Name)), "mcp__"+status.Name+"__startup",
		acp.WithStartKind(acp.ToolKindOther), acp.WithStartStatus(acp.ToolCallStatusFailed),
		acp.WithStartContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(detail))}))
	c.interactionCount++
	c.interactions.Add(1)
	go func() {
		defer c.interactions.Done()
		defer func() { c.mu.Lock(); c.interactionCount--; c.mu.Unlock() }()
		ctx, cancel := context.WithTimeout(c.life, controlTimeout)
		defer cancel()
		_ = c.host.Observe(ctx, agentclient.Scope{SessionID: s.id}, acp.SessionNotification{SessionId: s.id, Update: update})
	}()
}

func recordSteeredItem(t *turn, item protocol.ThreadItem) {
	if id := value(item.ClientID); id != "" {
		if _, attempted := t.steerInputs[id]; attempted {
			consumeInput(t, id)
		}
	}
}
