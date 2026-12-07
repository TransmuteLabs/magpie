package routes

import (
	"slices"
	"testing"

	"github.com/yetone/magpie/internal/provider"
)

// A group editor's preview uses the pool's order without advancing its live
// turn, weighted credits, drain seat or probe count.
func TestPeekMovesNothing(t *testing.T) {
	catalog := NewCatalog()
	t.Cleanup(catalog.RegisterRotation())
	rotate, _ := catalog.Find(provider.Rotate)
	drain, _ := catalog.Find(provider.Drain)
	paceDrain, _ := catalog.Find(provider.PaceDrain)
	fastest, _ := catalog.Find(provider.Fastest)
	seats := []Seat{{Key: "a", Known: true}, {Key: "b", Known: true}, {Key: "c", Known: true}}
	show := func(routing, pool string, seats []Seat) []int {
		preview, _ := catalog.NewPlanPreview().Find(routing)
		return Apply(preview, pool, seats)
	}

	// Rotate: peeking again and again shows the same start, the request
	// after them starts there
	Apply(rotate, "rot", seats)
	for range 4 {
		if got := show(provider.Rotate, "rot", seats); !slices.Equal(got, []int{1, 2, 0}) {
			t.Fatalf("rotate peek: %v", got)
		}
	}
	if got := Apply(rotate, "rot", seats); !slices.Equal(got, []int{1, 2, 0}) {
		t.Fatalf("rotate after peeks: %v, want the turn the peek showed", got)
	}

	// Round: a peek picks as the next real pick does, and charges nothing
	keys, w, rests := []string{"a", "b"}, []int{1, 3}, []bool{false, false}
	weighted := []Seat{{Key: "a", Weight: 1}, {Key: "b", Weight: 3}}
	var real []int
	for range 4 {
		peek := show(provider.Weighted, "wr", weighted)[0]
		if again := show(provider.Weighted, "wr", weighted)[0]; again != peek {
			t.Fatalf("round: a peek moved the round (%d then %d)", peek, again)
		}
		got := catalog.Round("wr", keys, w, rests)
		if got != peek {
			t.Fatalf("round: peek %d, then the real pick %d", peek, got)
		}
		real = append(real, got)
	}
	if !slices.Equal(real, []int{1, 0, 1, 1}) {
		t.Fatalf("round 1:3 over 4: %v", real)
	}

	// Drain: a peek with the first used up shows the next, and doesn't go
	// on to it — with the first renewed the pool still starts at it
	spent := slices.Clone(seats)
	spent[0].Used = 100
	if got := show(provider.Drain, "dr", spent); got[0] != 1 {
		t.Fatalf("drain peek: %v", got)
	}
	if got := Apply(drain, "dr", seats); got[0] != 0 {
		t.Fatalf("drain after a peek: %v, want the pool where it was", got)
	}

	paced := []Seat{{Key: "a", Known: true, Pace: 2}, {Key: "b", Known: true, Pace: 1}}
	Apply(paceDrain, "pd", paced)
	paused := slices.Clone(paced)
	paused[0].Resting = true
	if got := show(provider.PaceDrain, "pd", paused); got[0] != 1 {
		t.Fatalf("pace drain peek: %v", got)
	}
	if got := Apply(paceDrain, "pd", paced); got[0] != 0 {
		t.Fatalf("pace drain after a peek: %v, want the original seat", got)
	}

	// Fastest: peeks don't count toward the probe of the unmeasured seat
	timed := []Seat{{Key: "a", TTFT: 1}, {Key: "b"}}
	for range ProbeEvery * 2 {
		if got := show(provider.Fastest, "fa", timed); got[0] != 0 {
			t.Fatalf("fastest peek probed: %v", got)
		}
	}
	for i := 1; i < ProbeEvery; i++ {
		if got := Apply(fastest, "fa", timed); got[0] != 0 {
			t.Fatalf("fastest request %d probed early: %v", i, got)
		}
	}
	if got := show(provider.Fastest, "fa", timed); got[0] != 1 {
		t.Fatalf("fastest preview at request %d: %v, want the probe", ProbeEvery, got)
	}
	if got := Apply(fastest, "fa", timed); got[0] != 1 {
		t.Fatalf("fastest request %d: %v, want the probe", ProbeEvery, got)
	}
}

func TestPreviewFollowsTheServingRegistration(t *testing.T) {
	catalog := NewCatalog()
	check := func(served, preview bool) {
		t.Helper()
		got, found := catalog.FindPreview(provider.Rotate)
		if found != served || (got.Order != nil) != preview {
			t.Fatalf("served=%v preview=%v, want %v/%v", found, got.Order != nil, served, preview)
		}
	}
	check(false, false)
	stop := catalog.RegisterRotation()
	t.Cleanup(stop)
	check(true, true)
	remove := catalog.Register(Option{ID: provider.Rotate}, Ordered)
	t.Cleanup(remove)
	check(true, false)
	remove()
	check(true, true)
	stop()
	check(false, false)
}
