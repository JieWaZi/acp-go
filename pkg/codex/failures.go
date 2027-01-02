package codex

import (
	"errors"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/agentclient"
	"github.com/JieWaZi/acp-go/pkg/codex/protocol"
)

// Map only app-server facts. A failed tool or a recoverable stream retry
// is not a failed turn, and additionalDetails can contain private data.
func codexTurnFailure(native *protocol.Error) error {
	const fallback = "Codex reported a failed turn"
	if native == nil {
		return errors.New(fallback)
	}
	rpc := &acp.RequestError{Code: -32603, Message: agentclient.NativeFailureMessage(safeDiagnostic(native.Message))}
	if kind := codexTurnFailureKind(native.CodexErrorInfo); kind != "" {
		rpc.Data = map[string]any{"errorKind": kind}
	}
	if rpc.Message == "" {
		rpc.Message = fallback
	}
	return immutableNativeError(rpc)
}

func codexFailureKind(code protocol.CodexErrorInfoEnum) string {
	switch code {
	case protocol.ContextWindowExceeded:
		return "context_window_exceeded"
	case protocol.CodexAppServerProtocolSchemasUsageLimitExceeded, "apiKeySpendLimitExceeded",
		"projectSpendLimitExceeded", "organizationSpendLimitExceeded", "gatewaySpendLimitExceeded":
		return "quota_exhausted"
	case "rateLimitExceeded":
		return "rate_limit"
	case protocol.Unauthorized:
		return "authentication_failed"
	case protocol.ServerOverloaded, "flexUnavailable", "policyCapacityUnavailable":
		return "overloaded"
	case protocol.InternalServerError:
		return "server_error"
	case "modelNotFound":
		return "model_not_found"
	}
	return ""
}

func codexTurnFailureKind(info *protocol.CodexErrorInfoUnion) string {
	if info == nil {
		return ""
	}
	if info.Enum != nil {
		return codexFailureKind(*info.Enum)
	}
	transport := info.CodexErrorInfo
	if transport == nil || transport.ActiveTurnNotSteerable != nil {
		return ""
	}
	var status int64
	switch {
	case transport.HTTPConnectionFailed != nil:
		status = value(transport.HTTPConnectionFailed.HTTPStatusCode)
	case transport.ResponseStreamConnectionFailed != nil:
		status = value(transport.ResponseStreamConnectionFailed.HTTPStatusCode)
	case transport.ResponseStreamDisconnected != nil:
		status = value(transport.ResponseStreamDisconnected.HTTPStatusCode)
	case transport.ResponseTooManyFailedAttempts != nil:
		status = value(transport.ResponseTooManyFailedAttempts.HTTPStatusCode)
	}
	switch {
	case status == 401:
		return "authentication_failed"
	case status == 429:
		return "rate_limit"
	case status == 408 || status == 504:
		return "timeout"
	case status >= 500 && status < 600:
		return "server_error"
	}
	return ""
}
