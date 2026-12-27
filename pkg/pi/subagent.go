package pi

import (
	"encoding/json"
	"strconv"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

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
		Messages []struct {
			// Role selects assistant output.
			Role string `json:"role"`
			// Content can also be a string in user messages.
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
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
	next := make([]acpmeta.Subagent, len(details.Results))
	for i, result := range details.Results {
		if strings.TrimSpace(result.Agent) == "" || result.ExitCode == nil {
			return
		}
		id := string(event.ToolID)
		s := acpmeta.Subagent{ID: id + "#" + strconv.Itoa(i+1), ToolCallID: id, Name: result.Agent, Model: result.Model, Status: "running"}
		// Earlier chain steps have already returned when a subsequent step starts.
		if final || details.Mode == "chain" && i < len(details.Results)-1 {
			switch {
			case result.StopReason == "aborted":
				s.Status = "cancelled"
			case result.StopReason == "error" || *result.ExitCode != 0:
				s.Status = "failed"
			default:
				s.Status = "completed"
			}
		}
		for j := len(result.Messages) - 1; j >= 0; j-- {
			msg := result.Messages[j]
			if msg.Role != "assistant" {
				continue
			}
			var parts []struct {
				// Type identifies a tool or text block.
				Type string `json:"type"`
				// Name is the tool name without its arguments.
				Name string `json:"name"`
				// Text is consumed only from a completed assistant's text block.
				Text string `json:"text"`
			}
			if json.Unmarshal(msg.Content, &parts) == nil {
				for _, part := range parts {
					if part.Type == "toolCall" {
						s.Activity = part.Name
					}
					if part.Type == "text" && s.Status == "completed" && s.Result == "" {
						s.Result = part.Text
					}
				}
			}
			break
		}
		next[i] = s
	}
	for i, s := range next {
		if i < len(previous) && s == previous[i] {
			continue
		}
		n := acp.SessionNotification{SessionId: e.session.id, Update: acp.SessionUpdate{SessionInfoUpdate: &acp.SessionSessionInfoUpdate{SessionUpdate: "session_info_update"}}, Meta: acpmeta.WithSubagent(nil, s)}
		data, err := json.Marshal(n)
		if err == nil {
			e.enqueue(n, len(data))
		}
	}
	e.children[event.ToolID] = next
}
