package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"slices"
	"sync"
	"time"
)

// The client splits transfers across three independently capped balances.
type tabGold [3]uint32

func (g tabGold) valid() bool { return max(g[0], g[1], g[2]) <= 2500000 }

func (g *tabGold) UnmarshalJSON(raw []byte) error {
	var values []uint32
	if err := json.Unmarshal(raw, &values); err != nil {
		return err
	}
	if len(values) != len(g) {
		return fmt.Errorf("invalid shared balance count")
	}
	*g = tabGold(values)
	if !g.valid() {
		return fmt.Errorf("invalid shared balance")
	}
	return nil
}

// Shared tabs belong to an account and mode, even after its last hero is deleted.
// Pin the mode at join so a season change cannot redirect a pending checkpoint.
type stashData struct {
	Gold    tabGold        `json:"gold"`
	Version int64          `json:"version"`
	Items   []d2rSavedItem `json:"items"`
}

type stashKey struct{ subject, mode string }

type stashLease struct {
	stashKey
	hero        uint64
	version     int64
	ids         [3]uint32
	initialGold tabGold
}

var sharedTabs = map[string]map[string]stashData{} // guarded by charMu
var playingStashes sync.Map

func acquireStash(subject string, c d2rCharacter) *stashLease {
	flags := c.runtimeFlags()
	if os.Getenv("BATTLENET_D2_SHARED_STASH") != "1" || flags&0x20 == 0 || subject == "" || c.ID == 0 {
		return nil
	}
	season := uint64(0)
	if flags&0x40 != 0 {
		season = max(c.Season, 1)
	}
	key := stashKey{subject, fmt.Sprintf("%d:%d", flags&4, season)}
	lease := &stashLease{stashKey: key, hero: c.ID}
	if _, busy := playingStashes.LoadOrStore(key, lease); busy {
		return nil
	}
	charMu.Lock()
	data := sharedTabs[subject][key.mode]
	lease.version, lease.initialGold = data.Version, data.Gold
	charMu.Unlock()
	return lease
}

func (s *stashLease) release() {
	if s != nil {
		playingStashes.CompareAndDelete(s.stashKey, s)
	}
}

func (s *stashLease) valid(subject string, id uint64) bool {
	current, _ := playingStashes.Load(s.stashKey)
	return current == s && subject == s.subject && id == s.hero && sharedTabs[subject][s.mode].Version == s.version
}

func (s *stashLease) restore(c d2rCharacter) ([]d2rSavedItem, bool) {
	for _, it := range c.Items {
		if it.Container > 5 {
			return nil, false
		}
	}
	if s == nil {
		return c.Items, true
	}
	charMu.Lock()
	defer charMu.Unlock()
	if !s.valid(s.subject, c.ID) {
		return nil, false
	}
	tabs := sharedTabs[s.subject][s.mode].Items
	for _, it := range tabs {
		if it.Container < 6 || it.Container > 8 {
			return nil, false
		}
	}
	return append(slices.Clone(c.Items), tabs...), true
}

func (s *stashLease) registration(player uint32, x, y uint16) []byte {
	if s == nil {
		return nil
	}
	var out []byte
	for i, id := range s.ids {
		out = append(out, assignPlayer(id, 0, fmt.Sprintf("SharedStash%d", i+1), x, y)...)
		out = appendUnitState(out, 0xa7, 0, id, 186)
		var bind [24]byte
		bind[0] = 0x83
		binary.LittleEndian.PutUint32(bind[1:], player)
		binary.LittleEndian.PutUint32(bind[5:], id)
		binary.LittleEndian.PutUint32(bind[19:], uint32(i))
		bind[23] = 1
		out = append(out, bind[:]...)
	}
	return out
}

func (p *gsPlayer) saveInventory(snap *charSnapshot, items []d2rSavedItem, merc *d2rMerc, progress uint64, quests *[96]byte) bool {
	private := items
	var tabs []d2rSavedItem
	if p.stash != nil {
		private = nil
	}
	for _, it := range items {
		switch {
		case it.Container <= 5:
			if p.stash != nil {
				private = append(private, it)
			}
		case it.Container <= 8 && p.stash != nil:
			tabs = append(tabs, it)
		default:
			return false
		}
	}
	if snap != nil && (p.stash != nil) != (snap.SharedGold != nil) {
		return false
	}
	if !commitCharacterState(p.subject, p.charID, snap, progress, &private, merc, p.world.difficulty, quests, p.stash, tabs) {
		return false
	}
	worldsMu.Lock()
	p.char.Items, p.char.Merc = private, merc
	worldsMu.Unlock()
	return true
}

// Publish both halves of a move under charMu. A subsequent unrelated file
// rewrite must never include a failed character or tab update.
func commitRosterLocked(subject string, index int, c d2rCharacter, s *stashLease, items []d2rSavedItem, gold *tabGold) bool {
	roster := charRosters[subject]
	old := roster[index]
	if (s != nil && !s.valid(subject, c.ID)) || (gold != nil && (s == nil || !gold.valid())) {
		return false
	}
	roster[index] = c
	if s == nil {
		if saveCharacterLocked(subject, c) {
			return true
		}
		roster[index] = old
		return false
	}
	modes := sharedTabs[subject]
	previous := modes[s.mode]
	next := stashData{Version: s.version + 1, Items: items, Gold: previous.Gold}
	if gold != nil {
		next.Gold = *gold
	}
	if modes == nil {
		modes = map[string]stashData{}
		sharedTabs[subject] = modes
	}
	modes[s.mode] = next
	ok := false
	if rewardsDB == nil {
		ok = saveCharactersLocked()
	} else if err := s.saveDB(c, next); err != nil {
		log.Printf("CHARACTERS: shared checkpoint id=%d failed: %v", c.ID, err)
	} else {
		ok = true
	}
	if ok {
		s.version = next.Version
		return true
	}
	roster[index] = old
	if previous.Version == 0 {
		delete(modes, s.mode)
	} else {
		modes[s.mode] = previous
	}
	if len(modes) == 0 {
		delete(sharedTabs, subject)
	}
	return false
}

func (s *stashLease) saveDB(c d2rCharacter, next stashData) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := rewardsDB.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE d2r_characters SET data=$3,updated_at=now() WHERE id=$1 AND subject=$2`, int64(c.ID), s.subject, string(raw))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("missing character")
	}
	raw, err = json.Marshal(next.Items)
	if err != nil {
		return err
	}
	if s.version == 0 {
		tag, err = tx.Exec(ctx, `INSERT INTO d2r_shared_stash(subject,mode,version,items,gold) VALUES ($1,$2,1,$3,$4) ON CONFLICT DO NOTHING`, s.subject, s.mode, string(raw), next.Gold)
	} else {
		tag, err = tx.Exec(ctx, `UPDATE d2r_shared_stash SET version=version+1,items=$3,gold=$5 WHERE subject=$1 AND mode=$2 AND version=$4`, s.subject, s.mode, string(raw), s.version, next.Gold)
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("stale shared stash")
	}
	return tx.Commit(ctx)
}

// Do not process a subsequent command or flush the movement packets before
// both halves of a shared move have been saved. Leave retries a failed save.
func (p *gsPlayer) transferShared(raw []byte) bool {
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	if p.retired || p.stash == nil || d2Engine == nil {
		return false
	}
	d2Engine.tickGate.RLock()
	defer d2Engine.tickGate.RUnlock()
	engineClientCmd(p.world.gameID, p.connID, raw)
	snap, items, merc, ok := d2Engine.checkpoint(p.world.gameID, p.connID, false)
	if !ok || !p.saveInventory(snap, items, merc, 0, nil) {
		return false
	}
	p.applySnapshot(snap)
	return true
}
