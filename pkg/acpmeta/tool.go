package acpmeta

import "strings"

// ToolNameKey carries a provider-reported identity independently of the display title.
const ToolNameKey = "acp-go/tool-name"

// ToolName excludes labels, commands and large provider metadata from the identifier.
func ToolName(meta map[string]any) string {
	name, _ := meta[ToolNameKey].(string)
	if len(name) > 256 || strings.ContainsAny(name, " \t\r\n\x00") {
		return ""
	}
	return name
}
