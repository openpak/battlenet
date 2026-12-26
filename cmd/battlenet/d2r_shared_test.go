package main

import (
	"context"
	"encoding/binary"
	"net"
	"os"
	"reflect"
	"testing"
)

func TestRejectedCharacterWrite(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	c, _ := addCharacter("owner", d2rCharacter{Name: "Bank", Gold: 35, Skills: map[uint16]uint8{3: 1}})
	path := charStorePath()
	t.Setenv("BATTLENET_CHARACTER_STORE", path+"/invalid")
	items := []d2rSavedItem{{Code: "hp1"}}
	if saveCharacterSnapshot("owner", c.ID, &charSnapshot{Level: 2, Gold: 1}, 0, &items, nil, 0) || setCharacterSkill("owner", c.ID, 3, 2, 0) || updateCharacterQuests("owner", c.ID, [96]byte{1}, 3, 0) {
		t.Fatal("failed write accepted")
	}
	saveWaypoints("owner", c.ID, [12]byte{0xff}, 1)
	if got, _ := findCharacter("owner", c.ID); !reflect.DeepEqual(got, c) {
		t.Fatal("failed changes visible")
	}
	t.Setenv("BATTLENET_CHARACTER_STORE", path)
	addCharacter("other", d2rCharacter{Name: "Other"})
	resetCharacters()
	loadCharacters()
	if got, _ := findCharacter("owner", c.ID); !reflect.DeepEqual(got, c) {
		t.Fatal("unrelated save committed rejected updates")
	}
}

func TestSharedStashStorage(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	hero, _ := addCharacter("owner", d2rCharacter{Name: "First", Field4: 2})
	other, _ := addCharacter("owner", d2rCharacter{Name: "Second", Field4: 2})
	t.Setenv("BATTLENET_D2_SHARED_STASH", "0")
	if acquireStash("owner", hero) != nil {
		t.Fatal("default enabled")
	}
	t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
	t.Setenv("BATTLENET_D2_SEASON", "2")
	if acquireStash("owner", d2rCharacter{ID: 1}) != nil {
		t.Fatal("classic")
	}
	lease := acquireStash("owner", hero)
	defer lease.release()
	if lease == nil || acquireStash("owner", other) != nil {
		t.Fatal("lease")
	}
	p := &gsPlayer{subject: "owner", charID: hero.ID, stash: lease, world: &gsWorld{}}
	items := []d2rSavedItem{{Code: "r01"}, {Code: "hp1", Container: 7}}
	if !p.saveInventory(nil, items, nil, 0, nil) {
		t.Fatal("save")
	}
	path := charStorePath()
	t.Setenv("BATTLENET_CHARACTER_STORE", path+"/invalid")
	if p.saveInventory(nil, nil, nil, 0, nil) || lease.version != 1 {
		t.Fatal("failed save")
	}
	t.Setenv("BATTLENET_CHARACTER_STORE", path)
	if ok, _ := removeCharacter("owner", hero.ID); !ok {
		t.Fatal("delete")
	}
	lease.release()
	resetCharacters()
	loadCharacters()
	second := acquireStash("owner", other)
	defer second.release()
	if got, ok := second.restore(other); !ok || !reflect.DeepEqual(got, items[1:]) {
		t.Fatal("restore")
	}
	if p.saveInventory(nil, nil, nil, 0, nil) {
		t.Fatal("expired lease")
	}
	for _, test := range []struct {
		sub   string
		flags uint64
	}{{"owner", 4}, {"owner", 64}, {"other", 0}} {
		c := other
		c.Flags = test.flags
		c.Season = 2
		s := acquireStash(test.sub, c)
		if s == nil {
			t.Fatal("independent mode blocked")
		}
		if got, ok := s.restore(c); !ok || len(got) != 0 {
			t.Fatal("cross-mode stash")
		}
		s.release()
	}
	links := fakeLinks{eraseA: {nil, {"owner"}}}
	t.Setenv("BATTLENET_CHARACTER_STORE", path+"/invalid")
	if _, err := eraseAccount(context.Background(), links, eraseA); err == nil {
		t.Fatal("failed erase accepted")
	}
	if got, ok := second.restore(other); !ok || len(got) != 1 {
		t.Fatal("failed erase changed memory")
	}
	t.Setenv("BATTLENET_CHARACTER_STORE", path)
	if _, err := eraseAccount(context.Background(), links, eraseA); err != nil {
		t.Fatal(err)
	}
	resetCharacters()
	loadCharacters()
	if len(sharedTabs) != 0 || len(accountCharacters("owner")) != 0 {
		t.Fatal("erase failed")
	}
}

func TestSharedStashPostgres(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	seedJoinRoster(t)
	defer resetCharacters()
	t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
	hero, _ := addCharacter("owner", d2rCharacter{Name: "First", Field4: 2})
	lease := acquireStash("owner", hero)
	defer lease.release()
	p := &gsPlayer{subject: "owner", charID: hero.ID, stash: lease, world: &gsWorld{}}
	if !p.saveInventory(nil, []d2rSavedItem{{Code: "r01", Container: 6}}, nil, 0, nil) {
		t.Fatal("file save")
	}
	ctx := context.Background()
	st, err := openRewardsStore(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err = st.pool.Exec(ctx, charSchema+"TRUNCATE d2r_shared_stash,d2r_characters,d2r_char_state"); err != nil {
		t.Fatal(err)
	}
	rewardsDB = st
	defer func() { rewardsDB = nil }()
	resetCharacters()
	loadCharacters()
	if got, ok := lease.restore(hero); !ok || len(got) != 1 {
		t.Fatal("import")
	}
	if !p.saveInventory(nil, []d2rSavedItem{{Code: "r01"}}, nil, 0, nil) {
		t.Fatal("withdraw")
	}
	if _, err = st.pool.Exec(ctx, "UPDATE d2r_shared_stash SET version=version+1"); err != nil {
		t.Fatal(err)
	}
	if p.saveInventory(nil, nil, nil, 0, nil) {
		t.Fatal("accepted stale writer")
	}
	for range 2 {
		if c, ok := findCharacter("owner", hero.ID); !ok || len(c.Items) != 1 || c.Items[0].Code != "r01" {
			t.Fatal("failed transaction leaked")
		}
		resetCharacters()
		loadCharacters()
	}
	if _, err = eraseAccount(ctx, fakeLinks{eraseA: {nil, {"owner"}}}, eraseA); err != nil {
		t.Fatal(err)
	}
	resetCharacters()
	loadCharacters()
	if len(sharedTabs) != 0 {
		t.Fatal("stash survived erasure")
	}
}

func TestSharedStashEngine(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
	c, _ := addCharacter("owner", d2rCharacter{Name: "First", Field4: 2, StarterReceived: true})
	s := acquireStash("owner", c)
	defer s.release()
	player := startProgressMode(t, c, 0x01403123, 0, 0).PlayerGUID
	p := &gsPlayer{subject: "owner", charID: c.ID, world: &gsWorld{gameID: 555}, connID: 1, stash: s}
	items := []d2rSavedItem{{Code: "hp1", Quality: 2}, {Code: "r01", Quality: 2, Container: 8}}
	if engineLoadTabs(555, 1, append(items, items[1]), nil, s) || engineLoadTabs(555, 1, []d2rSavedItem{{Code: "box", Container: 6}}, nil, s) {
		t.Fatal("invalid grid restored")
	}
	if !engineLoadTabs(555, 1, items, nil, s) {
		t.Fatal("load")
	}
	burst := s.registration(player, 100, 100)
	for i, id := range s.ids {
		b := burst[103*i:][:103]
		if id == 0 || id == player || b[0] != 0x59 || binary.LittleEndian.Uint32(b[1:]) != id || b[71] != 0xa7 || binary.LittleEndian.Uint32(b[75:]) != id || binary.LittleEndian.Uint16(b[73:]) != 186 || b[79] != 0x83 || binary.LittleEndian.Uint32(b[80:]) != player || binary.LittleEndian.Uint32(b[84:]) != id || b[98] != byte(i) || b[102] != 1 {
			t.Fatal("registration")
		}
	}
	var x, y uint16
	var item, stored uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
			x = binary.LittleEndian.Uint16(b[8:])
			y = binary.LittleEndian.Uint16(b[10:])
		}
		if b[0] == 0x9d && b[1] == 4 {
			switch binary.LittleEndian.Uint32(b[9:]) {
			case player:
				item = binary.LittleEndian.Uint32(b[4:])
			case s.ids[2]:
				stored = binary.LittleEndian.Uint32(b[4:])
			}
		}
	}
	if x == 0 || item == 0 || stored == 0 {
		t.Fatalf("missing stash %d item %d stored %d", x, item, stored)
	}
	send := func(owner, source, dest, cell, dir uint32) {
		cmd := translateC2SUPDTo114d(goldRequest(0x55, item, owner, source, 0, dest, cell, dir))
		if cmd == nil || !p.transferShared(cmd) {
			t.Fatal("transfer")
		}
	}
	check := func(container byte) {
		t.Helper()
		gear, _, ok := engineQueryState(555, 1)
		if !ok || len(gear) != 2 {
			t.Fatal("lost items")
		}
		for _, it := range gear {
			if it.Code == "hp1" && it.Container == container {
				return
			}
		}
		t.Fatalf("expected container %d got %d,%d", container, gear[0].Container, gear[1].Container)
	}
	engineClientPos(555, 1, x+65, y)
	send(s.ids[1], 0, 4, 0, 0)
	check(0)
	engineClientPos(555, 1, x+1, y)
	send(player, 0, 4, 0, 0)
	send(s.ids[2], 0, 4, 0, 0)
	send(s.ids[0], 0, 4, 0, 1)
	send(s.ids[0], 0, 4, 10, 0)
	check(0)
	send(s.ids[1], 0, 4, 0, 0)
	send(s.ids[1], 0, 4, 0, 0)
	check(7)
	if got, _ := findCharacter("owner", c.ID); len(got.Items) != 0 {
		t.Fatal("private copy retained")
	}
	send(s.ids[0], 4, 0, 0, 1)
	check(7)
	send(s.ids[1], 4, 0, 0, 1)
	check(0)
	if got, _ := findCharacter("owner", c.ID); len(got.Items) != 1 {
		t.Fatal("withdrawal missing")
	}
}

func TestSharedStashFullRejoin(t *testing.T) {
	dir := os.Getenv("BATTLENET_D2_DATA_DIR")
	if dir == "" {
		t.Skip("requires engine tables")
	}
	seedJoinRoster(t)
	defer resetCharacters()
	t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
	prev := d2Engine
	proc := &d2EngineProc{binPath: resolveEngineBin(), dataDir: dir}
	d2Engine = proc
	defer func() { proc.close(); d2Engine = prev }()
	first, _ := addCharacter("shared", d2rCharacter{Name: "Alpha", Field4: 2, StarterReceived: true})
	second, _ := addCharacter("shared", d2rCharacter{Name: "Bravo", Field4: 2, StarterReceived: true})
	var items []d2rSavedItem
	for i := range 300 {
		items = append(items, d2rSavedItem{Code: "r01", Quality: 2, Container: byte(6 + i/100), X: byte(i % 10), Y: byte(i / 10 % 10)})
	}
	s := acquireStash("shared", first)
	p := &gsPlayer{subject: "shared", charID: first.ID, world: &gsWorld{}, stash: s}
	if !p.saveInventory(nil, items, nil, 0, nil) {
		t.Fatal("seed tabs")
	}
	s.release()
	enter := func(id uint64, game uint32, shared bool) *gsPlayer {
		t.Helper()
		server, client := net.Pipe()
		t.Cleanup(func() { server.Close(); client.Close() })
		player, join, ok := joinWorld(newPendingJoin("shared", id, game, 0), server)
		if !ok || join == nil {
			t.Fatal("join failed")
		}
		t.Cleanup(player.leave)
		if (player.stash != nil) != shared {
			t.Fatal("lease mismatch")
		}
		got, _, ok := engineQueryState(game, player.connID)
		if !ok || (shared && len(got) != 300) || (!shared && len(got) != 0) {
			t.Fatalf("restored %d items", len(got))
		}
		for i, it := range got {
			if it.Container != items[i].Container || it.Code != "r01" || it.X != items[i].X || it.Y != items[i].Y {
				t.Fatalf("cell %d changed", i)
			}
		}
		return player
	}
	a := enter(first.ID, 788, true)
	b := enter(second.ID, 789, false)
	b.leave()
	a.leave()
	resetCharacters()
	loadCharacters()
	next := enter(second.ID, 790, true)
	next.leave()
	for _, c := range accountCharacters("shared") {
		if len(c.Items) > 0 {
			t.Fatal("tabs leaked into hero")
		}
	}
}
