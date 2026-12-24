package main

import (
	"testing"
	"time"
)

func advanceStore(grace time.Duration) (*store, *Player, *Player, *Player) {
	s := queueStore()
	s.advanceGrace = grace
	q := &Player{ID: "queue", Kind: User, Adopted: true, Connected: true, QueueCommand: "continuous", State: Playing, Current: 1,
		Queue: []Entry{{ID: 1}, {ID: 2}, {ID: 3}}, OutputID: "fast", OutputIDs: []string{"fast", "slow"}}
	fast := &Player{ID: "fast", Kind: Device, Adopted: true, Connected: true}
	slow := &Player{ID: "slow", Kind: Device, Adopted: true, Connected: true}
	for _, p := range []*Player{q, fast, slow} {
		s.players[p.ID] = p
	}
	s.copyPlayback(fast, q)
	s.copyPlayback(slow, q)
	return s, q, fast, slow
}

// A secondary output still playing the finished track keeps it until it reports
// its own end, so its gapless session is not restarted by the primary's advance.
func TestAdvanceWaitsForSlowerOutput(t *testing.T) {
	s, q, fast, slow := advanceStore(time.Minute)
	slowVersion := slow.Version
	if err := s.report(fast.ID, report{Version: fast.Version, Entry: 1, State: Playing, Ended: true}); err != nil {
		t.Fatal(err)
	}
	if q.Current != 2 || fast.Current != 2 {
		t.Fatalf("primary did not advance: queue %d fast %d", q.Current, fast.Current)
	}
	if slow.Current != 1 || slow.Version != slowVersion || slow.advanceHold == nil {
		t.Fatalf("slower output moved on before finishing: entry %d version %d", slow.Current, slow.Version)
	}
	if err := s.report(slow.ID, report{Version: slow.Version, Entry: 1, State: Playing, Ended: true}); err != nil {
		t.Fatal(err)
	}
	if slow.Current != 2 || slow.Version == slowVersion || slow.advanceHold != nil || q.Current != 2 {
		t.Fatalf("slower output's end did not release it: entry %d, queue %d", slow.Current, q.Current)
	}
}

func TestAdvanceGraceExpires(t *testing.T) {
	s, _, fast, slow := advanceStore(20 * time.Millisecond)
	if err := s.report(fast.ID, report{Version: fast.Version, Entry: 1, State: Playing, Ended: true}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		current, held := slow.Current, slow.advanceHold != nil
		s.mu.Unlock()
		if current == 2 && !held {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("hold never expired: entry %d", current)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Explicit commands apply to every output at once.
func TestExplicitCommandReleasesHold(t *testing.T) {
	s, q, fast, slow := advanceStore(time.Minute)
	if err := s.report(fast.ID, report{Version: fast.Version, Entry: 1, State: Playing, Ended: true}); err != nil {
		t.Fatal(err)
	}
	s.start(q, 3, 0)
	s.sendQueue(q)
	if slow.Current != 3 || slow.advanceHold != nil {
		t.Fatalf("explicit command did not reach the held output: entry %d", slow.Current)
	}
}

func TestAdvanceGraceDisabled(t *testing.T) {
	s, _, fast, slow := advanceStore(0)
	if err := s.report(fast.ID, report{Version: fast.Version, Entry: 1, State: Playing, Ended: true}); err != nil {
		t.Fatal(err)
	}
	if slow.Current != 2 || slow.advanceHold != nil {
		t.Fatalf("zero grace still held the output: entry %d", slow.Current)
	}
}
