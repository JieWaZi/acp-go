package codex_test

import (
	"os"
	"strings"
	"testing"

	"github.com/JieWaZi/acp-go/pkg/agentclient"
)

var quotaReplies = map[string]string{
	"quota_current": `{
		"ordinaryUsageAllowed":false,
		"rateLimits":{"planType":"promax","primary":{"usedPercent":31}},
		"rateLimitsByLimitId":{
			"codex":{"credits":{"hasCredits":true,"unlimited":false,"balance":12.34567890123456789},"primary":{"usedPercent":0,"windowDurationMins":300},
				"individualLimit":{"limit":"unlimited","unit":"credit","used":"0","remainingPercent":100,"resetsAt":999}},
			"extra":{"individualLimit":{"limit":"150.00","unit":"usd","used":"60.000000000000001","remainingPercent":60,"resetsAt":995}}
		},
		"rateLimitResetCredits":{"availableCount":0,"credits":[]}
	}`,
	"quota_legacy":   `{"rateLimits":{"planType":"plus","secondary":{"usedPercent":100}}}`,
	"quota_map_only": `{"ordinaryUsageAllowed":true,"rateLimitsByLimitId":{"codex":{"planType":"go"}}}`,
	"quota_empty":    `{"ordinaryUsageAllowed":null,"rateLimitsByLimitId":{}}`,
}

func TestCodexRateLimitReadPreservesPermissionAndSpendCaps(t *testing.T) {
	c, ctx, _, trace := newFixture(t, "quota_current", agentclient.HostCallbacks{})
	q, err := c.ReadAccountUsage(ctx)
	if err != nil || q.Available == nil || *q.Available || q.PlanName == nil || *q.PlanName != "promax" || len(q.Buckets) != 2 {
		t.Fatalf("account facts = %+v, err = %v", q, err)
	}
	if q.ResetCredits == nil || q.ResetCredits.AvailableCount == nil || *q.ResetCredits.AvailableCount != 0 || q.ResetCredits.Details == nil {
		t.Fatalf("reset credits = %+v", q.ResetCredits)
	}
	first, second := q.Buckets[0], q.Buckets[1]
	if first.ID != "codex" || first.Balance == nil || *first.Balance != "12.34567890123456789" || first.HasCredits == nil || !*first.HasCredits ||
		first.Unlimited == nil || *first.Unlimited || first.Extra == nil || first.Extra.Unlimited == nil ||
		!*first.Extra.Unlimited || first.Extra.Limit != nil || first.Extra.Used == nil || *first.Extra.Used != "0" ||
		len(first.Windows) != 2 || first.Windows[0].RemainingPercent != nil || first.Windows[1].UsedPercent == nil || *first.Windows[1].UsedPercent != 0 {
		t.Fatalf("credit state or uncapped placeholder leaked: %+v / %+v", first, first.Extra)
	}
	if e := second.Extra; e == nil || e.Unit == nil || *e.Unit != "usd" || e.Limit == nil || *e.Limit != "150.00" ||
		e.Used == nil || *e.Used != "60.000000000000001" || e.Unlimited == nil || *e.Unlimited {
		t.Fatalf("spend cap = %+v", e)
	}
	b, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(b)) {
		if strings.Contains(line, "account/rateLimits/read") && strings.Contains(line, `"params"`) {
			t.Fatalf("legacy servers require absent params: %s", line)
		}
	}
}

func TestCodexQuotaCompatibleViews(t *testing.T) {
	for _, mode := range []string{"quota_legacy", "quota_map_only", "quota_empty"} {
		t.Run(mode, func(t *testing.T) {
			c, ctx, _, _ := newFixture(t, mode, agentclient.HostCallbacks{})
			q, err := c.ReadAccountUsage(ctx)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "quota_legacy":
				if q.Available != nil || q.PlanName == nil || *q.PlanName != "plus" || len(q.Buckets) != 1 || q.Buckets[0].ID != "codex" {
					t.Fatalf("legacy read inferred availability or lost plan: %+v", q)
				}
			case "quota_map_only":
				if q.Available == nil || !*q.Available || q.PlanName == nil || *q.PlanName != "go" || len(q.Buckets) != 1 {
					t.Fatalf("map view: %+v", q)
				}
			case "quota_empty":
				if q.Available != nil || q.PlanName != nil || q.Buckets == nil || len(q.Buckets) != 0 {
					t.Fatalf("known empty view: %+v", q)
				}
			}
		})
	}
}
