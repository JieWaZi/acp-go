package acpmeta

import (
	"encoding/json"
	"strings"
	"unicode"
)

const subagentKey = "acp-go/subagent"

// SubagentOperation carries one child-local tool update, never its input,
// output, or permission. The same ID can occur in other children or runs.
type SubagentOperation struct {
	// ID matches progress and completion within the child.
	ID string `json:"id"`
	// Kind is a normalized operation category, independent of tool titles.
	Kind string `json:"kind"`
	// Status describes only this operation.
	Status string `json:"status"`
	// File is the basename of a reported file location, when unambiguous.
	File string `json:"file,omitempty"`
}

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
	// Task is a public task description, never a prompt.
	Task string `json:"task,omitempty"`
	// Failure describes the reported failure or cancellation without raw diagnostics.
	Failure string `json:"failure,omitempty"`
	// Operation is the individual tool transition carried by this observation.
	Operation *SubagentOperation `json:"operation,omitempty"`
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

func boundedText(v string, limit int) string {
	for i := range v {
		if limit == 0 {
			return strings.Clone(v[:i])
		}
		limit--
	}
	return v
}

// SubagentFile retains only a filename from an explicit location. URLs,
// directory markers and ambiguous control characters are not file hints.
func SubagentFile(file string) string {
	if strings.Contains(file, "://") {
		return ""
	}
	file = file[strings.LastIndexAny(file, "/\\")+1:]
	if file == "." || file == ".." || len(file) > 255 || strings.ContainsAny(file, ":?#") ||
		strings.IndexFunc(file, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 {
		return ""
	}
	return strings.Clone(file)
}

func boundedOperation(source *SubagentOperation) *SubagentOperation {
	if source == nil || source.ID == "" || len(source.ID) > 512 || strings.IndexFunc(source.ID, unicode.IsControl) >= 0 {
		return nil
	}
	switch source.Status {
	case "running", "completed", "failed", "cancelled":
	default:
		return nil
	}
	op := *source
	switch op.Kind {
	case "read", "edit", "delete", "move", "search", "execute", "think", "fetch", "switch_mode", "other":
	default:
		op.Kind = "other"
	}
	op.File = SubagentFile(op.File)
	return &op
}

func (s Subagent) bounded() Subagent {
	for _, field := range []*string{&s.Name, &s.Role, &s.Model, &s.Activity, &s.Task, &s.Failure} {
		*field = boundedText(*field, 512)
	}
	s.Result = boundedText(s.Result, 4096)
	s.Operation = boundedOperation(s.Operation)
	return s
}

// WithSubagent preserves other evidence on the notification without mutating it.
func WithSubagent(meta map[string]any, s Subagent) map[string]any {
	m := copyMetadata(meta)
	m[subagentKey] = s.bounded()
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
		return s.bounded(), true
	default:
		return Subagent{}, false
	}
}
