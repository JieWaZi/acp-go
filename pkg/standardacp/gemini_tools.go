package standardacp

import (
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

// Gemini usually sends a display title without rawInput. It can pass a
// model's function call ID through or generate <name>-<Date.now()>-<counter>.
func geminiToolName(id acp.ToolCallId, meta map[string]any) string {
	native, _ := meta["gemini-cli"].(map[string]any)
	if meta["is_mcp_tool_call"] == true || native["mcp"] != nil {
		return ""
	}
	if name := acpmeta.ToolName(meta); name != "" {
		return name
	}
	if name, suffix, ok := strings.Cut(string(id), "__"); ok && suffix != "" {
		return name
	}
	name, rest, _ := strings.Cut(string(id), "-")
	when, counter, ok := strings.Cut(rest, "-")
	if !ok || len(when) != 13 || counter == "" || strings.Trim(when, "0123456789") != "" || strings.Trim(counter, "0123456789") != "" {
		return ""
	}
	return name
}

// Use the builtin name together with the ACP kind. A label alone might be
// human prose or an unrelated MCP tool with the same title.
func normalizeGeminiTool(update *acp.SessionUpdate) {
	var id acp.ToolCallId
	var kind acp.ToolKind
	var title string
	var meta *map[string]any
	var input *any
	if call := update.ToolCall; call != nil {
		id, kind, title, meta, input = call.ToolCallId, call.Kind, call.Title, &call.Meta, &call.RawInput
	} else if change := update.ToolCallUpdate; change != nil && change.Kind != nil {
		// Never reconstruct input on an update. The earlier call can have
		// authoritative arguments even when the result repeats only a label.
		id, kind, meta = change.ToolCallId, *change.Kind, &change.Meta
	} else {
		return
	}

	tool := geminiToolName(id, *meta)
	var name, key, value string
	switch {
	case tool == "google_web_search" && kind == acp.ToolKindSearch:
		name, key = "web_search", "query"
		value = geminiQuotedTitle(title, `Searching the web for: "`)
	case tool == "web_fetch" && kind == acp.ToolKindFetch:
		name, key = "web_fetch", "prompt"
		value = geminiQuotedTitle(title, `Processing URLs and instructions from prompt: "`)
		// The CLI displays at most 97 characters followed by three dots.
		if strings.HasSuffix(value, "...") {
			value = ""
		}
		if url, ok := strings.CutPrefix(title, "Fetching content from: "); ok {
			key, value = "url", url
		}
	case tool == "run_shell_command" && kind == acp.ToolKindExecute:
		name, key, value = "command", "command", title
	case kind == acp.ToolKindSearch && (tool == "grep_search" || tool == "search_file_content" || tool == "glob"):
		name, key = "grep", "pattern"
		if tool == "glob" {
			name = "glob"
		}
		// The optional search scope is a shortened path, not a raw argument.
		if pattern, rest, ok := strings.Cut(strings.TrimPrefix(title, "'"), "'"); ok && strings.HasPrefix(title, "'") &&
			(rest == "" || strings.HasPrefix(rest, " within ") || strings.HasPrefix(rest, " in ") || rest == " across all workspace directories") {
			value = pattern
		}
	case tool == "list_directory" && kind == acp.ToolKindSearch:
		name = "list"
		if !strings.Contains(title, "...") && !strings.Contains(title, "…") {
			key, value = "path", title
		}
	case tool == "write_file" && kind == acp.ToolKindEdit:
		name = "write"
	default:
		return
	}
	if *meta == nil {
		*meta = make(map[string]any)
	}
	(*meta)[acpmeta.ToolNameKey] = name
	if input != nil && *input == nil && value != "" {
		*input = map[string]any{key: value}
	}
}

func geminiQuotedTitle(title, prefix string) string {
	if s, ok := strings.CutPrefix(title, prefix); ok && strings.HasSuffix(s, `"`) {
		return s[:len(s)-1]
	}
	return ""
}
