package standardacp

import (
	"math"
	"slices"
	"strconv"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

// Both tool_call and tool_call_update can carry the entire result.
func commandOutput(update *acp.SessionUpdate) (map[string]any, acp.ToolCallStatus) {
	if call := update.ToolCall; call != nil {
		fields, _ := call.RawOutput.(map[string]any)
		return fields, call.Status
	}
	if change := update.ToolCallUpdate; change != nil {
		fields, _ := change.RawOutput.(map[string]any)
		if change.Status != nil {
			return fields, *change.Status
		}
		return fields, ""
	}
	return nil, ""
}

func normalizeGrokTool(update *acp.SessionUpdate) {
	var meta map[string]any
	if call := update.ToolCall; call != nil {
		meta = call.Meta
	} else if change := update.ToolCallUpdate; change != nil {
		meta = change.Meta
	}
	tool, _ := meta["x.ai/tool"].(map[string]any)
	if name, ok := tool["name"].(string); ok && len(name) > 0 && len(name) <= 256 {
		meta[acpmeta.ToolNameKey] = name
	}
	fields, status := commandOutput(update)
	if (status != acp.ToolCallStatusCompleted && status != acp.ToolCallStatusFailed) || fields["type"] != "Bash" || fields["exitCode"] != nil {
		return
	}
	if exit, ok := fields["exit_code"].(float64); ok && exit >= 0 && exit <= 1<<53-1 && math.Trunc(exit) == exit {
		fields["exitCode"] = exit
		delete(fields, "exit_code")
	}
}

// OpenCode's command transcript can live in either output or metadata.output.
// Move the selected value so a large result is not stored a second time.
func normalizeOpenCodeTool(update *acp.SessionUpdate) {
	fields, _ := commandOutput(update)
	meta, _ := fields["metadata"].(map[string]any)
	if fields["exitCode"] == nil {
		if exit, ok := fields["exit_code"].(float64); ok {
			fields["exitCode"] = exit
			delete(fields, "exit_code")
		} else if exit, ok := meta["exit"].(float64); ok && math.Trunc(exit) == exit {
			fields["exitCode"] = exit
			delete(meta, "exit")
		}
	}
	if fields["stdout"] == nil && fields["stderr"] == nil && fields["output_for_prompt"] == nil {
		if body, ok := fields["output"].(string); ok {
			fields["stdout"] = body
		} else if body, ok := meta["output"].(string); ok {
			fields["stdout"] = body
		}
	}
	if body, ok := fields["stdout"].(string); ok {
		if fields["output"] == body {
			delete(fields, "output")
		}
		if meta["output"] == body {
			delete(meta, "output")
		}
	}
	if meta != nil && len(meta) == 0 {
		delete(fields, "metadata")
	}
}

func normalizeKimiTool(update *acp.SessionUpdate) {
	if call := update.ToolCall; call != nil {
		// Kimi first announces the builtin name, then replaces the title
		// with prose. Grep and Glob can both carry the generic read kind.
		if acpmeta.ToolName(call.Meta) == "" && call.Meta["is_mcp_tool_call"] != true {
			switch call.Title {
			case "Bash", "Shell", "Read", "ReadFile", "ReadMediaFile", "Write", "WriteFile", "Edit",
				"Grep", "Glob", "FetchURL", "SearchWeb", "WebSearch", "Skill", "Agent", "AskUserQuestion":
				if call.Meta == nil {
					call.Meta = make(map[string]any)
				}
				call.Meta[acpmeta.ToolNameKey] = call.Title
			}
		}
		kimiCommand(&call.Status, call.RawInput, &call.RawOutput, &call.Content)
	} else if change := update.ToolCallUpdate; change != nil && change.Status != nil {
		kimiCommand(change.Status, change.RawInput, &change.RawOutput, &change.Content)
	}
}

func kimiCommand(status *acp.ToolCallStatus, input any, output *any, content *[]acp.ToolCallContent) {
	if *status == acp.ToolCallStatusPending || *status == acp.ToolCallStatusInProgress {
		// Text before the tool starts consists of argument pieces, not stdout.
		if input == nil {
			*status = acp.ToolCallStatusPending
		}
		*content = slices.DeleteFunc(*content, func(block acp.ToolCallContent) bool { return block.Content != nil && block.Content.Content.Text != nil })
		return
	}
	raw, ok := (*output).(string)
	if !ok {
		return
	}
	var body string
	var exit int64
	switch *status {
	case acp.ToolCallStatusCompleted:
		if raw != "Command executed successfully." {
			return
		}
	case acp.ToolCallStatusFailed:
		last := raw
		if i := strings.LastIndexByte(raw, '\n'); i >= 0 {
			body, last = raw[:i], raw[i+1:]
		}
		code, ok := strings.CutPrefix(last, "Command failed with exit code: ")
		if !ok || !strings.HasSuffix(code, ".") || strings.HasPrefix(code, "+") {
			return
		}
		var err error
		exit, err = strconv.ParseInt(strings.TrimSuffix(code, "."), 10, 32)
		if err != nil {
			return
		}
		if body == "Process exited with code "+strconv.FormatInt(exit, 10) {
			body = ""
		}
	default:
		return
	}
	*output = map[string]any{"stdout": body, "exitCode": exit}
	*content = slices.DeleteFunc(*content, func(block acp.ToolCallContent) bool {
		return block.Content != nil && block.Content.Content.Text != nil && block.Content.Content.Text.Text == raw
	})
}
