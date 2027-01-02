package standardacp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

func TestAntigravityUsageWindows(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	data := []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
 {"name":"Native","buckets":[
  {"id":"gemini-a","window":"5h","remaining_fraction":0.9},
  {"id":"gemini-b","window":"5h","remaining_fraction":0.125,"reset_time":"2026-01-01T04:00:00Z"},
  {"id":"gemini-c","window":"weekly","remaining_fraction":1,"reset_time":"2026-01-08T00:00:20Z"},
  {"id":"gemini-d","window":"weekly","remaining_fraction":0,"disabled":true},
  {"id":"gemini-e","window":"daily","remaining_fraction":0},
  {"id":"missing","window":"5h"}
 ]},
 {"buckets":[
  {"id":"3p-hour","window":"5h","remaining_fraction":0,"reset_time":"2026-01-01T01:30:00Z"},
  {"id":"3p-limit","window":"5h","remaining_fraction":0,"reset_time":"2026-01-01T03:00:00Z"},
  {"id":"gemini-argon-week","window":"weekly","remaining_fraction":1,"description":"active","reset_time":"2026-01-08T00:00:00Z"},
  {"id":"gemini-carbon-hour","window":"5h","remaining_fraction":1.01,"reset_time":"1970-01-01T00:00:00Z"}
 ]}
 ]}}}`)
	usage, err := parseAntigravityUsage(data, now)
	if err != nil || usage.Available == nil || !*usage.Available || usage.PlanName != nil || len(usage.Buckets) != 8 {
		t.Fatalf("groups: %+v %v", usage, err)
	}
	if usage.Buckets[0].ID != "gemini-a" || usage.Buckets[1].ID != "gemini-b" || *usage.Buckets[1].Name != "Native" {
		t.Fatal("independent native bucket IDs lost")
	}
	h, w := usage.Buckets[1].Windows[0], usage.Buckets[2].Windows[0]
	if h.Kind != "primary" || *h.DurationSeconds != 18000 || *h.UsedPercent != 87.5 || *h.RemainingPercent != 12.5 || *h.ResetAtUnixSeconds != now.Add(4*time.Hour).Unix() {
		t.Fatalf("binding 5h: %+v", h)
	}
	if w.Kind != "secondary" || *w.DurationSeconds != 604800 || *w.UsedPercent != 0 || w.ResetAtUnixSeconds != nil {
		t.Fatalf("untouched week: %+v", w)
	}
	if unknown := usage.Buckets[3].Windows[0]; unknown.Kind != "daily" || unknown.DurationSeconds != nil {
		t.Fatalf("unexpected duration: %+v", unknown)
	}
	if *usage.Buckets[4].Windows[0].UsedPercent != 100 || *usage.Buckets[5].Windows[0].ResetAtUnixSeconds != now.Add(3*time.Hour).Unix() {
		t.Fatal("exhausted pools lost")
	}
	if usage.Buckets[6].ID != "gemini-argon-week" || usage.Buckets[6].Windows[0].ResetAtUnixSeconds == nil || usage.Buckets[7].ID != "gemini-carbon-hour" || usage.Buckets[7].Windows[0].ResetAtUnixSeconds != nil || *usage.Buckets[7].Windows[0].UsedPercent != 0 {
		t.Fatal("independent families or reset evidence lost")
	}
}

func TestAntigravityUsageKeepsSiblingNamesAndValidWindows(t *testing.T) {
	data := []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
		{"name":"Gemini","buckets":[
			{"id":"gemini-a","name":"Pro limit remaining","window":"5h","remaining_fraction":0.5},
			{"id":"gemini-b","name":"Flash","window":"5h","remaining_fraction":0.1},
			{"id":"gemini-c","name":"bad","window":"5h","remaining_fraction":"bad"}
		]},
		{"name":"Partner","buckets":[{"id":"third","name":"Active","window":"weekly","remaining_fraction":0},{"id":"test","disabled":true}]}
	]}}}`)
	u, err := parseAntigravityUsage(data, time.Now())
	if err != nil || len(u.Buckets) != 3 {
		t.Fatalf("usage: %+v %v", u, err)
	}
	for i, want := range []string{"Gemini · Pro", "Gemini · Flash", "Partner"} {
		if u.Buckets[i].Name == nil || *u.Buckets[i].Name != want {
			t.Errorf("bucket %d: %+v, want %s", i, u.Buckets[i], want)
		}
	}
	for _, groups := range []string{`[]`, `[{"name":"Gemini","description":"No quota reported","buckets":[]}]`} {
		data := []byte(fmt.Sprintf(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":%s}}}`, groups))
		if got, err := parseAntigravityUsage(data, time.Now()); err != nil || len(got.Buckets) != 0 {
			t.Errorf("empty result: %+v %v", got, err)
		}
	}
}

func TestAntigravityUsageDisabledSessionFollowsOnlyItsSpentWeek(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	data := []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
		{"name":"Gemini","buckets":[
			{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":1,"disabled":true,"reset_time":"1970-01-01T00:00:00Z"},
			{"id":"gemini-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0,"reset_time":"2027-01-05T00:00:00Z"}
		]},
		{"name":"Partner","buckets":[
			{"id":"3p-weekly","window":"weekly","remaining_fraction":0,"reset_time":"2027-01-02T00:00:00Z"},
			{"id":"3p-5h","window":"5h","disabled":true}
		]},
		{"name":"Open","buckets":[
			{"id":"open-week","window":"weekly","remaining_fraction":0.7},
			{"id":"open-off","window":"5h","disabled":true}
		]},
		{"name":"Mixed","buckets":[
			{"id":"mixed-off","window":"5h","disabled":true},
			{"id":"mixed-week","window":"weekly","remaining_fraction":0},
			{"id":"mixed-live","window":"5h","remaining_fraction":0.6}
		]},
		{"name":"Weekly","buckets":[
			{"id":"weekly","window":"weekly","remaining_fraction":0},
			{"id":"invalid-5h","window":"5h","disabled":true,"remaining_fraction":"unknown"}
		]}
	]}}}`)
	u, err := parseAntigravityUsage(data, now)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, b := range u.Buckets {
		ids = append(ids, b.ID)
	}
	if !slices.Equal(ids, []string{"gemini-5h", "gemini-weekly", "3p-weekly", "3p-5h", "open-week", "mixed-week", "mixed-live", "weekly"}) {
		t.Fatalf("unexpected windows: %v", ids)
	}
	for i, days := range map[int]int{0: 4, 3: 1} {
		w := u.Buckets[i].Windows[0]
		if w.Kind != "primary" || *w.DurationSeconds != 18000 || *w.UsedPercent != 100 || *w.RemainingPercent != 0 ||
			w.ResetAtUnixSeconds == nil || *w.ResetAtUnixSeconds != now.AddDate(0, 0, days).Unix() {
			t.Errorf("lost weekly limit for %s: %+v", ids[i], w)
		}
	}
	if *u.Buckets[0].Name != "Gemini · Five Hour" || *u.Buckets[6].Windows[0].RemainingPercent != 60 {
		t.Fatal("sibling titles or live readings lost")
	}
}

func TestAntigravityUsageRejectsInvalidOutput(t *testing.T) {
	for _, data := range []string{
		`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":null}}}`,
		`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"A","buckets":[{"id":"bad"}]}]}}}`,
		`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"A","buckets":[{"id":"off","disabled":true,"remaining_fraction":1}]}]}}}`,
		`{"status":"FAILED","command":{"name":"usage","data":{"groups":[]}}}`,
		`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"buckets":[{"id":"bad","window":"weekly","remaining_fraction":"0"}]}]}}}`,
		`{"status":"SUCCESS","command":{"name":"other","data":{"groups":[]}}}`,
		`{"status":"SUCCESS","conversation_id":"hidden","num_turns":1}`,
	} {
		if _, err := parseAntigravityUsage([]byte(data), time.Now()); err == nil {
			t.Errorf("invalid quota accepted: %s", data)
		}
	}
}

func TestReadAntigravityUsage(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"ok", "old", "verify", "sign-in", "invalid", "cancel", "unauthenticated", "throttled", "server", "misrouted", "description", "silent", "denied"} {
		t.Run(scenario, func(t *testing.T) {
			cwd := t.TempDir()
			opts := Options{Provider: Antigravity, Executable: executable, WorkingDirectory: cwd,
				PrefixArgs:  []string{"-test.run=^TestAntigravityUsageProcess$", "--"},
				Environment: []string{"AGY_USAGE_FIXTURE=" + scenario, "HOME=" + cwd},
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if scenario == "cancel" {
				cancel()
			}
			usage, err := ReadAntigravityUsage(ctx, opts)
			switch scenario {
			case "ok", "description":
				if err != nil || usage.Buckets == nil || len(usage.Buckets) != 0 || usage.Available == nil || *usage.Available {
					t.Fatalf("empty usage: %+v %v", usage, err)
				}
			case "misrouted":
				var native *acp.RequestError
				if !errors.As(err, &native) || native.Code != -32601 {
					t.Fatalf("model turn must stop future probes: %v", err)
				}
			case "throttled":
				var limited *acpmeta.AccountUsageRateLimit
				if !errors.As(err, &limited) || strings.Contains(err.Error(), "private") {
					t.Fatalf("quota read throttle: %v", err)
				}
			case "denied":
				if !errors.Is(err, ErrAntigravityNoSubscription) {
					t.Fatalf("subscription denial: %v", err)
				}
			case "old":
				var native *acp.RequestError
				if _, statErr := os.Stat(filepath.Join(cwd, "ran-usage")); !errors.As(err, &native) || native.Code != -32601 || !os.IsNotExist(statErr) {
					t.Fatal("old CLI ran the usage command")
				}
			case "verify":
				if !errors.Is(err, ErrAntigravityVerificationRequired) {
					t.Fatalf("verification: %v", err)
				}
			case "sign-in", "unauthenticated":
				if !errors.Is(err, ErrAntigravitySignInRequired) {
					t.Fatalf("sign in: %v", err)
				}
			case "invalid", "server", "silent":
				if !errors.Is(err, errAntigravityUsage) || strings.Contains(err.Error(), "private") {
					t.Fatalf("unsafe failure: %v", err)
				}
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("context: %v", err)
				}
			}
		})
	}
}

func TestAntigravityUsageProcess(t *testing.T) {
	scenario := os.Getenv("AGY_USAGE_FIXTURE")
	if scenario == "" {
		return
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	if slices.Equal(args, []string{"--version"}) {
		if scenario == "old" {
			fmt.Println("1.5.21")
		} else {
			fmt.Println("1.5.22")
		}
		os.Exit(0)
	}
	if !slices.Equal(args, []string{"usage", "--json"}) || os.Getenv("HOME") == "" || os.Getenv("SSH_CONNECTION") == "" || os.Getenv("AGY_CLI_DISABLE_AUTO_UPDATE") != "true" {
		os.Exit(70)
	}
	switch scenario {
	case "old":
		_ = os.WriteFile("ran-usage", nil, 0600)
	case "ok":
		fmt.Println("startup notice")
		fmt.Println(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[]}}}`)
		os.Exit(0)
	case "verify":
		fmt.Fprintln(os.Stderr, "Eligibility check failed: private")
	case "sign-in":
		fmt.Println("Please sign in: private")
	case "description":
		fmt.Println(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Partner","description":"Please sign in to enable more models","buckets":[]}]}}}`)
		os.Exit(0)
	case "misrouted":
		fmt.Println(`{"status":"ERROR","num_turns":1,"error":"private"}`)
	case "throttled":
		fmt.Fprintln(os.Stderr, `warn AGY_ERROR: {"status":"RESOURCE_EXHAUSTED","message":"private"}`)
	case "unauthenticated":
		fmt.Println(`AGY_ERROR: {"error_code":401,"message":"private"}`)
	case "denied":
		fmt.Fprintln(os.Stderr, `AGY_ERROR: {"status":"PERMISSION_DENIED","error_code":403,"message":"private"}`)
	case "server":
		fmt.Println(`AGY_ERROR: {"error_code":503,"message":"please sign in: private"}`)
	case "silent":
		fmt.Println("Please sign in to view account usage")
	default:
		fmt.Fprintln(os.Stderr, "private diagnostics")
	}
	os.Exit(1)
}

func TestAntigravityUsageNeverAcceptsPromptFrames(t *testing.T) {
	data := []byte(`notice
{"conversation_id":"private","num_turns":1}
{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[]}}}`)
	_, err := parseAntigravityUsage(data, time.Now())
	var native *acp.RequestError
	if !errors.As(err, &native) || native.Code != -32601 || strings.Contains(err.Error(), "private") {
		t.Fatalf("expected unsupported command: %v", err)
	}
}
