package standardacp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
)

type grokLogin struct {
	// Key is a login token scoped to one issuer.
	Key string `json:"key"`
	// User identifies the billing subject of the xAI request.
	User string `json:"user_id"`
	// Expiry is optional on the original xAI grant.
	Expiry string `json:"expires_at"`
}

func (g grokLogin) fresh(cursor bool) bool {
	if g.Key == "" {
		return false
	}
	if g.Expiry == "" {
		return !cursor
	}
	margin := 5 * time.Minute
	if cursor {
		margin *= 2
	}
	exp, err := time.Parse(time.RFC3339, g.Expiry)
	return err == nil && exp.After(time.Now().Add(margin))
}

func (r *usageReader) grok(ctx context.Context) (acpmeta.AccountUsage, error) {
	var empty acpmeta.AccountUsage
	if r.env("GROK_API_KEY") != "" || r.env("XAI_API_KEY") != "" || r.env("GROK_CLI_CHAT_PROXY_BASE_URL") != "" || r.env("GROK_BASE_URL") != "" {
		return empty, acp.NewMethodNotFound(acpmeta.AccountUsageMethod)
	}
	var credentials map[string]grokLogin
	if err := profileJSON(r.root("GROK_HOME", ".grok"), "auth.json", &credentials); err != nil {
		return empty, err
	}
	const issuer = "https://auth.x.ai"
	if login := credentials[issuer]; login.fresh(false) {
		return r.grokBilling(ctx, login)
	}
	var selected grokLogin
	hasLogin := credentials[issuer].Key != "" || credentials["cursor::session"].Key != ""
	for key, login := range credentials {
		if !strings.HasPrefix(key, issuer+"::") || login.Key == "" {
			continue
		}
		hasLogin = true
		if !login.fresh(false) {
			continue
		}
		// Do not select an arbitrary account if multiple sub-logins are fresh.
		if selected.Key != "" {
			return empty, errQuotaUnavailable
		}
		selected = login
	}
	if selected.Key != "" {
		return r.grokBilling(ctx, selected)
	}
	if credentials["cursor::session"].fresh(true) {
		return r.grokCommandUsage(ctx)
	}
	if hasLogin {
		return empty, errQuotaUnavailable
	}
	return empty, acp.NewAuthRequired(nil)
}

type grokAmount struct {
	// Value is in the same native units for the cap and the debit.
	Value *json.Number `json:"val"`
}

type grokBilling struct {
	// Percent is weekly credit consumption. Absence need not mean zero.
	Percent *float64 `json:"creditUsagePercent"`
	// Tier is the provider-issued plan identifier.
	Tier string `json:"subscriptionTier"`
	// Limit describes a separate monthly allowance.
	Limit grokAmount `json:"monthlyLimit"`
	// Used is a monetary amount and cannot be used as a percentage.
	Used grokAmount `json:"used"`
	// Cap is the discretionary spending ceiling.
	Cap grokAmount `json:"onDemandCap"`
	// Spend is separate on-demand consumption.
	Spend grokAmount `json:"onDemandUsed"`
	// Balance distinguishes free and prepaid account shapes.
	Balance grokAmount `json:"prepaidBalance"`
	// Start is the active billing period's start.
	Start string `json:"billingPeriodStart"`
	// End is the reset fallback when the period object is absent.
	End string `json:"billingPeriodEnd"`
	// Period can establish an explicitly bounded weekly cycle.
	Period struct {
		// Type names the native meter.
		Type string `json:"type"`
		// Start is the current meter's start.
		Start string `json:"start"`
		// End is the current meter's reset.
		End string `json:"end"`
	} `json:"currentPeriod"`
}

func (g grokBilling) reset() string {
	if g.Period.End != "" {
		return g.Period.End
	}
	return g.End
}

func (g grokBilling) monthly() *acpmeta.AccountUsageWindow {
	limit, ok := quotaNumber(g.Limit.Value)
	used, valid := quotaNumber(g.Used.Value)
	if !ok || limit <= 0 || !valid {
		return nil
	}
	return acp.Ptr(usedWindow("monthly", 2592000, 100*used/limit, g.reset()))
}

// Some paid plans omit a weekly zero. A free plan, hidden usage or a
// mismatched billing period does not prove an unused allowance.
func (g grokBilling) confirmsZero() bool {
	tier := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(g.Tier)), "subscription_tier_")
	if tier == "" || tier == "free" || g.Period.Type != "USAGE_PERIOD_TYPE_WEEKLY" || g.monthly() != nil {
		return false
	}
	start, end := quotaReset(g.Start), quotaReset(g.End)
	from, to := quotaReset(g.Period.Start), quotaReset(g.Period.End)
	if start == nil || end == nil || from == nil || to == nil || *start != *from || *end != *to || *start >= *end {
		return false
	}
	for _, value := range []*json.Number{g.Used.Value, g.Spend.Value} {
		if v, ok := quotaNumber(value); ok && v > 0 {
			return false
		}
	}
	if cap, ok := quotaNumber(g.Cap.Value); ok && cap == 0 {
		return true
	}
	for _, field := range []grokAmount{g.Limit, g.Used, g.Spend, g.Balance} {
		if v, ok := quotaNumber(field.Value); ok && v == 0 {
			return false
		}
	}
	return true
}

func (r *usageReader) grokBilling(ctx context.Context, login grokLogin) (acpmeta.AccountUsage, error) {
	headers := http.Header{}
	headers.Set("X-XAI-Token-Auth", "xai-grok-cli")
	if login.User != "" {
		headers.Set("x-userid", login.User)
	}
	var tier string
	for _, view := range []string{"?format=credits", ""} {
		raw, err := r.request(ctx, "https://cli-chat-proxy.grok.com/v1/billing"+view, login.Key, nil, headers)
		if err != nil {
			return acpmeta.AccountUsage{}, err
		}
		var reply struct {
			grokBilling
			// Config wraps billing on older installations.
			Config *grokBilling `json:"config"`
		}
		if json.Unmarshal(raw, &reply) != nil {
			return acpmeta.AccountUsage{}, errQuotaUnavailable
		}
		g := reply.grokBilling
		if reply.Config != nil {
			g = *reply.Config
		}
		if tier == "" {
			tier = strings.TrimSpace(g.Tier)
		}
		if view != "" {
			if g.Percent != nil && *g.Percent >= 0 {
				return grokWindow(tier, usedWindow("weekly", 604800, *g.Percent, g.reset()))
			}
			if g.Percent == nil && g.confirmsZero() {
				return grokWindow(tier, usedWindow("weekly", 604800, 0, g.reset()))
			}
		}
		if w := g.monthly(); w != nil {
			return grokWindow(tier, *w)
		}
	}
	return acpmeta.AccountUsage{}, errQuotaUnavailable
}

func grokWindow(plan string, w acpmeta.AccountUsageWindow) (acpmeta.AccountUsage, error) {
	u, err := quotaWindows("grok", w)
	u.PlanName = quotaPlanName(plan)
	return u, err
}

func (r *usageReader) grokCommandUsage(ctx context.Context) (acpmeta.AccountUsage, error) {
	var empty acpmeta.AccountUsage
	help, err := r.grokCommand(ctx, "--help")
	if err != nil {
		return empty, err
	}
	// An older binary can interpret positional arguments as a prompt.
	supported, commands := false, false
	for line := range strings.Lines(string(help)) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			commands = strings.EqualFold(strings.TrimSpace(line), "Commands:")
		} else if commands && strings.Fields(line)[0] == "usage" {
			supported = true
			break
		}
	}
	if !supported {
		return empty, acp.NewMethodNotFound(acpmeta.AccountUsageMethod)
	}
	raw, err := r.grokCommand(ctx, "usage", "--json")
	if err != nil {
		return empty, err
	}
	start, end := bytes.IndexByte(raw, '{'), bytes.LastIndexByte(raw, '}')
	var result struct {
		// Status confirms that the command returned a usage receipt.
		Status string `json:"status"`
		// Plan names the entitlement.
		Plan string `json:"plan"`
		// Period distinguishes monthly and weekly limits.
		Period string `json:"period"`
		// Percent is the reported share already spent.
		Percent *float64 `json:"usedPercent"`
		// Reset is an absolute timestamp, when available.
		Reset string `json:"resetsAt"`
	}
	if start < 0 || end <= start || json.Unmarshal(raw[start:end+1], &result) != nil || result.Status != "ok" || result.Percent == nil || *result.Percent < 0 {
		return empty, errQuotaUnavailable
	}
	switch strings.ToLower(strings.TrimSpace(result.Period)) {
	case "monthly":
		return grokWindow(result.Plan, usedWindow("monthly", 2592000, *result.Percent, result.Reset))
	case "weekly", "":
		return grokWindow(result.Plan, usedWindow("weekly", 604800, *result.Percent, result.Reset))
	}
	return empty, errQuotaUnavailable
}

func (r *usageReader) grokCommand(ctx context.Context, args ...string) ([]byte, error) {
	opts := r.options
	exe := opts.Executable
	if exe == "" {
		exe = "grok"
	}
	proc, err := agentclient.NewProcess(agentclient.ProcessSpec{Executable: exe, Args: append(slices.Clone(opts.PrefixArgs), args...), Env: opts.Environment, Dir: opts.WorkingDirectory, Redact: func(string) string { return "" }})
	if err != nil {
		return nil, errQuotaUnavailable
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = proc.Close(cleanup)
	}()
	if err := proc.Start(ctx); err != nil {
		return nil, errQuotaUnavailable
	}
	_ = proc.Stdin().Close()
	stdout := proc.Stdout()
	stop := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stop()
	raw, err := io.ReadAll(io.LimitReader(stdout, quotaLimit+1))
	if err != nil || len(raw) > quotaLimit {
		return nil, errQuotaUnavailable
	}
	exit, err := proc.Wait(ctx)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || exit.Code != 0 || exit.Err != nil {
		return nil, errQuotaUnavailable
	}
	return raw, nil
}
