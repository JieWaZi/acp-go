package acpmeta

import (
	"encoding/json"
	"strings"
)

const subagentKey = "acp-go/subagent"

// Subagent is a partial observation scoped to its originating root invocation.
// Missing fields leave earlier evidence unchanged. Never forward child prompts or reasoning.
type Subagent struct {
	// ID identifies a child within its root, or a delegation when only the tool is known.
	ID string `json:"id"`
	// ParentID identifies the direct parent child. Empty denotes the root.
	ParentID string `json:"parentId,omitempty"`
	// RunID distinguishes confirmed repeat invocations of the same child.
	RunID string `json:"runId,omitempty"`
	// ToolCallID links the dispatch tool, independently of child execution status.
	ToolCallID string `json:"toolCallId,omitempty"`
	// Name is the native display name or short task label.
	Name string `json:"name,omitempty"`
	// Role is the provider's reported agent type.
	Role string `json:"role,omitempty"`
	// Model is the reported child model, never inferred from the parent.
	Model string `json:"model,omitempty"`
	// Status describes the observed child state or a delegation-only outcome.
	Status string `json:"status,omitempty"`
	// Activity describes the latest operation without its raw arguments.
	Activity string `json:"activity,omitempty"`
	// Result is a bounded excerpt of a reported final response.
	Result string `json:"result,omitempty"`
	// ClearName distinguishes an explicit null label from a missing update.
	ClearName bool `json:"clearName,omitempty"`
	// ClearRole distinguishes an explicit null role from a missing update.
	ClearRole bool `json:"clearRole,omitempty"`
	// ChildTool marks an accompanying tool that ran inside this child.
	ChildTool bool `json:"childTool,omitempty"`
	// DelegationOnly means there is no independent evidence of child execution.
	DelegationOnly bool `json:"delegationOnly,omitempty"`
}

// WithSubagent preserves other evidence on the notification without mutating it.
func WithSubagent(meta map[string]any, s Subagent) map[string]any {
	for _, field := range []*string{&s.Name, &s.Role, &s.Model, &s.Activity, &s.Result} {
		n := 0
		for offset := range *field {
			if n == 512 {
				*field = strings.Clone((*field)[:offset])
				break
			}
			n++
		}
	}
	m := copyMetadata(meta)
	m[subagentKey] = s
	return m
}

// ReadSubagent accepts native observations and JSON round trips. Successful dispatch
// alone does not prove completion of the associated task.
func ReadSubagent(meta map[string]any) (Subagent, bool) {
	s, ok := meta[subagentKey].(Subagent)
	if !ok {
		value, present := meta[subagentKey].(map[string]any)
		if !present {
			return Subagent{}, false
		}
		b, err := json.Marshal(value)
		if err != nil || json.Unmarshal(b, &s) != nil {
			return Subagent{}, false
		}
	}
	if strings.TrimSpace(s.ID) == "" || s.ID == s.ParentID || (s.DelegationOnly && s.Status == "completed") {
		return Subagent{}, false
	}
	switch s.Status {
	case "", "starting", "running", "waiting", "idle", "completed", "failed", "cancelled", "unknown", "delegated":
		return s, true
	default:
		return Subagent{}, false
	}
}
