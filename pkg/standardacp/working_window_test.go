package standardacp

import "testing"

func TestAntigravityWorkingWindow(t *testing.T) {
	for id, want := range map[string]int64{"gemini-4-carbon-high": 512000, "claude-sonnet-5-5": 840000, "claude-opus-5-5:low": 1048576, "another-model": 1048576} {
		if got := antigravityWorkingWindow(id, 1048576); got != want || antigravityWorkingWindow(id, 200000) != 200000 {
			t.Fatalf("%s window = %d", id, got)
		}
	}
}
