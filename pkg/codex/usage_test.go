package codex

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/JieWaZi/acp-go/pkg/acpmeta"
	"github.com/JieWaZi/acp-go/pkg/codex/protocol"
)

func TestOptionalCacheWriteDeltaUsesNativeDefaultAndPreservesPresence(t *testing.T) {
	zero, two := pointer(int64(0)), pointer(int64(2))
	for _, tc := range []struct {
		// name describes the cumulative cache-write transition.
		name string
		// start and end preserve the two native field presences.
		start, end *int64
		// want preserves the expected closing field presence.
		want *int64
		// regressed marks a decrease in the actual native count.
		regressed bool
	}{
		{"omitted_to_positive", nil, two, two, false},
		{"explicit_zero_to_positive", zero, two, two, false},
		{"explicit_zero_to_omitted", zero, nil, nil, false},
		{"omitted_to_explicit_zero", nil, zero, zero, false},
		{"positive_to_omitted", two, nil, nil, true},
		{"positive_to_explicit_zero", two, zero, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := tokenCounters{Input: pointer(int64(10)), Read: zero, Write: tc.start, Output: zero, Reasoning: zero, Context: pointer(int64(10))}
			end := tokenCounters{Input: pointer(int64(13)), Read: zero, Write: tc.end, Output: zero, Reasoning: zero, Context: pointer(int64(13))}
			delta, comparable := subtractCounters(&end, &start)
			if countersRegressed(&end, &start) != tc.regressed || comparable == tc.regressed ||
				(delta.Write == nil) != (tc.want == nil) || value(delta.Write) != value(tc.want) {
				t.Fatalf("cache-write transition: comparable=%t, regressed=%t, delta=%v (present=%t)",
					comparable, countersRegressed(&end, &start), value(delta.Write), delta.Write != nil)
			}
		})
	}
}

func TestLastRequestProofRequiresRealMatchAndRequiredCounters(t *testing.T) {
	zero := pointer(int64(0))
	delta := tokenCounters{Input: pointer(int64(3)), Read: zero, Output: zero, Reasoning: zero, Context: pointer(int64(3))}
	last := delta
	last.Write = zero
	if !matchesLastRequest(delta, &last) {
		t.Fatal("explicit last zero must corroborate an omitted cache-write delta")
	}
	last.Write = pointer(int64(1))
	if matchesLastRequest(delta, &last) {
		t.Fatal("different cache writes corroborated the delta")
	}
	last = delta
	last.Output = nil
	if matchesLastRequest(delta, &last) {
		t.Fatal("a missing required last counter corroborated the delta")
	}
	delta.Output = nil
	if matchesLastRequest(delta, &last) {
		t.Fatal("two absent required counters corroborated each other")
	}
	if _, comparable := subtractCounters(&last, &delta); comparable {
		t.Fatal("two absent required cumulative counters were comparable")
	}
}

func TestUsagePublishesNativeCacheWriteDefault(t *testing.T) {
	for _, tc := range []struct {
		// name identifies the native cache-write representation.
		name string
		// write preserves the optional wire counter.
		write *int64
		// wantInput is the noncached part of the inclusive input.
		wantInput int64
		// wantWrite is the native cache-write count after applying its default.
		wantWrite int64
	}{
		{name: "omitted defaults to zero", wantInput: 75},
		{name: "explicit zero", write: pointer(int64(0)), wantInput: 75},
		{name: "positive write", write: pointer(int64(10)), wantInput: 65, wantWrite: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := turnUsage{}
			counts := tokenCounters{Input: pointer(int64(100)), Read: pointer(int64(25)), Write: tc.write,
				Output: pointer(int64(20)), Reasoning: pointer(int64(5))}
			owner.publish(intervalConsumption(counts), "observed_turn")
			got := owner.usage
			if got.InputTokens == nil || *got.InputTokens != tc.wantInput || got.CacheWriteTokens == nil || *got.CacheWriteTokens != tc.wantWrite {
				t.Fatalf("published input=%v write=%v; want input=%d write=%d", got.InputTokens, got.CacheWriteTokens, tc.wantInput, tc.wantWrite)
			}
			if counts.Write != tc.write {
				t.Fatal("normalization changed native field presence")
			}
		})
	}
}

func TestUsageInputBreakdownRejectsInvalidCacheCounts(t *testing.T) {
	owner := turnUsage{}
	maxCount, zero, negative, one := pointer(int64(math.MaxInt64)), pointer(int64(0)), pointer(int64(-1)), pointer(int64(1))
	for _, counts := range []tokenCounters{
		{Input: maxCount, Read: zero, Write: negative, Output: one},
		{Input: maxCount, Read: maxCount, Write: one, Output: one},
		{Input: maxCount, Read: negative, Output: one},
	} {
		for _, observed := range []acpmeta.ModelUsage{intervalConsumption(counts), *addConsumption(nil, intervalConsumption(counts))} {
			owner.publish(observed, "last_request")
			usage := owner.usage
			if usage.InputTokens != nil || usage.OutputTokens == nil || *usage.OutputTokens != 1 {
				t.Fatalf("invalid cache breakdown must leave uncached input unknown and preserve output: %+v", usage)
			}
		}
	}
}

func TestUsageCacheWriteDefaultPreservesOtherUnknownCounters(t *testing.T) {
	got := intervalConsumption(tokenCounters{})
	if got.CacheWriteTokens == nil || *got.CacheWriteTokens != 0 || got.InputTokens != nil ||
		got.CacheReadTokens != nil || got.OutputTokens != nil || got.ReasoningTokens != nil {
		t.Fatalf("native cache-write default changed another unknown counter: %+v", got)
	}
	got = intervalConsumption(tokenCounters{Write: pointer(int64(-1))})
	if got.CacheWriteTokens != nil {
		t.Fatal("invalid native cache-write count became a known default")
	}
}

func TestUsageRejectsInvalidNativeCacheWrite(t *testing.T) {
	for _, count := range []string{"null", `"0"`, "0.5", "9223372036854775808"} {
		t.Run(count, func(t *testing.T) {
			var counters tokenCounters
			if err := json.Unmarshal([]byte(`{"inputTokens":100,"cacheWriteInputTokens":`+count+`}`), &counters); err == nil {
				t.Fatalf("invalid native cache-write %s was accepted", count)
			}
		})
	}
}

func TestUsageOnlyDecomposesCacheEvidenceWithinSameInterval(t *testing.T) {
	client := &Client{}
	owner := &turn{session: &session{}}
	counts := func(input int64, read *int64) *tokenCounters {
		return &tokenCounters{
			Input: pointer(input), Read: read, Output: pointer(int64(0)),
			Reasoning: pointer(int64(0)), Context: pointer(input),
		}
	}
	// First sample identifies this request's inclusive input, but says nothing
	// about cache reads. The next sample provides a cumulative cache count.
	// Its cache-read delta remains unknown until both endpoints have a count.
	client.captureUsageLocked(owner, tokenSnapshot{Total: counts(100, nil), Last: counts(100, nil)})
	client.captureUsageLocked(owner, tokenSnapshot{Total: counts(200, pointer(int64(60))), Last: counts(100, pointer(int64(20)))})
	// The final interval has both endpoints. Only its 75 uncached tokens
	// and 25 cache reads can enter the known disjoint subtotals.
	client.captureUsageLocked(owner, tokenSnapshot{Total: counts(300, pointer(int64(85))), Last: counts(100, pointer(int64(25)))})
	got := owner.outcome.Turn.Usage
	if got == nil || value(got.InputTokens) != 75 || value(got.CacheReadTokens) != 25 {
		if got == nil {
			t.Fatal("expected known request counters")
		}
		t.Fatalf("uncached known=%d, cached known=%d, coverage=%s, complete=%t; want uncached known=75, cached known=25", value(got.InputTokens), value(got.CacheReadTokens), got.Coverage, got.Complete)
	}
}

func TestContextOnlyRestatementDoesNotStartPaidTurn(t *testing.T) {
	floor := &tokenCounters{Input: pointer(int64(990)), Read: pointer(int64(900)), Output: pointer(int64(10)), Reasoning: pointer(int64(5)), Context: pointer(int64(1000))}
	u := turnUsage{previous: &tokenCheckpoint{total: floor}}
	u.capture(tokenSnapshot{Last: &tokenCounters{Context: pointer(int64(100))}, Total: floor, Window: pointer(int64(400))})
	if u.usage != nil || value(u.contextUsage.UsedTokens) != 100 {
		t.Fatalf("context-only restatement became usage %+v", u.usage)
	}
	u.capture(tokenSnapshot{Last: &tokenCounters{Context: pointer(int64(0))}, Total: floor})
	if value(u.contextUsage.UsedTokens) != 100 || value(u.contextUsage.WindowTokens) != 400 {
		t.Fatal("zero sample erased actual context")
	}
}

func TestCodexUnchangedSpendUsesNewestContextOnly(t *testing.T) {
	var u turnUsage
	counts := func(n int64) *tokenCounters {
		return &tokenCounters{Input: pointer(n - 10), Read: pointer(int64(2)), Output: pointer(int64(10)), Reasoning: pointer(int64(3)), Context: pointer(n)}
	}
	u.model = "one"
	u.capture(tokenSnapshot{Last: counts(150), Total: counts(150), Window: pointer(int64(1000))})
	u.capture(tokenSnapshot{Last: counts(30), Total: counts(150)})
	if value(u.contextUsage.WindowTokens) != 1000 {
		t.Fatal("partial update erased window")
	}
	if value(u.usage.InputTokens) != 138 || value(u.usage.OutputTokens) != 10 || value(u.contextUsage.UsedTokens) != 30 {
		t.Fatal("context was charged")
	}
	u.reroute("two")
	u.capture(tokenSnapshot{Last: counts(35), Total: counts(150)})
	if u.contextUsage.WindowTokens != nil {
		t.Fatal("copied the previous model's window")
	}
}

func TestFreshThreadAndConfirmedCompactionReset(t *testing.T) {
	counts := func(n int64) *tokenCounters {
		return &tokenCounters{Input: pointer(n - 10), Read: pointer(int64(2)), Output: pointer(int64(10)), Reasoning: pointer(int64(3)), Context: pointer(n)}
	}
	for _, fresh := range []bool{true, false} {
		u := turnUsage{fresh: fresh, usageGap: true}
		u.capture(tokenSnapshot{Last: counts(150), Total: counts(150)})
		if u.usageGap == fresh {
			t.Fatalf("fresh=%t gap=%t", fresh, u.usageGap)
		}
		u.observeCompaction(protocol.ThreadItem{ID: "a"}, false)
		u.observeCompaction(protocol.ThreadItem{ID: "a"}, true)
		u.capture(tokenSnapshot{Last: counts(30), Total: counts(30)})
		u.capture(tokenSnapshot{Last: counts(30), Total: counts(30)})
		if value(u.usage.InputTokens) != 156 || value(u.usage.OutputTokens) != 20 || value(u.usage.CacheReadTokens) != 4 {
			t.Fatalf("reset counters %+v", u.usage)
		}
	}
}

func TestCodexSpendJumpCountsOnlyAttributedLastRequest(t *testing.T) {
	counts := func(n int64) *tokenCounters {
		return &tokenCounters{Input: pointer(n - 10), Read: pointer(int64(2)), Output: pointer(int64(10)), Reasoning: pointer(int64(3)), Context: pointer(n)}
	}
	u := turnUsage{previous: &tokenCheckpoint{total: counts(100)}}
	u.capture(tokenSnapshot{Last: counts(50), Total: counts(1000)})
	if value(u.usage.InputTokens) != 38 || value(u.usage.OutputTokens) != 10 || !u.usageGap {
		t.Fatalf("unrelated cumulative spend: %+v", u.usage)
	}
}

func TestCompactionDiscardsStaleOccupancyWithoutLosingSpend(t *testing.T) {
	counts := &tokenCounters{Input: pointer(int64(24)), Read: pointer(int64(2)), Output: pointer(int64(2)), Reasoning: pointer(int64(1)), Context: pointer(int64(26))}
	var u turnUsage
	u.capture(tokenSnapshot{Last: counts, Total: counts, Window: pointer(int64(100))})
	u.observeCompaction(protocol.ThreadItem{ID: "a"}, false)
	u.observeCompaction(protocol.ThreadItem{ID: "a"}, true)
	if u.contextUsage.UsedTokens != nil || u.previous.used != 0 || value(u.previous.total.Context) != 26 || value(u.usage.InputTokens) != 22 {
		t.Fatal("old context survived or spend changed")
	}
	u.capture(tokenSnapshot{Last: &tokenCounters{Context: pointer(int64(12))}, Total: counts, Window: pointer(int64(100))})
	u.observeCompaction(protocol.ThreadItem{ID: "a"}, true)
	if value(u.contextUsage.UsedTokens) != 12 {
		t.Fatal("legacy duplicate erased newer occupancy")
	}
}

func TestCompactionCanResetAtFollowingTurn(t *testing.T) {
	counts := func(n int64) *tokenCounters {
		return &tokenCounters{Input: pointer(n - 10), Read: pointer(int64(2)), Output: pointer(int64(10)), Reasoning: pointer(int64(3)), Context: pointer(n)}
	}
	first := turnUsage{fresh: true}
	first.capture(tokenSnapshot{Last: counts(180), Total: counts(180)})
	first.observeCompaction(protocol.ThreadItem{ID: "a"}, false)
	first.observeCompaction(protocol.ThreadItem{ID: "a"}, true)
	next := turnUsage{previous: first.previous}
	next.capture(tokenSnapshot{Last: counts(30), Total: counts(30)})
	next.capture(tokenSnapshot{Last: counts(40), Total: &tokenCounters{Input: pointer(int64(50)), Read: pointer(int64(4)), Output: pointer(int64(20)), Reasoning: pointer(int64(6)), Context: pointer(int64(70))}})
	if next.usage == nil || value(next.usage.InputTokens) != 46 || value(next.usage.OutputTokens) != 20 || next.usageGap {
		t.Fatalf("new native epoch lost: %+v", next.usage)
	}
	next.capture(tokenSnapshot{Last: counts(30), Total: counts(30)})
	if value(next.usage.InputTokens) != 46 {
		t.Fatalf("accepted a second reset: %+v", next.usage)
	}
}
