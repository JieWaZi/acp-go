package acpclient

import (
	"context"
	"testing"

	acp "github.com/JieWaZi/acp-go-sdk"
)

func TestSessionSkillsFollowsCommandSnapshots(t *testing.T) {
	s := &session{id: "current"}
	c := &Client{sessions: map[acp.SessionId]*session{s.id: s}}
	c.opts.Protocol.SkillDescription = func(cmd acp.AvailableCommand) (string, bool) { return cmd.Description, cmd.Name != "help" }
	if _, ok := c.SessionSkills(t.Context(), s.id); ok {
		t.Fatal("missing command report should allow discovery")
	}
	replace := func(commands ...acp.AvailableCommand) {
		update := &receivedUpdate{}
		update.note.Update.AvailableCommandsUpdate = &acp.SessionAvailableCommandsUpdate{AvailableCommands: commands}
		if !c.applySessionUpdateLocked(s, update) {
			t.Fatal("update rejected")
		}
	}
	replace(acp.AvailableCommand{Name: "/project-check", Description: "local"}, acp.AvailableCommand{Name: "help"})
	got, ok := c.SessionSkills(t.Context(), s.id)
	if !ok || len(got) != 1 || got[0].Invocation != "/project-check" || got[0].Description != "local" {
		t.Fatalf("%v %v", got, ok)
	}
	got[0].Name = "changed"
	if again, _ := c.SessionSkills(t.Context(), s.id); again[0].Name != "project-check" {
		t.Fatal("shared mutable data")
	}
	replace()
	if got, ok := c.SessionSkills(t.Context(), s.id); !ok || len(got) != 0 {
		t.Fatalf("empty report: %v %v", got, ok)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, ok := c.SessionSkills(ctx, s.id); ok {
		t.Fatal("context canceled")
	}
}
