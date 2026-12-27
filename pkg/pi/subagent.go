package pi

import (
	"encoding/json"
	"strconv"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

type piChild struct {
	// agent is the last bounded display snapshot for this result position.
	agent acpmeta.Subagent
	// tools identifies already published transitions in repeated extension snapshots.
	tools map[string]acpmeta.SubagentOperation
}

type childMessage struct {
	// Role selects assistant blocks or a matching tool receipt.
	Role string `json:"role"`
	// Content is decoded only on assistant messages.
	Content json.RawMessage `json:"content"`
	// ToolCallID identifies a tool receipt without reading its payload.
	ToolCallID string `json:"toolCallId"`
	// IsError is the outcome of this tool only.
	IsError bool `json:"isError"`
}

type childBlock struct {
	// Type distinguishes tool calls and text from thinking and media.
	Type string `json:"type"`
	// ID is the native child-local tool identifier.
	ID string `json:"id"`
	// Name selects built-in operation categories.
	Name string `json:"name"`
	// Text is consumed only from a final assistant message.
	Text string `json:"text"`
	// Arguments supplies a path only for built-in file tools.
	Arguments json.RawMessage `json:"arguments"`
}

// Only the optional example extension's structured result is evidence of a
// child. Its positions are stable within one call, even for identical names.
type subagentDetails struct {
	// Mode distinguishes single, chain and parallel snapshots.
	Mode string `json:"mode"`
	// Results includes only the steps reached so far in a chain.
	Results []struct {
		// Agent is the configured agent name.
		Agent string `json:"agent"`
		// Model identifies the model used in this child.
		Model string `json:"model"`
		// ExitCode starts at zero in a running process and -1 in parallel placeholders.
		ExitCode *int `json:"exitCode"`
		// StopReason records the last provider response, independent of the process exit.
		StopReason string `json:"stopReason"`
		// Messages carries the child transcript. Read only operation names and final text.
		Messages []childMessage `json:"messages"`
	} `json:"results"`
}

func (e *turnEvents) subagentSnapshot(event nativeEvent) {
	final := event.Type == "tool_execution_end"
	raw := event.PartialResult.Details
	if final {
		raw = event.Result.Details
	}
	var details subagentDetails
	if e.delivery == nil || len(raw) > 1<<20 || json.Unmarshal(raw, &details) != nil || len(details.Results) > 32 {
		return
	}
	switch details.Mode {
	case "single":
		if len(details.Results) != 1 {
			return
		}
	case "chain", "parallel":
	default:
		return
	}
	previous := e.children[event.ToolID]
	if len(previous) > len(details.Results) {
		return
	}
	for _, result := range details.Results {
		if strings.TrimSpace(result.Agent) == "" || result.ExitCode == nil {
			return
		}
	}
	next := make([]piChild, len(details.Results))
	copy(next, previous)
	// A single large history snapshot cannot spend the delivery capacity
	// needed by task outcomes and ordinary parent observations.
	budget := max(0, cap(e.delivery)-len(e.delivery)-len(next)-4)
	for i, result := range details.Results {
		id := string(event.ToolID)
		s := acpmeta.Subagent{ID: id + "#" + strconv.Itoa(i+1), ToolCallID: id, Name: result.Agent, Model: result.Model, Status: "running"}
		// Earlier chain steps have already returned when a subsequent step starts.
		if final || details.Mode == "chain" && i < len(details.Results)-1 {
			switch {
			case result.StopReason == "aborted":
				s.Status = "cancelled"
			case result.StopReason == "error" || *result.ExitCode != 0:
				s.Status = "failed"
				if *result.ExitCode > 0 {
					s.Failure = "exit code " + strconv.Itoa(*result.ExitCode)
				}
			default:
				s.Status = "completed"
			}
		}
		child := &next[i]
		if child.agent.ID != "" && child.agent.Status != "running" {
			continue
		}
		ops := child.transcript(&s, result.Messages)
		s, _ = acpmeta.ReadSubagent(acpmeta.WithSubagent(nil, s))
		changed := s != child.agent
		child.agent = s
		for _, op := range ops {
			if budget == 0 {
				break
			}
			prev, seen := child.tools[op.ID]
			if seen && (prev == op || prev.Status != "running") || !seen && len(child.tools) >= 128 {
				continue
			}
			if child.tools == nil {
				child.tools = make(map[string]acpmeta.SubagentOperation)
			}
			child.tools[op.ID] = op
			progress := s
			progress.Status, progress.Result, progress.Failure = "running", "", ""
			progress.Operation = &op
			progress.Activity = op.Kind
			e.emitChild(progress)
			budget--
			if s.Status == "running" {
				changed = false
			}
		}
		if changed {
			e.emitChild(s)
		}
	}
	e.children[event.ToolID] = next
}

func (e *turnEvents) emitChild(s acpmeta.Subagent) {
	n := acp.SessionNotification{SessionId: e.session.id, Update: acp.SessionUpdate{SessionInfoUpdate: &acp.SessionSessionInfoUpdate{SessionUpdate: "session_info_update"}}, Meta: acpmeta.WithSubagent(nil, s)}
	data, err := json.Marshal(n)
	if err == nil {
		e.enqueue(n, len(data))
	}
}

// Collapse the transcript to ordered, distinct operations before delivery.
// Ignore prompts, reasoning, tool outputs and intermediate assistant text.
func (child *piChild) transcript(s *acpmeta.Subagent, messages []childMessage) []acpmeta.SubagentOperation {
	var operations []acpmeta.SubagentOperation
	indexes := make(map[string]int)
	for i, msg := range messages {
		if msg.Role == "toolResult" {
			idx, found := indexes[msg.ToolCallID]
			if !found {
				prev, known := child.tools[msg.ToolCallID]
				if !known || prev.Status != "running" || len(operations) >= 128 {
					continue
				}
				idx = len(operations)
				indexes[prev.ID] = idx
				operations = append(operations, prev)
			}
			operations[idx].Status = "completed"
			if msg.IsError {
				operations[idx].Status = "failed"
			}
			continue
		}
		if msg.Role != "assistant" {
			continue
		}
		var parts []childBlock
		if json.Unmarshal(msg.Content, &parts) != nil {
			continue
		}
		var text []string
		hasTool := false
		for _, part := range parts {
			if part.Type == "text" && s.Status == "completed" && i == len(messages)-1 {
				text = append(text, part.Text)
			}
			if part.Type != "toolCall" {
				continue
			}
			hasTool = true
			s.Activity = part.Name
			if part.ID == "" || len(part.ID) > 512 || len(operations) >= 128 {
				continue
			}
			if _, seen := indexes[part.ID]; seen {
				continue
			}
			op := acpmeta.SubagentOperation{ID: part.ID, Status: "running", Kind: "other"}
			switch part.Name {
			case "read", "edit", "write":
				op.Kind = "edit"
				if part.Name == "read" {
					op.Kind = "read"
				}
				var args struct {
					// Path is the exact built-in file location, never command text.
					Path string `json:"path"`
				}
				if json.Unmarshal(part.Arguments, &args) == nil {
					op.File = acpmeta.SubagentFile(args.Path)
				}
			case "grep", "find", "ls":
				op.Kind = "search"
			case "bash":
				op.Kind = "execute"
			}
			s.Activity = op.Kind
			indexes[op.ID] = len(operations)
			operations = append(operations, op)
		}
		if !hasTool && len(text) > 0 {
			s.Result = strings.Join(text, "\n")
		}
	}
	return operations
}
