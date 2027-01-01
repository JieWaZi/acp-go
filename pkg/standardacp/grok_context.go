package standardacp

import (
	"encoding/json"
	"math"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpclient"
)

type grokContext struct{}

func (grokContext) Used(meta map[string]any) int64 {
	value, _ := meta["totalTokens"].(float64)
	if value <= 0 || value > maxExactMetadataCounter || math.Trunc(value) != value || meta["isReplay"] == true {
		return 0
	}
	return int64(value)
}

func (grokContext) Window(raw json.RawMessage) int64 {
	var directory struct {
		// Current is the model selected for this session.
		Current string `json:"currentModelId"`
		// Models is the advertised directory, not a separate catalog request.
		Models []struct {
			// ID identifies a selectable model.
			ID string `json:"modelId"`
			// Meta carries native model-specific limits.
			Meta map[string]any `json:"_meta"`
		} `json:"availableModels"`
	}
	if json.Unmarshal(raw, &directory) != nil {
		return 0
	}
	var fallback int64
	for _, model := range directory.Models {
		count := func(key string) int64 {
			n, _ := model.Meta[key].(float64)
			if n > 0 && n <= maxExactMetadataCounter && math.Trunc(n) == n {
				return int64(n)
			}
			return 0
		}
		if model.ID == directory.Current && model.ID != "" && model.Meta != nil {
			if n := count("contextWindow"); n > 0 {
				return n
			}
			return count("totalContextTokens")
		}
		if fallback == 0 {
			fallback = count("totalContextTokens")
		}
	}
	return fallback
}

func (g grokContext) Notification(method, kind string, params json.RawMessage) (acpclient.ContextReport, bool) {
	var report acpclient.ContextReport
	switch strings.TrimPrefix(method, "_") {
	case "x.ai/models/update":
		var target struct {
			// ID is optional on a process-wide directory announcement.
			ID acp.SessionId `json:"sessionId"`
		}
		if json.Unmarshal(params, &target) == nil {
			report.SessionID = target.ID
			report.Window = g.Window(params)
		}
		return report, true
	case acp.ClientMethodSessionUpdate:
		if kind != "response_completed" {
			return report, false
		}
	case "x.ai/session_notification", "x.ai/session/update":
	default:
		return report, false
	}
	var packet struct {
		// Session identifies the active native context.
		Session acp.SessionId `json:"sessionId"`
		// Meta contains the live count outside the standard payload.
		Meta map[string]any `json:"_meta"`
		// Update is the native response boundary including optional billing.
		Update struct {
			// Kind discriminates response completion from other private events.
			Kind string `json:"sessionUpdate"`
			// Usage may be absent even on a successful response.
			Usage json.RawMessage `json:"usage"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &packet) != nil || packet.Update.Kind != "response_completed" {
		return report, false
	}
	if packet.Meta["isReplay"] == true || packet.Session == "" {
		return report, true
	}
	report.SessionID, report.Responded, report.Used = packet.Session, true, g.Used(packet.Meta)
	if report.Used > 0 {
		return report, true
	}
	var usage struct {
		// Input excludes cache reads and writes on a native response.
		Input *int64 `json:"input_tokens"`
		// Output includes all generated tokens.
		Output int64 `json:"output_tokens"`
		// Read and Write account for the cache portion of this request.
		Read int64 `json:"cache_read_input_tokens"`
		// Write counts newly cached input.
		Write int64 `json:"cache_creation_input_tokens"`
	}
	if json.Unmarshal(packet.Update.Usage, &usage) == nil && exactCounter(usage.Input) && exactCounter(&usage.Output) && exactCounter(&usage.Read) && exactCounter(&usage.Write) {
		// The estimate measures input occupancy, including both cache categories.
		total := *usage.Input + usage.Read + usage.Write
		if exactCounter(&total) {
			report.Billed = total
		}
	}
	return report, true
}
