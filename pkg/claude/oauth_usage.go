package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/claude/protocol"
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
	var data oauthUsage
	if err != nil || len(body) > limit || json.Unmarshal(body, &data) != nil {
		return empty, errors.New("invalid Claude usage response")
	}
	return data.accountUsage()
}

type oauthWindow struct {
	// Utilization is the legacy used percentage.
	Utilization *float64 `json:"utilization"`
	// UsedPercentage is the alternate legacy percentage field.
	UsedPercentage *float64 `json:"used_percentage"`
	// Percent is used by the newer limits array.
	Percent *float64 `json:"percent"`
	// ResetAt is an ISO timestamp or a Unix timestamp in seconds or milliseconds.
	ResetAt json.RawMessage `json:"resets_at"`
}

func (w *oauthWindow) window(kind string) (acpmeta.AccountUsageWindow, bool) {
	if w == nil {
		return acpmeta.AccountUsageWindow{}, false
	}
	percent := w.Utilization
	if percent == nil {
		percent = w.UsedPercentage
	}
	if percent == nil {
		percent = w.Percent
	}
	if percent == nil || *percent < 0 || *percent > 100 {
		return acpmeta.AccountUsageWindow{}, false
	}
	reset := strings.Trim(string(w.ResetAt), `"`)
	window := quotaWindow(kind, protocol.QuotaWindow{Utilization: percent, ResetAt: &reset})
	if value, err := strconv.ParseInt(reset, 10, 64); err == nil && value > 0 {
		if value > 10_000_000_000 {
			value /= 1000
		}
		window.ResetAtUnixSeconds = &value
	}
	return window, true
}

type oauthMoney struct {
	// Amount is the provider's exact minor-unit observation.
	Amount *json.Number `json:"amount_minor"`
	// Currency names the unit of this amount when reported.
	Currency *string `json:"currency"`
	// Exponent counts decimal places of the minor unit, defaulting to two.
	Exponent *int `json:"exponent"`
}

func (m oauthMoney) exponent() int {
	if m.Exponent == nil {
		return 2
	}
	return *m.Exponent
}

// Only the ratio enters the display. Keep both provider amounts exact.
func spendPercentage(used, limit *json.Number, scale int) *float64 {
	if used == nil || limit == nil {
		return nil
	}
	u, err := used.Float64()
	if err != nil || u < 0 {
		return nil
	}
	l, err := limit.Float64()
	if err != nil || l <= 0 {
		return nil
	}
	return acp.Ptr(min(100, u*math.Pow10(scale)/l*100))
}

type oauthUsage struct {
	// FiveHour is the session allowance.
	FiveHour *oauthWindow `json:"five_hour"`
	// SevenDay is the account-wide weekly allowance.
	SevenDay *oauthWindow `json:"seven_day"`
	// Opus identifies the separate Opus weekly allowance.
	Opus *oauthWindow `json:"seven_day_opus"`
	// Sonnet identifies the separate Sonnet weekly allowance.
	Sonnet *oauthWindow `json:"seven_day_sonnet"`
	// OAuthApps is the legacy weekly allowance for OAuth applications.
	OAuthApps *oauthWindow `json:"seven_day_oauth_apps"`
	// FableWeekly is the legacy weekly Fable allowance.
	FableWeekly *oauthWindow `json:"fable_weekly"`
	// FableSevenDay is an alternate legacy Fable key.
	FableSevenDay *oauthWindow `json:"fable_seven_day"`
	// SevenDayFable is the model-suffixed Fable key.
	SevenDayFable *oauthWindow `json:"seven_day_fable"`
	// Extra is the optional overage allowance.
	Extra *protocol.ExtraUsage `json:"extra_usage"`
	// Spend is the newer overage meter, sometimes the only allowance reported.
	Spend struct {
		// Enabled reports whether the account can consume extra usage.
		Enabled *bool `json:"enabled"`
		// Percent is the reported share of the spending cap.
		Percent *float64 `json:"percent"`
		// Used is the current spending amount.
		Used oauthMoney `json:"used"`
		// Limit is the direct spending cap.
		Limit oauthMoney `json:"limit"`
		// Cap is the alternative nested spending cap.
		Cap struct {
			// Money carries the amount and currency of the cap.
			Money oauthMoney `json:"money"`
		} `json:"cap"`
	} `json:"spend"`
	// Limits carries the server's scoped and aggregate meters.
	Limits []struct {
		// oauthWindow contains the reported percentage and reset.
		oauthWindow
		// Kind identifies the meter independently of its label.
		Kind string `json:"kind"`
		// Scope distinguishes model-specific rows from unrelated surface limits.
		Scope struct {
			// Model contains the provider-issued label for this row.
			Model struct {
				// Name identifies the model in the provider's own terms.
				Name string `json:"display_name"`
			} `json:"model"`
		} `json:"scope"`
	} `json:"limits"`
}

func (data *oauthUsage) accountUsage() (acpmeta.AccountUsage, error) {
	var usage acpmeta.AccountUsage
	models := map[string]bool{}
	addModel := func(name string, row *oauthWindow) {
		key := strings.ToLower(name)
		if value, ok := row.window("seven_day"); ok && name != "" && !models[key] {
			usage.ModelBuckets = append(usage.ModelBuckets, acpmeta.AccountUsageBucket{Name: &name, Windows: []acpmeta.AccountUsageWindow{value}})
			models[key] = true
		}
	}
	for i := range data.Limits {
		row := &data.Limits[i]
		switch row.Kind {
		case "session":
			if _, ok := data.FiveHour.window("five_hour"); !ok {
				data.FiveHour = &row.oauthWindow
			}
		case "weekly_all":
			if _, ok := data.SevenDay.window("seven_day"); !ok {
				data.SevenDay = &row.oauthWindow
			}
		case "weekly_scoped":
			addModel(strings.TrimSpace(row.Scope.Model.Name), &row.oauthWindow)
		}
	}
	addModel("Fable", data.FableWeekly)
	addModel("Fable", data.FableSevenDay)
	addModel("Fable", data.SevenDayFable)
	bucket := acpmeta.AccountUsageBucket{ID: "rate_limits"}
	add := func(kind string, row *oauthWindow) {
		if value, ok := row.window(kind); ok {
			bucket.Windows = append(bucket.Windows, value)
		}
	}
	add("five_hour", data.FiveHour)
	add("seven_day", data.SevenDay)
	add("seven_day_oauth_apps", data.OAuthApps)
	if !models["opus"] {
		add("seven_day_opus", data.Opus)
	}
	if !models["sonnet"] {
		add("seven_day_sonnet", data.Sonnet)
	}
	if len(bucket.Windows) > 0 {
		usage.Buckets = append(usage.Buckets, bucket)
	}
	if extra := data.extraBucket(); extra != nil {
		usage.Buckets = append(usage.Buckets, *extra)
	}
	if len(usage.Buckets) == 0 && len(usage.ModelBuckets) == 0 {
		return acpmeta.AccountUsage{}, errors.New("Claude usage returned no recognized allowance")
	}
	usage.Available = acp.Ptr(true)
	return usage, nil
}

// The provider can report both spend and extra_usage for the same allowance.
// Keep one observation and preserve native minor amounts without assuming USD.
func (data *oauthUsage) extraBucket() *acpmeta.AccountUsageBucket {
	spend := data.Spend
	limit := spend.Limit
	if limit.Amount == nil {
		limit = spend.Cap.Money
	}
	if limit.Amount != nil {
		currency := limit.Currency
		if currency == nil {
			currency = spend.Used.Currency
		}
		if spend.Used.Currency != nil && *currency != *spend.Used.Currency {
			return nil
		}
		percent := spend.Percent
		if percent == nil {
			usedScale, limitScale := spend.Used.exponent(), limit.exponent()
			if usedScale >= 0 && usedScale <= 6 && limitScale >= 0 && limitScale <= 6 {
				percent = spendPercentage(spend.Used.Amount, limit.Amount, limitScale-usedScale)
			}
		}
		bucket := extraUsageBucket(protocol.ExtraUsage{
			Enabled: spend.Enabled, Used: spend.Used.Amount, Limit: limit.Amount, Currency: currency, Utilization: percent,
		})
		bucket.Extra.Unit = acp.Ptr("amount_minor")
		return &bucket
	}
	if data.Extra == nil || (data.Extra.Enabled == nil && data.Extra.Limit == nil && data.Extra.Used == nil && data.Extra.Utilization == nil) {
		return nil
	}
	bucket := legacyExtraUsageBucket(*data.Extra)
	return &bucket
}
