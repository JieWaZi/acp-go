package claude

import (
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/claude/protocol"
)

type usageWindow struct {
	// Name identifies a native model-scoped allowance.
	Name string `json:"display_name"`
	// Utilization is the legacy used percentage.
	Utilization *float64 `json:"utilization"`
	// UsedPercentage is the alternate legacy percentage field.
	UsedPercentage *float64 `json:"used_percentage"`
	// Percent is used by the newer limits array.
	Percent *float64 `json:"percent"`
	// ResetAt is an ISO timestamp or a Unix timestamp in seconds or milliseconds.
	ResetAt json.RawMessage `json:"resets_at"`
}

func (w *usageWindow) window(kind string) (acpmeta.AccountUsageWindow, bool) {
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
	if percent == nil {
		return acpmeta.AccountUsageWindow{}, false
	}
	reset := strings.TrimSpace(strings.Trim(string(w.ResetAt), `"`))
	window := acpmeta.AccountUsageWindow{Kind: kind, UsedPercent: acp.Ptr(min(100, max(0, *percent)))}
	switch {
	case kind == "five_hour":
		window.DurationSeconds = acp.Ptr(int64(5 * 3600))
	case kind == "seven_day" || strings.HasPrefix(kind, "seven_day_"):
		window.DurationSeconds = acp.Ptr(int64(7 * 24 * 3600))
	}
	if value, err := strconv.ParseFloat(reset, 64); err == nil && value >= 1 && value < 1e15 {
		if value > 10_000_000_000 {
			value /= 1000
		}
		window.ResetAtUnixSeconds = acp.Ptr(int64(value))
	} else if at, err := time.Parse(time.RFC3339Nano, reset); err == nil {
		window.ResetAtUnixSeconds = acp.Ptr(at.Unix())
	}
	return window, true
}

type usageMoney struct {
	// Amount is the provider's exact minor-unit observation.
	Amount *json.Number `json:"amount_minor"`
	// Currency names the unit of this amount when reported.
	Currency *string `json:"currency"`
	// Exponent counts decimal places of the minor unit, defaulting to two.
	Exponent *int `json:"exponent"`
}

func (m usageMoney) exponent() int {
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

type usageSpend struct {
	// Enabled reports whether the account can consume extra usage.
	Enabled *bool `json:"enabled"`
	// Percent is the reported share of the spending cap.
	Percent *float64 `json:"percent"`
	// Used is the current spending amount.
	Used usageMoney `json:"used"`
	// Limit is the direct spending cap.
	Limit usageMoney `json:"limit"`
	// Cap is the alternative nested spending cap.
	Cap struct {
		// Money carries the amount and currency of the cap.
		Money usageMoney `json:"money"`
	} `json:"cap"`
}

type usageLimit struct {
	// usageWindow contains the reported percentage and reset.
	usageWindow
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
}

// get_usage and the OAuth fallback can contain both current and legacy meters.
// Decode each independently so a malformed optional row cannot discard a plan.
func accountUsageMeters(fields map[string]json.RawMessage, allowNamed bool) (acpmeta.AccountUsage, error) {
	var usage acpmeta.AccountUsage
	models := map[string]bool{}
	addModel := func(name string, row *usageWindow) {
		name = strings.TrimSpace(name)
		key := strings.ToLower(name)
		if value, ok := row.window("seven_day"); ok && name != "" && !models[key] {
			usage.ModelBuckets = append(usage.ModelBuckets, acpmeta.AccountUsageBucket{Name: &name, Windows: []acpmeta.AccountUsageWindow{value}})
			models[key] = true
		}
	}
	for _, raw := range meterRows(fields["model_scoped"]) {
		if row := decodeOptional[usageWindow](raw); row != nil {
			addModel(row.Name, row)
		}
	}
	session := decodeOptional[usageWindow](fields["five_hour"])
	weekly := decodeOptional[usageWindow](fields["seven_day"])
	for _, raw := range meterRows(fields["limits"]) {
		row := decodeOptional[usageLimit](raw)
		if row == nil {
			continue
		}
		switch row.Kind {
		case "session":
			if _, ok := session.window("five_hour"); !ok {
				session = &row.usageWindow
			}
		case "weekly_all":
			if _, ok := weekly.window("seven_day"); !ok {
				weekly = &row.usageWindow
			}
		case "weekly_scoped":
			addModel(row.Scope.Model.Name, &row.usageWindow)
		}
	}
	for _, name := range []string{"fable_weekly", "fable_seven_day", "seven_day_fable"} {
		addModel("Fable", decodeOptional[usageWindow](fields[name]))
	}
	bucket := acpmeta.AccountUsageBucket{ID: "rate_limits"}
	add := func(kind string, row *usageWindow) {
		if value, ok := row.window(kind); ok {
			bucket.Windows = append(bucket.Windows, value)
		}
	}
	add("five_hour", session)
	add("seven_day", weekly)
	for _, kind := range slices.Sorted(maps.Keys(fields)) {
		if model, ok := strings.CutPrefix(kind, "seven_day_"); ok {
			if model != "" && !models[strings.ToLower(model)] {
				add(kind, decodeOptional[usageWindow](fields[kind]))
			}
			continue
		}
		// Only the native rate_limits object is a map of arbitrarily named windows.
		// The top-level OAuth response may contain unrelated measurements.
		if allowNamed {
			switch kind {
			case "five_hour", "seven_day", "fable_weekly", "fable_seven_day", "extra_usage", "spend", "limits", "model_scoped":
				continue
			}
			add(kind, decodeOptional[usageWindow](fields[kind]))
		}
	}
	if len(bucket.Windows) > 0 {
		usage.Buckets = append(usage.Buckets, bucket)
	}
	if extra := usageExtraBucket(decodeOptional[usageSpend](fields["spend"]), decodeOptional[protocol.ExtraUsage](fields["extra_usage"])); extra != nil {
		usage.Buckets = append(usage.Buckets, *extra)
	}
	if len(usage.Buckets) == 0 && len(usage.ModelBuckets) == 0 {
		return acpmeta.AccountUsage{}, errors.New("Claude usage returned no recognized allowance")
	}
	usage.Available = acp.Ptr(true)
	return usage, nil
}

func meterRows(raw json.RawMessage) []json.RawMessage {
	var rows []json.RawMessage
	if len(raw) > 0 && json.Unmarshal(raw, &rows) != nil {
		return nil
	}
	return rows
}

func positiveLimit(limit *json.Number) bool {
	if limit == nil {
		return false
	}
	n, err := limit.Float64()
	return err == nil && n > 0
}

// The provider can report both spend and extra_usage for the same allowance.
// Keep one observation and preserve native minor amounts without assuming USD.
func usageExtraBucket(spend *usageSpend, extra *protocol.ExtraUsage) *acpmeta.AccountUsageBucket {
	if spend != nil {
		if b := spend.bucket(); b != nil && (len(b.Windows) > 0 || extra == nil || !positiveLimit(extra.Limit)) {
			return b
		}
	}
	if extra == nil || (extra.Enabled == nil && extra.Limit == nil && extra.Used == nil && extra.Utilization == nil) {
		return nil
	}
	bucket := legacyExtraUsageBucket(*extra)
	return &bucket
}

func (spend *usageSpend) bucket() *acpmeta.AccountUsageBucket {
	limit := spend.Limit
	if !positiveLimit(limit.Amount) && spend.Cap.Money.Amount != nil {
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
	return nil
}

// Older extra_usage responses use both a fraction and percentage for the
// same field. Amounts in a common unit avoid misreading 0.25 as 0.25%.
func legacyExtraUsageBucket(row protocol.ExtraUsage) acpmeta.AccountUsageBucket {
	if utilization := spendPercentage(row.Used, row.Limit, 0); utilization != nil {
		row.Utilization = utilization
	}
	return extraUsageBucket(row)
}

func extraUsageBucket(row protocol.ExtraUsage) acpmeta.AccountUsageBucket {
	extra := acpmeta.AccountUsageBucket{ID: "extra_usage", Windows: []acpmeta.AccountUsageWindow{}, Extra: &acpmeta.AccountUsageExtra{
		Enabled: row.Enabled, Used: row.Used, Limit: row.Limit, Currency: row.Currency,
	}}
	// Zero utilization can be a placeholder for a seat with no spending cap.

	if row.Utilization != nil && positiveLimit(row.Limit) {
		extra.Windows = append(extra.Windows, acpmeta.AccountUsageWindow{Kind: "extra_usage", UsedPercent: acp.Ptr(min(100, max(0, *row.Utilization)))})
	}
	return extra
}
