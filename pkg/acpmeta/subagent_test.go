package acpmeta

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSubagentEvidence(t *testing.T) {
	original := map[string]any{"vendor": true}
	s := Subagent{ID: "c", ParentID: "p", RunID: "r", ToolCallID: "t", Role: "reviewer", Model: "model", Name: "review", Status: "failed", Activity: "read", Result: "done"}
	meta := WithSubagent(original, s)
	if len(original) != 1 || meta["vendor"] != true {
		t.Fatal("provider metadata changed")
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip map[string]any
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatal(err)
	}
	for _, value := range []map[string]any{meta, roundTrip} {
		if got, ok := ReadSubagent(value); !ok || got != s {
			t.Fatalf("round trip: %#v", got)
		}
	}
	for _, invalid := range []Subagent{{}, {ID: "a", ParentID: "a"}, {ID: "a", Status: "ok"}, {ID: "a", DelegationOnly: true, Status: "completed"}} {
		if _, ok := ReadSubagent(WithSubagent(nil, invalid)); ok {
			t.Fatalf("invalid evidence accepted: %v", invalid)
		}
	}
}

func TestSubagentDetailEnvelope(t *testing.T) {
	// JSON round trips must retain displayable evidence without forwarding raw tool data.
	summary := strings.Repeat("核", 700)
	answer := "第一行\n" + strings.Repeat("测", 4200)
	child, ok := ReadSubagent(map[string]any{subagentKey: map[string]any{
		"id": "child", "status": "failed", "task": summary, "failure": "timeout", "result": answer,
		"operation": map[string]any{"id": "op", "kind": "edit", "status": "failed", "file": `C:\work\src\foo.go`, "input": "private"},
	}})
	if !ok {
		t.Fatal("lost child")
	}
	raw, err := json.Marshal(WithSubagent(nil, child))
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	got := wire[subagentKey]
	op, _ := got["operation"].(map[string]any)
	if got["task"] != strings.Repeat("核", 512) || got["failure"] != "timeout" || got["result"] != string([]rune(answer)[:4096]) || op["file"] != "foo.go" || op["id"] != "op" || strings.Contains(string(raw), "private") {
		t.Fatalf("unsafe or incomplete subagent detail, keys %d operation %v", len(got), op)
	}
}

func TestSubagentDetailReadOnlyProjection(t *testing.T) {
	for _, file := range []string{"https://example.org/private?secret", "../", "..", "file?token=abc", "file\x00.go", "bidi\u202e.exe"} {
		if got := SubagentFile(file); got != "" {
			t.Fatalf("unsafe file hint %q", got)
		}
	}
	child, ok := ReadSubagent(map[string]any{subagentKey: map[string]any{"id": "agent", "operation": map[string]any{"id": "call", "kind": "Read /private", "file": "private/foo.go", "status": "completed"}}})
	if !ok || child.Operation == nil || child.Operation.File != "foo.go" || child.Operation.Kind != "other" {
		t.Fatalf("unbounded wire operation %+v", child.Operation)
	}
	meta := WithSubagent(nil, child)
	child.Operation.Status = "failed"
	again, _ := ReadSubagent(meta)
	if again.Operation.Status != "completed" {
		t.Fatal("mutation escaped metadata capture")
	}
}
