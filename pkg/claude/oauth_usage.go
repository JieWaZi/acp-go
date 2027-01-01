package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

const oauthUsageURL = "https://api.anthropic.com/api/oauth/usage"

// readOAuthUsage is opt-in and never reads or refreshes credentials itself.
// The URL is independent of CLI launch options, including ANTHROPIC_BASE_URL.
func readOAuthUsage(ctx context.Context, readToken func(context.Context) (string, error)) (acpmeta.AccountUsage, error) {
	var empty acpmeta.AccountUsage
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	token, err := readToken(ctx)
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	if err != nil || strings.ContainsAny(token, "\r\n") {
		return empty, errors.New("Claude usage credential unavailable")
	}
	if token = strings.TrimSpace(token); token == "" {
		return empty, acp.NewMethodNotFound(acpmeta.AccountUsageMethod)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, oauthUsageURL, nil)
	if err != nil {
		return empty, errors.New("invalid Claude usage request")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("anthropic-beta", "oauth-2025-04-20")
	request.Header.Set("Accept", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return empty, ctx.Err()
		}
		return empty, errors.New("Claude usage transport failed")
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return empty, acp.NewAuthRequired(nil)
	case http.StatusForbidden:
		// Parse only stable denial facts. Provider messages may contain
		// account details and must never be forwarded to the client.
		var envelope struct {
			// Error is the OAuth endpoint's structured denial.
			Error struct {
				// Message can identify the missing OAuth scope.
				Message string `json:"message"`
				// Details distinguishes an organization without a subscription.
				Details struct {
					// Code is independent of the localized error message.
					Code string `json:"error_code"`
				} `json:"details"`
			} `json:"error"`
		}
		if json.NewDecoder(io.LimitReader(response.Body, 16<<10)).Decode(&envelope) == nil {
			if envelope.Error.Details.Code == "oauth_not_allowed_for_organization" {
				return acpmeta.AccountUsage{Available: acp.Ptr(false)}, nil
			}
			if strings.Contains(envelope.Error.Message, "user:profile") {
				return empty, acp.NewMethodNotFound(acpmeta.AccountUsageMethod)
			}
		}
		return empty, acp.NewAuthRequired(nil)
	case http.StatusTooManyRequests:
		return empty, acpmeta.NewAccountUsageRateLimit(response.Header.Get("Retry-After"), time.Now())
	}
	if response.StatusCode != http.StatusOK {
		return empty, fmt.Errorf("Claude usage returned HTTP %d", response.StatusCode)
	}
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	var data map[string]json.RawMessage
	if err != nil || len(body) > limit || json.Unmarshal(body, &data) != nil {
		return empty, errors.New("invalid Claude usage response")
	}
	return accountUsageMeters(data, false)
}
