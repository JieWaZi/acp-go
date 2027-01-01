package codex

import (
	"encoding/json"
	"path"
	"slices"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/codex/protocol"
)

type toolState struct {
	// itemType rejects progress that belongs to a different tool variant.
	itemType protocol.ThreadItemType
	// complete fences late deltas and repeated terminal items.
	complete bool
	// streamed verifies the completed command against emitted terminal deltas.
	streamed *messagePrefix
	// output holds accumulated terminal text for snapshot consumers.
	output string
	// receivers remembers targets omitted from a timed-out collaboration result.
	receivers []string
}

func (c *Client) toolItemLocked(t *turn, item protocol.ThreadItem, complete bool) {
	state, known := t.tools[item.ID]
	if state.complete || known && state.itemType != item.Type {
		return
	}
	if item.Type == "collabAgentToolCall" && len(state.receivers) != 0 {
		// A wait may finish with fewer targets, while spawn may add one.
		receivers := slices.Clone(state.receivers)
		seen := make(map[string]bool, len(receivers))
		for _, id := range receivers {
			seen[id] = true
		}
		for _, id := range item.ReceiverThreadIDS {
			if !seen[id] {
				receivers = append(receivers, id)
				seen[id] = true
			}
		}
		item.ReceiverThreadIDS = receivers
	}
	call := toolCall(item, complete)
	if call == nil {
		return
	}
	state.itemType, state.complete = item.Type, complete
	if complete {
		if body := item.AggregatedOutput; body != nil && state.streamed != nil && state.streamed.size == len(*body) && state.streamed.matches(*body) {
			// Clear any earlier preview, preserving all exit data and locations.
			call.Content = []acp.ToolCallContent{}
		}
		state.streamed, state.output, state.receivers = nil, "", nil
	} else if item.Type == "collabAgentToolCall" {
		// The callback owns the projected input and can mutate its slice.
		state.receivers = slices.Clone(item.ReceiverThreadIDS)
	}
	t.tools[item.ID] = state
	if !known {
		c.queueLocked(t, acp.SessionUpdate{ToolCall: call}, nil)
		return
	}
	// Several tools, notably web search and collaboration, only have complete
	// arguments and a useful title on the final item.
	c.queueLocked(t, acp.SessionUpdate{ToolCallUpdate: &acp.SessionToolCallUpdate{
		ToolCallId: call.ToolCallId, Status: &call.Status, Kind: &call.Kind, Title: &call.Title,
		Content: call.Content, Locations: call.Locations, RawInput: call.RawInput, RawOutput: call.RawOutput, Meta: call.Meta,
	}}, nil)
}

// toolCall projects the same native item for live events and persisted history.
func toolCall(item protocol.ThreadItem, complete bool) *acp.SessionUpdateToolCall {
	if item.ID == "" {
		return nil
	}
	call := &acp.SessionUpdateToolCall{
		ToolCallId: acp.ToolCallId(item.ID), Kind: acp.ToolKindOther, Status: acp.ToolCallStatusInProgress,
	}
	if complete {
		call.Status = acp.ToolCallStatusCompleted
		if value(item.Status) == "failed" || value(item.Status) == "declined" || value(item.Status) == "interrupted" ||
			item.Error != nil || item.Failure != nil || item.Success != nil && !*item.Success || value(item.ExitCode) != 0 {
			call.Status = acp.ToolCallStatusFailed
		}
	}
	switch item.Type {
	case "commandExecution":
		commandTool(call, item)
	case "fileChange":
		call.Kind, call.Title = acp.ToolKindEdit, "Edit files"
		call.Content, call.Locations = fileChanges(item.Changes)
	case "webSearch":
		call.Kind, call.Title = webAction(item)
		if item.Action != nil {
			call.RawInput = map[string]any{"query": item.Query, "action": item.Action}
		} else if item.Query != nil {
			call.RawInput = *item.Query
		}
		if item.Results != nil {
			call.RawOutput = item.Results
		}
	case "mcpToolCall", "dynamicToolCall", "functionCallOutput":
		externalTool(call, item)
	case "collabAgentToolCall":
		call.Title = value(item.Tool)
		call.RawInput = map[string]any{"prompt": item.Prompt, "senderThreadId": item.SenderThreadID,
			"receiverThreadIds": item.ReceiverThreadIDS, "model": item.Model, "reasoningEffort": item.ReasoningEffort}
		if complete {
			call.RawOutput = map[string]any{"status": item.Status, "agentsStates": item.AgentsStates}
		}
	case "subAgentActivity":
		call.Title = "Subagent " + path.Base(value(item.AgentPath)) + " " + string(value(item.Kind))
		call.RawInput = map[string]any{"agentThreadId": item.AgentThreadID, "agentPath": item.AgentPath, "activityKind": item.Kind}
	case "imageView":
		call.Kind, call.Title = acp.ToolKindRead, "View image "+value(item.Path)
		if filename := value(item.Path); filename != "" {
			call.Locations = []acp.ToolCallLocation{{Path: filename}}
			call.RawInput = map[string]any{"path": filename}
		}
	case "imageGeneration":
		call.Title = "Generate image"
		if filename := value(item.SavedPath); filename != "" {
			call.Locations = []acp.ToolCallLocation{{Path: filename}}
		}
		switch {
		case item.Failure != nil:
			call.RawOutput = item.Failure
		case value(item.FileID) != "":
			// During migration an empty inline result can coexist with a durable file ID.
			call.RawOutput = map[string]any{"fileId": item.FileID, "savedPath": item.SavedPath}
		case item.Result != nil:
			call.RawOutput = item.Result
		case item.SavedPath != nil:
			call.RawOutput = map[string]any{"savedPath": item.SavedPath}
		}
	case "sleep":
		call.Title = "Sleep"
		call.RawInput = map[string]any{"durationMs": item.DurationMS}
	default:
		return nil
	}
	if call.Title == "" {
		call.Title = string(item.Type)
	}
	return call
}

func externalTool(call *acp.SessionUpdateToolCall, item protocol.ThreadItem) {
	call.Kind, call.Title = acp.ToolKindExecute, value(item.Tool)
	if item.Type == "functionCallOutput" {
		call.Title = value(item.Name)
	}
	if server := value(item.Server); server != "" {
		call.Title = server + "/" + call.Title
		call.Meta = map[string]any{"is_mcp_tool_call": true}
	} else if namespace := value(item.Namespace); namespace != "" {
		call.Title = namespace + "/" + call.Title
	}
	if len(item.Arguments) != 0 {
		call.RawInput = item.Arguments
	}
	// Keep the complete provider output, including non-text media and structured
	// data. Bound the redundant text preview so it cannot double a large frame.
	remaining := 16 << 10
	text := func(body string) {
		if body != "" && len(body) <= remaining {
			remaining -= len(body)
			call.Content = append(call.Content, acp.ToolContent(acp.TextBlock(body)))
		}
	}
	var parts []json.RawMessage
	switch {
	case item.Error != nil:
		call.RawOutput = item.Error
		text(item.Error.Message)
	case item.Result != nil:
		call.RawOutput = item.Result
		if result := item.Result.ResultClass; result != nil {
			parts = result.Content
		}
	case item.ContentItems != nil:
		call.RawOutput = item.ContentItems
		for _, part := range item.ContentItems {
			if part.Type == "inputText" {
				text(value(part.Text))
			}
		}
	case len(item.Output) != 0:
		call.RawOutput = item.Output
		if len(item.Output) > remaining {
			return
		}
		if item.Output[0] == '"' {
			var body string
			if json.Unmarshal(item.Output, &body) == nil {
				text(body)
			}
		} else if json.Unmarshal(item.Output, &parts) != nil {
			return
		}
	}
	for _, raw := range parts {
		if len(raw) > remaining {
			continue
		}
		var part struct {
			// Type distinguishes text from media and opaque resources.
			Type string `json:"type"`
			// Text is displayed for MCP text and Responses API input_text blocks.
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &part) == nil && (part.Type == "text" || part.Type == "input_text") {
			text(part.Text)
		}
	}
}

func commandTool(call *acp.SessionUpdateToolCall, item protocol.ThreadItem) {
	call.Kind, call.Title = acp.ToolKindExecute, value(item.Command)
	call.RawInput = map[string]any{"command": item.Command, "cwd": item.Cwd, "commandActions": item.CommandActions}
	// Keep a pipeline as an execution unless every action has the same
	// native classification. Never substitute cwd for an unknown read target.
	if len(item.CommandActions) != 0 {
		class := item.CommandActions[0].Type
		for _, action := range item.CommandActions {
			if action.Type != class {
				class = protocol.CommandActionTypeUnknown
				break
			}
		}
		switch class {
		case protocol.CommandActionTypeRead, protocol.ListFiles:
			call.Kind = acp.ToolKindRead
		case protocol.CommandActionTypeSearch:
			call.Kind = acp.ToolKindSearch
		}
	}
	if call.Kind != acp.ToolKindExecute {
		for _, action := range item.CommandActions {
			if target := value(action.Path); target != "" {
				call.Locations = append(call.Locations, acp.ToolCallLocation{Path: target})
			}
		}
	} else if cwd := value(item.Cwd); cwd != "" {
		call.Locations = []acp.ToolCallLocation{{Path: cwd}}
	}
	if item.AggregatedOutput != nil {
		call.Content = []acp.ToolCallContent{acp.ToolContent(acp.TextBlock(*item.AggregatedOutput))}
	}
	if item.ExitCode != nil || item.DurationMS != nil {
		call.RawOutput = map[string]any{"exitCode": item.ExitCode, "durationMs": item.DurationMS}
	}
}

func fileChanges(changes []protocol.ChangeElement) ([]acp.ToolCallContent, []acp.ToolCallLocation) {
	var content []acp.ToolCallContent
	var locations []acp.ToolCallLocation
	for _, change := range changes {
		locations = append(locations, acp.ToolCallLocation{Path: change.Path})
		if moved := value(change.Kind.MovePath); moved != "" && moved != change.Path {
			locations = append(locations, acp.ToolCallLocation{Path: moved})
		}
		switch change.Kind.Type {
		case "add":
			content = append(content, acp.ToolDiffContent(change.Path, change.Diff))
		case "delete":
			content = append(content, acp.ToolDiffContent(change.Path, "", change.Diff))
		default:
			// Unified patches are not full file bodies. History replay cannot
			// reconstruct them from the current working tree.
			if change.Diff != "" {
				content = append(content, acp.ToolContent(acp.TextBlock(change.Diff)))
			}
		}
	}
	return content, locations
}

func webAction(item protocol.ThreadItem) (acp.ToolKind, string) {
	query := value(item.Query)
	if a := item.Action; a != nil {
		switch a.Type {
		case protocol.OpenPage:
			return acp.ToolKindFetch, strings.TrimSpace("Open page " + value(a.URL))
		case protocol.FindInPage:
			return acp.ToolKindSearch, strings.TrimSpace("Find in page " + value(a.Pattern) + " " + value(a.URL))
		case protocol.WebSearchActionTypeSearch:
			if value(a.Query) != "" {
				query = *a.Query
			} else if len(a.Queries) != 0 {
				query = strings.Join(a.Queries, ", ")
			}
		}
	}
	if query == "" {
		query = "Web search"
	}
	return acp.ToolKindSearch, query
}
