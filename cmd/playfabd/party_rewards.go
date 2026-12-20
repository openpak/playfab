package main

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	emit "github.com/openpak/rewards-emit"

	"openpak/playfab/internal/party"
)

// partySessionMetrics maps PlayFab TitleIds whose Party relay sessions report
// to OpenPak Rewards under game_sessions.<slug>.
var partySessionMetrics = map[string]string{
	"DB8C6": "game_sessions.grounded",
	"94845": "game_sessions.core-keeper",
	"A0C71": "game_sessions.doom-plus-doom-ii",
}

// isNumericSearchHandle reports whether a room's SearchHandleId is a decimal
// Switch NEX gathering ID (used when Grounded runs in Switch-only mode, where
// openpak-switch-grounded already tracks and emits game_sessions.grounded).
// Crossplay sessions use Xbox MPSD UUID handles and bypass Switch NEX.
func isNumericSearchHandle(handle string) bool {
	handle = strings.TrimSpace(handle)
	if handle == "" {
		return false
	}
	_, err := strconv.ParseUint(handle, 10, 64)
	return err == nil
}

// isSwitchNEXSession returns true if any active CloudScript room hosted by one
// of playFabIDs for title carries a numeric Switch NEX gathering handle.
func (g *gameRoomStore) isSwitchNEXSession(title string, playFabIDs []string) bool {
	if g == nil || len(playFabIDs) == 0 {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, pfID := range playFabIDs {
		roomID, ok := g.byCreator[title+":"+strings.ToUpper(strings.TrimSpace(pfID))]
		if !ok {
			continue
		}
		if room, ok := g.rooms[title+":"+roomID]; ok {
			if isNumericSearchHandle(stringField(room, "SearchHandleId")) {
				return true
			}
		}
	}
	return false
}

// partySessionTracker turns PlayFab Party network snapshots into Rewards
// game_sessions.<slug> events once >= 2 distinct accounts share a network
// continuously for minTime. Accounts are identified directly by OpenPak
// account_id so Crossplay sessions work across every platform.
type partySessionTracker struct {
	rw      *emit.Client
	min     time.Duration
	since   map[string]time.Time
	emitted map[string]bool
	onEmit  func(emit.Event) // optional test hook
}

func newPartySessionTracker(rw *emit.Client, min time.Duration) *partySessionTracker {
	if min <= 0 {
		min = emit.SessionMin()
	}
	return &partySessionTracker{
		rw:      rw,
		min:     min,
		since:   make(map[string]time.Time),
		emitted: make(map[string]bool),
	}
}

type partySessionRoom struct {
	Metric   string
	ID       string
	Accounts []string
}

func (t *partySessionTracker) tick(now time.Time, rooms []partySessionRoom) int {
	seen := make(map[string]bool)
	sent := 0
	sort.Slice(rooms, func(i, j int) bool {
		if rooms[i].Metric != rooms[j].Metric {
			return rooms[i].Metric < rooms[j].Metric
		}
		return rooms[i].ID < rooms[j].ID
	})
	for _, r := range rooms {
		if r.Metric == "" || r.ID == "" {
			continue
		}
		uniq := make(map[string]bool, len(r.Accounts))
		for _, a := range r.Accounts {
			a = strings.ToLower(strings.TrimSpace(a))
			if a != "" {
				uniq[a] = true
			}
		}
		if len(uniq) < 2 {
			continue
		}
		accts := make([]string, 0, len(uniq))
		for a := range uniq {
			accts = append(accts, a)
		}
		sort.Strings(accts)
		for _, acct := range accts {
			k := r.Metric + "\x00" + r.ID + "\x00" + acct
			seen[k] = true
			if _, ok := t.since[k]; !ok {
				t.since[k] = now
			}
			if !t.emitted[k] && now.Sub(t.since[k]) >= t.min {
				t.emitted[k] = true
				ev := emit.Event{
					ID:      r.Metric + ":party:" + r.ID + ":" + acct,
					Metric:  r.Metric,
					Account: acct,
					Keys:    []string{"party:" + r.ID},
					At:      now,
				}
				if t.onEmit != nil {
					t.onEmit(ev)
				} else if t.rw != nil {
					t.rw.Event(ev)
				}
				sent++
			}
		}
	}
	for k := range t.since {
		if !seen[k] {
			delete(t.since, k)
		}
	}
	for k := range t.emitted {
		if !seen[k] {
			delete(t.emitted, k)
		}
	}
	return sent
}

func (s *server) snapshotPartySessions() []partySessionRoom {
	if s == nil || s.party == nil || s.state == nil {
		return nil
	}
	return s.buildPartySessionRooms(s.party.SnapshotNetworks())
}

func (s *server) buildPartySessionRooms(snaps []party.NetworkSnapshot) []partySessionRoom {
	if len(snaps) == 0 {
		return nil
	}
	out := make([]partySessionRoom, 0, len(snaps))
	for _, snap := range snaps {
		metric := partySessionMetrics[strings.ToUpper(snap.TitleID)]
		if metric == "" || snap.NetworkID == "" || len(snap.EntityIDs) < 2 {
			continue
		}
		accts := make([]string, 0, len(snap.EntityIDs))
		pfIDs := make([]string, 0, len(snap.EntityIDs))
		for _, eid := range snap.EntityIDs {
			if p, ok := s.state.playerByEntityID(snap.TitleID, eid); ok {
				if p.AccountID != "" {
					accts = append(accts, p.AccountID)
				}
				if p.PlayFabID != "" {
					pfIDs = append(pfIDs, p.PlayFabID)
				}
			}
		}
		if len(accts) < 2 {
			continue
		}
		// Avoid double-counting Grounded Switch-only sessions that are already
		// tracked via openpak-switch-grounded NEX gatherings.
		if strings.EqualFold(snap.TitleID, "DB8C6") && s.roomStore().isSwitchNEXSession(snap.TitleID, pfIDs) {
			continue
		}
		out = append(out, partySessionRoom{
			Metric:   metric,
			ID:       snap.NetworkID,
			Accounts: accts,
		})
	}
	return out
}

func (s *server) startPartyRewardsWatcher(ctx context.Context, rw *emit.Client) {
	if s == nil || s.party == nil || rw == nil || !rw.Enabled() {
		return
	}
	tracker := newPartySessionTracker(rw, emit.SessionMin())
	go func() {
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				tracker.tick(now, s.snapshotPartySessions())
			}
		}
	}()
}
