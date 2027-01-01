package standardacp

import (
	"regexp"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
)

// Gemini forwards upstream HTTP status codes as JSON-RPC error codes.
func geminiFailureKind(err *acp.RequestError) string {
	switch err.Code {
	case 401:
		return "authentication_failed"
	case 429:
		return "rate_limit"
	}
	return ""
}

// Grok uses the same 429 wrapper for throttling and an exhausted allowance.
// Its balance message is authoritative only with a matching payment status.
var grokPaymentPrefix = regexp.MustCompile(`(?i)^(?:request failed \(402\)|api error \(status 402 payment required\))(?::\s*|\s+)`)
var grokBalance = regexp.MustCompile(`(?i)^(?:[^\s"':][^\r\n"':]{0,79}: )?(?:grok build )?usage balance exhausted\b`)

func grokFailureKind(err *acp.RequestError) string {
	data, _ := err.Data.(map[string]any)
	detail, _ := data["message"].(string)
	if detail == "" {
		detail, _ = err.Data.(string)
	}
	if detail == "" {
		detail = err.Message
	}
	if err.Code == -32003 {
		if strings.Contains(detail, "subscription:free-usage-exhausted") {
			return "quota_exhausted"
		}
		return "rate_limit"
	}
	status := data["http_status"]
	if status != nil && status != float64(402) {
		return ""
	}
	detail = detail[:min(len(detail), 512)]
	if match := grokPaymentPrefix.FindStringIndex(detail); match != nil {
		detail = detail[match[1]:]
	} else if status == nil {
		return ""
	}
	if grokBalance.MatchString(detail) {
		return "quota_exhausted"
	}
	return ""
}

// These phrases occur in agy provider errors, not arbitrary assistant text.
// In particular, a filesystem "disk quota exceeded" is not a model quota.
var agyQuotaWords = regexp.MustCompile(`(?i)\b(?:resource_exhausted|(?:individual|third-party|weekly) quota reached|(?:usage|quota|5-hour|weekly) limit reached|exhausted your (?:capacity|quota) on this model|exceeded your current quota|quota exceeded for|your usage limit has been reached|prepaid balance is insufficient|ai credits balance is too low to continue)\b`)

func antigravityFailureKind(err *acp.RequestError) string {
	if err.Code != -32603 && err.Code != 429 {
		return ""
	}
	data, _ := err.Data.(map[string]any)
	for _, value := range []any{err.Message, err.Data, data["message"], data["details"], data["error"]} {
		if text, ok := value.(string); ok && agyQuotaWords.MatchString(text[:min(len(text), 64<<10)]) {
			return "quota_exhausted"
		}
	}
	return ""
}
