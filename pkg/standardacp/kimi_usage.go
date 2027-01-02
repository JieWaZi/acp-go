package standardacp

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/pelletier/go-toml/v2"
)

const kimiManagedBase = "https://api.kimi.com/coding/v1"

func (r *usageReader) kimi(ctx context.Context) (acpmeta.AccountUsage, error) {
	var empty acpmeta.AccountUsage
	home := r.root("KIMI_CODE_HOME", ".kimi-code")
	raw, err := profileFile(home, "config.toml")
	if err != nil {
		return empty, err
	}
	defer clear(raw)
	var config struct {
		// Providers contains the managed login and any user-defined backends.
		Providers map[string]struct {
			// Base scopes the stored access token to the intended service.
			Base string `toml:"base_url"`
			// OAuth identifies the login issuer selected by Kimi.
			OAuth struct {
				// Host can select a separate credential store.
				Host string `toml:"oauth_host"`
			} `toml:"oauth"`
		} `toml:"providers"`
	}
	if len(raw) > 0 && toml.Unmarshal(raw, &config) != nil {
		return empty, errQuotaUnavailable
	}
	provider := config.Providers["managed:kimi-code"]
	base, issuer := r.env("KIMI_CODE_BASE_URL"), r.env("KIMI_CODE_OAUTH_HOST")
	if issuer == "" {
		issuer = r.env("KIMI_OAUTH_HOST")
	}
	if issuer == "" {
		issuer = provider.OAuth.Host
	}
	if base == "" {
		base = provider.Base
	}
	// Custom endpoints use separately scoped credentials. Do not send the
	// official token to a custom host or use an unrelated saved login.
	if base != "" && strings.TrimRight(base, "/") != kimiManagedBase ||
		issuer != "" && strings.TrimRight(issuer, "/") != "https://auth.kimi.com" ||
		r.env("KIMI_API_KEY") != "" || r.env("KIMI_MODEL_API_KEY") != "" || r.env("KIMI_BASE_URL") != "" || r.env("KIMI_MODEL_BASE_URL") != "" {
		return empty, acp.NewMethodNotFound(acpmeta.AccountUsageMethod)
	}
	var login struct {
		// Access is the managed CLI bearer token.
		Access string `json:"access_token"`
		// Expires is an absolute Unix timestamp in seconds.
		Expires int64 `json:"expires_at"`
	}
	if err := profileJSON(home, filepath.Join("credentials", "kimi-code.json"), &login); err != nil {
		return empty, err
	}
	if login.Access == "" {
		return empty, acp.NewAuthRequired(nil)
	}
	if login.Expires <= time.Now().Unix()+5 {
		return empty, errQuotaUnavailable
	}
	body, err := r.request(ctx, kimiManagedBase+"/usages", login.Access, nil, nil)
	if err != nil {
		return empty, err
	}
	return kimiWindows(body)
}

type kimiDetail struct {
	// Limit is the allowance in provider units.
	Limit *json.Number `json:"limit"`
	// Used is preferred when both measures are reported.
	Used *json.Number `json:"used"`
	// Remaining can substitute for the missing used amount.
	Remaining *json.Number `json:"remaining"`
	// ResetTime is the first generation reset timestamp.
	ResetTime string `json:"resetTime"`
	// ResetAt appears on other versions of the service.
	ResetAt string `json:"resetAt"`
}

func (d kimiDetail) window(kind string, seconds int64) *acpmeta.AccountUsageWindow {
	limit, ok := quotaNumber(d.Limit)
	if !ok || limit <= 0 {
		return nil
	}
	used, ok := quotaNumber(d.Used)
	if !ok {
		left, ok := quotaNumber(d.Remaining)
		if !ok || left > limit {
			return nil
		}
		used = limit - left
	}
	reset := d.ResetTime
	if reset == "" {
		reset = d.ResetAt
	}
	return acp.Ptr(usedWindow(kind, seconds, used/limit*100, reset))
}

type kimiRatio struct {
	// UsedRatio reports the fraction consumed by the entire pool.
	UsedRatio *json.Number `json:"used_ratio"`
	// ResetTime reports when this pool replenishes.
	ResetTime string `json:"reset_time"`
}

func (p *kimiRatio) window(kind string, seconds int64) *acpmeta.AccountUsageWindow {
	if p == nil {
		return nil
	}
	ratio, ok := quotaNumber(p.UsedRatio)
	if !ok {
		return nil
	}
	return acp.Ptr(usedWindow(kind, seconds, ratio*100, p.ResetTime))
}

func kimiWindows(body []byte) (acpmeta.AccountUsage, error) {
	var data struct {
		// Usage is the legacy weekly total, retained on some plans without a weekly limit.
		Usage kimiDetail `json:"usage"`
		// Limits are native short-window candidates.
		Limits []struct {
			// Window gives the duration and native time unit.
			Window struct {
				// Duration is the number of time units.
				Duration int64 `json:"duration"`
				// Unit is one of the native TIME_UNIT_* values.
				Unit string `json:"timeUnit"`
			} `json:"window"`
			// Detail contains the counts and reset time of this window.
			Detail kimiDetail `json:"detail"`
		} `json:"limits"`
		// Usages enumerates the limits enforced by the current plan.
		Usages map[string]*kimiRatio `json:"usages"`
	}
	if json.Unmarshal(body, &data) != nil {
		return acpmeta.AccountUsage{}, errQuotaUnavailable
	}
	var short *acpmeta.AccountUsageWindow
	for _, row := range data.Limits {
		seconds := row.Window.Duration
		if seconds < 0 || seconds > 31*86400 {
			continue
		}
		switch strings.TrimPrefix(strings.ToUpper(row.Window.Unit), "TIME_UNIT_") {
		case "SECOND", "SECONDS":
		case "MINUTE", "MINUTES", "":
			seconds *= 60
		case "HOUR", "HOURS":
			seconds *= 3600
		case "DAY", "DAYS":
			seconds *= 86400
		default:
			continue
		}
		if seconds == 0 {
			seconds = 18000
		}
		if seconds > 31*86400 || short != nil && math.Abs(float64(seconds-18000)) >= math.Abs(float64(*short.DurationSeconds-18000)) {
			continue
		}
		if w := row.Detail.window("session", seconds); w != nil {
			short = w
		}
	}
	rolling, week, month := data.Usages["limit_5h"], data.Usages["limit_7d"], data.Usages["limit_month_total"]
	if short == nil {
		short = rolling.window("session", 18000)
	}
	var weekly *acpmeta.AccountUsageWindow
	if week != nil || rolling == nil && month == nil {
		weekly = data.Usage.window("weekly", 604800)
		if weekly == nil {
			weekly = week.window("weekly", 604800)
		}
	}
	var windows []acpmeta.AccountUsageWindow
	for _, w := range []*acpmeta.AccountUsageWindow{short, weekly, month.window("monthly", 2592000)} {
		if w != nil {
			windows = append(windows, *w)
		}
	}
	return quotaWindows("kimi", windows...)
}
