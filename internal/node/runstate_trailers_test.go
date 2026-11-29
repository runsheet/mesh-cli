package node

import (
	"testing"
	"time"
)

// The day's trailer count round-trips through node.trailers, adds up
// within a day and starts afresh on the next.
func TestTrailerCountsRoundTrip(t *testing.T) {
	s := RunState{Dir: t.TempDir()}
	if _, ok := s.TrailerCounts(); ok {
		t.Fatal("a fresh run state has trailer counts")
	}
	want := TrailerCounts{Day: "2026-11-29", Stripped: 3}
	if err := s.WriteTrailerCounts(want); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.TrailerCounts(); !ok || got != want {
		t.Fatalf("TrailerCounts() = %+v, %v; want %+v", got, ok, want)
	}

	day := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	if err := s.NoteTrailerStripped(day, 2); err != nil {
		t.Fatal(err)
	}
	if got := s.TrailersToday(day); got != 5 {
		t.Fatalf("TrailersToday = %d, want 5", got)
	}
	next := day.Add(24 * time.Hour)
	if got := s.TrailersToday(next); got != 0 {
		t.Fatalf("the next day reads %d, want 0", got)
	}
	if err := s.NoteTrailerStripped(next, 1); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.TrailerCounts(); got != (TrailerCounts{Day: "2026-11-30", Stripped: 1}) {
		t.Fatalf("after the next day's strip: %+v", got)
	}
}
