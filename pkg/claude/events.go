package claude

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	agentclient "github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/claude/protocol"
)

func (s *session) receive(frame protocol.Message) {
	var cwdErr error
	if init, ok := frame.(*protocol.SystemInitMessage); ok && s.launch.workspace != nil {
		// Native paths are resolved outside the admission lock.
		cwdErr = s.launch.workspace.verifyNativeDirectory(init.CWD)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return
	}
	switch m := frame.(type) {
	case *protocol.SystemInitMessage:
		if m.SessionID != "" && m.SessionID != string(s.id) {
			s.faultAndStopLocked(errors.New("Claude reported a different session ID"))
			return
		}
		if cwdErr != nil {
			s.faultAndStopLocked(cwdErr)
			return
		}
		s.init = *m
		if s.open && s.settings.observeInit(*m) {
			s.announceSettingsLocked()
		}
	case *protocol.SystemMessage:
		if s.matches(m.SessionID) {
			s.systemLocked(m)
		}
	case *protocol.ConversationResetMessage:
		if m.SessionID == string(s.id) && isUUID(m.UUID) && isUUID(m.NewConversationID) {
			if !s.counters.reset(m.UUID, m.NewConversationID) {
				s.faultAndStopLocked(errors.New("Claude native conversation reset capacity exhausted"))
			}
		}
	case *protocol.ResultMessage:
		if s.matches(m.SessionID) {
			s.resultLocked(m)
		}
	case *protocol.AssistantMessage:
		if s.matches(m.SessionID) {
			s.assistantLocked(m)
		}
	case *protocol.StreamEventMessage:
		if s.matches(m.SessionID) {
			s.streamLocked(m)
		}
	case *protocol.UserMessage:
		if s.matches(m.SessionID) {
			s.observeLegacyEchoLocked(m)
			s.toolResultsLocked(m)
		}
	case *protocol.ToolProgressMessage:
		if s.matches(m.SessionID) {
			s.toolProgressLocked(m)
		}
	case *protocol.TaskMessage:
		if s.matches(m.SessionID) {
			s.taskUpdateLocked(m)
		}
	case *protocol.RateLimitMessage:
		if s.matches(m.SessionID) {
			s.rateLimitLocked(m)
		}
	case *protocol.ControlRequestMessage:
		s.interactionLocked(m)
	case *protocol.ControlCancelRequestMessage:
		if cancel := s.interactions[m.RequestID]; cancel != nil {
			cancel()
		}
	}
}

func (s *session) matches(id string) bool { return id == "" || id == string(s.id) }

func (s *session) systemLocked(m *protocol.SystemMessage) {
	switch m.Subtype {
	case "session_state_changed":
		if m.State == "running" || m.State == "requires_action" {
			// A state snapshot proves the native boundary, but it carries
			// no input ID and cannot prove which pending input it consumed.
			s.observeLivenessLocked()
		} else if m.State == "idle" && s.current == nil {
			s.nativeQueued = 0
			s.signalLocked()
		}
	case "background_tasks_changed":
		if m.BackgroundTasks != nil {
			s.observeBackgroundLocked(*m.BackgroundTasks)
			s.sessionUpdateLocked(metaEvent(), acpmeta.WithNativeBackground(nil, acpmeta.NativeBackground{ActiveCount: acp.Ptr(int64(s.background))}))
			s.signalLocked()
		}
	case "commands_changed":
		if m.SlashCommands != nil || m.Skills != nil {
			s.init.SlashCommands = m.SlashCommands
			s.init.Skills = m.Skills
		}
		if m.Commands != nil {
			s.initialization.Commands = slices.Clone(m.Commands)
			s.announceCommandsLocked()
		}
	case "compact_boundary", "status":
		s.observeCompactionLocked(m)
	case "thinking_tokens":
		s.observeMainLocked(m.TurnIdentity)
	case "api_retry":
		if inv := s.current; inv != nil {
			s.sendTurnLocked(inv, metaEvent(), map[string]any{"claude.retry": map[string]any{
				"attempt": m.RetryAttempt, "max_attempts": m.MaxRetries, "delay_ms": m.RetryDelayMS, "http_status": m.RetryHTTPStatus,
			}})
		}
	case "model_refusal_fallback":
		if s.current != nil && m.FallbackScope != "local" {
			s.current.output.evict(m.RetractedMessages)
		}
	}
}

func (s *session) announceCommandsLocked() {
	commands := make([]acp.AvailableCommand, 0, len(s.initialization.Commands))
	terminal := s.init.TerminalSlashCommands
	for _, cmd := range s.initialization.Commands {
		name := strings.TrimPrefix(cmd.Name, "/")
		if terminalOnly(name, terminal) {
			continue
		}
		command := acp.AvailableCommand{Name: name, Description: cmd.Description}
		switch hint := cmd.ArgumentHint.(type) {
		case string:
			if hint != "" {
				command.Input = &acp.AvailableCommandInput{Unstructured: &acp.UnstructuredCommandInput{Hint: hint}}
			}
		case []any:
			var parts []string
			for _, value := range hint {
				if text, ok := value.(string); ok {
					parts = append(parts, text)
				}
			}
			if len(parts) > 0 {
				command.Input = &acp.AvailableCommandInput{Unstructured: &acp.UnstructuredCommandInput{Hint: strings.Join(parts, " ")}}
			}
		}
		commands = append(commands, command)
	}
	s.sessionUpdateLocked(acp.SessionUpdate{AvailableCommandsUpdate: &acp.SessionAvailableCommandsUpdate{
		SessionUpdate: "available_commands_update", AvailableCommands: commands,
	}}, nil)
}

func (s *session) rateLimitLocked(m *protocol.RateLimitMessage) {
	info := m.Info
	if s.current != nil && info.Status == "rejected" {
		s.current.rejectedLimit = &info
	}
	meta := map[string]any{"claude.rate_limit": info}
	if s.current != nil {
		s.sendTurnLocked(s.current, metaEvent(), meta)
	} else {
		s.sessionUpdateLocked(metaEvent(), meta)
	}
}

func (s *session) resultLocked(m *protocol.ResultMessage) {
	if startup := decodeOptional[struct {
		Reason string `json:"startup_failure_reason"`
	}](m.RawJSON()); startup != nil && startup.Reason != "" {
		var err error = errors.New("Claude native startup failed")
		if startup.Reason == "gateway_signin_required" {
			err = nativeFailure{kind: "authentication", message: resultFailureMessage(m)}
		}
		s.faultAndStopLocked(err)
		return
	}
	if m.ResultIndex != nil && (*m.ResultIndex < 0 || s.lastResultSeen && *m.ResultIndex <= s.lastResultIndex) {
		return
	}
	if m.ResultIndex == nil && m.UUID == "" {
		return
	}
	if m.UUID != "" && len(m.UUID) <= 512 {
		if _, seen := s.terminalIDs[m.UUID]; seen {
			return
		}
	}
	usage := reportedUsage(m.Usage)
	// An unnumbered, unconsumed, singular failure key may be an input
	// delivery error produced by the relay. It cannot retire the native turn.
	if nativeFailed(m) && m.ResultIndex == nil && m.ResumeReason == "" && m.UserMessageUUID != "" && len(m.UserMessageUUIDs) == 0 && !positiveUsage(usage) {
		confirmed := s.current != nil && slices.Contains(s.current.outcome.Turn.ConsumedInputIDs, m.UserMessageUUID)
		if !confirmed {
			if in := s.sent[m.UserMessageUUID]; in != nil {
				s.withdrawnInputs[m.UserMessageUUID] = struct{}{}
				in.admission = agentclient.AdmissionNotAccepted
				s.finishInputLocked(in, nativeFailure{kind: "native_execution_failed", message: resultFailureMessage(m)})
			}
			return
		}
	}
	gap := m.ResultIndex != nil && (s.lastResultSeen && *m.ResultIndex-s.lastResultIndex > 1 || !s.lastResultSeen && *m.ResultIndex > 0)
	if m.ResultIndex != nil {
		s.lastResultIndex = *m.ResultIndex
		s.lastResultSeen = true
	}
	if m.UUID != "" && len(m.UUID) <= 512 {
		if len(s.terminalIDs) >= maxRememberedIDs {
			s.faultAndStopLocked(errCapacity)
			return
		}
		s.terminalIDs[m.UUID] = struct{}{}
	}
	inv, lost := s.associateResultLocked(m.TurnIdentity, gap)
	if inv == nil {
		if lost != nil {
			s.publishAfterDeliveryLocked(lost)
		}
		return
	}
	if m.UUID != "" && len(m.UUID) <= 512 {
		inv.outcome.Turn.TerminalEventID = acp.Ptr(m.UUID)
	}
	if m.QueuedTurnCount != nil && *m.QueuedTurnCount >= 0 {
		s.nativeQueued = *m.QueuedTurnCount
	}
	if s.settings.observeFast(m.FastModeState, m.FastModeDisabledReason) {
		s.announceSettingsLocked()
	}
	s.applyContextLocked(inv, m)
	if window := resultWindow(m.ModelUsage, s.init.Model, inv.model); window > 0 && inv.outcome.ContextUsage.WindowTokens == nil {
		inv.outcome.ContextUsage.WindowTokens = acp.Ptr(window)
	}
	inv.outcome.Turn.Usage = s.counters.final(inv, m, usage)
	reason, failure := resultReason(m, inv)
	inv.outcome.StopReason = reason
	inv.outcome.NativeFailure = failure
	switch {
	case reason != nil && *reason == acp.StopReasonCancelled:
		inv.outcome.Turn.Status = acpmeta.NativeTurnCancelled
	case failure != nil || nativeFailed(m) || m.TerminalReason == "max_turns":
		inv.outcome.Turn.Status = acpmeta.NativeTurnFailed
	default:
		inv.outcome.Turn.Status = acpmeta.NativeTurnCompleted
	}
	if inv.compact && failure == nil && inv.outcome.Turn.Status == acpmeta.NativeTurnCompleted && (inv.manualCompact == nil || inv.opening.initiator != inv.manualCompact || inv.manualCompact.inv != inv) {
		inv.outcome.OperationError = errors.New("Claude did not confirm manual compaction")
	}
	if failure == nil && m.Subtype == "success" && m.LocalCommand == "" && inv.outcome.Turn.Status != acpmeta.NativeTurnCancelled {
		if text := firstString(m.Result, inv.output.answerText()); text != "" {
			id := inv.output.messageID(inv, false)
			inv.outcome.ObservedOutput = true
			inv.outcome.FinalMessage = &agentclient.FinalMessage{ID: id, Text: text}
			if !inv.output.rendered {
				s.textLocked(inv, id, text, false, true)
			}
		} else if inv.output.limited {
			inv.outcome.Unavailable = append(inv.outcome.Unavailable, acpmeta.ReceiptResultTextUnavailable)
		}
	}
	if lost == nil {
		s.sealLocked(inv)
	} else {
		s.freezeNativeLocked(inv)
		s.publishAfterDeliveryLocked(lost, inv)
	}
	if s.client.usesLegacyReplay() && len(s.sent) != 0 {
		// Retain the native result and its usage. This stream did not confirm
		// the host edge, and a later replay cannot be assigned safely.
		s.faultAndStopLocked(errors.New("Claude did not acknowledge the legacy host input"))
		return
	}
	if usage := inv.outcome.ContextUsage; usage.Estimated || usage.UsedTokens == nil || usage.WindowTokens == nil {
		s.refreshContextLocked(inv)
	}
}

func nativeFailed(m *protocol.ResultMessage) bool {
	return m.IsError || m.Subtype != "success"
}

func resultReason(m *protocol.ResultMessage, inv *invocation) (*acp.StopReason, error) {
	switch m.TerminalReason {
	case "aborted_streaming", "aborted_tools":
		return acp.Ptr(acp.StopReasonCancelled), nil
	case "max_turns":
		return acp.Ptr(acp.StopReasonMaxTurnRequests), nil
	}
	if m.Subtype == "error_max_turns" {
		return acp.Ptr(acp.StopReasonMaxTurnRequests), nil
	}
	if nativeFailed(m) {
		kind := "native_execution_failed"
		if inv.rejectedLimit != nil && inv.rejectedLimit.ErrorCode == "credits_required" {
			kind = "billing_error"
		} else if inv.rejectedLimit != nil || m.TerminalReason == "blocking_limit" || m.APIErrorStatus != nil && *m.APIErrorStatus == 429 {
			kind = "rate_limit"
		} else if m.APIErrorStatus != nil && (*m.APIErrorStatus == 401 || *m.APIErrorStatus == 403) {
			kind = "authentication"
		} else if contextRefusal(m, inv.compactionExhausted) {
			kind = "context_window_exceeded"
		}
		return nil, nativeFailure{kind: kind, message: resultFailureMessage(m)}
	}
	if m.StopReason != nil {
		switch *m.StopReason {
		case "max_tokens":
			return acp.Ptr(acp.StopReasonMaxTokens), nil
		case "refusal":
			return acp.Ptr(acp.StopReasonRefusal), nil
		}
	}
	return acp.Ptr(acp.StopReasonEndTurn), nil
}

var gatewayInputLimit = regexp.MustCompile(`(?im)\binput token limit is [0-9]+(?:\.?[ \t]*\r?$|\.\s)|\binput exceeds the context limit \([0-9]+ tokens\)`)
var promptTooLong = regexp.MustCompile(`(?i)^(?:(?:the )?prompt is too long(?:$|[:.!])|request (?:size )?exceeds (?:the )?model(?:'s)? context window\b|context (?:length|window) (?:has been )?exceeded\b)`)

// Only a failed root result can confirm a refusal. A failed compaction alone
// is insufficient. A gateway may instead wrap the provider's input limit in
// a 500 without running compaction. Match before shortening diagnostics so
// that a trailing rate unit (e.g. "per minute") cannot be lost.
func contextRefusal(m *protocol.ResultMessage, exhausted bool) bool {
	message, _, _ := strings.Cut(m.Result, " · ")
	message = strings.TrimSpace(message)
	if (m.APIErrorStatus == nil || *m.APIErrorStatus == 500) && gatewayInputLimit.MatchString(message) {
		return true
	}
	if !exhausted || m.APIErrorStatus != nil && *m.APIErrorStatus != 400 && *m.APIErrorStatus != 413 {
		return false
	}
	if m.TerminalReason == "prompt_too_long" {
		return true
	}
	switch m.APIErrorType {
	case "context_length_exceeded", "context_window_exceeded", "prompt_too_long":
		return true
	case "", "invalid_request_error", "bad_request", "other":
		return promptTooLong.MatchString(message)
	}
	return false
}

func (s *session) assistantLocked(m *protocol.AssistantMessage) {
	if m.ParentToolUseID != nil || m.AgentID != "" {
		if owner := s.sidechainOwnerLocked(m.AgentID, m.ParentToolUseID); owner.scope.NativeInvocationID != "" {
			for _, block := range m.Message.Content {
				if toolUseBlock(block.Type) {
					s.startToolLocked(owner, block)
				} else {
					s.assistantResultLocked(owner, block)
				}
			}
		}
		return
	}
	inv := s.observeMainLocked(m.TurnIdentity)
	if inv == nil {
		return
	}
	if inv.model != "" && m.Message.Model != "" && inv.model != m.Message.Model {
		inv.outcome.ContextUsage = agentclient.ContextUsage{}
	}
	if m.Message.Model != "" {
		inv.model = m.Message.Model
	}
	if m.Message.Usage != nil {
		inv.recordUsage(m.Message.ID, m.Message.Model, reportedUsage(*m.Message.Usage))
	}
	previous := inv.outcome.ContextUsage
	s.applyContextLocked(inv, m)
	if next := inv.outcome.ContextUsage; next.UsedTokens != nil && next.WindowTokens != nil &&
		(previous.Estimated != next.Estimated || previous.UsedTokens == nil || previous.WindowTokens == nil || *previous.UsedTokens != *next.UsedTokens || *previous.WindowTokens != *next.WindowTokens) {
		s.sendTurnLocked(inv, usageUpdate(next), nil)
	}
	o := &inv.output
	frame, accepted := o.acceptFrame(m)
	if !accepted {
		return
	}
	o.beginRequest(m.Message.ID)
	o.evict(m.Supersedes)
	if m.Error != "" && m.Error != "max_output_tokens" {
		return
	}
	for _, block := range m.Message.Content {
		switch {
		case block.Type == "text":
			s.completeAssistantBlockLocked(inv, frame, block.Text, false, m.Aborted)
		case block.Type == "thinking":
			s.completeAssistantBlockLocked(inv, frame, block.Thinking, true, m.Aborted)
		case toolUseBlock(block.Type):
			s.assistantToolLocked(inv, block)
		default:
			s.assistantResultLocked(toolOwner{scope: inv.scope}, block)
		}
	}
}

func (s *session) streamLocked(m *protocol.StreamEventMessage) {
	if m.ParentToolUseID != nil || m.AgentID != "" {
		block := m.Event.ContentBlock
		if m.Event.Type == "content_block_start" && block != nil && toolUseBlock(block.Type) {
			s.startToolLocked(s.sidechainOwnerLocked(m.AgentID, m.ParentToolUseID), *block)
		}
		return
	}
	e := m.Event
	switch e.Type {
	case "message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop":
	default:
		return
	}
	inv := s.observeMainLocked(m.TurnIdentity)
	if inv == nil {
		return
	}
	switch e.Type {
	case "message_start":
		if e.Message == nil {
			return
		}
		if inv.model != "" && e.Message.Model != "" && inv.model != e.Message.Model {
			inv.outcome.ContextUsage = agentclient.ContextUsage{}
		}
		if e.Message.Model != "" {
			inv.model = e.Message.Model
		}
		inv.output.beginRequest(e.Message.ID)
		if e.Message.Usage != nil {
			inv.recordUsage(e.Message.ID, e.Message.Model, reportedUsage(*e.Message.Usage))
		}
	case "message_delta":
		if e.Usage == nil {
			return
		}
		inv.recordUsage(inv.output.request, inv.model, acpmeta.TurnUsage{
			InputTokens: e.Usage.InputTokens, CacheReadTokens: e.Usage.CacheReadInputTokens,
			CacheWriteTokens: e.Usage.CacheCreationInputTokens, OutputTokens: nonnegative(e.Usage.OutputTokens),
		})
	case "content_block_start":
		if e.ContentBlock == nil {
			return
		}
		block := *e.ContentBlock
		switch {
		case toolUseBlock(block.Type):
			s.assistantToolLocked(inv, block)
		case block.Type == "text":
			s.assistantDeltaLocked(inv, e.Index, block.Text, false)
		case block.Type == "thinking":
			s.assistantDeltaLocked(inv, e.Index, block.Thinking, true)
		}
	case "content_block_delta":
		if e.Delta == nil {
			return
		}
		switch e.Delta.Type {
		case "text_delta":
			s.assistantDeltaLocked(inv, e.Index, e.Delta.Text, false)
		case "thinking_delta":
			s.assistantDeltaLocked(inv, e.Index, e.Delta.Thinking, true)
		}
	}
}

func (s *session) textLocked(inv *invocation, id, text string, thinking, complete bool) {
	if text == "" {
		return
	}
	inv.outcome.ObservedOutput = true
	kind := acpmeta.MessagePhaseUnknown
	if thinking {
		kind = acpmeta.MessagePhaseCommentary
	}
	info := acpmeta.MessageInfo{Phase: kind, Complete: complete, Source: acpmeta.MessageSourceNativeMessage}
	var update acp.SessionUpdate
	if thinking {
		update = acp.UpdateAgentThoughtText(text)
		update.AgentThoughtChunk.MessageId = &id
		update.AgentThoughtChunk.Meta = acpmeta.WithMessageInfo(nil, info)
	} else {
		update = acp.UpdateAgentMessageText(text)
		update.AgentMessageChunk.MessageId = &id
		update.AgentMessageChunk.Meta = acpmeta.WithMessageInfo(nil, info)
	}
	s.sendTurnLocked(inv, update, nil)
}

func (s *session) applyContextLocked(inv *invocation, m protocol.Message) {
	// Estimate from the latest root request, not the sum of all requests.
	// Output and reasoning are not inputs to this context reading.
	var raw json.RawMessage
	switch a := m.(type) {
	case *protocol.ResultMessage:
		raw = a.ContextUsage
	case *protocol.AssistantMessage:
		raw = a.ContextUsage
		if a.ParentToolUseID != nil || a.AgentID != "" {
			return
		}
		if u := a.Message.Usage; u != nil {
			n, r, w := u.InputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens
			if n >= 0 && r >= 0 && w >= 0 && r <= math.MaxInt64-n && w <= math.MaxInt64-n-r && n+r+w > 0 {
				inv.outcome.ContextUsage.UsedTokens = acp.Ptr(n + r + w)
				inv.outcome.ContextUsage.Estimated = true
			}
		}
	}
	if len(raw) == 0 {
		return
	}
	value := decodeOptional[struct {
		// Used is the current occupancy, including a measured zero.
		Used *int64 `json:"total_tokens"`
		// Window is the full context size before reserved tokens.
		Window *int64 `json:"raw_max_tokens"`
		// Max is the usable limit on older versions.
		Max *int64 `json:"max_tokens"`
	}](raw)
	if value == nil {
		return
	}
	if value.Used != nil && *value.Used >= 0 {
		inv.outcome.ContextUsage.Estimated = false
		inv.outcome.ContextUsage.UsedTokens = value.Used
	}
	if value.Window == nil || *value.Window <= 0 {
		value.Window = value.Max
	}
	if value.Window != nil && *value.Window > 0 {
		inv.outcome.ContextUsage.WindowTokens = value.Window
	}
}

// resultWindow selects the main response model even when sidechains report
// larger windows. A compatible exact init key disambiguates [1m] variants.
func resultWindow(rows map[string]protocol.ModelUsage, init, response string) int64 {
	base := func(name string) string { return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), "[1m]") }
	if response == "" {
		response = init
	}
	if init != "" && base(init) == base(response) && rows[init].ContextWindow > 0 {
		return rows[init].ContextWindow
	}
	var matched, largest int64
	for name, row := range rows {
		if name == "" || strings.TrimSpace(name) != name {
			continue
		}
		largest = max(largest, row.ContextWindow)
		if response != "" && (base(name) == base(response) || base(row.CanonicalModel) == base(response)) {
			matched = max(matched, row.ContextWindow)
		}
	}
	if matched > 0 {
		return matched
	}
	if strings.HasSuffix(strings.ToLower(response), "[1m]") || base(init) == base(response) && strings.HasSuffix(strings.ToLower(init), "[1m]") {
		return 1000000
	}
	return largest
}

// refreshContextLocked follows Claude's cheap summary control. It publishes
// session context only while the completed native epoch still owns it.
func (s *session) refreshContextLocked(inv *invocation) {
	if !s.open || s.client.host.Observe == nil || s.closing || s.nativeQueued > 0 || len(s.sent) > 0 || s.contextReading {
		return
	}
	epoch := s.epoch
	summary := make(chan agentclient.ContextUsage, 1)
	inv.summary = summary
	s.contextReading = true
	s.taskLocked(func() {
		defer func() { s.mu.Lock(); s.contextReading = false; s.mu.Unlock(); close(summary) }()
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
		defer cancel()
		request := struct {
			// Subtype selects the native context report.
			Subtype string `json:"subtype"`
			// Detail avoids the full category breakdown.
			Detail string `json:"detail"`
		}{Subtype: "get_context_usage", Detail: "summary"}
		check := func() error {
			if err := s.guardSessionLocked(); err != nil {
				return err
			}
			if s.epoch != epoch || s.current != nil || len(s.sent) > 0 {
				return errStale
			}
			return nil
		}
		// The caller owns the one-shot channel. Decode the reply here rather
		// than sending from a reader callback that may outlive cancellation.
		var value struct {
			// Used is the CLI's measured occupancy after the turn.
			Used *int64 `json:"totalTokens"`
			// Window is the unreserved window.
			Window *int64 `json:"rawMaxTokens"`
			// Max is the older usable limit.
			Max *int64 `json:"maxTokens"`
		}
		if err := s.wire.call(ctx, request, &value, func() error {
			s.mu.Lock()
			defer s.mu.Unlock()
			return check()
		}, nil); err != nil {
			return
		}
		if value.Used != nil && *value.Used < 0 {
			value.Used = nil
		}
		if value.Window == nil || *value.Window <= 0 {
			value.Window = value.Max
		}
		if value.Window != nil && *value.Window <= 0 {
			value.Window = nil
		}
		if value.Used == nil && value.Window == nil {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if check() != nil {
			return
		}
		snapshot := agentclient.ContextUsage{UsedTokens: value.Used, WindowTokens: value.Window}
		summary <- snapshot
		s.sessionUpdateLocked(usageUpdate(snapshot), map[string]any{"claude.context_usage": snapshot})
	})
}

func usageUpdate(ctx agentclient.ContextUsage) acp.SessionUpdate {
	if ctx.UsedTokens == nil || ctx.WindowTokens == nil {
		return metaEvent()
	}
	update := &acp.SessionUsageUpdate{SessionUpdate: "usage_update", Used: int(*ctx.UsedTokens), Size: int(*ctx.WindowTokens)}
	if ctx.Estimated {
		update.Meta = map[string]any{acpmeta.ContextEstimatedKey: true}
	}
	return acp.SessionUpdate{UsageUpdate: update}
}

func promptContent(prompt []acp.ContentBlock) (json.RawMessage, error) {
	// Claude consumes the trailing text block. Keep the user's leading
	// slash command and join any later ACP context without dropping images.
	blocks := make([]protocol.ContentBlock, 0, len(prompt))
	var texts []string
	for _, b := range prompt {
		switch {
		case b.Text != nil:
			if b.Text.Text != "" {
				texts = append(texts, b.Text.Text)
			}
		case b.Image != nil:
			switch b.Image.MimeType {
			case "image/jpeg", "image/png", "image/gif", "image/webp":
				if b.Image.Data == "" {
					return nil, errors.New("Claude image content is empty")
				}
				blocks = append(blocks, protocol.ContentBlock{Type: "image", Source: &protocol.ImageSource{Type: "base64", MediaType: b.Image.MimeType, Data: b.Image.Data}})
			default:
				return nil, errors.New("unsupported Claude image MIME type")
			}
		case b.ResourceLink != nil:
			texts = append(texts, b.ResourceLink.Name+" ("+b.ResourceLink.Uri+")")
		case b.Resource != nil && b.Resource.Resource.TextResourceContents != nil:
			resource := b.Resource.Resource.TextResourceContents
			texts = append(texts, resource.Uri+"\n"+resource.Text)
		default:
			return nil, errors.New("unsupported Claude prompt content")
		}
	}
	if len(texts) > 0 {
		blocks = append(blocks, protocol.ContentBlock{Type: "text", Text: strings.Join(texts, "\n")})
	}
	if len(blocks) == 0 {
		return nil, errors.New("Claude prompt is empty")
	}
	data, err := json.Marshal(blocks)
	if len(data) > maxNativeFrame-1024 {
		return nil, errors.New("Claude prompt exceeds native frame limit")
	}
	return data, err
}

// nativeFailure is immutable. Its ACP projection materializes a fresh public
// classification so callers cannot mutate a retained provider outcome.
type nativeFailure struct {
	// kind is the native result's defined failure category.
	kind string
	// message retains only the public reason reported in that result.
	message string
}

func (f nativeFailure) Error() string {
	if f.message != "" {
		return f.message
	}
	return "Claude " + f.kind
}

func (f nativeFailure) As(target any) bool {
	wire, ok := target.(**acp.RequestError)
	if !ok {
		return false
	}
	data := map[string]any{"errorKind": f.kind}
	if f.kind == "authentication" {
		*wire = acp.NewAuthRequired(data)
	} else {
		*wire = acp.NewInternalError(data)
	}
	if f.message != "" {
		(*wire).Message = f.message
	}
	return true
}

func resultFailureMessage(result *protocol.ResultMessage) string {
	if len(result.Errors) != 0 {
		return agentclient.NativeFailureMessage(strings.Join(result.Errors, "\n"))
	}
	return agentclient.NativeFailureMessage(result.Result)
}
