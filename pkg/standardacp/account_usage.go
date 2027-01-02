package standardacp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

const quotaLimit = 1 << 20

var errQuotaUnavailable = errors.New("account usage unavailable")

// ReadAccountUsage reads the selected native profile outside the chat path.
// It never starts an ACP session or writes the provider's credential store.
func ReadAccountUsage(ctx context.Context, opts Options) (acpmeta.AccountUsage, error) {
	return readAccountUsage(ctx, opts, nil)
}

type usageReader struct {
	// options fixes the same launcher environment used by the account lease.
	options Options
	// client refuses all redirects, including same-host redirects.
	client http.Client
}

func readAccountUsage(ctx context.Context, opts Options, transport http.RoundTripper) (acpmeta.AccountUsage, error) {
	if err := ctx.Err(); err != nil {
		return acpmeta.AccountUsage{}, err
	}
	if opts.Environment == nil {
		opts.Environment = os.Environ()
	}
	if opts.Provider == Antigravity {
		return ReadAntigravityUsage(ctx, opts)
	}
	r := usageReader{options: opts, client: http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	switch opts.Provider {
	case Kimi:
		return r.kimi(ctx)
	case Gemini:
		return r.gemini(ctx)
	case OpenCode:
		return r.openCode(ctx)
	case Grok:
		return r.grok(ctx)
	}
	return acpmeta.AccountUsage{}, acp.NewMethodNotFound(acpmeta.AccountUsageMethod)
}

func (r *usageReader) env(key string) string { return environmentValue(r.options.Environment, key) }

func (r *usageReader) root(key, fallback string) string {
	if path := r.env(key); path != "" {
		return path
	}
	home := r.env("HOME")
	if home == "" {
		home = r.env("USERPROFILE")
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, fallback)
}

// Only credentials below an explicit absolute profile can participate. Do
// not follow a link into another account or open a named pipe while polling.
func profileFile(home, name string) ([]byte, error) {
	if !filepath.IsAbs(home) {
		return nil, acp.NewAuthRequired(nil)
	}
	root, err := os.OpenRoot(home)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errQuotaUnavailable
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > quotaLimit {
		return nil, errQuotaUnavailable
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, errQuotaUnavailable
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, quotaLimit+1))
	if err != nil || len(data) > quotaLimit {
		return nil, errQuotaUnavailable
	}
	return data, nil
}

func profileJSON(home, name string, value any) error {
	raw, err := profileFile(home, name)
	if err != nil || raw == nil {
		return err
	}
	defer clear(raw)
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, value) != nil {
		return errQuotaUnavailable
	}
	return nil
}

// Endpoints are fixed provider constants. Never echo a response, credential,
// request URL or network error into a bridge error or log.
func (r *usageReader) request(ctx context.Context, endpoint, token string, body []byte, headers http.Header) ([]byte, error) {
	if token == "" || strings.ContainsAny(token, "\r\n\x00") {
		return nil, acp.NewAuthRequired(nil)
	}
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errQuotaUnavailable
	}
	for key, values := range headers {
		req.Header[key] = values
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := r.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errQuotaUnavailable
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusUnauthorized:
		return nil, acp.NewAuthRequired(nil)
	case http.StatusTooManyRequests:
		return nil, acpmeta.NewAccountUsageRateLimit(res.Header.Get("Retry-After"), time.Now())
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, quotaLimit+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || len(raw) > quotaLimit {
		return nil, errQuotaUnavailable
	}
	if res.StatusCode != http.StatusOK {
		if endpoint == openCodeUsageURL {
			return nil, openCodeDenial(res.StatusCode, req.Header.Get("x-opencode-org-id"), raw)
		}
		if res.StatusCode == http.StatusForbidden && r.options.Provider == Kimi {
			return nil, acp.NewAuthRequired(nil)
		}
		return nil, errQuotaUnavailable
	}
	return raw, nil
}

func quotaPlanName(raw string) *string {
	name := strings.TrimSpace(raw)
	if name == "" || len(name) > 128 || strings.ContainsAny(name, "\r\n\x00") {
		return nil
	}
	return &name
}

func quotaReset(raw string) *int64 {
	when, err := time.Parse(time.RFC3339, raw)
	if err != nil || when.Unix() <= 0 {
		return nil
	}
	return acp.Ptr(when.Unix())
}

func usedWindow(kind string, seconds int64, percent float64, reset string) acpmeta.AccountUsageWindow {
	return acpmeta.AccountUsageWindow{Kind: kind, DurationSeconds: &seconds, UsedPercent: acp.Ptr(min(100, max(0, percent))), ResetAtUnixSeconds: quotaReset(reset)}
}

func quotaNumber(n *json.Number) (float64, bool) {
	if n == nil {
		return 0, false
	}
	value, err := n.Float64()
	return value, err == nil && !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0
}

func quotaWindows(id string, windows ...acpmeta.AccountUsageWindow) (acpmeta.AccountUsage, error) {
	if len(windows) == 0 {
		return acpmeta.AccountUsage{}, errQuotaUnavailable
	}
	return acpmeta.AccountUsage{Available: acp.Ptr(true), Buckets: []acpmeta.AccountUsageBucket{{ID: id, Windows: windows}}}, nil
}
