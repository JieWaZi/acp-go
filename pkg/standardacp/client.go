// Package standardacp configures native CLI profiles for the shared ACP client.
package standardacp

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpclient"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	agentclient "github.com/JieWaZi/acp-go/pkg/agentclient"
)

// Provider identifies a native standard ACP launcher.
type Provider string

const (
	Antigravity Provider = "antigravity"
	Kimi        Provider = "kimi"
	Gemini      Provider = "gemini"
	Grok        Provider = "grok"
	OpenCode    Provider = "opencode"
)

// Options freezes the executable, credential environment, and native launch policy.
type Options struct {
	// Provider selects the documented native CLI profile.
	Provider Provider
	// Executable overrides lookup in the frozen environment.
	Executable string
	// DetectedVersion selects the credential store for read-only usage queries.
	// It is not a substitute for the native ACP handshake.
	DetectedVersion string
	// PrefixArgs precede the CLI's native ACP or version arguments.
	PrefixArgs []string
	// PluginDirectories contains per-session Grok plugin roots confirmed during initialization.
	PluginDirectories []string
	// Environment is the complete child environment. Nil snapshots the host environment.
	Environment []string
	// WorkingDirectory is the absolute native workspace after resolution.
	WorkingDirectory string
	// AdditionalDirectories grants the same absolute directories to all Antigravity workers.
	AdditionalDirectories []string
	// PermissionMode selects a supported native approval policy.
	PermissionMode string
	// Logger receives safe SDK diagnostics.
	Logger *slog.Logger
	// RequireVerifiedMCP rejects MCP requests that lack a native loading receipt.
	RequireVerifiedMCP bool
}

// NewClient freezes the selected CLI without launching it.
func NewClient(ctx context.Context, options Options, host agentclient.HostCallbacks) (*acpclient.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cwd, err := filepath.Abs(options.WorkingDirectory)
	if err != nil {
		return nil, errors.New("cannot resolve native ACP working directory")
	}
	if options.Environment == nil {
		options.Environment = os.Environ()
	}
	directories, err := agentclient.PhysicalPluginDirectories(options.PluginDirectories, options.PrefixArgs)
	if err != nil {
		return nil, err
	}
	if len(directories) > 0 && options.Provider != Grok {
		return nil, errors.New("native ACP provider cannot load plugin directories")
	}
	if len(options.AdditionalDirectories) > 0 && options.Provider != Antigravity {
		return nil, errors.New("native ACP provider does not accept launch directories")
	}
	environment := slices.Clone(options.Environment)
	policy := options.PermissionMode
	switch policy {
	case "", "default", "auto", "full-access":
	default:
		return nil, errors.New("unknown native ACP permission mode")
	}
	protocol := acpclient.Protocol{
		PromptUsage: acpclient.UsageUnattributed, RequireExactMissing: true,
		SessionMissing: exactResourceSessionMissing,
		ValidateInitialize: func(response acp.InitializeResponse) error {
			if len(directories) > 0 && response.Meta["x.ai/pluginDirs"] != true {
				return errors.New("Grok did not advertise session plugin directories")
			}
			return validateIdentity(options.Provider, response)
		},
	}
	args := []string{"acp"}
	switch options.Provider {
	case Antigravity:
		protocol.ToolName = antigravityToolName
		protocol.NormalizeTool = normalizeAntigravityTool
		protocol.NormalizeUsage = antigravityLiveUsage
		protocol.ReadPromptUsage = antigravityPromptUsage
		protocol.ClassifyText = antigravityText
		protocol.ClassifyKeyedText = antigravityKeyedText
		protocol.FailureKind = antigravityFailureKind
		protocol.SilentCompaction = antigravitySilentCompaction
		protocol.CompactCommand = func(string) bool { return true }
		protocol.StaleCompactionUsage = true
		if !slices.ContainsFunc(environment, func(v string) bool {
			raw, ok := strings.CutPrefix(v, "AGY_CLI_AUTO_COMPACT_OVERRIDE=")
			return ok && strings.TrimSpace(raw) != ""
		}) {
			protocol.WorkingWindow = antigravityWorkingWindow
		}
		// The ACP front process multiplexes sessions. Keep each workspace in its own worker.
		args = append(args, "--process-per-session")
		environment = append(environment, "AGY_CLI_DISABLE_AUTO_UPDATE=true")
		protocol.Authentication.RetireOnLogout = true
		protocol.BlockUntypedExtensions = true
		protocol.RequireLoadEvidence = true
		protocol.SessionMissing = func(err *acp.RequestError, id acp.SessionId) bool {
			return exactResourceSessionMissing(err, id) || err.Code == -32002 && err.Message == "Session not found: "+string(id)
		}
		protocol.ModeOption = "mode"
		if policy == "full-access" {
			args = append(args, "--dangerously-skip-permissions")
			protocol.OpeningMode = "default"
		} else {
			protocol.OpeningMode = acp.SessionModeId(policy)
		}
		for _, dir := range options.AdditionalDirectories {
			if !filepath.IsAbs(dir) || strings.ContainsRune(dir, 0) {
				return nil, errors.New("Antigravity launch directories must be absolute")
			}
			args = append(args, "--add-dir", dir)
		}
	case Kimi:
		protocol.NormalizeTool = normalizeKimiTool
		protocol.ReadCompaction = kimiCompaction
		protocol.CompactCommand = kimiBackgroundReports
		protocol.PostPromptReports = kimiBackgroundReports
		protocol.OpeningMode = acp.SessionModeId(policy)
		if policy == "full-access" {
			protocol.OpeningMode = "yolo"
		}
		home := kimiProfileHome(environment, cwd, "KIMI_CODE_HOME", ".kimi-code")
		pythonHome := kimiProfileHome(environment, cwd, "KIMI_SHARE_DIR", ".kimi")
		protocol.LegacyModel = kimiLegacyModelBehavior(environment, cwd)
		protocol.CapturePromptJournal = func(ctx context.Context, scope acpclient.PromptJournalScope) func(context.Context, acpclient.PromptJournalReceipt) acpclient.PromptJournalEvidence {
			return captureKimiJournal(ctx, scope, home, pythonHome)
		}
		protocol.ForkAllowed = func(response acp.InitializeResponse) bool {
			// Verified releases return a separate native ID and support child cleanup.
			return response.AgentInfo != nil &&
				(response.AgentInfo.Version == kimiWireVersion || response.AgentInfo.Version == kimiBackgroundVersion) &&
				response.AgentCapabilities.SessionCapabilities.Close != nil
		}
		protocol.Authentication = acpclient.Authentication{Method: "login", RetireOnLogout: true}
		protocol.SessionMissing = kimiSessionMissing
	case Gemini:
		args = []string{"--acp"}
		// Gemini restores project state using the process launch workspace.
		protocol.CwdBoundProcess = true
		protocol.RequireLoadEvidence = true
		protocol.ValidateRestoreID = func(id acp.SessionId) bool {
			value := string(id)
			return strings.TrimSpace(value) == value && value != "latest" && strings.Trim(value, "0123456789") != ""
		}
		protocol.PrepareRestore = func(ctx context.Context, version, cwd string, id acp.SessionId) error {
			if version != "0.62.0" {
				return nil
			}
			return prepareGeminiRestore(ctx, environment, cwd, id)
		}
		// The pinned setter updates the current native session's model before ACK.
		protocol.LegacyModel.ConfirmsValue = func(string) bool { return true }
		protocol.SessionMissing = func(err *acp.RequestError, id acp.SessionId) bool {
			return exactResourceSessionMissing(err, id) || err.Code == -32602 && err.Message == "Session not found: "+string(id)
		}
		protocol.NormalizeTool = normalizeGeminiTool
		protocol.ReadPromptUsage = geminiNativePromptUsage
		protocol.FailureKind = geminiFailureKind
		if policy == "auto" {
			return nil, errors.New("Gemini has no native automatic risk review mode")
		}
		if policy == "full-access" {
			args = append(args, "--approval-mode", "yolo")
		} else if policy == "default" {
			args = append(args, "--approval-mode", "default")
		}
	case Grok:
		protocol.NormalizeTool = normalizeGrokTool
		protocol.CompactCommand = func(string) bool { return true }
		protocol.FailureKind = grokFailureKind
		protocol.Context = grokContext{}
		protocol.StaleCompactionUsage = true
		protocol.ReadNativeVersion = func(response acp.InitializeResponse) string {
			version, _ := response.Meta["agentVersion"].(string)
			return version
		}
		args = []string{"--no-auto-update", "agent", "stdio"}
		protocol.BlockUntypedExtensions = true
		protocol.ReadPromptUsage = func(_ string, _ *acpclient.PromptUsageCounters, meta map[string]any) (*acpmeta.TurnUsage, acpclient.PromptUsageScope) {
			return grokPromptUsage(meta), acpclient.UsageUnattributed
		}
		protocol.ReadModelConfig = grokModelConfig
		protocol.StartupAuthentication = func(response acp.InitializeResponse) string {
			// The native handshake already activates cached authentication. Calling
			// cached_token can fall through to a browser if the token expired.
			if response.Meta["defaultAuthMethodId"] == "xai.api_key" {
				return "xai.api_key"
			}
			return ""
		}
		protocol.PrepareSessionMeta = func(meta map[string]any) {
			// The native requirements gate still decides if auto is available.
			delete(meta, "pluginDirs")
			if len(directories) > 0 {
				meta["pluginDirs"] = slices.Clone(directories)
			}
			meta["autoMode"] = policy == "auto"
			meta["yoloMode"] = policy == "full-access"
		}
	case OpenCode:
		protocol.NormalizeTool = normalizeOpenCodeTool
		protocol.SessionCompaction = true
		protocol.ReadCompaction = openCodeCompaction
		protocol.CompactCommand = func(string) bool { return true }
		if policy == "auto" {
			return nil, errors.New("OpenCode has no native automatic risk review mode")
		}
		if policy == "full-access" {
			environment = append(environment, `OPENCODE_PERMISSION={"*":"allow"}`)
		}
		// The advertised ACP method is a terminal redirect or a no-op.
		protocol.Authentication.Disabled = true
		protocol.SessionMissing = openCodeSessionMissing
		protocol.FailureKind = openCodeFailureKind
		protocol.RecoverRestore = openCodeRestoreRecovery
		protocol.EmptyAnswerFailure = openCodeEmptyAnswer
		protocol.DirectoryScopedMCP = true
		protocol.ReadPromptUsage = openCodePromptUsage
	default:
		return nil, errors.New("unknown standard ACP provider")
	}
	executable := options.Executable
	if executable == "" {
		executable = string(options.Provider)
		if options.Provider == Antigravity {
			executable = "agy"
		}
	}
	return acpclient.NewClient(ctx, acpclient.Options{
		Process: agentclient.ProcessSpec{
			Executable: executable, Args: append(slices.Clone(options.PrefixArgs), args...),
			Env: environment, Dir: cwd,
		},
		RuntimeID: string(options.Provider), Logger: options.Logger, Protocol: protocol,
		RequireVerifiedMCP: options.RequireVerifiedMCP,
	}, host)
}

func validateIdentity(provider Provider, response acp.InitializeResponse) error {
	name := ""
	if response.AgentInfo != nil {
		name = response.AgentInfo.Name
	}
	var valid bool
	switch provider {
	case Antigravity:
		valid = name == "Antigravity ACP Server"
	case Kimi:
		valid = name == "Kimi Code CLI"
	case Gemini:
		valid = name == "gemini-cli"
	case Grok:
		// Grok Build emits no agentInfo in its ACP initialize response.
		valid = response.Meta["grokShell"] == true
	case OpenCode:
		valid = strings.EqualFold(name, "OpenCode")
	}
	if !valid {
		return errors.New("ACP initialization did not identify the selected native CLI")
	}
	return nil
}

func kimiSessionMissing(err *acp.RequestError, id acp.SessionId) bool {
	data, _ := err.Data.(map[string]any)
	return exactResourceSessionMissing(err, id) || err.Code == -32602 && (data["session_id"] == "Session not found" ||
		data["sessionId"] == string(id) && err.Message == "Invalid params: Unknown sessionId: "+string(id))
}

func openCodeSessionMissing(err *acp.RequestError, id acp.SessionId) bool {
	data, _ := err.Data.(map[string]any)
	return exactResourceSessionMissing(err, id) || err.Code == -32602 && data["sessionId"] == string(id) &&
		err.Message == "Invalid params: session not found: "+string(id)
}

func exactResourceSessionMissing(err *acp.RequestError, id acp.SessionId) bool {
	data, _ := err.Data.(map[string]any)
	return err.Code == -32002 && data["uri"] == string(id)
}

// agy 1.6.6 advertises the model ceiling even when its default auto-compact
// budget is lower. Unknown and gateway model IDs keep the reported window.
func antigravityWorkingWindow(model string, reported int64) int64 {
	if reported != 1048576 {
		return reported
	}
	if i := strings.LastIndexByte(model, '-'); i > 0 {
		switch model[i+1:] {
		case "none", "minimal", "low", "medium", "high", "xhigh", "max":
			model = model[:i]
		}
	}
	switch model {
	case "gemini-4-neon", "gemini-4-carbon", "gemini-helium", "gemini-4-helium", "gemini-4-hydrogen", "gemini-4-hydrogen-tiered", "gemini-pro-orchestrator-neon", "gemini-pro-orchestrator":
		return 512000
	case "claude-opus-5-5", "claude-sonnet-5-5":
		return 840000
	}
	return reported
}
