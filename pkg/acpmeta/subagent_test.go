package acpmeta

import (
	"encoding/json"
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
