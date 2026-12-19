package main

import (
	"testing"
	"time"

	emit "github.com/openpak/rewards-emit"

	"openpak/playfab/internal/party"
)

func TestPartySessionTrackerCrossplayAndDedup(t *testing.T) {
	var events []emit.Event
	tr := newPartySessionTracker(nil, 3*time.Minute)
	tr.onEmit = func(ev emit.Event) { events = append(events, ev) }

	t0 := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	netID := "11111111-2222-3333-4444-555555555555"

	// Solo player never counts.
	if n := tr.tick(t0, []partySessionRoom{{Metric: "game_sessions.grounded", ID: netID, Accounts: []string{"acct-a"}}}); n != 0 {
		t.Fatalf("solo tick emitted %d events", n)
	}
	if n := tr.tick(t0.Add(5*time.Minute), []partySessionRoom{{Metric: "game_sessions.grounded", ID: netID, Accounts: []string{"acct-a"}}}); n != 0 {
		t.Fatalf("solo 5m tick emitted %d events", n)
	}

	// Two players join: starts clock at t1, does not emit at +2m, emits once each at +3m.
	t1 := t0.Add(6 * time.Minute)
	room := []partySessionRoom{{Metric: "game_sessions.grounded", ID: netID, Accounts: []string{"acct-a", "acct-b"}}}
	if n := tr.tick(t1, room); n != 0 {
		t.Fatalf("t1 emitted %d", n)
	}
	if n := tr.tick(t1.Add(2*time.Minute), room); n != 0 {
		t.Fatalf("t1+2m emitted %d", n)
	}
	if n := tr.tick(t1.Add(3*time.Minute), room); n != 2 {
		t.Fatalf("t1+3m emitted %d want 2", n)
	}
	// Subsequent ticks must not double-emit.
	if n := tr.tick(t1.Add(6*time.Minute), room); n != 0 {
		t.Fatalf("t1+6m double-emitted %d", n)
	}
	if len(events) != 2 {
		t.Fatalf("got %d events want 2", len(events))
	}
	if events[0].Metric != "game_sessions.grounded" || events[0].Account != "acct-a" || events[0].ID != "game_sessions.grounded:party:"+netID+":acct-a" {
		t.Fatalf("unexpected event[0]: %+v", events[0])
	}
	if events[1].Account != "acct-b" || len(events[1].Keys) != 1 || events[1].Keys[0] != "party:"+netID {
		t.Fatalf("unexpected event[1]: %+v", events[1])
	}
}

func TestBuildPartySessionRoomsSkipsSwitchNEX(t *testing.T) {
	s, _, _ := testServiceWithApp(t, groundedApplication)

	now := s.now().UTC()
	p1, _, err := s.state.login("DB8C6", "11111111-1111-1111-1111-111111111111", true, now)
	if err != nil {
		t.Fatalf("login p1: %v", err)
	}
	p2, _, err := s.state.login("DB8C6", "22222222-2222-2222-2222-222222222222", true, now)
	if err != nil {
		t.Fatalf("login p2: %v", err)
	}

	snap := []party.NetworkSnapshot{{
		NetworkID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		TitleID:   "DB8C6",
		EntityIDs: []string{p1.EntityID, p2.EntityID},
	}}

	// Switch-only room with numeric NEX gathering SearchHandleId must be skipped.
	s.roomStore().createRoom("DB8C6", p1.PlayFabID, map[string]any{
		"SearchHandleId": "374207",
	})
	if rooms := s.buildPartySessionRooms(snap); len(rooms) != 0 {
		t.Fatalf("expected Switch-only NEX room to be skipped, got %+v", rooms)
	}

	// Crossplay room with MPSD UUID SearchHandleId must be tracked.
	s.roomStore().createRoom("DB8C6", p1.PlayFabID, map[string]any{
		"SearchHandleId": "0b7306ae-08df-5da2-d948-54a22f68d4de",
	})
	rooms := s.buildPartySessionRooms(snap)
	if len(rooms) != 1 || rooms[0].Metric != "game_sessions.grounded" || len(rooms[0].Accounts) != 2 {
		t.Fatalf("expected Crossplay room to be tracked, got %+v", rooms)
	}
}

func TestBuildPartySessionRoomsTracksCoreKeeper(t *testing.T) {
	s, _, _ := testServiceWithApp(t, coreKeeperApplication)

	now := s.now().UTC()
	p1, _, err := s.state.login("94845", "11111111-1111-1111-1111-111111111111", true, now)
	if err != nil {
		t.Fatalf("login p1: %v", err)
	}
	p2, _, err := s.state.login("94845", "22222222-2222-2222-2222-222222222222", true, now)
	if err != nil {
		t.Fatalf("login p2: %v", err)
	}

	snap := []party.NetworkSnapshot{{
		NetworkID: "a506772d-5a5b-f947-a73a-e2679892a561",
		TitleID:   "94845",
		EntityIDs: []string{p1.EntityID, p2.EntityID},
	}}

	rooms := s.buildPartySessionRooms(snap)
	if len(rooms) != 1 || rooms[0].Metric != "game_sessions.core-keeper" || len(rooms[0].Accounts) != 2 {
		t.Fatalf("expected Core Keeper Party room to be tracked, got %+v", rooms)
	}
}
