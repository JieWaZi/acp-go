package standardacp

import (
	"regexp"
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

// A numbered step can contain the model's own explanation of an error.
// Only the native warning frame (one leading and trailing newline) is special.
func antigravityKeyedText(_ string, text string) acpclient.TextClass {
	body, ok := strings.CutPrefix(strings.TrimPrefix(text, "\r"), "\n")
	if !ok || !strings.HasPrefix(body, "⚠") {
		return acpclient.TextAnswer
	}
	body, ok = strings.CutSuffix(body, "\n")
	if !ok {
		return acpclient.TextAnswer
	}
	body = strings.TrimSuffix(body, "\r")
	if strings.HasSuffix(body, "\r") || strings.HasSuffix(body, "\n") {
		return acpclient.TextAnswer
	}
	return antigravityWarning(body, true)
}

// Executor notices can precede a successful retry. Keep their status provisional
// until a real answer arrives, and do not surface provider diagnostics as prose.
func antigravityText(version string, text string) acpclient.TextClass {
	line := strings.TrimSpace(text)
	switch {
	case strings.HasPrefix(line, "⚠"):
		if strings.HasPrefix(text, "\n") || strings.HasPrefix(text, "\r\n") {
			if class := antigravityKeyedText(version, text); class != acpclient.TextAnswer {
				return class
			}
		}
		return antigravityWarning(line, false)
	case line == "API key not valid. Please pass a valid API key.",
		strings.HasPrefix(line, "Agent connection was lost and could not be re-established: Failed to rebuild agent: "),
		!strings.ContainsAny(line, "\r\n") && strings.HasPrefix(line, "Agent execution error: failed to create Gemini client: "):
		return acpclient.TextProviderFailure
	}
	return acpclient.TextAnswer
}

// agy has both account-wide and per-family limits. Restrict bare notices to
// known leads so prose about an unrelated quota is still an answer.
var agyQuotaNotice = regexp.MustCompile(`^(?:Individual quota|Third-party quota|Weekly quota) reached\b|^(?:5-hour |Weekly )(?:third-party )?(?:usage |quota )?limit reached\b|^(?:Third-party (?:usage|quota)|Usage|Quota) limit reached\b|^(?:You have exhausted your (?:quota|capacity) on this model|Your organization's prepaid balance is insufficient|Your usage limit has been reached|Your AI credits balance is too low to continue)\b`)
var agyRequestFailure = regexp.MustCompile(`^request failed (?:(?:\(code [45][0-9]{2}\)|with status [45][0-9]{2}):|with empty body \(code [45][0-9]{2}\)$)`)
var agyRPCFailure = regexp.MustCompile(`^(?:CANCELLED|UNKNOWN|INVALID_ARGUMENT|DEADLINE_EXCEEDED|NOT_FOUND|ALREADY_EXISTS|PERMISSION_DENIED|RESOURCE_EXHAUSTED|FAILED_PRECONDITION|ABORTED|OUT_OF_RANGE|UNIMPLEMENTED|INTERNAL|UNAVAILABLE|DATA_LOSS|UNAUTHENTICATED) \(code (?:[45][0-9]{2}|[1-9]|1[0-6])\)(?::|$)`)

func antigravityWarning(line string, framed bool) acpclient.TextClass {
	if len(line) > 64<<10 {
		return acpclient.TextAnswer
	}
	body, ok := strings.CutPrefix(line, "⚠ ")
	if !ok {
		// Only the verification prompt also uses the emoji presentation.
		if strings.TrimLeft(strings.TrimPrefix(line, "⚠"), "\ufe0e\ufe0f \t") == "Verification Required" {
			return acpclient.TextProviderFailure
		}
		return acpclient.TextAnswer
	}
	single := !strings.ContainsAny(body, "\r\n")
	switch {
	case single && len(line) <= 2048 && agyQuotaNotice.MatchString(body):
		return acpclient.TextProviderQuota
	case body == "Verification Required" || body == "Model produced invalid output.":
		return acpclient.TextProviderFailure
	case framed && body == "There was a network issue connecting to the server, please try again.":
		return acpclient.TextProviderNetwork
	case (single || framed) && (strings.HasPrefix(body, "agent executor error: ") || strings.HasPrefix(body, "failed to construct executor: ")),
		framed && (agyRPCFailure.MatchString(body) || agyRequestFailure.MatchString(body)):
		if agyQuotaWords.MatchString(body) {
			return acpclient.TextProviderQuota
		}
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
	case "view_file":
		return "read_file"
	case "list_dir":
		return "list"
	case "grep_search":
		return "grep"
	case "find_by_name":
		return "glob"
	case "read_url_content":
		return "web_fetch"
	case "edit_file", "replace_file_content", "multi_replace_file_content":
		return "edit"
	case "write_file", "write_to_file":
		return "write"
	}
	return name
}
