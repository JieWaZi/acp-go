package cursor

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpclient"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

const observedVersion = "2026.10.22-27dcf5f"

var skillScopeTag = regexp.MustCompile(`\s*\((?:project |user |builtin )?skill\)$`)

func cursorProtocol(c *Client) acpclient.Protocol {
	protocol := acpclient.Protocol{
		ModelScope: acpclient.ModelPerProcess,
		SkillDescription: func(command acp.AvailableCommand) (string, bool) {
			description := skillScopeTag.ReplaceAllString(command.Description, "")
			return description, description != command.Description
		},
		NormalizeTool: normalizeCursorTool,
		// Cursor 2026.10.22 ACP completion responses omit usage; attribution of other counters is unverified.
		PromptUsage:     acpclient.UsageUnattributed,
		ExecutionOption: func(category acp.SessionConfigOptionCategory) bool { return category == "model_config" },
		SessionMissing:  cursorMissingSession,
		ClassifyText:    classifyCursorText,
		Private:         privateProtocol{},
		Catalog: &acpclient.CatalogProbe{
			Method: "cursor/list_available_models", Decode: decodeModelCatalog,
			// A cold request initializes backend services before fetching models.
			Timeout: 15 * time.Second,
		},
		ParameterizedModelPicker: true,
		Authentication: acpclient.Authentication{
			Disabled: c.apiKey != "", Method: "cursor_login", RetireOnLogout: true,
			LogoutFallback: func(ctx context.Context) error {
				return c.runCommandTo(ctx, c.opts.Environment, "logout", 64<<10, io.Discard)
			},
		},
	}
	if c.usage != nil {
		protocol.CapturePromptJournal = c.captureUsageJournal
	}
	return protocol
}

func cursorMissingSession(err *acp.RequestError, id acp.SessionId) bool {
	details, _ := err.Data.(map[string]any)
	return err.Code == -32602 && details["message"] == fmt.Sprintf("Session %q not found", id)
}

var cursorErrorClass = regexp.MustCompile(`^[a-zA-Z0-9_$]+$`)

// Cursor often omits its version in initialize. Classify only whole native frames.
func classifyCursorText(version, text string) acpclient.TextClass {
	// Cursor can finish with end_turn after emitting an in-band refusal.
	const rejected = "\n\nError: [unauthenticated] Backend rejected authentication."
	const hint = " Verify this is a User API Key for the same endpoint/environment, then rerun with --debug for request-level auth logs."
	switch text {
	case "\n\nPlease sign in to continue", rejected, rejected + hint:
		return acpclient.TextAuthenticationLost
	case "\n\nUpgrade your plan to continue", "\n\nAdd a payment method to continue", "\n\nCheck your settings to continue":
		return acpclient.TextProviderRefusal
	}
	if detail, ok := strings.CutPrefix(text, "\n\nError: RetriableError: "); ok && detail != "" && !strings.ContainsAny(detail, "\r\n") {
		return acpclient.TextProviderFailure
	}
	if version != observedVersion {
		return acpclient.TextAnswer
	}
	if suffix, ok := strings.CutPrefix(text, rejected); ok && !strings.ContainsAny(suffix, "\r\n") {
		return acpclient.TextAuthenticationLost
	}
	if detail, ok := strings.CutPrefix(strings.TrimSpace(text), "Error: "); ok {
		if name, rest, hasClass := strings.Cut(detail, ": "); hasClass && cursorErrorClass.MatchString(name) {
			detail = rest
		}
		if detail == "WritableIterable is closed" {
			return acpclient.TextNoise
		}
	}
	return acpclient.TextAnswer
}

// Cursor marks completed calls as successful on the wire even when their
// result records a refusal or an error. Do not infer failure from prose.
func normalizeCursorFields(kind *acp.ToolKind, meta *map[string]any, input, output any, status *acp.ToolCallStatus) {
	if kind != nil && *kind == acp.ToolKindSearch {
		fields, _ := input.(map[string]any)
		// Semantic code search already uses query. Only a web search emits
		// searchTerm, independently of the localized, dynamic title.
		if term, ok := fields["searchTerm"].(string); ok && fields["query"] == nil && fields["toolName"] == nil && fields["command"] == nil {
			if *meta == nil {
				*meta = make(map[string]any)
			}
			(*meta)[acpmeta.ToolNameKey] = "web_search"
			fields["query"] = term
			delete(fields, "searchTerm")
		}
	}
	if status == nil || *status != acp.ToolCallStatusCompleted {
		return
	}
	result, _ := output.(map[string]any)
	message, _ := result["error"].(string)
	detail, _ := result["error"].(map[string]any)
	if result["rejected"] == true || result["permissionDenied"] == true || message != "" || len(detail) != 0 {
		*status = acp.ToolCallStatusFailed
	}
}

func normalizeCursorTool(update *acp.SessionUpdate) {
	var blocks []acp.ToolCallContent
	if call := update.ToolCall; call != nil {
		normalizeCursorFields(&call.Kind, &call.Meta, call.RawInput, call.RawOutput, &call.Status)
		blocks = call.Content
	} else if change := update.ToolCallUpdate; change != nil {
		normalizeCursorFields(change.Kind, &change.Meta, change.RawInput, change.RawOutput, change.Status)
		blocks = change.Content
	}
	// Only Cursor's explicit null-device marker makes the following path header
	// synthetic. A missing old body can also describe an edit with no changes.
	for _, block := range blocks {
		diff := block.Diff
		if diff == nil {
			continue
		}
		if diff.OldText == nil {
			diff.OldText = acp.Ptr("")
		} else if *diff.OldText == "-- /dev/null" {
			diff.OldText = nil
			if strings.HasPrefix(diff.NewText, "++ b/") {
				_, diff.NewText, _ = strings.Cut(diff.NewText, "\n")
			}
		}
	}
}
