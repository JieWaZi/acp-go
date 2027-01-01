package workbuddy

import (
	"math"
	"slices"
	"strconv"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

func normalizeTool(update *acp.SessionUpdate) {
	if call := update.ToolCall; call != nil {
		recordToolName(call.Meta)
		normalizeShell(call.Meta, &call.RawOutput, &call.Content)
	} else if change := update.ToolCallUpdate; change != nil {
		recordToolName(change.Meta)
		if change.Status == nil && change.RawOutput == nil {
			// Before execution CodeBuddy sends an argument fragment in each text block.
			change.Content = slices.DeleteFunc(change.Content, func(block acp.ToolCallContent) bool { return block.Content != nil && block.Content.Content.Text != nil })
			if len(change.Content) == 0 {
				change.Content = nil
				if change.RawInput == nil && change.Locations == nil && change.Kind == nil && change.Title == nil && len(change.Meta) == 0 {
					update.ToolCallUpdate = nil
				}
			}
			return
		}
		normalizeShell(change.Meta, &change.RawOutput, &change.Content)
	}
}

func recordToolName(meta map[string]any) {
	if name, ok := meta["codebuddy.ai/toolName"].(string); ok && name != "" && len(name) <= 256 {
		meta[acpmeta.ToolNameKey] = name
	}
}

func normalizeShell(meta map[string]any, output *any, content *[]acp.ToolCallContent) {
	if meta["codebuddy.ai/toolName"] != "Bash" {
		return
	}
	native, _ := meta["codebuddy.ai/rawResponse"].(map[string]any)
	exit, ok := native["exitCode"].(float64)
	if !ok || math.Abs(exit) > 1<<53-1 || math.Trunc(exit) != exit {
		return
	}
	fields, ok := (*output).(map[string]any)
	if !ok || fields["type"] != "text" {
		return
	}
	text, ok := fields["text"].(string)
	if !ok {
		return
	}
	// The structured receipt owns the status, even if the text format changes.
	fields["exitCode"] = exit
	if stdout, stderr, ok := shellStreams(text); ok {
		delete(fields, "type")
		delete(fields, "text")
		fields["stdout"] = stdout
		if stderr != "" {
			fields["stderr"] = stderr
		}
	}
	*content = slices.DeleteFunc(*content, func(block acp.ToolCallContent) bool {
		return block.Content != nil && block.Content.Content.Text != nil && block.Content.Content.Text.Text == text
	})
}

func shellStreams(text string) (string, string, bool) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	body, ok := strings.CutPrefix(text, "Stdout: ")
	if !ok {
		return "", "", false
	}
	tail := strings.LastIndex(body, "\nExit Code: ")
	if tail < 0 {
		return "", "", false
	}
	code, signal, ok := strings.Cut(body[tail+len("\nExit Code: "):], "\nSignal: ")
	if !ok || strings.Contains(signal, "\n") {
		return "", "", false
	}
	if _, err := strconv.ParseInt(code, 10, 32); err != nil {
		return "", "", false
	}
	body = body[:tail]
	split := strings.LastIndex(body, "\nStderr: ")
	if split < 0 {
		return "", "", false
	}
	stream := func(s string) string {
		s = strings.TrimRight(s, " \t\n\r")
		if s == "(empty)" {
			return ""
		}
		return s
	}
	return stream(body[:split]), stream(body[split+len("\nStderr: "):]), true
}
