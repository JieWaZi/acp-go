package standardacp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
)

var (
	// ErrAntigravityVerificationRequired indicates that Google requires account verification.
	ErrAntigravityVerificationRequired = errors.New("Antigravity requires Google account verification")
	// ErrAntigravitySignInRequired indicates that the selected CLI credential needs sign-in.
	ErrAntigravitySignInRequired = errors.New("Antigravity requires sign-in")
	// ErrAntigravityNoSubscription is an explicit refusal of quota access for this login.
	ErrAntigravityNoSubscription = errors.New("Antigravity quota access denied")
	errAntigravityUsage          = errors.New("Antigravity did not report valid account usage")
)

// ReadAntigravityUsage runs only the dedicated management command, outside ACP sessions.
// The selected HOME and native credential store must match those of the ACP launcher.
func ReadAntigravityUsage(ctx context.Context, options Options) (acpmeta.AccountUsage, error) {
	var empty acpmeta.AccountUsage
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if options.Provider != "" && options.Provider != Antigravity {
		return empty, errors.New("expected Antigravity usage provider")
	}
	if options.Environment == nil {
		options.Environment = os.Environ()
	}
	if options.Executable == "" {
		options.Executable = "agy"
	}
	// Keep interactive OAuth out of the management process and never retain native diagnostics.
	env := append(slices.Clone(options.Environment), "AGY_CLI_DISABLE_AUTO_UPDATE=true", "SSH_CONNECTION=127.0.0.1 0 127.0.0.1 0")
	ctx, stop := context.WithTimeout(ctx, 25*time.Second)
	defer stop()
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	proc, err := agentclient.NewProcess(agentclient.ProcessSpec{
		Executable: options.Executable, Dir: options.WorkingDirectory, Env: env,
		Args: append(slices.Clone(options.PrefixArgs), "usage", "--json"),
		Redact: func(line string) string {
			if reason := antigravityUsageFailure(line); reason != nil {
				fail(reason)
			}
			return ""
		},
	})
	if err != nil {
		return empty, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = proc.Close(cleanup)
	}()
	// Older versions can treat unrecognized positional arguments as prompts.
	version := agentclient.RuntimeVersion(ctx, proc.Executable(), append(slices.Clone(options.PrefixArgs), "--version"), env, options.WorkingDirectory)
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if !antigravityHasUsageCommand(version) {
		return empty, acp.NewMethodNotFound(acpmeta.AccountUsageMethod)
	}
	requestedAt := time.Now()
	if err := proc.Start(ctx); err != nil {
		return empty, err
	}
	_ = proc.Stdin().Close()
	stdout := proc.Stdout()
	stopRead := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stopRead()
	const limit = 512 << 10
	data, err := io.ReadAll(io.LimitReader(stdout, limit+1))
	if cause := context.Cause(ctx); cause != nil {
		return empty, cause
	}
	if err != nil || len(data) > limit {
		return empty, errAntigravityUsage
	}
	exit, err := proc.Wait(ctx)
	if cause := context.Cause(ctx); cause != nil {
		return empty, cause
	}
	// Even a failed command can have run a model turn. Tell the host to stop
	// polling that binary, and never treat a valid group's description as an error.
	usage, parseErr := parseAntigravityUsage(data, requestedAt)
	if parseErr != nil && !errors.Is(parseErr, errAntigravityUsage) {
		return empty, parseErr
	}
	if err == nil && exit.Err == nil && exit.Code == 0 && parseErr == nil {
		return usage, nil
	}
	if reason := antigravityUsageFailure(string(data)); reason != nil {
		return empty, reason
	}
	return empty, errAntigravityUsage
}

func antigravityUsageFailure(text string) error {
	// agy may prefix its JSON error with a timestamp or logging level. Read
	// only the stable status and code, never the provider's diagnostic text.
	for line := range strings.Lines(text) {
		_, payload, ok := strings.Cut(line, "AGY_ERROR:")
		if !ok {
			continue
		}
		var reply struct {
			// Status is the canonical RPC status.
			Status string `json:"status"`
			// Code is the corresponding HTTP error when available.
			Code int `json:"error_code"`
		}
		if json.Unmarshal([]byte(payload), &reply) != nil {
			continue
		}
		switch status := strings.ToUpper(reply.Status); {
		case status == "UNAUTHENTICATED" || reply.Code == 401:
			return ErrAntigravitySignInRequired
		case status == "PERMISSION_DENIED" || reply.Code == 403:
			return ErrAntigravityNoSubscription
		case status == "RESOURCE_EXHAUSTED" || reply.Code == 429:
			return &acpmeta.AccountUsageRateLimit{}
		case reply.Code >= 500 && reply.Code < 600:
			return errAntigravityUsage
		}
	}
	text = strings.ToLower(text)
	switch {
	case strings.Contains(text, "eligibility check failed"), strings.Contains(text, "verify your account"):
		return ErrAntigravityVerificationRequired
	case strings.Contains(text, "please sign in to view account usage"):
		// agy emits this for both revoked credentials and transient refresh failures.
		return errAntigravityUsage
	}
	for _, phrase := range []string{"authentication required", "please sign in", "not signed in", "run agy login",
		"not logged in", "not authenticated", "not-authenticated", "unauthenticated", "please log in", "sign in to antigravity", "no credentials"} {
		if strings.Contains(text, phrase) {
			return ErrAntigravitySignInRequired
		}
	}
	return nil
}

func antigravityHasUsageCommand(version string) bool {
	parts := strings.Split(strings.TrimPrefix(version, "v"), ".")
	if len(parts) != 3 {
		return false
	}
	var v [3]int
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return false
		}
		v[i] = n
	}
	return v[0] > 1 || v[0] == 1 && (v[1] > 5 || v[1] == 5 && v[2] >= 22)
}

type antigravityUsageAnswer struct {
	// Status must confirm success independently of the process exit code.
	Status string `json:"status"`
	// NumTurns signals a command misrouted to the model.
	NumTurns int `json:"num_turns"`
	// ConversationID must be empty for a quota-only response.
	ConversationID string `json:"conversation_id"`
	// DeniedActions also indicates a model turn on older Windows builds.
	DeniedActions []json.RawMessage `json:"denied_actions"`
	// Command identifies the dedicated quota response.
	Command struct {
		// Name distinguishes usage from other CLI subcommands.
		Name string `json:"name"`
		// Data holds model-family allowances.
		Data struct {
			// Groups is required even for a known empty result.
			Groups []json.RawMessage `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type antigravityUsageGroup struct {
	// Name is the family display label.
	Name string `json:"name"`
	// Description explains an intentionally empty allowance.
	Description string `json:"description"`
	// Buckets are decoded separately so a bad slot cannot erase its siblings.
	Buckets []json.RawMessage `json:"buckets"`
}

type antigravityUsageBucket struct {
	// ID identifies the family and its native metering rule.
	ID string `json:"id"`
	// Name is the label for a metered window.
	Name string `json:"name"`
	// Window is the provider's period label.
	Window string `json:"window"`
	// Remaining distinguishes zero allowance from an unknown observation.
	Remaining *float64 `json:"remaining_fraction"`
	// Disabled also marks a session blocked by its group's weekly cap.
	Disabled bool `json:"disabled"`
	// ResetTime is the provider's RFC3339 timestamp.
	ResetTime string `json:"reset_time"`
	// Description distinguishes initialized windows from untouched defaults.
	Description *string `json:"description"`
}

func parseAntigravityUsage(data []byte, requestedAt time.Time) (acpmeta.AccountUsage, error) {
	var answer antigravityUsageAnswer
	if json.Unmarshal(data, &answer) != nil {
		answer = antigravityUsageAnswer{}
		// Some releases print a notice before the single-line command result.
		for line := range bytes.Lines(data) {
			var candidate antigravityUsageAnswer
			if json.Unmarshal(line, &candidate) != nil {
				continue
			}
			if candidate.NumTurns > 0 || strings.TrimSpace(candidate.ConversationID) != "" || len(candidate.DeniedActions) > 0 {
				return acpmeta.AccountUsage{}, acp.NewMethodNotFound(acpmeta.AccountUsageMethod)
			}
			if candidate.Command.Name == "usage" {
				answer = candidate
			}
		}
	}
	if answer.NumTurns > 0 || strings.TrimSpace(answer.ConversationID) != "" || len(answer.DeniedActions) > 0 {
		return acpmeta.AccountUsage{}, acp.NewMethodNotFound(acpmeta.AccountUsageMethod)
	}
	if answer.Status != "SUCCESS" || answer.Command.Name != "usage" || answer.Command.Data.Groups == nil {
		return acpmeta.AccountUsage{}, errAntigravityUsage
	}
	usage := acpmeta.AccountUsage{Buckets: []acpmeta.AccountUsageBucket{}}
	// An empty reply is valid only when the CLI reported no groups or
	// explicitly explained each empty group. Malformed data is retryable.
	empty := true
	for _, raw := range answer.Command.Data.Groups {
		var group antigravityUsageGroup
		if json.Unmarshal(raw, &group) != nil || group.Buckets == nil {
			empty = false
			continue
		}
		group.Name = strings.TrimSpace(group.Name)
		if len(group.Buckets) == 0 && group.Name != "" && strings.TrimSpace(group.Description) != "" {
			continue
		}
		empty = false
		valid := group.meteredBuckets()
		for _, b := range valid {
			name := b.displayName(group.Name, len(valid))
			usage.Buckets = append(usage.Buckets, acpmeta.AccountUsageBucket{
				ID: b.ID, Name: &name, Windows: []acpmeta.AccountUsageWindow{b.window(requestedAt)},
			})
		}
	}
	if !empty && len(usage.Buckets) == 0 {
		return acpmeta.AccountUsage{}, errAntigravityUsage
	}
	usage.Available = acp.Ptr(len(usage.Buckets) > 0)
	return usage, nil
}

func (g antigravityUsageGroup) meteredBuckets() []antigravityUsageBucket {
	var valid []antigravityUsageBucket
	var disabled antigravityUsageBucket
	var latestReset time.Time
	position := -1
	hasSession, spentWeek := false, false
	for _, slot := range g.Buckets {
		var b antigravityUsageBucket
		if json.Unmarshal(slot, &b) != nil {
			continue
		}
		b.ID = strings.TrimSpace(b.ID)
		if b.ID == "" {
			continue
		}
		if b.Disabled {
			if b.Window == "5h" && position < 0 {
				disabled, position = b, len(valid)
			}
			continue
		}
		if b.Remaining == nil {
			continue
		}
		valid = append(valid, b)
		if b.Window == "5h" {
			hasSession = true
		}
		if b.Window == "weekly" && *b.Remaining <= 0 {
			spentWeek = true
			if reset, err := time.Parse(time.RFC3339, b.ResetTime); err == nil && reset.After(latestReset) {
				latestReset = reset
			}
		}
	}
	// agy disables the 5h bucket when the weekly cap prevents any use. Keep
	// its native ID and position, but never override an active session meter.
	if position >= 0 && !hasSession && spentWeek {
		disabled.Remaining = acp.Ptr(0.0)
		disabled.ResetTime = latestReset.Format(time.RFC3339)
		valid = slices.Insert(valid, position, disabled)
	}
	return valid
}

func (b antigravityUsageBucket) displayName(group string, siblings int) string {
	label := strings.TrimSpace(b.Name)
	const suffix = "limit remaining"
	if strings.HasSuffix(strings.ToLower(label), suffix) {
		label = strings.TrimSpace(label[:len(label)-len(suffix)])
	}
	switch {
	case group == "" && label == "":
		return b.ID
	case group == "":
		return label
	case siblings > 1 && label != "" && label != group:
		return group + " · " + label
	default:
		return group
	}
}

func (b antigravityUsageBucket) window(requestedAt time.Time) acpmeta.AccountUsageWindow {
	var w acpmeta.AccountUsageWindow
	var duration time.Duration
	switch b.Window {
	case "5h":
		w.Kind, duration = "primary", 5*time.Hour
	case "weekly":
		w.Kind, duration = "secondary", 7*24*time.Hour
	default:
		// An unfamiliar native interval is still a valid observation, with no known duration.
		w.Kind = strings.TrimSpace(b.Window)
		if w.Kind == "" {
			w.Kind = "unknown"
		}
	}
	remaining := max(0, min(100, *b.Remaining*100))
	if duration > 0 {
		w.DurationSeconds = acp.Ptr(int64(duration / time.Second))
	}
	w.RemainingPercent = &remaining
	w.UsedPercent = acp.Ptr(100 - remaining)
	reset, err := time.Parse(time.RFC3339, b.ResetTime)
	// An untouched window reports a moving timestamp exactly one period ahead.
	untouched := duration > 0 && *b.Remaining == 1 && b.Description == nil && reset.Sub(requestedAt.Add(duration)).Abs() <= time.Minute
	if err == nil && reset.Unix() >= 946684800 && !untouched {
		w.ResetAtUnixSeconds = acp.Ptr(reset.Unix())
	}
	return w
}
