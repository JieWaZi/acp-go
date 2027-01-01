package claude

import (
	"encoding/json"
	"testing"

	acp "github.com/JieWaZi/acp-go-sdk"
	"github.com/JieWaZi/acp-go/pkg/claude/protocol"
)

func TestSkillListUsesInitAndSkipsTerminalCommands(t *testing.T) {
	s := &session{open: true}
	c := &Client{initialized: true, sessions: map[acp.SessionId]*session{"a": s}}
	if _, ok := c.SessionSkills(t.Context(), "a"); ok {
		t.Fatal("unconfirmed list must allow disk fallback")
	}
	if err := json.Unmarshal([]byte(`{"skills":["pkg:lint","exit","terminal","account","not-invocable"],"slash_commands":["pkg:lint","exit","terminal","account","compact"],"terminal_slash_commands":["terminal"]}`), &s.init); err != nil {
		t.Fatal(err)
	}
	s.initialization.Commands = []protocol.SlashCommand{{Name: "pkg:lint", Description: "Lint"}, {Name: "compact", Builtin: true}}
	got, ok := c.SessionSkills(t.Context(), "a")
	if !ok || len(got) != 2 || got[1].Invocation != "/pkg:lint" || got[1].Description != "Lint" {
		t.Fatalf("%v %v", got, ok)
	}
	s.systemLocked(&protocol.SystemMessage{Subtype: "commands_changed", Skills: []string{"new"}, SlashCommands: []string{"new"}})
	got, ok = c.SessionSkills(t.Context(), "a")
	if !ok || len(got) != 1 || got[0].Invocation != "/new" {
		t.Fatalf("stale catalog: %v %v", got, ok)
	}
}

func TestPromptContentPreservesSkillWithImageAndFacts(t *testing.T) {
	raw, err := promptContent([]acp.ContentBlock{
		acp.TextBlock("/pkg:review run"),
		acp.ImageBlock("aW1n", "image/png"),
		acp.TextBlock("Workspace context"),
		acp.ResourceLinkBlock("source", "file:///file"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []protocol.ContentBlock
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Type != "image" || got[0].Source == nil || got[0].Source.Data != "aW1n" || got[1].Type != "text" || got[1].Text != "/pkg:review run\nWorkspace context\nsource (file:///file)" {
		t.Fatalf("unexpected trailing prompt: %s", raw)
	}
}
