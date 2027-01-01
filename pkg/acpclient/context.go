package acpclient

import (
	"encoding/json"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

// ContextReports describes peers that attach live context to responses instead
// of reporting it exclusively in ACP usage_update events.
type ContextReports interface {
	// Window selects the limit from the current model directory.
	Window(json.RawMessage) int64
	// Used reads the live sample on a prompt result or notification envelope.
	Used(map[string]any) int64
	// Notification recognizes native response and model-change packets.
	Notification(method, kind string, params json.RawMessage) (ContextReport, bool)
}

type ContextReport struct {
	// SessionID is required for occupancy, optional for a model directory.
	SessionID acp.SessionId
	// Window is the selected model's native limit.
	Window int64
	// Responded excludes pre-response seed values from visible occupancy.
	Responded bool
	// Used is a live measurement, zero means no sample on these peers.
	Used int64
	// Billed is a fallback estimate for builds that never emit live samples.
	Billed int64
}

func (c *Client) receiveContextReport(frame acp.ReceiveNotification, kind string) bool {
	reader := c.opts.Protocol.Context
	if reader == nil || len(frame.Params) > maxOpeningBytes {
		return false
	}
	report, handled := reader.Notification(frame.Method, kind, frame.Params)
	if !handled {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return true
	}
	s := c.sessions[report.SessionID]
	if report.SessionID == "" && report.Window > 0 && len(c.sessions) == 1 && c.opening == nil {
		// A process-wide announcement is ambiguous on a multiplexed transport.
		for _, only := range c.sessions {
			s = only
		}
	}
	if s == nil {
		return true
	}
	if report.Window > 0 {
		s.contextWindow = &report.Window
	}
	t := c.turn
	if t != nil && t.writing && !t.terminal && t.session == s {
		if report.Window > 0 {
			t.contextUsage.WindowTokens = s.contextWindow
		}
		if report.SessionID == s.id {
			c.applyContextReportLocked(t, report, true)
		}
	}
	return true
}

func (c *Client) applyContextReportLocked(t *turn, report ContextReport, emit bool) {
	s := t.session
	s.responded = s.responded || report.Responded
	s.liveContext = s.liveContext || report.Used > 0
	if !s.responded || (t.compacting > 0 || t.manualCompact) && c.opts.Protocol.StaleCompactionUsage {
		return
	}
	used := report.Used
	if !s.liveContext {
		used = report.Billed
	}
	if used <= 0 {
		return
	}
	old := t.contextUsage
	if old.UsedTokens != nil && *old.UsedTokens == used && old.WindowTokens == s.contextWindow {
		return
	}
	t.recordContextUsed(&used)
	if !emit || t.manualCompact || s.contextWindow == nil {
		return
	}
	u := &acp.SessionUsageUpdate{SessionUpdate: "usage_update", Used: int(used), Size: int(*s.contextWindow), Meta: map[string]any{acpmeta.ContextEstimatedKey: true}}
	c.enqueueLocked(t.delivery, t.scope, acp.SessionNotification{SessionId: s.id, Update: acp.SessionUpdate{UsageUpdate: u}}, 128)
}

func (t *turn) recordContextUsed(used *int64) {
	s := t.session
	if previous := s.contextUsed; previous != nil && float64(*used) < float64(*previous)*compactionContextRatio {
		s.instructionEpoch++
		s.instructionPrompts = 0
	}
	s.contextUsed = used
	t.contextUsage.UsedTokens = used
	t.contextUsage.WindowTokens = s.contextWindow
	t.contextUsage.Estimated = true
}
