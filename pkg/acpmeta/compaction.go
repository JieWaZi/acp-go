package acpmeta

import acp "github.com/JieWaZi/acp-go-sdk"

const compactionKey = "acp-go/context-compaction"

// ContextCompaction marks a confirmed boundary. Zero means the size was not reported.
type ContextCompaction struct {
	// TokensBefore is context occupancy before summarization.
	TokensBefore int64 `json:"tokensBefore,omitempty"`
	// TokensAfter is context occupancy after summarization.
	TokensAfter int64 `json:"tokensAfter,omitempty"`
}

// Notification carries no summary or prompt text and does not synthesize a tool.
func (c ContextCompaction) Notification(id acp.SessionId) acp.SessionNotification {
	fields := map[string]any{}
	if c.TokensBefore > 0 {
		fields["tokensBefore"] = c.TokensBefore
	}
	if c.TokensAfter > 0 {
		fields["tokensAfter"] = c.TokensAfter
	}
	return acp.SessionNotification{SessionId: id, Meta: map[string]any{compactionKey: fields}, Update: acp.SessionUpdate{SessionInfoUpdate: &acp.SessionSessionInfoUpdate{SessionUpdate: "session_info_update"}}}
}

// ReadContextCompaction decodes a confirmed boundary on an adapter observation.
func ReadContextCompaction(note acp.SessionNotification) (ContextCompaction, bool) {
	fields, ok := note.Meta[compactionKey].(map[string]any)
	if !ok || note.Update.SessionInfoUpdate == nil {
		return ContextCompaction{}, false
	}
	before, _ := usageInteger(fields["tokensBefore"])
	after, _ := usageInteger(fields["tokensAfter"])
	return ContextCompaction{TokensBefore: before, TokensAfter: after}, true
}
