package standardacp

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/acpmeta"
)

// OpenCode may report a manually requested compaction as a session metadata
// update. Auto markers can refer to a different prompt in the same queue.
func openCodeCompaction(u acp.SessionUpdate, _ json.RawMessage) (acpmeta.ContextCompaction, bool) {
	if u.SessionInfoUpdate == nil {
		return acpmeta.ContextCompaction{}, false
	}
	m, _ := u.SessionInfoUpdate.Meta["opencode/compaction"].(map[string]any)
	id, _ := m["messageId"].(string)
	if id == "" || len(id) > 512 || m["reason"] != "manual" {
		return acpmeta.ContextCompaction{}, false
	}
	b := acpmeta.ContextCompaction{ID: id}
	switch m["status"] {
	case "started":
		b.Status = acpmeta.CompactionRunning
	case "completed":
	case "failed":
		b.Status = acpmeta.CompactionFailed
		e, _ := m["error"].(map[string]any)
		if e["type"] == "aborted" || e["type"] == "compaction.interrupted" {
			b.Status = acpmeta.CompactionCancelled
		}
	default:
		return acpmeta.ContextCompaction{}, false
	}
	return b, true
}

const kimiBackgroundVersion = "2.7.3"

// Kimi 2.7.3 and later 2.x releases can send the final context or compaction
// report after the prompt reply. The session must also advertise /compact.
func kimiBackgroundReports(version string) bool {
	minorPatch, ok := strings.CutPrefix(version, "2.")
	minor, patch, found := strings.Cut(minorPatch, ".")
	if !ok || !found || minor == "" || patch == "" || strings.Trim(minor+patch, "0123456789") != "" {
		return false
	}
	m, errM := strconv.Atoi(minor)
	p, errP := strconv.Atoi(patch)
	return errM == nil && errP == nil && (m > 7 || m == 7 && p >= 3)
}

const kimiCompactionStart = "Context compaction started — it runs in the background and the compacted context applies once it finishes."
const kimiCount = `([0-9]{1,3}(?:,[0-9]{3})+|[0-9]+)`

var kimiCompactionResult = regexp.MustCompile(`^Compaction completed\.\n- Messages compacted: ` + kimiCount + `(?:\n- Tokens before: ` + kimiCount + `\n- Tokens after: ` + kimiCount + `)?$`)

// Kimi reports this control as anonymous, plain text. Keep attributed model
// replies and rich content intact even if their text quotes the CLI message.
func kimiCompaction(u acp.SessionUpdate, raw json.RawMessage) (acpmeta.ContextCompaction, bool) {
	chunk := u.AgentMessageChunk
	if chunk == nil || chunk.Content.Text == nil {
		return acpmeta.ContextCompaction{}, false
	}
	text := chunk.Content.Text.Text
	if text != kimiCompactionStart && !strings.HasPrefix(text, "Compaction ") {
		return acpmeta.ContextCompaction{}, false
	}
	var message struct {
		// Kind is the ACP message discriminator.
		Kind string `json:"sessionUpdate"`
		// Content admits the two fields of a plain text block only.
		Content struct {
			// Type identifies plain text.
			Type string `json:"type"`
			// Text holds the control report.
			Text string `json:"text"`
		} `json:"content"`
		// ID must be null or absent for CLI control messages.
		ID any `json:"messageId"`
		// Meta must be null or absent for CLI control messages.
		Meta any `json:"_meta"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&message) != nil || message.ID != nil || message.Meta != nil || message.Content.Type != "text" {
		return acpmeta.ContextCompaction{}, false
	}
	b := acpmeta.ContextCompaction{ID: "kimi"}
	switch {
	case text == kimiCompactionStart:
		b.Status = acpmeta.CompactionRunning
	case text == "Compaction cancelled.":
		b.Status = acpmeta.CompactionCancelled
	case strings.HasPrefix(text, "Compaction failed: "):
		b.Status = acpmeta.CompactionFailed
	default:
		parts := kimiCompactionResult.FindStringSubmatch(text)
		if parts == nil {
			return acpmeta.ContextCompaction{}, false
		}
		count := func(raw string) int64 {
			n, err := strconv.ParseInt(strings.ReplaceAll(raw, ",", ""), 10, 53)
			if err != nil {
				return 0
			}
			return n
		}
		b.TokensBefore = count(parts[2])
		b.TokensAfter = count(parts[3])
	}
	return b, true
}
