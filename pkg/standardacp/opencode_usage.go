package standardacp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	sqlite3 "github.com/ncruces/go-sqlite3"
)

const openCodeUsageURL = "https://opencode.ai/zen/go/v1/usage"

var errNoGoPlan = errors.New("OpenCode Go subscription absent")

func openCodeDenial(status int, org string, raw []byte) error {
	var denial struct {
		// Error contains the structured console verdict, without the diagnostic text.
		Error struct {
			// Type distinguishes an entitlement denial from an unavailable gateway.
			Type string `json:"type"`
		} `json:"error"`
	}
	if len(raw) <= 4096 {
		_ = json.Unmarshal(raw, &denial)
	}
	switch {
	case denial.Error.Type == "EntitlementError" || status == http.StatusForbidden && org != "":
		return errNoGoPlan
	case denial.Error.Type == "AuthError":
		return acp.NewAuthRequired(nil)
	}
	return errQuotaUnavailable
}

func (r *usageReader) openCode(ctx context.Context) (acpmeta.AccountUsage, error) {
	var empty acpmeta.AccountUsage
	key, org, err := r.openCodeLogin(ctx)
	if err != nil {
		return empty, err
	}
	if key == "" {
		return empty, acp.NewAuthRequired(nil)
	}
	headers := make(http.Header)
	if org != "" {
		headers.Set("x-opencode-org-id", org)
	}
	raw, err := r.request(ctx, openCodeUsageURL, key, nil, headers)
	if errors.Is(err, errNoGoPlan) {
		return acpmeta.AccountUsage{Available: acp.Ptr(false)}, nil
	}
	if err != nil {
		return empty, err
	}
	var usage struct {
		// Usage contains Go subscription percentages, independent of Zen balances.
		Usage map[string]json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(raw, &usage) != nil {
		return empty, errQuotaUnavailable
	}
	var windows []acpmeta.AccountUsageWindow
	for i, kind := range []string{"rolling", "weekly", "monthly"} {
		var meter struct {
			// Percent is consumption on a 0..100 scale.
			Percent *float64 `json:"percent"`
			// Reset is optional and does not determine the validity of the meter.
			Reset json.RawMessage `json:"resetsAt"`
		}
		if json.Unmarshal(usage.Usage[kind], &meter) != nil || meter.Percent == nil || *meter.Percent < 0 {
			if kind == "monthly" {
				continue
			}
			return empty, errQuotaUnavailable
		}
		var reset string
		_ = json.Unmarshal(meter.Reset, &reset)
		windows = append(windows, usedWindow(kind, [...]int64{18000, 604800, 2592000}[i], *meter.Percent, reset))
	}
	u, err := quotaWindows("opencode-go", windows...)
	u.PlanName = acp.Ptr("OpenCode Go")
	return u, err
}

var openCodeVersion = regexp.MustCompile(`(?i)^(?:opencode\s+)?v?([12])\.\d+\.\d+(?:[-+][\w.-]+)?$`)

// V1 and V2 can be installed side by side. A V1 process can leave a
// credential table behind, and V2 ignores the old inline auth overrides.
func (r *usageReader) openCodeLogin(ctx context.Context) (string, string, error) {
	home := filepath.Join(r.root("XDG_DATA_HOME", filepath.Join(".local", "share")), "opencode")
	envKey := strings.TrimSpace(r.env("OPENCODE_API_KEY"))
	var major string
	if version := openCodeVersion.FindStringSubmatch(strings.TrimSpace(r.options.DetectedVersion)); version != nil {
		major = version[1]
	}
	var store map[string]json.RawMessage
	if content := r.env("OPENCODE_AUTH_CONTENT"); content != "" && major != "2" {
		if len(content) > quotaLimit || json.Unmarshal([]byte(content), &store) != nil || store == nil {
			return "", "", errQuotaUnavailable
		}
	} else if major != "1" {
		dbPath := r.env("OPENCODE_DB")
		if dbPath == "" {
			dbPath = filepath.Join(home, "opencode.db")
		}
		if filepath.IsAbs(dbPath) {
			key, org, v2, err := openCodeDatabaseLogin(ctx, dbPath, envKey)
			if err != nil || key != "" {
				return key, org, err
			}
			if v2 {
				return envKey, "", nil
			}
		} else if r.env("OPENCODE_DB") != "" {
			return "", "", acp.NewMethodNotFound(acpmeta.AccountUsageMethod)
		}
	}
	if store == nil && filepath.IsAbs(home) {
		if err := profileJSON(home, "auth.json", &store); err != nil {
			return "", "", err
		}
	}
	if raw, ok := store["opencode-go"]; ok {
		var record struct {
			// Type must explicitly identify a Go API key.
			Type string `json:"type"`
			// Key belongs to the opencode-go integration only.
			Key string `json:"key"`
		}
		if json.Unmarshal(raw, &record) != nil || record.Type != "api" || strings.TrimSpace(record.Key) == "" {
			return "", "", errQuotaUnavailable
		}
		return strings.TrimSpace(record.Key), "", nil
	}
	return envKey, "", nil
}

// OpenCode 2 keeps both the dedicated Go key and the org-scoped Console
// login in credential. Query only those two integrations, in native order.
func openCodeDatabaseLogin(ctx context.Context, path, envKey string) (string, string, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", false, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return "", "", false, errQuotaUnavailable
	}
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sqlite3.OpenContext(ctx, u.String())
	if err != nil {
		return "", "", false, errQuotaUnavailable
	}
	defer db.Close()
	db.SetInterrupt(ctx)
	if db.Exec("PRAGMA trusted_schema=OFF; PRAGMA query_only=ON; BEGIN") != nil {
		return "", "", false, errQuotaUnavailable
	}
	defer db.Exec("ROLLBACK")
	stmt, _, err := db.Prepare("SELECT 1 FROM sqlite_schema WHERE type='table' AND name='credential'")
	if err != nil {
		return "", "", false, errQuotaUnavailable
	}
	defer stmt.Close()
	if !stmt.Step() {
		if stmt.Err() != nil {
			return "", "", false, errQuotaUnavailable
		}
		return "", "", false, nil
	}
	row, _, err := db.Prepare(`SELECT integration_id,length(value),value FROM credential
		WHERE integration_id IN ('opencode-go','opencode') AND (active = 1 OR active IS NULL)
		ORDER BY integration_id DESC,active DESC,time_created DESC,id DESC LIMIT 1`)
	if err != nil {
		return "", "", true, errQuotaUnavailable
	}
	defer row.Close()
	if !row.Step() {
		if row.Err() != nil {
			return "", "", true, errQuotaUnavailable
		}
		return "", "", true, nil
	}
	// A Console sign-in may be Zen-only. Use the selected key ahead of
	// Console, but never ahead of the dedicated opencode-go integration.
	if row.ColumnText(0) == "opencode" && envKey != "" {
		return envKey, "", true, nil
	}
	if row.ColumnInt64(1) <= 0 || row.ColumnInt64(1) > quotaLimit {
		return "", "", true, errQuotaUnavailable
	}
	var record struct {
		// Type identifies a provider key or an OAuth session.
		Type string `json:"type"`
		// Key belongs to the selected integration.
		Key string `json:"key"`
		// Access is the current non-renewed console token.
		Access string `json:"access"`
		// Expires is in milliseconds and zero denotes no supplied lifetime.
		Expires int64 `json:"expires"`
		// Metadata binds a Console login to its server and organization.
		Metadata struct {
			// Org is the organization selected by this credential.
			Org string `json:"orgID"`
			// Server is the issuing console, if explicitly configured.
			Server string `json:"server"`
		} `json:"metadata"`
	}
	if json.Unmarshal([]byte(row.ColumnText(2)), &record) != nil {
		return "", "", true, errQuotaUnavailable
	}
	server := strings.TrimRight(record.Metadata.Server, "/")
	if server != "" && server != "https://opencode.ai" && server != "https://console.opencode.ai" {
		return "", "", true, acp.NewMethodNotFound(acpmeta.AccountUsageMethod)
	}
	org := strings.TrimSpace(record.Metadata.Org)
	if record.Type == "key" && strings.TrimSpace(record.Key) != "" {
		return strings.TrimSpace(record.Key), org, true, nil
	}
	if row.ColumnText(0) == "opencode" && record.Type == "oauth" && org != "" && record.Access != "" {
		if record.Expires != 0 && record.Expires <= time.Now().UnixMilli() {
			return "", "", true, errQuotaUnavailable
		}
		return record.Access, org, true, nil
	}
	return "", "", true, acp.NewAuthRequired(nil)
}
