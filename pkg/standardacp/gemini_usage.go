package standardacp

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

func (r *usageReader) gemini(ctx context.Context) (acpmeta.AccountUsage, error) {
	var empty acpmeta.AccountUsage
	home := filepath.Join(r.root("GEMINI_CLI_HOME", ""), ".gemini")
	var settings struct {
		// Security carries the CLI's selected authentication mode.
		Security struct {
			// Auth scopes the managed OAuth choice to this profile.
			Auth struct {
				// SelectedType can point at a non-subscription API backend.
				SelectedType string `json:"selectedType"`
			} `json:"auth"`
		} `json:"security"`
	}
	if err := profileJSON(home, "settings.json", &settings); err != nil {
		return empty, err
	}
	mode := settings.Security.Auth.SelectedType
	if mode == "" {
		mode = r.env("GEMINI_DEFAULT_AUTH_TYPE")
	}
	if mode != "" && mode != "oauth-personal" || mode == "" && (r.env("GEMINI_API_KEY") != "" || r.env("GOOGLE_API_KEY") != "" || strings.EqualFold(r.env("GOOGLE_GENAI_USE_VERTEXAI"), "true") || r.env("GOOGLE_APPLICATION_CREDENTIALS") != "") {
		return empty, acp.NewMethodNotFound(acpmeta.AccountUsageMethod)
	}
	var login struct {
		// Access is the CLI's current OAuth bearer.
		Access string `json:"access_token"`
		// Expiry is the UTC expiry in milliseconds, when reported.
		Expiry int64 `json:"expiry_date"`
	}
	if err := profileJSON(home, "oauth_creds.json", &login); err != nil {
		return empty, err
	}
	if login.Access == "" {
		return empty, acp.NewAuthRequired(nil)
	}
	if login.Expiry != 0 && login.Expiry <= time.Now().Add(5*time.Second).UnixMilli() {
		// A renewable grant is still logged in. The CLI owns token rotation.
		return empty, errQuotaUnavailable
	}
	const api = "https://cloudcode-pa.googleapis.com/v1internal:"
	raw, err := r.request(ctx, api+"loadCodeAssist", login.Access, []byte(`{"metadata":{"ideType":"GEMINI_CLI","pluginType":"GEMINI"}}`), nil)
	if err != nil {
		return empty, err
	}
	var project struct {
		// ID comes from this OAuth login, never the chat workspace.
		ID string `json:"cloudaicompanionProject"`
		// Tier is optional and independent of the project used to fetch quotas.
		Tier json.RawMessage `json:"currentTier"`
	}
	if json.Unmarshal(raw, &project) != nil || strings.TrimSpace(project.ID) == "" || len(project.ID) > 512 {
		return empty, errQuotaUnavailable
	}
	body, _ := json.Marshal(map[string]string{"project": project.ID})
	raw, err = r.request(ctx, api+"retrieveUserQuota", login.Access, body, nil)
	if err != nil {
		return empty, err
	}
	usage, err := geminiBuckets(raw)
	var tier struct {
		// Name is the provider's display name, when reported.
		Name string `json:"name"`
	}
	if err == nil && json.Unmarshal(project.Tier, &tier) == nil {
		usage.PlanName = quotaPlanName(tier.Name)
	}
	return usage, err
}

func geminiBuckets(raw []byte) (acpmeta.AccountUsage, error) {
	var envelope struct {
		// Buckets holds both shared and model-specific quota rows.
		Buckets []json.RawMessage `json:"buckets"`
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '[' {
		if json.Unmarshal(raw, &envelope.Buckets) != nil {
			return acpmeta.AccountUsage{}, errQuotaUnavailable
		}
	} else if json.Unmarshal(raw, &envelope) != nil {
		return acpmeta.AccountUsage{}, errQuotaUnavailable
	}
	if len(envelope.Buckets) > 512 {
		return acpmeta.AccountUsage{}, errQuotaUnavailable
	}
	var usage acpmeta.AccountUsage
	type pool struct {
		// fraction and reset together identify a repeated pool in a single reading.
		fraction float64
		// reset is the exact instant reported by the billing service.
		reset int64
	}
	seen := make(map[pool]int)
	for _, data := range envelope.Buckets {
		var b struct {
			// Model names the CLI model.
			Model string `json:"modelId"`
			// Fraction is remaining allowance, not consumption.
			Fraction *float64 `json:"remainingFraction"`
			// Reset is the provider's absolute reset time.
			Reset string `json:"resetTime"`
		}
		if json.Unmarshal(data, &b) != nil || strings.TrimSpace(b.Model) == "" || len(b.Model) > 128 || strings.ContainsAny(b.Model, "\r\n\x00") || b.Fraction == nil || *b.Fraction < 0 || *b.Fraction > 1 {
			continue
		}
		w := acpmeta.AccountUsageWindow{Kind: "model", RemainingPercent: acp.Ptr(*b.Fraction * 100), ResetAtUnixSeconds: quotaReset(b.Reset)}
		parts := strings.Split(strings.TrimPrefix(b.Model, "gemini-"), "-")
		for i, part := range parts {
			if len(part) != 0 && part[0] >= 'a' && part[0] <= 'z' {
				parts[i] = strings.ToUpper(part[:1]) + part[1:]
			}
		}
		row := acpmeta.AccountUsageBucket{ID: b.Model, Name: acp.Ptr(strings.Join(parts, " ")), Windows: []acpmeta.AccountUsageWindow{w}}
		if w.ResetAtUnixSeconds != nil {
			key := pool{*b.Fraction, *w.ResetAtUnixSeconds}
			if i, ok := seen[key]; ok {
				if len(b.Model) < len(usage.ModelBuckets[i].ID) {
					usage.ModelBuckets[i] = row
				}
				continue
			}
			seen[key] = len(usage.ModelBuckets)
		}
		usage.ModelBuckets = append(usage.ModelBuckets, row)
	}
	if len(usage.ModelBuckets) == 0 {
		return usage, errQuotaUnavailable
	}
	usage.Available = acp.Ptr(true)
	return usage, nil
}
