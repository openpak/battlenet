package main

import (
	"net"
	"os"
	"slices"
	"testing"
)

func TestInventoryRestore(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Restore", Level: 30, StarterReceived: true})
	ring := d2rSavedItem{Code: "rin", Quality: 2}
	cap := d2rSavedItem{Code: "cap", Quality: 2, Container: 1, BodyLoc: 1}
	potion := d2rSavedItem{Code: "hp1", Quality: 2, Container: 2, X: 3}
	if !engineLoadState(555, 1, []d2rSavedItem{cap, potion}, nil) {
		t.Fatal("initial load")
	}
	original, _, ok := engineQueryState(555, 1)
	if !ok || len(original) != 2 {
		t.Fatal("initial state")
	}
	engineTickAll(555)
	merc := &d2rMerc{Kind: 271, Level: 5, HireID: 3411, NameID: 3411, Seed: 123, Alive: true}
	reject := func(label string, batch []d2rSavedItem) {
		t.Helper()
		if engineLoadState(555, 1, batch, merc) {
			t.Fatalf("accepted %s", label)
		}
		saved, hire, ok := engineQueryState(555, 1)
		if !ok || hire != nil || !slices.Equal(saved, original) {
			t.Fatalf("%s changed saved equipment or hireling", label)
		}
		for _, pkt := range collectGamePackets(t) {
			if pkt[0] == 0x9d {
				t.Fatalf("%s emitted an item", label)
			}
		}
	}
	reject("existing body slot", []d2rSavedItem{ring, cap})
	reject("existing belt slot", []d2rSavedItem{ring, potion})
	potion.X = 2
	reject("repeated belt slot", []d2rSavedItem{potion, potion})
	reject("ring on belt", []d2rSavedItem{ring, {Code: "rin", Container: 2}})
	potion.X = 4
	reject("no extra row", []d2rSavedItem{ring, potion})
	potion.X = 16
	reject("out-of-range belt", []d2rSavedItem{ring, potion})
	cap.BodyLoc = 11
	reject("repeated reserve slot", []d2rSavedItem{cap, cap})
	cap.BodyLoc = 13
	reject("out-of-range equipment", []d2rSavedItem{ring, cap})
	reject("unknown page", []d2rSavedItem{ring, {Code: "amu", Container: 6}})
	reject("truncated code", []d2rSavedItem{ring, {Code: "capXX"}})
	reject("oversized socket count", []d2rSavedItem{ring, {Code: "cap", Sockets: 8}})
	reject("missing first filler", []d2rSavedItem{ring, {Code: "cap", Sockets: 2, Fillers: [6]socketFiller{{}, {Code: "r01"}}}})
	reject("truncated personalized name", []d2rSavedItem{ring, {Code: "cap", Personalized: "abcdefghijklmnop"}})
	reject("unknown code", []d2rSavedItem{ring, {Code: "!!!"}})
	for _, tc := range []struct {
		name  string
		page  uint8
		cells int
	}{{"inventory", 0, 40}, {"cube", 3, 12}, {"stash", 4, 100}} {
		batch := make([]d2rSavedItem, tc.cells+1)
		for i := range batch {
			batch[i] = ring
			batch[i].Container = tc.page
		}
		reject(tc.name, batch)
	}
	// Preserve the existing first-fit repair for old, overlapping saves.
	if !engineLoadState(555, 1, []d2rSavedItem{ring, ring}, nil) {
		t.Fatal("valid retry")
	}
	items, hire, ok := engineQueryState(555, 1)
	if !ok || hire != nil || len(items) != 4 || items[0].X != 0 || items[1].X != 1 {
		t.Fatalf("unexpected repaired grid: %+v", items)
	}
}

func TestInvalidInventoryJoin(t *testing.T) {
	dir := os.Getenv("BATTLENET_D2_DATA_DIR")
	if dir == "" {
		t.Skip("requires engine tables")
	}
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
	resetCharacters()
	defer resetCharacters()
	prev := d2Engine
	proc := &d2EngineProc{binPath: resolveEngineBin(), dataDir: dir}
	d2Engine = proc
	defer func() { proc.close(); d2Engine = prev }()
	items := []d2rSavedItem{{Code: "cap", Container: 1, BodyLoc: 1, Quality: 2}, {Code: "skp", Container: 1, BodyLoc: 1, Quality: 2}}
	hero, _ := addCharacter("restore", d2rCharacter{Name: "Restore", Level: 10, Items: items})
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	if p, _, ok := joinWorld(newPendingJoin("restore", hero.ID, 722, 0), server); ok {
		p.leave()
		t.Fatal("accepted duplicate gear on join")
	}
	resetCharacters()
	loadCharacters()
	saved, ok := findCharacter("restore", hero.ID)
	if !ok || !slices.Equal(saved.Items, items) || saved.StarterReceived {
		t.Fatal("failed join overwrote the roster")
	}
	if _, busy := playingCharacters.Load(characterKey{"restore", hero.ID}); busy {
		t.Fatal("failed join retained the character")
	}
}
