package standardacp

import (
	acp "github.com/JieWaZi/acp-go-sdk"
	"testing"
)

func TestAntigravityToolFields(t *testing.T) {
	chunk := map[string]any{"TargetContent": "old", "ReplacementContent": "new"}
	args := map[string]any{"TargetFile": "a", "ReplacementChunks": []any{chunk}, "path": "canonical", "Query": "term", "Target": "permission", "extra": false}
	out := map[string]any{"stdout": "canonical", "combinedOutput": "other", "exit_code": 2}
	update := acp.UpdateToolCall("call", acp.WithUpdateRawInput(args), acp.WithUpdateRawOutput(out))
	normalizeAntigravityTool(&update)
	if args["file_path"] != nil || args["path"] != "canonical" || args["Target"] != "permission" || args["old_string"] != nil || args["query"] != "term" || args["extra"] != false || args["edits"] == nil || args["ReplacementChunks"] != nil || chunk["old_string"] != "old" || chunk["new_string"] != "new" {
		t.Fatalf("edit arguments: %+v", args)
	}
	if out["stdout"] != "canonical" || out["combinedOutput"] != "other" || out["exitCode"] != 2 {
		t.Fatalf("result fields: %+v", out)
	}
}
