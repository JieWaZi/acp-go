package cursor

import (
	"testing"

	acp "github.com/JieWaZi/acp-go-sdk"
)

func TestCursorSkillTags(t *testing.T) {
	parse := cursorProtocol(&Client{}).SkillDescription
	for _, scope := range []string{"user skill", "project skill", "builtin skill", "skill"} {
		if got, ok := parse(acp.AvailableCommand{Description: "Lint (" + scope + ")"}); !ok || got != "Lint" {
			t.Fatalf("%q %v", got, ok)
		}
	}
	if _, ok := parse(acp.AvailableCommand{Description: "List skills"}); ok {
		t.Error("builtin")
	}
}
