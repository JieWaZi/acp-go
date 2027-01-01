package standardacp

import (
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpclient"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

// The agy 1.6.7 prompt ledger accumulates all main-loop requests. Input is
// uncached, output already includes thoughts, and usage_update.used describes
// only the last request's context. The two totals commonly differ.
func antigravityUsage(raw *acpclient.PromptUsageCounters) *acpmeta.TurnUsage {
	if raw == nil || !exactCounter(raw.Total) || !exactCounter(raw.Input) || !exactCounter(raw.Output) ||
		!exactCounter(raw.CacheRead) || !exactCounter(raw.CacheWrite) || !exactCounter(raw.Thought) ||
		*raw.Thought > *raw.Output || *raw.Input+*raw.Output+*raw.CacheRead+*raw.CacheWrite != *raw.Total {
		return nil
	}
	return &acpmeta.TurnUsage{Source: "antigravity.turn.usage", Coverage: "invocation", InputTokens: raw.Input, OutputTokens: raw.Output,
		CacheReadTokens: raw.CacheRead, CacheWriteTokens: raw.CacheWrite, ReasoningTokens: raw.Thought}
}

func antigravityPromptUsage(version string, raw *acpclient.PromptUsageCounters, _ map[string]any) (*acpmeta.TurnUsage, acpclient.PromptUsageScope) {
	if usage := antigravityUsage(raw); version == "1.6.7" && usage != nil {
		usage.Complete = true
		return usage, acpclient.UsageUnavailable
	}
	return nil, acpclient.UsageUnattributed
}

func antigravityLiveUsage(update *acp.SessionUsageUpdate) *acpmeta.UsageObservation {
	native, _ := update.Meta["antigravity"].(map[string]any)
	var raw acpclient.PromptUsageCounters
	if native["turnUsage"] != nil && decodeMetadata(native["turnUsage"], &raw) {
		if usage := antigravityUsage(&raw); usage != nil {
			usage.ContextKnown = update.Size > 0 && update.Used >= 0
			update.Meta = acpmeta.WithTurnUsage(update.Meta, *usage)
		}
	}
	return nil
}

// A successful /compact on this release reports only its summarizer ledger.
// An empty session may instead forward the command to the model as plain text.
func antigravitySilentCompaction(version string, raw *acpclient.PromptUsageCounters) bool {
	return version == "1.6.7" && antigravityUsage(raw) != nil && *raw.Total > 0
}

// Executor notices can precede a successful retry. Keep their status provisional
// until a real answer arrives, and do not surface provider diagnostics as prose.
func antigravityText(_ string, text string) acpclient.TextClass {
	line := strings.TrimSpace(text)
	switch {
	case line == "⚠ Model produced invalid output.",
		line == "API key not valid. Please pass a valid API key.",
		strings.HasPrefix(line, "Agent connection was lost and could not be re-established: Failed to rebuild agent: "):
		return acpclient.TextProviderFailure
	case !strings.ContainsAny(line, "\r\n") && (strings.HasPrefix(line, "⚠ agent executor error: ") ||
		strings.HasPrefix(line, "⚠ failed to construct executor: ") ||
		strings.HasPrefix(line, "Agent execution error: failed to create Gemini client: ")):
		return acpclient.TextProviderFailure
	}
	return acpclient.TextAnswer
}

func antigravityToolName(name string) string {
	switch name {
	case "search_web":
		return "web_search"
	case "run_command":
		return "command"
	case "edit_file":
		return "edit"
	case "write_file":
		return "write"
	}
	return name
}
