package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestRepoOf(t *testing.T) {
	for client, want := range map[string]string{
		"auto-mobile-oss/simee/ci": "auto-mobile-oss/simee",
		"tinkworks/mek":            "tinkworks/mek",
		"laptop":                   "",
		"":                         "",
	} {
		if got := repoOf(client); got != want {
			t.Errorf("repoOf(%q) = %q, want %q", client, got, want)
		}
	}
}

// build notes a build of 5-second Execute calls, one every 10 s, from start to end (minutes).
func build(b *builds, repo, invocation string, start time.Time, from, to float64) {
	for at := from; at <= to; at += 1.0 / 6 {
		t := start.Add(time.Duration(at * float64(time.Minute)))
		b.start(repo, invocation, t)
		b.end(repo, invocation, t.Add(5*time.Second))
	}
}

// of is a lease of each tenant.
func of(builders ...string) []lease {
	var leases []lease
	for _, builder := range builders {
		leases = append(leases, lease{builder, "any"})
	}
	return leases
}

func TestIdleLearnsEachTenantsGaps(t *testing.T) {
	b := newBuilds()
	start := time.Unix(0, 0)
	// No history: the default.
	if got := b.idleFor(nil); got != idleDefault {
		t.Fatalf("with nothing known: %v", got)
	}
	// simee: 4-minute builds, each 3 minutes after the last ended.
	for i := range 6 {
		at := float64(i * 7)
		build(b, "o/simee", string(rune('a'+i)), start, at, at+4)
	}
	// The calls are 10 s apart, so the gaps are 3 to 3.2 minutes.
	simee := b.idleFor(of("o/simee"))
	if simee < 4*time.Minute || simee > 4*time.Minute+20*time.Second {
		t.Fatalf("simee, gaps of about 3 minutes: %v, want about 4m", simee)
	}
	if got := b.idleFor(of("o/new")); got != idleDefault {
		t.Fatalf("a tenant not seen before: %v", got)
	}
	// rare: builds an hour apart. Alone, it waits the least, though simee builds at the same time.
	for i := range 4 {
		at := float64(100 + i*60)
		build(b, "o/rare", string(rune('a'+i)), start, at, at+2)
	}
	b.start("o/simee", "z", start.Add(282*time.Minute))
	if got := b.idleFor(of("o/rare")); got != idleMin {
		t.Fatalf("rare, gaps of an hour: %v, want %v", got, idleMin)
	}
	// Woken for both: the longer wait wins.
	if got, want := b.idleFor(of("o/rare", "o/simee")), b.idleFor(of("o/simee")); got != want {
		t.Fatalf("both: %v, want simee's %v", got, want)
	}
}

func TestBuilderIsTheTenantOrTheLegacyRepository(t *testing.T) {
	legacy := context.Background()
	for _, c := range []struct {
		ctx          context.Context
		client, want string
	}{
		{legacy, "o/r/ci", "o/r"},
		{legacy, "", ""},
		{withTenant(legacy, legacyTenant), "o/r/ci", "o/r"},
		{withTenant(legacy, "o/mine"), "o/other/ci", "o/mine"}, // the header has no say
		{withTenant(legacy, "o/mine"), "", "o/mine"},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(c.ctx)
		if c.client != "" {
			r.Header.Set(clientHeader, c.client)
		}
		if got, _ := buildOf(r); got != c.want {
			t.Errorf("a call of %q by %q is a build of %q, want %q", tenantOf(c.ctx), c.client, got, c.want)
		}
	}
}

func TestRepoWaitBounds(t *testing.T) {
	gaps := func(d time.Duration) []time.Duration { return []time.Duration{d, d, d, d} }
	cases := []struct {
		gaps []time.Duration
		want time.Duration
	}{
		{nil, idleDefault},
		{[]time.Duration{time.Second, time.Second}, idleDefault},                             // too few to learn from
		{gaps(5 * time.Second), idleMargin + 5*time.Second},                                  // builds back to back
		{gaps(9 * time.Minute), 10 * time.Minute},                                            // the usual gap and the margin
		{gaps(14 * time.Minute), idleMax},                                                    // at the limit
		{gaps(20 * time.Minute), idleMin},                                                    // too far apart to wait for
		{[]time.Duration{time.Minute, time.Minute, time.Minute, time.Hour}, 2 * time.Minute}, // one outlier
	}
	for _, c := range cases {
		if got := repoWait(c.gaps); got != c.want {
			t.Errorf("repoWait(%v) = %v, want %v", c.gaps, got, c.want)
		}
	}
}

func TestBuildsSideBySideAreNoGap(t *testing.T) {
	b := newBuilds()
	at := func(seconds int) time.Time { return time.Unix(int64(seconds), 0) }
	// Each round, two CI jobs of one repository build side by side, their calls interleaved.
	for round := range 5 {
		base := round * 600
		first, second := fmt.Sprint("a", round), fmt.Sprint("b", round)
		for i := 0; i < 240; i += 20 {
			b.start("o/r", first, at(base+i))
			b.start("o/r", second, at(base+i+5))
			b.end("o/r", first, at(base+i+10))
			b.end("o/r", second, at(base+i+15))
		}
	}
	// A round's last call is at 235 s and the next round starts at 600 s: one gap of 365 s per round,
	// none between the two jobs.
	r := b.repos["o/r"]
	if len(r.gaps) != 4 {
		t.Fatalf("gaps %v, want 4", r.gaps)
	}
	for _, gap := range r.gaps {
		if gap != 365*time.Second {
			t.Fatalf("gaps %v, want 365 s each", r.gaps)
		}
	}
}

func TestOpenListsBuildsWithACallOpen(t *testing.T) {
	b := newBuilds()
	at := time.Unix(0, 0)
	b.start("o/b", "2", at)
	b.start("o/a", "1", at)
	b.start("o/a", "1", at) // a second call of the same build
	b.start("o/a", "0", at)
	b.end("o/a", "0", at)
	b.end("o/a", "1", at)
	if got, want := b.open(), []lease{{"o/a", "1"}, {"o/b", "2"}}; !slices.Equal(got, want) {
		t.Fatalf("open: %v, want %v", got, want)
	}
}
