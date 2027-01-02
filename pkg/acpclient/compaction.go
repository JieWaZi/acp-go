package acpclient

import (
	"time"

	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

// A single explicit control may produce progress and a terminal report.
// Multiple native IDs cannot be attributed to one manual command.
func (t *turn) manualCompaction() *acpmeta.ContextCompaction {
	if t.manualCompact && len(t.compactions) == 1 {
		for _, b := range t.compactions {
			return &b
		}
	}
	return nil
}

// recordCompactionLocked folds standard and dialect reports into one boundary per
// native ID. A completed, failed or cancelled attempt cannot be reopened.
func (c *Client) recordCompactionLocked(s *session, b acpmeta.ContextCompaction, size int) {
	if s == nil || c.closed || b.ID == "" || len(b.ID) > 512 {
		return
	}
	t := c.turn
	if t == nil || t.session != s || !t.writing || t.delivery.sealed {
		if b.Status == "" {
			s.applyCompaction(b)
		}
		return
	}
	old, seen := t.compactions[b.ID]
	if t.terminal && (t.reportReady == nil || !seen || old.Status != acpmeta.CompactionRunning || t.cancelled) {
		return
	}
	if seen && (old.Status != acpmeta.CompactionRunning || old.Status == b.Status) || !seen && len(t.compactions) >= 128 {
		return
	}
	if t.compactions == nil {
		t.compactions = make(map[string]acpmeta.ContextCompaction)
	}
	if seen {
		t.compacting--
		if b.TokensBefore == 0 {
			// A usage report received during summarization cannot retroactively
			// establish the starting occupancy. Keep even an unknown start.
			b.TokensBefore, b.EstimatedBefore = old.TokensBefore, old.EstimatedBefore
		}
	} else if b.TokensBefore == 0 && s.contextUsed != nil && *s.contextUsed > 0 {
		b.TokensBefore, b.EstimatedBefore = *s.contextUsed, true
	}
	switch b.Status {
	case acpmeta.CompactionRunning:
		t.compacting++
	case "":
		s.applyCompaction(b)
		t.contextUsage.UsedTokens = s.contextUsed
		t.contextUsage.Estimated = b.EstimatedAfter
		if b.TokensAfter > 0 && t.contextUsage.WindowTokens == nil {
			t.contextUsage.WindowTokens = s.contextWindow
		}
	}
	t.compactions[b.ID] = b
	if !t.manualCompact && (seen || b.Status == "" || b.Status == acpmeta.CompactionRunning) {
		c.enqueueLocked(t.delivery, t.scope, b.Notification(s.id), size)
	}
	if t.terminal && t.compacting == 0 {
		t.reportReceived()
	}
}

func (s *session) applyCompaction(b acpmeta.ContextCompaction) {
	s.instructionEpoch++
	s.instructionPrompts = 0
	s.contextUsed = nil
	if b.TokensAfter > 0 {
		s.contextUsed = &b.TokensAfter
	}
}

// A verified peer can finish session/prompt before sending its context sample
// or the result of an already started background compaction. Keep the original
// owner until that report, cancellation or a bounded timeout. Ordinary text,
// tool calls, permissions and accounting still stop at the prompt response.
func (c *Client) waitPromptReport(t *turn) {
	c.mu.Lock()
	ready, compacting := t.reportReady, t.compacting > 0
	c.mu.Unlock()
	if ready == nil {
		return
	}
	timeout := 50 * time.Millisecond
	if compacting {
		timeout = 2 * time.Minute
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ready:
	case <-timer.C:
	case <-t.preparation.Done():
	case <-c.ctx.Done():
	case <-t.conn.Done():
	}
	c.mu.Lock()
	t.reportReady = nil
	c.mu.Unlock()
}

func (t *turn) reportReceived() {
	if t.reportReady == nil {
		return
	}
	if t.outcome != nil {
		t.outcome.ContextUsage = t.contextUsage
		if u := t.outcome.Turn.Usage; u != nil {
			u.ContextKnown = t.contextUsage.UsedTokens != nil && t.contextUsage.WindowTokens != nil
		}
	}
	close(t.reportReady)
	t.reportReady = nil
}

func (c *Client) finishCompactionsLocked(t *turn) {
	if t.compacting == 0 {
		return
	}
	for id, b := range t.compactions {
		if b.Status != acpmeta.CompactionRunning {
			continue
		}
		b.Status = acpmeta.CompactionFailed
		if t.cancelled || t.preparation.Err() != nil || t.outcome != nil && t.outcome.Turn.Status == acpmeta.NativeTurnCancelled {
			b.Status = acpmeta.CompactionCancelled
		}
		t.compactions[id] = b
		if !t.manualCompact {
			c.enqueueLocked(t.delivery, t.scope, b.Notification(t.session.id), 0)
		}
	}
	t.compacting = 0
}
