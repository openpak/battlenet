package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Failed final saves and unpublished debits share a journal. The roster remains
// authoritative if another save or a previous retry already replaced it.
type inventoryJournal struct {
	Format  int
	Base    [32]byte
	Pending pendingInventory
	Tabs    []journalTab
}

// Detect partial writes and accidental changes even when the JSON parses.
type inventoryFileData struct {
	Payload  json.RawMessage
	Checksum [32]byte
}

type journalTab struct {
	Mode    string
	Version int64
	Next    stashData
}

func inventoryBase(subject string, c d2rCharacter) ([32]byte, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(append(append(b, 0), subject...)), nil
}

func inventoryDir() string { return charStorePath() + ".pending" }
func inventoryFile(id uint64) string {
	return filepath.Join(inventoryDir(), strconv.FormatUint(id, 10)+".json")
}

func removeInventoryFile(id uint64) {
	if err := os.Remove(inventoryFile(id)); err != nil && !os.IsNotExist(err) {
		log.Printf("D2GS: removing inventory journal character=%d: %v", id, err)
	}
}

// Serialize publication with account erasure and with the retry worker's
// commit. A failed disk write must still leave the in-memory retry active.
func holdFinalInventory(key characterKey, p *pendingInventory) bool {
	charMu.Lock()
	defer charMu.Unlock()
	for _, hero := range charRosters[key.subject] {
		if hero.ID != key.id {
			continue
		}
		j := inventoryJournal{Format: 1, Pending: *p}
		for _, w := range p.writes {
			j.Tabs = append(j.Tabs, journalTab{Mode: w.lease.mode, Version: w.lease.version, Next: w.data})
		}
		if !playingCharacters.CompareAndSwap(key, struct{}{}, p) {
			return false
		}
		var err error
		j.Base, err = inventoryBase(key.subject, hero)
		if err == nil {
			err = j.write(key.id)
		}
		if err != nil {
			log.Printf("D2GS: inventory retry memory only character=%d: %v", key.id, err)
		}
		return true
	}
	return false
}

func (j *inventoryJournal) write(id uint64) error {
	payload, err := json.Marshal(j)
	if err != nil {
		return err
	}
	data := inventoryFileData{Payload: payload, Checksum: sha256.Sum256(payload)}
	dir := inventoryDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".saving-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), inventoryFile(id)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Run once after loading the roster, before accepting connections. Match
// by globally unique ID and the original owner/hero fingerprint. Do not
// derive stash modes from today's Ladder season or the current trial flag.
func restoreFinalInventories() {
	entries, err := os.ReadDir(inventoryDir())
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		log.Fatalf("D2GS: reading inventory journals: %v", err)
	}
	if len(entries) == 0 {
		return
	}
	type owner struct {
		subject string
		hero    *d2rCharacter
	}
	owners := make(map[uint64]owner)
	for subject, roster := range charRosters {
		for i := range roster {
			owners[roster[i].ID] = owner{subject, &roster[i]}
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".saving-") {
			_ = os.Remove(filepath.Join(inventoryDir(), name))
			continue
		}
		id, err := strconv.ParseUint(strings.TrimSuffix(name, ".json"), 10, 64)
		if err != nil || name != filepath.Base(inventoryFile(id)) || !entry.Type().IsRegular() {
			continue
		}
		original, exists := owners[id]
		if !exists {
			removeInventoryFile(id)
			continue
		}
		raw, err := os.ReadFile(inventoryFile(id))
		if err != nil {
			log.Fatalf("D2GS: reading inventory journal character=%d: %v", id, err)
		}
		key := characterKey{original.subject, id}
		var data inventoryFileData
		var j inventoryJournal
		if json.Unmarshal(raw, &data) != nil || sha256.Sum256(data.Payload) != data.Checksum ||
			json.Unmarshal(data.Payload, &j) != nil || j.Format != 1 || j.Pending.Snap == nil || j.Pending.Difficulty > 2 || len(j.Tabs) > 2 {
			log.Printf("D2GS: invalid inventory journal character=%d", id)
			continue
		}
		base, err := inventoryBase(key.subject, *original.hero)
		if err != nil {
			log.Printf("D2GS: cannot compare inventory journal character=%d: %v", id, err)
			continue
		}
		if j.Base != base || !j.current(key.subject) {
			log.Printf("D2GS: ignoring superseded inventory journal character=%d", id)
			removeInventoryFile(id)
			continue
		}
		if err := j.reserve(key); err != nil {
			log.Printf("D2GS: inventory journal character=%d: %v", id, err)
		}
	}
	retryInventories(time.Now())
}

func (j *inventoryJournal) current(subject string) bool {
	for _, tab := range j.Tabs {
		if sharedTabs[subject][tab.Mode].Version != tab.Version {
			return false
		}
	}
	return true
}

func (j *inventoryJournal) reserve(key characterKey) error {
	p := &j.Pending
	for i, tab := range j.Tabs {
		s := &stashLease{stashKey: stashKey{key.subject, tab.Mode}, hero: key.id, version: tab.Version}
		if _, busy := playingStashes.LoadOrStore(s.stashKey, s); busy {
			p.stash.release()
			return fmt.Errorf("shared tab already reserved")
		}
		if i == 0 {
			p.stash = s
		} else {
			p.stash.past = s
		}
		p.writes = append(p.writes, stashWrite{lease: s, data: tab.Next, undoDrop: p.UndoDrop})
	}
	if _, busy := playingCharacters.LoadOrStore(key, p); busy {
		p.stash.release()
		return fmt.Errorf("character already reserved")
	}
	return nil
}

// Called under charMu immediately before the debit. Match the result
// of that commit, including the version bump on every attached tab.
// A crash before commit leaves a nonmatching journal.
func journalDrop(subject string, after d2rCharacter, before *pendingInventory) error {
	base, err := inventoryBase(subject, after)
	if err != nil {
		return err
	}
	j := inventoryJournal{Format: 1, Base: base, Pending: *before}
	j.Pending.UndoDrop = true
	for _, w := range before.writes {
		j.Tabs = append(j.Tabs, journalTab{Mode: w.lease.mode, Version: w.lease.version + 1, Next: w.data})
	}
	return j.write(after.ID)
}

// No other command may see the pile until its undo record is gone.
// Both the write-ahead file and the roster are saved outside this lock.
func (e *d2EngineProc) publishSavedDrop(game, conn uint32, hero uint64) bool {
	dir, err := os.Open(inventoryDir())
	if err != nil {
		return false
	}
	defer dir.Close()
	return e.releaseDrop(game, conn, hero, dir.Sync)
}

func (e *d2EngineProc) releaseDrop(game, conn uint32, hero uint64, syncDir func() error) bool {
	// Keep a recipient's durable pickup behind the journal deletion,
	// without holding the simulation lock over the directory flush.
	charMu.Lock()
	defer charMu.Unlock()
	if !e.appendAndUnlinkDrop(game, conn, hero) {
		return false
	}
	// Unlink is the release point. A peer can already own this pile,
	// so a sync failure must never re-credit the original owner.
	if err := syncDir(); err != nil {
		log.Printf("D2GS: retrying drop directory sync character=%d: %v", hero, err)
		if err := syncDir(); err != nil {
			log.Printf("D2GS: released drop directory sync failed character=%d: %v", hero, err)
		}
	}
	return true
}

func (e *d2EngineProc) appendAndUnlinkDrop(game, conn uint32, hero uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	status, received := e.dropStatusLocked(engOpPublishDrop, game, conn, nil)
	if received && status == 0 {
		return false
	}
	if received && status == 1 {
		err := os.Remove(inventoryFile(hero))
		if err == nil {
			return true
		}
		log.Printf("D2GS: failed to clear drop journal character=%d: %v", hero, err)
	}
	// A missing or malformed reply cannot establish whether the append
	// occurred. Retract before the next request can observe a pile.
	if _, ok := e.dropCommandLocked(engOpRetractDrop, game, conn, nil); !ok && e.alive {
		// The engine cannot safely serve a pile with a live recovery record.
		e.killLocked()
	}
	return false
}
