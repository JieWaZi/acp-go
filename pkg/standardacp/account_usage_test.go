package standardacp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	sqlite3 "github.com/ncruces/go-sqlite3"
)

type usageTransport func(*http.Request) (*http.Response, error)

func (f usageTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func usageResponse(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func usageFixture(t *testing.T, home, name, data string) {
	t.Helper()
	path := filepath.Join(home, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestKimiUsageDoesNotRestoreRemovedWeeklyLimit(t *testing.T) {
	home := t.TempDir()
	opts := Options{Provider: Kimi, Environment: []string{"KIMI_CODE_HOME=" + home, "HOME=" + t.TempDir()}}
	usageFixture(t, home, "credentials/kimi-code.json", `{"access_token":"fixture-secret","expires_at":4102444800}`)
	transport := usageTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://api.kimi.com/coding/v1/usages" || r.Method != "GET" || r.Header.Get("Authorization") != "Bearer fixture-secret" {
			t.Fatal("incorrect credential or endpoint")
		}
		return usageResponse(200, `{"usage":{"used":9,"limit":10},"limits":[{"window":{"duration":1,"timeUnit":"HOUR"},"detail":{"limit":5,"used":2}},{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":{"limit":"500","remaining":375,"resetTime":"2030-01-01T00:00:00Z"}}],"usages":{"limit_5h":{"used_ratio":0.25},"limit_month_total":{"used_ratio":"0.75"},"limit_month_code":{"used_ratio":0.2}}}`)
	})
	u, err := readAccountUsage(t.Context(), opts, transport)
	if err != nil || len(u.Buckets) != 1 || len(u.Buckets[0].Windows) != 2 {
		t.Fatalf("usage=%+v err=%v", u, err)
	}
	w := u.Buckets[0].Windows
	if *w[0].DurationSeconds != 18000 || *w[0].UsedPercent != 25 || *w[0].ResetAtUnixSeconds != 1893456000 || *w[1].UsedPercent != 75 || *w[1].DurationSeconds != 2592000 {
		t.Fatalf("wrong windows: %+v", w)
	}
	for _, config := range []string{`[providers."managed:kimi-code"]
base_url = "https://example.org/coding/v1"`, `[providers."managed:kimi-code".oauth]
oauth_host = "https://example.org"`} {
		usageFixture(t, home, "config.toml", config)
		assertUsageOffline(t, opts)
	}
	usageFixture(t, home, "config.toml", "")
	usageFixture(t, home, "credentials/kimi-code.json", `{"access_token":"old","expires_at":12}`)
	assertUsageOffline(t, opts)
}

func TestGeminiUsageProjectAndBuckets(t *testing.T) {
	home := t.TempDir()
	opts := Options{Provider: Gemini, Environment: []string{"GEMINI_CLI_HOME=" + home, "HOME=" + t.TempDir()}}
	usageFixture(t, home, ".gemini/oauth_creds.json", `{"access_token":"fixture-secret","expiry_date":4102444800000}`)
	n := 0
	u, err := readAccountUsage(t.Context(), opts, usageTransport(func(r *http.Request) (*http.Response, error) {
		n++
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer fixture-secret" || r.URL.Host != "cloudcode-pa.googleapis.com" {
			t.Fatal("incorrect Gemini transport")
		}
		if n == 1 && r.URL.Path == "/v1internal:loadCodeAssist" && strings.Contains(string(body), "GEMINI_CLI") {
			return usageResponse(200, `{"cloudaicompanionProject":"quota-project","currentTier":{"name":"Pro"}}`)
		}
		if n != 2 || r.URL.Path != "/v1internal:retrieveUserQuota" || string(body) != `{"project":"quota-project"}` {
			t.Fatal("project from the selected login required")
		}
		return usageResponse(200, `{"buckets":[{"modelId":"gemini-3.1-pro-preview","remainingFraction":0.75,"resetTime":"2030-01-01T00:00:00Z"},{"modelId":"gemini-3.1-pro","remainingFraction":0.75,"resetTime":"2030-01-01T00:00:00Z"},{"modelId":"gemini-flash","remainingFraction":0,"resetTime":"2030-01-02T00:00:00Z"},{"modelId":"missing"},{"modelId":"bad","remainingFraction":-1}]}`)
	}))
	if err != nil || n != 2 || u.PlanName == nil || *u.PlanName != "Pro" || len(u.ModelBuckets) != 2 || u.ModelBuckets[0].ID != "gemini-3.1-pro" || *u.ModelBuckets[0].Windows[0].RemainingPercent != 75 || *u.ModelBuckets[1].Windows[0].RemainingPercent != 0 {
		t.Fatalf("usage=%+v err=%v", u, err)
	}
	usageFixture(t, home, ".gemini/settings.json", `{"security":{"auth":{"selectedType":"gemini-api-key"}}}`)
	assertUsageOffline(t, opts)
}

func TestOpenCodeGoCredentialAndPeriods(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "opencode")
	opts := Options{Provider: OpenCode, Environment: []string{"XDG_DATA_HOME=" + home, "OPENCODE_API_KEY=unrelated"}}
	usageFixture(t, home, "opencode/auth.json", `{"opencode-go":{"type":"api","key":"v1-secret"},"openai":{"type":"api","key":"other"}}`)
	check := func(key, org string) {
		t.Helper()
		u, err := readAccountUsage(t.Context(), opts, usageTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://opencode.ai/zen/go/v1/usage" || r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("x-opencode-org-id") != org {
				t.Fatal("wrong source, endpoint or organization")
			}
			return usageResponse(200, `{"usage":{"rolling":{"percent":0},"weekly":{"percent":25,"resetsAt":"2030-01-01T00:00:00Z"},"monthly":{"percent":99.5}}}`)
		}))
		if err != nil || len(u.Buckets) != 1 || len(u.Buckets[0].Windows) != 3 || *u.Buckets[0].Windows[1].UsedPercent != 25 || *u.Buckets[0].Windows[2].UsedPercent != 99.5 {
			t.Fatalf("usage=%+v err=%v", u, err)
		}
		data, _ := json.Marshal(u)
		if strings.Contains(string(data), "secret") || strings.Contains(string(data), "org-a") {
			t.Fatal("login leaked")
		}
	}
	check("v1-secret", "")
	db, err := sqlite3.Open(filepath.Join(dir, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(sql string) {
		t.Helper()
		if err := db.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE credential (id TEXT, integration_id TEXT, active INTEGER, time_created INTEGER, value TEXT);
	INSERT INTO credential VALUES ('old','opencode-go',0,20,'{"type":"key","key":"inactive"}'), ('new','opencode-go',1,10,'{"type":"key","key":"v2-secret"}'), ('console','opencode',1,10,'{"type":"oauth","access":"console-secret","metadata":{"orgID":"org-a","server":"https://console.opencode.ai"}}');`)
	check("v2-secret", "")
	opts.DetectedVersion = "opencode 1.2.20"
	check("v1-secret", "")
	opts.Environment = append(opts.Environment, `OPENCODE_AUTH_CONTENT={"opencode-go":{"type":"api","key":"inline-secret"}}`)
	check("inline-secret", "")
	opts.DetectedVersion = "v2.0.29"
	check("v2-secret", "")
	opts.Environment = opts.Environment[:1]
	exec(`UPDATE credential SET active=0 WHERE integration_id='opencode-go'`)
	check("console-secret", "org-a")
	opts.Environment = append(opts.Environment, "OPENCODE_API_KEY=selected-go")
	check("selected-go", "")
	exec(`UPDATE credential SET active=NULL WHERE id='new'`)
	check("v2-secret", "")
	opts.Environment = opts.Environment[:1]
	exec(`DELETE FROM credential WHERE integration_id='opencode-go'`)
	check("console-secret", "org-a")
	exec(`UPDATE credential SET value='{"type":"oauth","access":"other","metadata":{"orgID":"other","server":"https://wrong.example"}}'`)
	opts.Environment = opts.Environment[:1]
	assertUsageOffline(t, opts)
	exec(`DELETE FROM credential`)
	assertUsageOffline(t, opts)
}

func assertUsageOffline(t *testing.T, opts Options) {
	t.Helper()
	u, err := readAccountUsage(t.Context(), opts, usageTransport(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected network access"); return nil, nil }))
	if err == nil || len(u.Buckets)+len(u.ModelBuckets) > 0 {
		t.Fatal("unverified source accepted")
	}
}

func TestQuotaIgnoresUnrelatedAndOptionalFields(t *testing.T) {
	t.Run("Gemini keeps a valid project without a usable tier", func(t *testing.T) {
		home := t.TempDir()
		opts := Options{Provider: Gemini, Environment: []string{"GEMINI_CLI_HOME=" + home}}
		usageFixture(t, home, ".gemini/oauth_creds.json", `{"access_token":"fixture-secret"}`)
		u, err := readAccountUsage(t.Context(), opts, usageTransport(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, ":loadCodeAssist") {
				return usageResponse(200, `{"cloudaicompanionProject":"quota-project","currentTier":"unknown"}`)
			}
			return usageResponse(200, `{"buckets":[{"modelId":"gemini-flash","remainingFraction":0.25}]}`)
		}))
		if err != nil || u.PlanName != nil || len(u.ModelBuckets) != 1 {
			t.Fatalf("lost quota without tier: %+v, %v", u, err)
		}
	})
	t.Run("OpenCode reads only valid windows", func(t *testing.T) {
		opts := Options{Provider: OpenCode, DetectedVersion: "1.2.20", Environment: []string{"OPENCODE_API_KEY=selected-go"}}
		for _, extra := range []string{`"monthly":{"percent":"unsupported"}`, `"other":"unrelated"`, `"monthly":null`} {
			u, err := readAccountUsage(t.Context(), opts, usageTransport(func(*http.Request) (*http.Response, error) {
				return usageResponse(200, `{"usage":{"rolling":{"percent":0},"weekly":{"percent":15},"unused":null,`+extra+`}}`)
			}))
			if err != nil || len(u.Buckets) != 1 || len(u.Buckets[0].Windows) != 2 {
				t.Errorf("lost required windows for %s: %+v, %v", extra, u, err)
			}
		}
	})
}

func TestUsageTransportStopsRedirectsAndProtectsErrors(t *testing.T) {
	opts := Options{Provider: OpenCode, Environment: []string{`OPENCODE_AUTH_CONTENT={"opencode-go":{"type":"api","key":"fixture-secret"}}`}}
	for _, code := range []int{200, 302, 401, 403, 429, 503} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			calls := 0
			_, err := readAccountUsage(t.Context(), opts, usageTransport(func(*http.Request) (*http.Response, error) {
				calls++
				res, _ := usageResponse(code, `{"message":"fixture-secret"}`)
				res.Header.Set("Location", "https://example.com/")
				res.Header.Set("Retry-After", "310")
				return res, nil
			}))
			if calls != 1 || err == nil || strings.Contains(err.Error(), "fixture-secret") {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			var rate *acpmeta.AccountUsageRateLimit
			var auth *acp.RequestError
			if code == 429 && (!errors.As(err, &rate) || rate.RetryAfter != 310*time.Second) || code == 401 && (!errors.As(err, &auth) || auth.Code != -32000) {
				t.Errorf("unmapped denial %v", err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadAccountUsage(ctx, opts); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestGrokUsageSeparatesWeeklyAndMonthlyBudgets(t *testing.T) {
	home := t.TempDir()
	opts := Options{Provider: Grok, Environment: []string{"GROK_HOME=" + home}}
	usageFixture(t, home, "auth.json", `{"https://auth.x.ai::primary":{"key":"fixture-auth","user_id":"user-a"},"cursor::session":{"key":"different","expires_at":"2099-01-01T00:00:00Z"}}`)
	for _, tc := range []struct {
		// name describes the provider payload.
		name string
		// credits is the first billing response.
		credits string
		// fallback is returned only for the default billing view.
		fallback string
		// want is the reported consumption in percent.
		want float64
		// period is the expected window in seconds.
		period int64
	}{
		{"direct", `{"config":{"creditUsagePercent":17.5,"currentPeriod":{"end":"2030-01-01T00:00:00Z"}}}`, "", 17.5, 604800},
		{"monthly", `{"monthlyLimit":{"val":100},"used":{"val":"33"}}`, "", 33, 2592000},
		{"default monthly", `{"subscriptionTier":"paid"}`, `{"config":{"monthlyLimit":{"val":"50"},"used":{"val":10}}}`, 20, 2592000},
		{"confirmed zero", `{"subscriptionTier":"paid","currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2030-01-01T00:00:00Z","end":"2030-01-08T00:00:00Z"},"billingPeriodStart":"2030-01-01T00:00:00Z","billingPeriodEnd":"2030-01-08T00:00:00Z"}`, "", 0, 604800},
		{"free unknown", `{"subscriptionTier":"FREE"}`, `{"config":{"monthlyLimit":{"val":0},"used":{"val":1}}}`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			u, err := readAccountUsage(t.Context(), opts, usageTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Host != "cli-chat-proxy.grok.com" || r.Header.Get("X-XAI-Token-Auth") != "xai-grok-cli" || r.Header.Get("x-userid") != "user-a" || r.Header.Get("Authorization") != "Bearer fixture-auth" {
					t.Fatal("wrong issuer, login or endpoint")
				}
				if calls == 1 && r.URL.RequestURI() == "/v1/billing?format=credits" {
					return usageResponse(200, tc.credits)
				}
				if calls != 2 || r.URL.RequestURI() != "/v1/billing" || tc.fallback == "" {
					t.Fatal("unexpected extra billing read")
				}
				return usageResponse(200, tc.fallback)
			}))
			if tc.period == 0 {
				if err == nil && len(u.Buckets) > 0 {
					t.Fatal("unknown balance was synthesized")
				}
				return
			}
			if err != nil || len(u.Buckets) != 1 || len(u.Buckets[0].Windows) != 1 {
				t.Fatalf("usage=%+v err=%v", u, err)
			}
			w := u.Buckets[0].Windows[0]
			if *w.UsedPercent != tc.want || *w.DurationSeconds != tc.period {
				t.Error("wrong window")
			}
		})
	}
}

func TestGrokCursorLoginUsesOnlySupportedNativeCommand(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"legacy", "supported", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			home := t.TempDir()
			expiry := "2099-01-01T00:00:00Z"
			if scenario == "expired" {
				expiry = "2020-01-01T00:00:00Z"
			}
			usageFixture(t, home, "auth.json", `{"cursor::session":{"key":"cursor-credential","expires_at":"`+expiry+`"}}`)
			opts := Options{Provider: Grok, Environment: []string{"GROK_HOME=" + home, "GROK_FIXTURE=" + scenario}, WorkingDirectory: home, Executable: exe, PrefixArgs: []string{"-test.run=^TestGrokUsageProcess$", "--"}}
			u, err := readAccountUsage(t.Context(), opts, usageTransport(func(*http.Request) (*http.Response, error) {
				t.Fatal("cursor token used for xAI billing")
				return nil, nil
			}))
			if scenario == "supported" {
				if err != nil || len(u.Buckets) != 1 || *u.Buckets[0].Windows[0].UsedPercent != 40 || *u.Buckets[0].Windows[0].DurationSeconds != 2592000 || u.PlanName == nil || *u.PlanName != "Pro" {
					t.Fatalf("Grok CLI usage: %+v %v", u, err)
				}
			} else if _, stat := os.Stat(filepath.Join(home, "submitted")); err == nil || !os.IsNotExist(stat) {
				t.Fatalf("unsafe command launched: %v", err)
			}
		})
	}
}

func TestGrokUsageProcess(t *testing.T) {
	scenario := os.Getenv("GROK_FIXTURE")
	if scenario == "" {
		return
	}
	args := strings.Join(os.Args, " ")
	if strings.HasSuffix(args, " --help") {
		fmt.Println("Commands:\n  agent    Run agent\nOptions:\n  --usage   Print usage")
		if scenario == "supported" {
			fmt.Println("Commands:\n  usage    Show limits")
		}
		os.Exit(0)
	}
	_ = os.WriteFile("submitted", []byte("1"), 0600)
	if !strings.HasSuffix(args, " usage --json") {
		os.Exit(72)
	}
	fmt.Println("diagnostic\n" + `{"status":"ok","plan":"Pro","period":"monthly","usedPercent":40,"resetsAt":"2030-01-01T00:00:00Z"}`)
	os.Exit(0)
}

func TestUsageIgnoresInvalidProfileDataAndDefersExpiredLoginToCLI(t *testing.T) {
	for _, tc := range []struct {
		// provider selects the native login.
		provider Provider
		// file is the native credential file relative to HOME.
		file string
		// grant contains an expired, renewable login.
		grant string
	}{
		{Kimi, ".kimi-code/credentials/kimi-code.json", `{"access_token":"old","expires_at":10,"refresh_token":"owned-by-cli"}`},
		{Gemini, ".gemini/oauth_creds.json", `{"access_token":"old","expiry_date":10,"refresh_token":"owned-by-cli"}`},
		{Grok, ".grok/auth.json", `{"https://auth.x.ai":{"key":"old","expires_at":"2021-01-01T00:00:00Z"}}`},
	} {
		t.Run(string(tc.provider), func(t *testing.T) {
			home := t.TempDir()
			opts := Options{Provider: tc.provider, Environment: []string{"HOME=" + home}}
			for _, content := range []string{"", tc.grant} {
				usageFixture(t, home, tc.file, content)
				_, err := readAccountUsage(t.Context(), opts, usageTransport(func(*http.Request) (*http.Response, error) { t.Fatal("expired credentials sent"); return nil, nil }))
				if !errors.Is(err, errQuotaUnavailable) {
					t.Errorf("unconfirmed logout: %v", err)
				}
				data, err := os.ReadFile(filepath.Join(home, tc.file))
				if err != nil || string(data) != content {
					t.Fatal("profile modified")
				}
			}
		})
	}
}

func TestGeminiPoolLabelAndUnknownResponses(t *testing.T) {
	u, err := geminiBuckets([]byte(`[{"modelId":"gemini-3.1-pro","remainingFraction":0.6}]`))
	if err != nil || len(u.ModelBuckets) != 1 || u.ModelBuckets[0].Name == nil || *u.ModelBuckets[0].Name != "3.1 Pro" {
		t.Fatal("model label was not formatted")
	}
	for _, data := range []string{`[{"modelId":"gemini-3.1-pro","remainingFraction":0.6},`, `{"buckets":[{"modelId":" ","remainingFraction":0.6}]}`, `{"buckets":[{"modelId":"gemini-3","remainingFraction":null}]}`} {
		if _, err := geminiBuckets([]byte(data)); err == nil {
			t.Error("accepted unconfirmed quota")
		}
	}
}
