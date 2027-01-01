package acpmeta

import acp "github.com/JieWaZi/acp-go-sdk"

const compactionKey = "acp-go/context-compaction"

const (
	CompactionRunning   = "in_progress"
	CompactionFailed    = "failed"
	CompactionCancelled = "cancelled"
)

// ContextCompaction carries a native transition. Empty status means confirmed completion.
type ContextCompaction struct {
	// ID correlates progress and completion within one native invocation.
	ID string `json:"id,omitempty"`
	// Status distinguishes progress and unsuccessful endings from a completed boundary.
	Status string `json:"status,omitempty"`
	// TokensBefore is context occupancy before summarization.
	TokensBefore int64 `json:"tokensBefore,omitempty"`
	// EstimatedBefore marks a pre-compaction size inferred from an earlier context sample.
	EstimatedBefore bool `json:"estimatedBefore,omitempty"`
	// TokensAfter is context occupancy after summarization.
	TokensAfter int64 `json:"tokensAfter,omitempty"`
	// EstimatedAfter distinguishes an estimated post-compaction size from a measured count.
	EstimatedAfter bool `json:"estimatedAfter,omitempty"`
}

// Notification carries no summary or prompt text and does not synthesize a tool.
func (c ContextCompaction) Notification(id acp.SessionId) acp.SessionNotification {
	fields := map[string]any{}
	if c.ID != "" && len(c.ID) <= 512 {
		fields["id"] = c.ID
	}
	if c.Status != "" {
		fields["status"] = c.Status
	}
	if c.TokensBefore > 0 {
		fields["tokensBefore"] = c.TokensBefore
		if c.EstimatedBefore {
			fields["estimatedBefore"] = true
		}
	}
	if c.TokensAfter > 0 {
		fields["tokensAfter"] = c.TokensAfter
		if c.EstimatedAfter {
			fields["estimatedAfter"] = true
		}
	}
	return acp.SessionNotification{SessionId: id, Meta: map[string]any{compactionKey: fields}, Update: acp.SessionUpdate{SessionInfoUpdate: &acp.SessionSessionInfoUpdate{SessionUpdate: "session_info_update"}}}
}

// ReadContextCompaction decodes a scoped transition without summary content.
func ReadContextCompaction(note acp.SessionNotification) (ContextCompaction, bool) {
	fields, ok := note.Meta[compactionKey].(map[string]any)
	if !ok || note.Update.SessionInfoUpdate == nil {
		return ContextCompaction{}, false
	}
	id, _ := fields["id"].(string)
	if len(id) > 512 {
		return ContextCompaction{}, false
	}
	status, _ := fields["status"].(string)
	switch status {
	case "", CompactionRunning, CompactionFailed, CompactionCancelled:
	default:
		return ContextCompaction{}, false
	}
	before, _ := usageInteger(fields["tokensBefore"])
	after, _ := usageInteger(fields["tokensAfter"])
	estimatedBefore, _ := fields["estimatedBefore"].(bool)
	estimatedAfter, _ := fields["estimatedAfter"].(bool)
	return ContextCompaction{
		ID: id, Status: status,
		TokensBefore: before, EstimatedBefore: before > 0 && estimatedBefore,
		TokensAfter: after, EstimatedAfter: after > 0 && estimatedAfter,
	}, true
}
