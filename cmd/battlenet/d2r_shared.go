package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"maps"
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
	past        *stashLease
}

var sharedTabs = map[string]map[string]stashData{} // guarded by charMu
var playingStashes sync.Map

// Only an operator can grant a time-limited trial. Keep the deadline outside
// the game save so neither client fields nor checkpoints can extend it.
// Check admission before taking the engine tick gate or any world locks.
func sharedStashAllowed(subject string, id uint64) bool {
	switch os.Getenv("BATTLENET_D2_SHARED_STASH") {
	case "1":
		return true
	case "":
	default:
		return false
	}
	if rewardsDB == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var allowed bool
	err := rewardsDB.pool.QueryRow(ctx, `SELECT COALESCE(shared_stash_until > now(), false)
 FROM d2r_characters WHERE subject=$1 AND id=$2`, subject, int64(id)).Scan(&allowed)
	return err == nil && allowed
}

func acquireStash(subject string, c d2rCharacter) *stashLease {
	flags := c.runtimeFlags()
	if flags&0x20 == 0 || subject == "" || c.ID == 0 || !sharedStashAllowed(subject, c.ID) {
		return nil
	}
	season := uint64(0)
	if flags&0x40 != 0 {
		season = max(c.Season, 1)
	}
	charMu.Lock()
	defer charMu.Unlock()
	reserve := func(n uint64, past bool) *stashLease {
		key := stashKey{subject, fmt.Sprintf("%d:%d", flags&4, n)}
		data := sharedTabs[subject][key.mode]
		if past && len(data.Items) == 0 && data.Gold == (tabGold{}) {
			return nil
		}
		lease := &stashLease{stashKey: key, hero: c.ID, version: data.Version, initialGold: data.Gold}
		if _, busy := playingStashes.LoadOrStore(key, lease); busy {
			return nil
		}
		return lease
	}
	lease := reserve(season, false)
	// Never lend a previous-season row while its final Ladder session owns it.
	if current := currentLadderSeason(); lease != nil && season == 0 && current > 1 {
		lease.past = reserve(current-1, true)
	}
	return lease
}

func (s *stashLease) groups() []*stashLease {
	if s == nil {
		return nil
	}
	if s.past == nil {
		return []*stashLease{s}
	}
	return []*stashLease{s, s.past}
}

func (s *stashLease) release() {
	if s != nil {
		s.past.release()
		playingStashes.CompareAndDelete(s.stashKey, s)
	}
}

func (s *stashLease) valid(subject string, id uint64) bool {
	current, _ := playingStashes.Load(s.stashKey)
	return current == s && subject == s.subject && id == s.hero && sharedTabs[subject][s.mode].Version == s.version
}

// A held item without a free backpack cell belongs to the character.
const handContainer = 254

// Iron Golem uses one private item record. BodyLoc stores the cast rank.
const ironGolemContainer = 255

func (s *stashLease) restore(c d2rCharacter) ([]d2rSavedItem, bool) {
	for _, it := range c.Items {
		if it.Container > 5 && it.Container != handContainer && it.Container != ironGolemContainer {
			return nil, false
		}
	}
	if s == nil {
		return c.Items, true
	}
	charMu.Lock()
	defer charMu.Unlock()
	items := slices.Clone(c.Items)
	for group, lease := range s.groups() {
		if !lease.valid(s.subject, c.ID) {
			return nil, false
		}
		for _, it := range sharedTabs[s.subject][lease.mode].Items {
			if it.Container < 6 || it.Container > 8 {
				return nil, false
			}
			// Keep the stored page stable across rollover. Only the engine needs
			// different container numbers while both sets are present.
			it.Container += uint8(group * 3)
			items = append(items, it)
		}
	}
	return items, true
}

func (s *stashLease) registration(player uint32, x, y uint16) []byte {
	if s == nil {
		return nil
	}
	var out []byte
	for group, lease := range s.groups() {
		for i, id := range lease.ids {
			out = append(out, assignPlayer(id, 0, fmt.Sprintf("SharedStash%d", group*3+i+1), x, y)...)
			out = appendUnitState(out, 0xa7, 0, id, 186)
			var bind [24]byte
			bind[0] = 0x83
			bind[17] = byte(group)
			binary.LittleEndian.PutUint32(bind[1:], player)
			binary.LittleEndian.PutUint32(bind[5:], id)
			binary.LittleEndian.PutUint32(bind[19:], uint32(i))
			// Ordinary pages use type zero. Both current and Past page lists skip type 1.
			bind[23] = 0
			out = append(out, bind[:]...)
		}
	}
	return out
}

type stashWrite struct {
	undoDrop bool
	lease    *stashLease
	data     stashData
}

func (p *gsPlayer) inventoryCheckpoint(snap *charSnapshot, items []d2rSavedItem, merc *d2rMerc, progress uint64, quests *[96]byte) *pendingInventory {
	groups := p.stash.groups()
	writes := make([]stashWrite, len(groups))
	if snap == nil || (len(groups) > 0) != (snap.SharedGold != nil) || (len(groups) > 1) != (snap.PastGold != nil) {
		return nil
	}
	balances := [2]*tabGold{snap.SharedGold, snap.PastGold}
	for i, s := range groups {
		writes[i].lease = s
		writes[i].data.Gold = *balances[i]
	}
	private := items
	if len(groups) > 0 {
		private = nil
	}
	for _, it := range items {
		if it.Container <= 5 || it.Container == handContainer || it.Container == ironGolemContainer {
			if len(groups) > 0 {
				private = append(private, it)
			}
			continue
		}
		group := int(it.Container-6) / 3
		if group >= len(writes) {
			return nil
		}
		it.Container -= uint8(group * 3)
		writes[group].data.Items = append(writes[group].data.Items, it)
	}
	return &pendingInventory{
		Snap: snap, Items: private, Merc: merc, Progress: progress,
		Difficulty: p.world.difficulty, Quests: quests, writes: writes, stash: p.stash,
	}
}

func (p *gsPlayer) saveInventory(snap *charSnapshot, items []d2rSavedItem, merc *d2rMerc, progress uint64, quests *[96]byte) bool {
	return p.saveWithDrop(snap, items, merc, progress, quests, nil)
}

func (p *gsPlayer) saveWithDrop(snap *charSnapshot, items []d2rSavedItem, merc *d2rMerc, progress uint64, quests *[96]byte, before *pendingInventory) bool {
	save := p.inventoryCheckpoint(snap, items, merc, progress, quests)
	if save == nil {
		return false
	}
	if !commitWithDrop(p.subject, p.charID, snap, progress, &save.Items, merc, save.Difficulty, quests, save.writes, before) {
		p.pending = save
		return false
	}
	p.pending = nil
	worldsMu.Lock()
	p.char.Items, p.char.Merc = save.Items, merc
	worldsMu.Unlock()
	return true
}

// The engine enforces withdrawal-only actions. Check the persisted cells too,
// so a misrouted snapshot cannot add anything to a previous-season tab.
func withdrawalOnly(old, next stashData) bool {
	for i, n := range next.Gold {
		if n > old.Gold[i] {
			return false
		}
	}
	cells := make(map[[3]byte]d2rSavedItem, len(old.Items))
	for _, it := range old.Items {
		cells[[3]byte{it.Container, it.X, it.Y}] = it
	}
	for _, it := range next.Items {
		cell := [3]byte{it.Container, it.X, it.Y}
		if saved, ok := cells[cell]; !ok || it != saved {
			return false
		}
		delete(cells, cell)
	}
	return true
}

// Publish the hero and all attached tabs under charMu. Reject a stale
// version on either set before allowing a subsequent save to see the changes.
func commitRosterLocked(subject string, index int, c d2rCharacter, writes []stashWrite) bool {
	roster := charRosters[subject]
	old := roster[index]
	if len(writes) == 0 {
		roster[index] = c
		if saveCharacterLocked(subject, c) {
			return true
		}
		roster[index] = old
		return false
	}
	previous := sharedTabs[subject]
	modes := maps.Clone(previous)
	if modes == nil {
		modes = map[string]stashData{}
	}
	for i := range writes {
		w := &writes[i]
		s := w.lease
		if !s.valid(subject, c.ID) || !w.data.Gold.valid() {
			return false
		}
		if i == 1 && !withdrawalOnly(previous[s.mode], w.data) {
			// Only reverse one unpublished withdrawal at this exact tab version.
			prev := previous[s.mode]
			if !w.undoDrop || prev.Gold != w.data.Gold || len(w.data.Items) != len(prev.Items)+1 || !withdrawalOnly(w.data, prev) {
				return false
			}
		}
		w.data.Version = s.version + 1
		modes[s.mode] = w.data
	}
	roster[index] = c
	sharedTabs[subject] = modes
	ok := false
	if rewardsDB == nil {
		ok = saveCharactersLocked()
	} else if err := saveStashesDB(subject, c, writes); err != nil {
		log.Printf("CHARACTERS: shared checkpoint id=%d failed: %v", c.ID, err)
	} else {
		ok = true
	}
	if ok {
		for _, w := range writes {
			w.lease.version = w.data.Version
		}
		return true
	}
	roster[index] = old
	if previous == nil {
		delete(sharedTabs, subject)
	} else {
		sharedTabs[subject] = previous
	}
	return false
}

func saveStashesDB(subject string, c d2rCharacter, writes []stashWrite) error {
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
	tag, err := tx.Exec(ctx, `UPDATE d2r_characters SET data=$3,updated_at=now() WHERE id=$1 AND subject=$2`, int64(c.ID), subject, string(raw))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("missing character")
	}
	for _, w := range writes {
		s, next := w.lease, w.data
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
	}
	return tx.Commit(ctx)
}

// Describe the shape of an experimental controller transfer without
// retaining account, character, item or owner identifiers. Values outside
// known page, slot and cell ranges are reported as unknown.
func (s *stashLease) transferLayout(pkt []byte) string {
	if s == nil || len(pkt) == 0 {
		return ""
	}
	op := pkt[0]
	switch op {
	case 0x54, 0x55, 0x56, 0x57, 0x58, 0x53, 0x5e:
	default:
		return ""
	}
	if len(pkt) != clientPacketSizes[op] {
		return ""
	}
	word := func(i int) uint32 { return binary.LittleEndian.Uint32(pkt[i:]) }
	field := func(n uint32) string {
		if n <= 16 || n == 255 {
			return fmt.Sprint(n)
		}
		if n == 65535 || n == 0xffffffff {
			return "auto"
		}
		return "other"
	}
	cell := func(n uint32) string { return field(n&65535) + "," + field(n>>16) }
	owner := func(n uint32) string {
		if n == 0 || n == 0xffffffff {
			return "none"
		}
		if slices.Contains(s.ids[:], n) {
			return "current"
		}
		if s.past != nil && slices.Contains(s.past.ids[:], n) {
			return "past"
		}
		return "other"
	}
	switch op {
	case 0x54:
		return fmt.Sprintf("move from=%s at=%s to=%s cell=%s", field(word(5)), cell(word(9)), field(word(13)), cell(word(17)))
	case 0x55:
		return fmt.Sprintf("transfer owner=%s from=%s at=%s to=%s cell=%s direction=%s", owner(word(5)), field(word(9)), cell(word(13)), field(word(17)), cell(word(21)), field(word(25)))
	case 0x58:
		return fmt.Sprintf("unequip owner=%s page=%s slot=%s cell=%s", owner(word(5)), field(word(13)), field(word(9)), cell(word(17)))
	case 0x5e:
		return fmt.Sprintf("belt removal owner=%s page=%s slot=%s cell=%s", owner(word(5)), field(uint32(pkt[13])), field(uint32(pkt[14])), cell(word(9)))
	default:
		at := 5
		if op == 0x57 {
			at = 9
		}
		return fmt.Sprintf("placement op=%#x owner=%s page=%s at=%s slot=%s", op, owner(word(at)), field(word(at+4)), cell(word(at+8)), field(word(at+12)))
	}
}

// Both private and shared tabs use page 4. Let the engine validate
// the registered owner while the gateway holds back placement packets.
func isStashBeltMove(raw []byte) bool {
	// Manual belt placement and swaps carry only the held item ID,
	// expected occupant and slot. The cursor may belong to a shared tab.
	return (len(raw) == 13 && raw[0] == 0x26) ||
		(len(raw) == 21 && raw[0] == 0x53 && binary.LittleEndian.Uint32(raw[9:]) == 4) ||
		(len(raw) == 33 && raw[0] == 0x5e && raw[13] == 4)
}

// Held equipment commands identify the item without naming its tab.
func isStashEquip(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case 0x1a, 0x1b, 0x1d, 0x1e:
		return true
	case 0x5a:
		return len(raw) == 37 && binary.LittleEndian.Uint32(raw[17:]) == 4
	case 0x58:
		return len(raw) == 21 && binary.LittleEndian.Uint32(raw[13:]) == 4
	case 0x56:
		return len(raw) == 21 && binary.LittleEndian.Uint32(raw[9:]) == 4
	case 0x57:
		return len(raw) == 29 && binary.LittleEndian.Uint32(raw[13:]) == 4
	}
	return false
}

func isGroundDrop(raw []byte) bool {
	return len(raw) > 0 && (raw[0] == 0x17 || raw[0] == 0x47 || (raw[0] == 0x5e && len(raw) == 33 && raw[13] == 255))
}

// A walk pickup or party share may already be in the engine while its
// tick save waits for saveMu. Capture it before debiting the drop. Keep
// the two reads and stage adjacent, never holding the engine over storage.
func (p *gsPlayer) stageDrop(raw []byte) (before *pendingInventory, changed, ok bool) {
	engine := d2Engine
	engine.mu.Lock()
	defer engine.mu.Unlock()
	game, id := p.world.gameID, p.connID
	items, merc, loaded := engine.stateLocked(game, id)
	if !loaded {
		return nil, false, false
	}
	snap, valid := engine.snapshotLocked(game, id, engOpQuerySnap)
	if !valid {
		return nil, false, false
	}
	before = p.inventoryCheckpoint(snap, items, merc, 0, nil)
	if before == nil {
		return nil, false, false
	}
	changed, ok = engine.dropCommandLocked(engOpStageDrop, game, id, raw)
	return before, changed, ok
}

// The socket stops on false. Keep character writes serialized, but do not
// block other games' ticks while storage holds up a private drop.
func (p *gsPlayer) transferInventory(raw []byte) bool {
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	drop := isGroundDrop(raw)
	if p.retired || d2Engine == nil || (!drop && p.stash == nil) {
		return false
	}
	game, id := p.world.gameID, p.connID
	var before *pendingInventory
	if drop {
		// Settle a known failed save even when the new request is stale.
		if p.pending != nil {
			snap, items, merc, ok := d2Engine.checkpoint(game, id, false)
			if !ok || !p.saveInventory(snap, items, merc, 0, nil) {
				return false
			}
		}
		var changed, ok bool
		before, changed, ok = p.stageDrop(raw)
		if !ok {
			if before != nil {
				p.pending = before
				engineRemoveClient(game, id)
			}
			return false
		}
		if !changed {
			return true
		}
	} else {
		// Exclude ticks from the command and snapshot only. The owner
		// cannot see the move until both halves commit together.
		d2Engine.tickGate.RLock()
		worldsMu.Lock()
		p.tabSaving = true
		worldsMu.Unlock()
		engineClientCmd(game, id, raw)
	}
	snap, items, merc, ok := d2Engine.checkpoint(game, id, false)
	if !drop {
		d2Engine.tickGate.RUnlock()
	}
	saved := ok && p.saveWithDrop(snap, items, merc, 0, nil, before)
	if !drop {
		worldsMu.Lock()
		if saved {
			p.tabSaving = false
			if p.ready {
				for _, b := range p.pendingEngine {
					p.send(b)
				}
				p.pendingEngine = nil
			}
		} else {
			// The command loop will close this session and retry on leave.
			p.pendingEngine = nil
		}
		worldsMu.Unlock()
	}
	if !saved {
		if drop {
			// Retry the pre-drop inventory on leave. The unpublished debit
			// must never supersede a pickup already taken from the ground.
			p.pending = before
			engineRemoveClient(game, id)
			log.Printf("D2GS: discarded uncommitted drop game=%d connection=%d", game, id)
		}
		return false
	}
	if drop && !d2Engine.publishSavedDrop(game, id, p.charID) {
		before.UndoDrop = true
		for i := range before.writes {
			before.writes[i].undoDrop = true
		}
		p.pending = before
		engineRemoveClient(game, id)
		log.Printf("D2GS: restoring unpublished drop game=%d connection=%d", game, id)
		return false
	}
	p.applySnapshot(snap)
	return true
}
