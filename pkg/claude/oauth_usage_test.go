package claude_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/claude"
)

type usageTransport func(*http.Request) (*http.Response, error)

func (fn usageTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

// These tests run serially and intercept the standard transport before constructing
// the client. No credentials or network resources are required.
func mockUsage(t *testing.T, transport usageTransport) {
	t.Helper()
	old := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = old })
}

const mixedUsageMeters = `{
 "five_hour":{"used_percentage":0,"resets_at":1793750400000},
 "seven_day":{"utilization":102,"resets_at":"1793750400"},
 "model_scoped":[{"display_name":"Opus","used_percentage":23.5,"resets_at":"2026-11-04T00:00:00Z"},{"utilization":"broken"}],
 "limits":[{"kind":"weekly_scoped","percent":9,"scope":{"model":{"display_name":"Fable"}}},{"kind":"weekly_scoped","percent":false}],
 "seven_day_opus":{"utilization":12},
 "fable_seven_day":{"utilization":17},
 "spend":{"enabled":true,"limit":{"amount_minor":200},"used":{"amount_minor":50}},
 "extra_usage":{"monthly_limit":"broken"}
}`

func TestClaudeUsageMetersAcrossControlAndOAuth(t *testing.T) {
	for _, mode := range []string{"mixed-usage", "unsupported-usage"} {
		t.Run(mode, func(t *testing.T) {
			mockUsage(t, func(*http.Request) (*http.Response, error) {
				if mode == "mixed-usage" {
					t.Fatal("native usage unexpectedly requested OAuth")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(mixedUsageMeters))}, nil
			})
			client, _, ctx := startClientMode(t, agentclient.HostCallbacks{}, mode, func(o *claude.Options) {
				o.ReadUsageToken = func(context.Context) (string, error) { return "fixture", nil }
			})
			u, err := client.ReadAccountUsage(ctx)
			if err != nil || u.PlanName == nil || *u.PlanName != "max" || len(u.Buckets) != 2 || len(u.ModelBuckets) != 2 ||
				len(u.Buckets[0].Windows) != 2 || len(u.Buckets[1].Windows) != 1 {
				t.Fatalf("lost or duplicated windows: %+v %v", u, err)
			}
			for i, w := range u.Buckets[0].Windows {
				if w.UsedPercent == nil || *w.UsedPercent != []float64{0, 100}[i] || w.ResetAtUnixSeconds == nil || *w.ResetAtUnixSeconds != 1793750400 {
					t.Fatalf("wrong main window: %+v", w)
				}
			}
			models := map[string]float64{}
			for _, m := range u.ModelBuckets {
				if m.Name == nil || len(m.Windows) != 1 || m.Windows[0].UsedPercent == nil {
					t.Fatalf("bad model: %+v", m)
				}
				models[*m.Name] = *m.Windows[0].UsedPercent
			}
			extra := u.Buckets[1].Windows[0].UsedPercent
			if models["Opus"] != 23.5 || models["Fable"] != 9 || extra == nil || *extra != 25 {
				t.Fatalf("models: %+v, extra: %+v", models, u.Buckets[1])
			}
		})
	}
}

func TestClaudeUsageNoPlaceholderAllowance(t *testing.T) {
	for _, payload := range []string{
		`{"extra_usage":{"is_enabled":true,"monthly_limit":null,"utilization":0}}`,
		`{"spend":{"enabled":true,"percent":0,"limit":{"amount_minor":0}}}`,
	} {
		mockUsage(t, func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload))}, nil
		})
		client, _, ctx := startClientMode(t, agentclient.HostCallbacks{}, "unsupported-usage", func(o *claude.Options) {
			o.ReadUsageToken = func(context.Context) (string, error) { return "fixture", nil }
		})
		u, err := client.ReadAccountUsage(ctx)
		if err != nil || len(u.Buckets) != 1 || u.Buckets[0].Extra == nil || len(u.Buckets[0].Windows) != 0 {
			t.Errorf("invented an allowance from a missing or zero cap: %+v, %v", u, err)
		}
	}
}

func TestClaudeLegacyUsageOAuth(t *testing.T) {
	var reads, calls int
	mockUsage(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodGet || r.URL.String() != "https://api.anthropic.com/api/oauth/usage" ||
			r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("anthropic-beta") != "oauth-2025-04-20" || r.Header.Get("Accept") != "application/json" {
			t.Fatal("unexpected usage request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{
			"five_hour":{"utilization":0,"resets_at":"2026-11-04T00:00:00Z"},
			"seven_day":{"used_percentage":51.5,"resets_at":1793750400000},
			"fable_weekly":{"utilization":7},
			"limits":[{"kind":"weekly_scoped","percent":32,"scope":{"model":{"display_name":"Fable"}},"resets_at":"1793750400"}],
			"extra_usage":{"is_enabled":true,"monthly_limit":100,"used_credits":25,"currency":"USD","utilization":25}
		}`))}, nil
	})
	client, _, ctx := startClientMode(t, agentclient.HostCallbacks{}, "unsupported-usage", func(o *claude.Options) {
		o.Environment = append(o.Environment, "ANTHROPIC_BASE_URL=http://127.0.0.1:1")
		o.ReadUsageToken = func(context.Context) (string, error) { reads++; return "fixture", nil }
	})
	got, err := client.ReadAccountUsage(ctx)
	if err != nil || reads != 1 || calls != 1 || got.PlanName == nil || *got.PlanName != "max" || got.Available == nil || !*got.Available ||
		len(got.Buckets) != 2 || len(got.Buckets[0].Windows) != 2 || len(got.ModelBuckets) != 1 {
		t.Fatalf("usage = %+v, %v; reads=%d calls=%d", got, err, reads, calls)
	}
	windows, model, extra := got.Buckets[0].Windows, got.ModelBuckets[0], got.Buckets[1].Extra
	if *windows[0].UsedPercent != 0 || *windows[1].UsedPercent != 51.5 || *windows[0].ResetAtUnixSeconds != 1793750400 || *windows[1].ResetAtUnixSeconds != 1793750400 ||
		*model.Name != "Fable" || *model.Windows[0].UsedPercent != 32 || *model.Windows[0].ResetAtUnixSeconds != 1793750400 || extra == nil || extra.Used.String() != "25" {
		t.Fatalf("windows=%+v model=%+v extra=%+v", windows, model, extra)
	}
}

func TestClaudeUsageDoesNotReadOAuthOnOtherResponses(t *testing.T) {
	mockUsage(t, func(*http.Request) (*http.Response, error) { t.Fatal("unexpected network request"); return nil, nil })
	for _, mode := range []string{"native-usage", "inapplicable-usage", "failed-usage", "rejected-usage", "external-usage", "api-key", "gateway"} {
		t.Run(mode, func(t *testing.T) {
			fixture := mode
			if mode == "api-key" || mode == "gateway" {
				fixture = "unsupported-usage"
			}
			client, _, ctx := startClientMode(t, agentclient.HostCallbacks{}, fixture, func(o *claude.Options) {
				if mode == "api-key" {
					o.Environment = append(o.Environment, "ANTHROPIC_API_KEY=fixture")
				}
				if mode == "gateway" {
					o.Environment = append(o.Environment, "ANTHROPIC_AUTH_TOKEN=fixture")
				}
				o.ReadUsageToken = func(context.Context) (string, error) { t.Fatal("unexpected credential read"); return "", nil }
			})
			_, err := client.ReadAccountUsage(ctx)
			if (err == nil) != (mode == "native-usage" || mode == "inapplicable-usage") {
				t.Fatalf("usage error = %v", err)
			}
		})
	}
}

func TestClaudeUsageRejectsRedirectAndRedactsErrors(t *testing.T) {
	const secret = "fixture-secret"
	for _, mode := range []string{"empty", "token-error", "invalid-header", "redirect", "transport", "unauthorized", "forbidden", "throttled", "missing-scope", "organization", "invalid-response", "oversize", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			mockUsage(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 || r.URL.Host != "api.anthropic.com" {
					t.Fatal("retried or followed redirect")
				}
				status, body := 200, secret
				header := http.Header{}
				switch mode {
				case "redirect":
					status = 307
					header.Set("Location", "https://example.invalid/"+secret)
				case "transport":
					return nil, errors.New(secret)
				case "unauthorized":
					status = 401
				case "throttled":
					status = 429
					header.Set("Retry-After", "650")
				case "forbidden":
					status = 403
				case "missing-scope":
					status, body = 403, `{"error":{"message":"user:profile fixture-secret"}}`
				case "organization":
					status, body = 403, `{"error":{"message":"fixture-secret","details":{"error_code":"oauth_not_allowed_for_organization"}}}`
				case "oversize":
					body = `{"five_hour":{"utilization":1}}` + strings.Repeat(" ", 1<<20)
				case "unknown":
					body = `{"unrecognized":{"utilization":1}}`
				}
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			client, _, ctx := startClientMode(t, agentclient.HostCallbacks{}, "unsupported-usage", func(o *claude.Options) {
				o.ReadUsageToken = func(context.Context) (string, error) {
					switch mode {
					case "empty":
						return "", nil
					case "token-error":
						return "", errors.New(secret)
					case "invalid-header":
						return secret + "\r\n", nil
					}
					return secret, nil
				}
			})
			usage, err := client.ReadAccountUsage(ctx)
			if mode == "organization" {
				if err != nil || usage.Available == nil || *usage.Available || len(usage.Buckets) > 0 || calls != 1 {
					t.Fatalf("organization refusal = %+v %v", usage, err)
				}
				return
			}
			if err == nil || strings.Contains(err.Error(), secret) {
				t.Fatalf("unexpected error = %v", err)
			}
			var throttle *acpmeta.AccountUsageRateLimit
			if mode == "throttled" && (!errors.As(err, &throttle) || throttle.RetryAfter != 650*time.Second) {
				t.Fatalf("lost retry time: %v", err)
			}
			var rpc *acp.RequestError
			if (mode == "unauthorized" || mode == "forbidden") && (!errors.As(err, &rpc) || rpc.Code != -32000) {
				t.Fatalf("expired login = %v", err)
			}
			if (mode == "empty" || mode == "missing-scope") && (!errors.As(err, &rpc) || rpc.Code != -32601) {
				t.Fatalf("empty credential = %v", err)
			}
			noRequest := mode == "empty" || mode == "token-error" || mode == "invalid-header"
			if (calls == 0) != noRequest {
				t.Fatalf("calls = %d", calls)
			}
		})
	}
}

func TestClaudeUsageNormalizesSpendObservations(t *testing.T) {
	for _, tc := range []struct {
		// Name describes the source of the percentage.
		Name string
		// Payload is an OAuth usage response.
		Payload string
		// Want is utilization in percentage points.
		Want float64
	}{
		{"legacy fraction", `{"extra_usage":{"is_enabled":true,"monthly_limit":10000,"used_credits":1250,"utilization":0.125}}`, 12.5},
		{"legacy zero", `{"extra_usage":{"is_enabled":true,"monthly_limit":10000,"used_credits":0}}`, 0},
		{"cap only", `{"spend":{"enabled":true,"used":{"amount_minor":1000,"currency":"EUR","exponent":3},"cap":{"money":{"amount_minor":400,"currency":"EUR","exponent":2}}}}`, 25},
		{"reported percent", `{"spend":{"enabled":true,"percent":20,"used":{"amount_minor":100},"limit":{"amount_minor":400}}}`, 20},
		{"over allowance", `{"extra_usage":{"monthly_limit":100,"used_credits":101}}`, 100},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			mockUsage(t, func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.Payload))}, nil
			})
			client, _, ctx := startClientMode(t, agentclient.HostCallbacks{}, "unsupported-usage", func(o *claude.Options) {
				o.ReadUsageToken = func(context.Context) (string, error) { return "fixture", nil }
			})
			u, err := client.ReadAccountUsage(ctx)
			if err != nil || len(u.Buckets) != 1 || len(u.Buckets[0].Windows) != 1 {
				t.Fatalf("lost allowance: %+v %v", u, err)
			}
			if got := u.Buckets[0].Windows[0].UsedPercent; got == nil || *got != tc.Want {
				t.Fatalf("used percent %v, want %v", got, tc.Want)
			}
		})
	}
}

func TestClaudeUsageMonthlySpend(t *testing.T) {
	mockUsage(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{
			"spend":{"enabled":true,"percent":12.5,"used":{"amount_minor":1250,"currency":"EUR"},"cap":{"money":{"amount_minor":10000,"currency":"EUR"}}},
			"extra_usage":{"monthly_limit":10000,"used_credits":1250}
		}`))}, nil
	})
	client, _, ctx := startClientMode(t, agentclient.HostCallbacks{}, "unsupported-usage", func(o *claude.Options) {
		o.ReadUsageToken = func(context.Context) (string, error) { return "fixture", nil }
	})
	usage, err := client.ReadAccountUsage(ctx)
	if err != nil || len(usage.Buckets) != 1 || len(usage.Buckets[0].Windows) != 1 {
		t.Fatalf("usage = %+v, %v", usage, err)
	}
	extra := usage.Buckets[0].Extra
	if extra == nil || *extra.Unit != "amount_minor" || *extra.Currency != "EUR" || extra.Used.String() != "1250" || extra.Limit.String() != "10000" || *usage.Buckets[0].Windows[0].UsedPercent != 12.5 {
		t.Fatalf("extra = %+v", extra)
	}
}

func TestClaudeOAuthCancellationBeforeDispatch(t *testing.T) {
	mockUsage(t, func(*http.Request) (*http.Response, error) { t.Fatal("dispatched after cancellation"); return nil, nil })
	var cancel context.CancelFunc
	client, _, ctx := startClientMode(t, agentclient.HostCallbacks{}, "unsupported-usage", func(o *claude.Options) {
		o.ReadUsageToken = func(ctx context.Context) (string, error) {
			cancel()
			<-ctx.Done()
			return "fixture", nil
		}
	})
	ctx, cancel = context.WithCancel(ctx)
	defer cancel()
	if _, err := client.ReadAccountUsage(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation = %v", err)
	}
}
