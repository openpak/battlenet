package main

import (
	"context"
	"encoding/binary"
	"fmt"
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
	if saveCharacterSnapshot("owner", c.ID, &charSnapshot{Level: 2, Gold: 1}, 0, &items, nil, 0) || setCharacterSkills("owner", c.ID, map[uint16]uint8{3: 2}, 0, 0, 0) || updateCharacterQuests("owner", c.ID, [96]byte{1}, 3, 0) {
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
	if !p.saveInventory(&charSnapshot{SharedGold: &tabGold{}}, items, nil, 0, nil) {
		t.Fatal("save")
	}
	path := charStorePath()
	t.Setenv("BATTLENET_CHARACTER_STORE", path+"/invalid")
	if p.saveInventory(&charSnapshot{SharedGold: &tabGold{}}, nil, nil, 0, nil) || lease.version != 1 {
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
	if p.saveInventory(&charSnapshot{SharedGold: &tabGold{}}, nil, nil, 0, nil) {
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
	if !p.saveInventory(&charSnapshot{Level: 1, Gold: 21, SharedGold: &tabGold{1, 2, 300}}, []d2rSavedItem{{Code: "r01", Container: 6}}, nil, 0, nil) {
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
	if got, ok := lease.restore(hero); !ok || len(got) != 1 || sharedTabs["owner"][lease.mode].Gold != (tabGold{1, 2, 300}) {
		t.Fatal("import")
	}
	if !p.saveInventory(&charSnapshot{Level: 1, Gold: 121, SharedGold: &tabGold{1, 2, 200}}, []d2rSavedItem{{Code: "r01"}}, nil, 0, nil) {
		t.Fatal("withdraw")
	}
	if _, err = st.pool.Exec(ctx, "UPDATE d2r_shared_stash SET version=version+1"); err != nil {
		t.Fatal(err)
	}
	if p.saveInventory(&charSnapshot{Level: 1, Gold: 321, SharedGold: &tabGold{1, 2, 0}}, nil, nil, 0, nil) {
		t.Fatal("accepted stale writer")
	}
	for range 2 {
		if c, ok := findCharacter("owner", hero.ID); !ok || len(c.Items) != 1 || c.Items[0].Code != "r01" || c.Gold != 121 || sharedTabs["owner"][lease.mode].Gold != (tabGold{1, 2, 200}) {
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
		if id == 0 || id == player || b[0] != 0x59 || binary.LittleEndian.Uint32(b[1:]) != id || b[71] != 0xa7 || binary.LittleEndian.Uint32(b[75:]) != id || binary.LittleEndian.Uint16(b[73:]) != 186 || b[79] != 0x83 || binary.LittleEndian.Uint32(b[80:]) != player || binary.LittleEndian.Uint32(b[84:]) != id || b[98] != byte(i) || b[102] != 0 {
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
		if cmd == nil || !p.transferInventory(cmd) {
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
	removed, placed := false, false
	for _, b := range collectGamePackets(t) {
		switch {
		case b[0] == 0x0a && b[1] == 4 && binary.LittleEndian.Uint32(b[2:]) == item:
			if removed || placed {
				t.Fatal("duplicate or late item removal")
			}
			removed = true
		case b[0] == 0x9d && binary.LittleEndian.Uint32(b[4:]) == item:
			if b[1] != 4 || binary.LittleEndian.Uint32(b[9:]) != s.ids[1] || !removed || placed {
				t.Fatal("deposit must retire local item before shared insert without cursor pickup")
			}
			placed = true
		}
	}
	if !placed {
		t.Fatal("missing shared insert")
	}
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
	manual := func(op byte, words ...uint32) {
		t.Helper()
		wire := goldRequest(op, words...)
		n, _, ok := clientPacketLen(op, wire[1:])
		if !ok || n != len(wire) {
			t.Fatalf("framing %x", op)
		}
		raw := translateC2SUPDTo114d(wire)
		if raw == nil || !p.transferInventory(raw) {
			t.Fatalf("manual move %x", op)
		}
	}
	type action struct {
		opcode, kind byte
		owner        uint32
	}
	checkActions := func(want ...action) {
		t.Helper()
		var got []action
		for _, pkt := range collectGamePackets(t) {
			switch pkt[0] {
			case 0x0a:
				if pkt[1] == 4 && binary.LittleEndian.Uint32(pkt[2:]) == item {
					got = append(got, action{0x0a, 4, 0})
				}
			case 0x9d:
				if binary.LittleEndian.Uint32(pkt[4:]) == item {
					got = append(got, action{0x9d, pkt[1], binary.LittleEndian.Uint32(pkt[9:])})
				}
			case 0x9c:
				if binary.LittleEndian.Uint32(pkt[4:]) == item {
					if readBitsLE(pkt[8:], 42, 3) != 4 {
						t.Fatal("pickup did not target cursor")
					}
					got = append(got, action{0x9c, pkt[1], 0})
				}
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("manual actions %v want %v", got, want)
		}
	}
	collectGamePackets(t)
	manual(0x19, item, 0, 0, 0)
	manual(0x45, item, s.ids[2], 0) // occupied
	manual(0x45, item, player, 8|7<<16)
	manual(0x45, item, s.ids[0], 10)
	manual(0x45, item, s.ids[0], 8|7<<16)
	check(6)
	checkActions(action{0x9d, 5, player}, action{0x9d, 4, player}, action{0x0a, 4, 0}, action{0x9d, 4, s.ids[0]})
	manual(0x46, item, s.ids[0], 8|6<<16)
	manual(0x46, item, s.ids[1], 8|7<<16)
	manual(0x45, item, s.ids[1], 0)
	check(6)
	manual(0x46, item, s.ids[0], 8|7<<16)
	checkActions(action{0x0a, 4, 0}, action{0x9c, 1, 0})
	check(6) // cursor reservation survives a checkpoint
	manual(0x45, item, s.ids[0], 8|7<<16)
	manual(0x46, item, s.ids[0], 8|7<<16)
	manual(0x45, item, s.ids[1], 1)
	check(7)
	manual(0x46, item, s.ids[1], 1)
	manual(0x18, item, 9, 3, 0)
	check(0)
	if got, _ := findCharacter("owner", c.ID); len(got.Items) != 1 || got.Items[0].X != 9 || got.Items[0].Y != 3 {
		t.Fatal("wrong manual withdrawal cell")
	}
	// The short release is only for a reserved item. Controller drops
	// must identify the right owner and cell and be within stash range.
	collectGamePackets(t)
	manual(0x17, stored)
	manual(0x5c, stored, s.ids[0], 4, 0)
	manual(0x5c, stored, s.ids[2], 4, 1)
	manual(0x5c, stored, s.ids[2], 0, 0)
	engineClientPos(555, 1, x+65, y)
	manual(0x5c, stored, s.ids[2], 4, 0)
	check(0)
	engineClientPos(555, 1, x+1, y)
	manual(0x5c, stored, s.ids[2], 4, 0)
	manual(0x5c, stored, s.ids[2], 4, 0)
	checkDropPackets(t, stored)
	if len(sharedTabs["owner"][s.mode].Items) != 0 {
		t.Fatal("shared drop was not saved")
	}
	manual(0x16, stored, uint32(x+1), uint32(y), 1)
	if got, _ := findCharacter("owner", c.ID); len(got.Items) != 2 {
		t.Fatal("ground pickup failed")
	}
	manual(0x19, item, 9, 3, 0)
	manual(0x45, item, s.ids[0], 8|7<<16)
	manual(0x46, item, s.ids[0], 8|7<<16)
	collectGamePackets(t)
	manual(0x17, item)
	manual(0x17, item)
	checkDropSequence(t, item, "place remove ground ")
	if len(sharedTabs["owner"][s.mode].Items) != 0 {
		t.Fatal("shared cursor drop was not saved")
	}
}

func TestSharedStashFullRejoin(t *testing.T) {
	for _, past := range []bool{false, true} {
		name := "current"
		if past {
			name = "current_and_past"
		}
		t.Run(name, func(t *testing.T) { testFullStashRejoin(t, past) })
	}
}
func testFullStashRejoin(t *testing.T, past bool) {
	t.Setenv("BATTLENET_D2_SEASON", "1")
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
		items = append(items, d2rSavedItem{Code: "r01", Quality: 2, Quantity: 1, Container: byte(6 + i/100), X: byte(i % 10), Y: byte(i / 10 % 10)})
	}
	s := acquireStash("shared", first)
	p := &gsPlayer{subject: "shared", charID: first.ID, world: &gsWorld{}, stash: s}
	if !p.saveInventory(&charSnapshot{SharedGold: &tabGold{}}, items, nil, 0, nil) {
		t.Fatal("seed tabs")
	}
	s.release()
	if past {
		ladder, _ := addCharacter("shared", d2rCharacter{Name: "Charlie", Flags: 64, Field4: 2, StarterReceived: true})
		p.charID = ladder.ID
		p.stash = acquireStash("shared", ladder)
		if !p.saveInventory(&charSnapshot{SharedGold: &tabGold{}}, items, nil, 0, nil) {
			t.Fatal("seed past tabs")
		}
		p.stash.release()
		t.Setenv("BATTLENET_D2_SEASON", "2")
		for _, it := range items {
			it.Container += 3
			items = append(items, it)
		}
	}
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
		if !ok || (shared && len(got) != len(items)) || (!shared && len(got) != 0) {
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

func TestSharedGoldTransfers(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
	c, _ := addCharacter("owner", d2rCharacter{Name: "Alpha", Field4: 2, StarterReceived: true, Gold: 9300, StashGold: 59})
	s := acquireStash("owner", c)
	defer s.release()
	p := &gsPlayer{subject: "owner", charID: c.ID, world: &gsWorld{gameID: 555}, connID: 1, stash: s}
	initial := tabGold{2499990, 1, 2000}
	if !p.saveInventory(&charSnapshot{Level: 1, Gold: 9300, SharedGold: &initial}, nil, nil, 0, nil) {
		t.Fatal("seed")
	}
	s.release()
	s = acquireStash("owner", c)
	defer s.release()
	p.stash = s
	player := startProgressMode(t, c, 0x01403123, 0, 0).PlayerGUID
	if !engineLoadTabs(555, 1, nil, nil, s) {
		t.Fatal("load")
	}
	var x, y uint16
	updates := func(want map[uint32]uint32) {
		t.Helper()
		for _, raw := range collectGamePackets(t) {
			switch raw[0] {
			case 0x51:
				if binary.LittleEndian.Uint16(raw[6:]) == 267 {
					x = binary.LittleEndian.Uint16(raw[8:])
					y = binary.LittleEndian.Uint16(raw[10:])
				}
			case 0x20:
				b := translateS2C114dToUPD(raw, player, false)
				if len(b) != 13 || binary.LittleEndian.Uint32(b[1:]) != 15 {
					t.Fatalf("bad player attribute %x", b)
				}
				owner := binary.LittleEndian.Uint32(b[5:])
				n, ok := want[owner]
				if !ok || n != binary.LittleEndian.Uint32(b[9:]) {
					t.Fatalf("unexpected owner/balance %x", b)
				}
				delete(want, owner)
			}
		}
		if len(want) != 0 {
			t.Fatalf("missing updates %v", want)
		}
	}
	a, b, d := s.ids[0], s.ids[1], s.ids[2]
	updates(map[uint32]uint32{a: 2499990, b: 1, d: 2000})
	if x == 0 {
		t.Fatal("missing stash")
	}
	send := func(id, bank, carried uint32, encoded int32) bool {
		t.Helper()
		raw := translateC2SUPDTo114d(goldRequest(0x27, id, bank, carried, uint32(encoded)))
		return len(raw) == 17 && p.transferInventory(raw)
	}
	check := func(carried, personal uint32, gold tabGold) {
		t.Helper()
		snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
		if !ok || snap.Gold != carried || snap.StashGold != personal || snap.SharedGold == nil || *snap.SharedGold != gold {
			t.Fatalf("unexpected snapshot %+v", snap)
		}
		saved, ok := findCharacter("owner", c.ID)
		if !ok || saved.Gold != carried || saved.StashGold != personal || sharedTabs["owner"][s.mode].Gold != gold {
			t.Fatal("checkpoint mismatch")
		}
	}
	engineClientPos(555, 1, x+65, y)
	if !send(a, 2499990, 9300, -10) {
		t.Fatal("remote checkpoint")
	}
	engineClientPos(555, 1, x+1, y)
	for _, tc := range []struct {
		id, bank, carry uint32
		delta           int32
	}{
		{a, 2499990, 9300, -11}, {a, 2499990, 9301, -1}, {d, 1, 9300, 0}, {d, 2000, 9300, 700}, {b, 1, 9300, 1}, {0, 0, 9300, -1}, {0xffffffff, 0, 9300, -1}, {b, 1, 9300, -9301}, {b, 1, 9300, -1 << 31}, {d, 2000, 9300, 1<<31 - 1},
	} {
		if !send(tc.id, tc.bank, tc.carry, tc.delta) {
			t.Fatal("rejected request lost checkpoint")
		}
	}
	check(9300, 59, initial)
	updates(nil)
	if !send(a, 2499990, 9300, -10) || !send(b, 1, 9290, -90) || !send(b, 1, 9290, -90) {
		t.Fatal("split deposit")
	}
	updates(map[uint32]uint32{a: 2500000, b: 91})
	check(9200, 59, tabGold{2500000, 91, 2000})
	if !send(b, 91, 9200, 90) || !send(a, 2500000, 9291, 708) {
		t.Fatal("split withdrawal")
	}
	updates(map[uint32]uint32{b: 0, a: 2499291})
	check(10000, 59, tabGold{2499291, 0, 2000})
	if !send(player, 59, 10000, -1) {
		t.Fatal("personal")
	}
	check(9999, 60, tabGold{2499291, 0, 2000})
	path := charStorePath()
	t.Setenv("BATTLENET_CHARACTER_STORE", path+"/invalid")
	if send(d, 2000, 9999, 0) {
		t.Fatal("failed transfer acknowledged")
	}
	t.Setenv("BATTLENET_CHARACTER_STORE", path)
	snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
	if !ok || !updateCharacterProgress("owner", c.ID, snap, 0) {
		t.Fatal("progress")
	}
	resetCharacters()
	loadCharacters()
	if saved, _ := findCharacter("owner", c.ID); saved.Gold != 9999 || sharedTabs["owner"][s.mode].Gold[2] != 2000 {
		t.Fatal("partial gold write")
	}
	p.checkpointInventory()
	check(10000, 60, tabGold{2499291, 0, 1999})
	s.release()
	resetCharacters()
	loadCharacters()
	other, _ := addCharacter("owner", d2rCharacter{Name: "Bravo", Field4: 2})
	next := acquireStash("owner", other)
	defer next.release()
	if next.initialGold != (tabGold{2499291, 0, 1999}) || other.StashGold != 0 {
		t.Fatal("account handoff")
	}
}

func TestSharedGoldWire(t *testing.T) {
	raw := []byte{0x20, 0x12, 0x34, 0x56, 0x78, 15, 0xa0, 0x25, 0x26, 0}
	want := []byte{0x20, 15, 0, 0, 0, 0x12, 0x34, 0x56, 0x78, 0xa0, 0x25, 0x26, 0}
	if got := translateS2C114dToUPD(raw, 0, false); !reflect.DeepEqual(got, want) {
		t.Fatalf("attribute %x", got)
	}
	frame := make([]byte, 133)
	frame[112] = 1
	binary.LittleEndian.PutUint32(frame[129:], 2500000)
	snap, ok := parseSnapshotFrame(frame)
	if !ok || snap.SharedGold == nil || snap.SharedGold[2] != 2500000 || snap.WeaponSets == nil || !snap.WeaponSets.Alternate {
		t.Fatal("snapshot")
	}
	if old, ok := parseSnapshotFrame(frame[:121]); !ok || old.SharedGold != nil {
		t.Fatal("legacy snapshot")
	}
	if _, ok := parseSnapshotFrame(frame[:132]); ok {
		t.Fatal("truncated snapshot")
	}
	binary.LittleEndian.PutUint32(frame[129:], 2500001)
	if _, ok := parseSnapshotFrame(frame); ok {
		t.Fatal("balance overflow")
	}
}

func TestSharedStashTrial(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("requires PostgreSQL")
	}
	t.Setenv("BATTLENET_D2_SHARED_STASH", "")
	seedJoinRoster(t)
	defer resetCharacters()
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
	loadCharacters()
	hero, _ := addCharacter("trial", d2rCharacter{Name: "Alpha", Field4: 2})
	other, _ := addCharacter("trial", d2rCharacter{Name: "Bravo", Field4: 2})
	if hero.ID == 0 || other.ID == 0 || acquireStash("trial", hero) != nil {
		t.Fatal("trial must default off")
	}
	set := func(seconds int) {
		t.Helper()
		tag, err := st.pool.Exec(ctx, `UPDATE d2r_characters SET shared_stash_until=now()+make_interval(secs=>$1) WHERE id=$2 AND subject='trial'`, seconds, int64(hero.ID))
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("set trial: %v", err)
		}
	}
	set(3600)
	classic := hero
	classic.Field4 = 1
	classic.Flags = 0
	if acquireStash("trial", other) != nil || acquireStash("other", hero) != nil || acquireStash("trial", classic) != nil {
		t.Fatal("trial leaked to another character or owner")
	}
	t.Setenv("BATTLENET_D2_SHARED_STASH", "0")
	if acquireStash("trial", hero) != nil {
		t.Fatal("explicit disable ignored")
	}
	t.Setenv("BATTLENET_D2_SHARED_STASH", "")
	s := acquireStash("trial", hero)
	if s == nil {
		t.Fatal("eligible hero denied")
	}
	defer s.release()
	p := &gsPlayer{subject: "trial", charID: hero.ID, stash: s, world: &gsWorld{}}
	set(-1)
	if !p.saveInventory(&charSnapshot{Level: 1, SharedGold: &tabGold{10}}, nil, nil, 0, nil) {
		t.Fatal("lost final checkpoint")
	}
	s.release()
	if acquireStash("trial", hero) != nil {
		t.Fatal("expired trial renewed by checkpoint")
	}
	set(60)
	next := acquireStash("trial", hero)
	defer next.release()
	if next == nil || next.initialGold[0] != 10 {
		t.Fatal("trial restore")
	}
	next.release()
	if ok, _ := removeCharacter("trial", hero.ID); !ok || acquireStash("trial", hero) != nil {
		t.Fatal("deleted trial still admitted")
	}
	if _, err = eraseAccount(ctx, fakeLinks{eraseA: {nil, {"trial"}}}, eraseA); err != nil {
		t.Fatal(err)
	}
}

func TestSharedCursorFull(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
	hero, _ := addCharacter("owner", d2rCharacter{Name: "Full", Field4: 2, StarterReceived: true})
	s := acquireStash("owner", hero)
	if s == nil {
		t.Fatal("stash lease")
	}
	defer s.release()
	player := startProgressMode(t, hero, 0x01403123, 0, 0).PlayerGUID
	items := []d2rSavedItem{
		{Code: "box", Quality: 2},
		{Code: "cap", Quality: 2, Container: 4, X: 7, Y: 6, ItemLevel: 45, Sockets: 2, Fillers: [6]socketFiller{{Code: "r01"}}},
		{Code: "cap", Quality: 2, Container: 6, ItemLevel: 10},
	}
	for _, grid := range []struct{ page, w, h byte }{{0, 10, 4}, {3, 3, 4}, {4, 10, 10}} {
		for y := byte(0); y < grid.h; y++ {
			for x := byte(0); x < grid.w; x++ {
				if grid.page == 0 && x < 2 && y < 2 || grid.page == 4 && x >= 7 && x <= 8 && y >= 6 && y <= 7 {
					continue
				}
				items = append(items, d2rSavedItem{Code: "r02", Quality: 2, Quantity: 1, Container: grid.page, X: x, Y: y})
			}
		}
	}
	if !engineLoadTabs(555, 1, items, nil, s) {
		t.Fatal("load full grids")
	}
	var held, cover, child uint32
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
			x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
		}
		if b[0] != 0x9d {
			continue
		}
		id, owner := binary.LittleEndian.Uint32(b[4:]), binary.LittleEndian.Uint32(b[9:])
		switch {
		case owner == s.ids[0] && b[1] == 4:
			held = id
		case owner == player && b[1] == 4 && readBitsLE(b[13:], 57, 3) == 5 && readBitsLE(b[13:], 49, 4) == 7 && readBitsLE(b[13:], 53, 4) == 6:
			cover = id
		case owner == cover && b[1] == 0x13:
			child = id
		}
	}
	if x == 0 || held == 0 || cover == 0 || child == 0 {
		t.Fatalf("missing fixture %d %d %d %d", x, held, cover, child)
	}
	engineClientPos(555, 1, x+1, y)
	before, _, ok := engineQueryState(555, 1)
	if !ok || len(before) != len(items) {
		t.Fatal("initial snapshot")
	}
	p := &gsPlayer{subject: "owner", charID: hero.ID, world: &gsWorld{gameID: 555}, connID: 1, stash: s}
	send := func(op byte, args ...uint32) {
		t.Helper()
		if !p.transferInventory(translateC2SUPDTo114d(goldRequest(op, args...))) {
			t.Fatalf("transfer %x", op)
		}
	}
	for _, action := range []string{"return", "travel", "drop"} {
		drop := action == "drop"
		send(0x46, held, s.ids[0], 0)
		collectGamePackets(t)
		if action == "travel" {
			engineClientWarp(555, 1, 2)
		} else if drop {
			send(0x5c, held, s.ids[0], 255, 0)
		} else {
			send(0x45, held, s.ids[0], 0)
		}
		var events string
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x0a || b[0] == 0x9d || b[0] == 0x9c {
				if !reflect.DeepEqual(b, translateS2C114dToUPD(b, player, false)) {
					t.Fatalf("item packet changed %x", b)
				}
			}
			switch b[0] {
			case 0x0a:
				if b[1] != 4 {
					continue
				}
				switch binary.LittleEndian.Uint32(b[2:]) {
				case cover:
					events += "hide "
				case held:
					events += "retire "
				default:
					t.Fatal("unrelated removal")
				}
			case 0x9d:
				id, owner := binary.LittleEndian.Uint32(b[4:]), binary.LittleEndian.Uint32(b[9:])
				switch {
				case id == child && owner == cover && b[1] == 0x13:
					events += "socket "
				case id == held && owner == s.ids[0] && b[1] == 4:
					events += "return "
				case (id == held || id == cover) && owner == player && b[1] == 4:
					if readBitsLE(b[13:], 57, 3) != 5 || readBitsLE(b[13:], 49, 4) != 7 || readBitsLE(b[13:], 53, 4) != 6 {
						t.Fatal("unexpected staging cell")
					}
					if id == held {
						events += "place "
					} else {
						events += "restore "
					}
				default:
					t.Fatalf("unexpected owned action %x", b)
				}
			case 0x9c:
				if b[1] == 0 && binary.LittleEndian.Uint32(b[4:]) == held {
					events += "ground "
				}
			}
		}
		want := "hide place retire restore socket "
		if drop {
			want += "ground "
		} else {
			want += "return "
		}
		if events != want {
			t.Fatalf("%s events %q want %q", action, events, want)
		}
		saved, _, ok := engineQueryState(555, 1)
		if drop {
			for i, it := range before {
				if it.Container == 6 {
					before = append(before[:i], before[i+1:]...)
					break
				}
			}
		}
		if !ok || !reflect.DeepEqual(before, saved) {
			t.Fatalf("private state changed during %s", action)
		}
		got, ok := findCharacter("owner", hero.ID)
		if !ok || len(got.Items) != len(items)-1 || len(sharedTabs["owner"][s.mode].Items) != len(saved)-len(got.Items) {
			t.Fatal("wrong saved ownership")
		}
		if action == "travel" {
			engineClientWarp(555, 1, 1)
			engineTickAll(555)
			engineTickAll(555)
			engineClientPos(555, 1, x+1, y)
		}
	}
}

func TestSharedBeltTransfer(t *testing.T) {
	t.Run("quick", func(t *testing.T) { sharedBeltTransfer(t, false) })
	t.Run("held", func(t *testing.T) { sharedBeltTransfer(t, true) })
}

func sharedBeltTransfer(t *testing.T, manual bool) {
	c := seedPast(t)
	c.Level, c.Strength = 50, 80
	sharedTabs["owner"]["0:7"].Items[0].Code = "hp2"
	s := acquireStash("owner", c)
	defer s.release()
	if s == nil || s.past == nil {
		t.Fatal("missing previous season")
	}
	player := startProgressMode(t, c, 0x01403123, 0, 0).PlayerGUID
	p := &gsPlayer{subject: "owner", charID: c.ID, world: &gsWorld{gameID: 555}, connID: 1, stash: s}
	if !engineLoadTabs(555, 1, []d2rSavedItem{
		{Code: "hbl", Quality: 2, Container: 1, BodyLoc: 8},
		{Code: "hp1", Quality: 2, Container: 2, X: 1},
		{Code: "mp1", Quality: 2, Container: 2, X: 5},
		{Code: "r01", Quality: 2, Container: 7},
		{Code: "hp2", Quality: 2, Container: 9, Quantity: 1},
	}, nil, s) {
		t.Fatal("load")
	}
	var x, y uint16
	var potion, next, rune, past uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
			x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
		}
		if b[0] != 0x9d {
			continue
		}
		id := binary.LittleEndian.Uint32(b[4:])
		if b[1] == 14 {
			switch readBitsLE(b[13:], 49, 4) {
			case 1:
				potion = id
			case 5:
				next = id
			}
		}
		if b[1] == 4 && binary.LittleEndian.Uint32(b[9:]) == s.past.ids[0] {
			past = binary.LittleEndian.Uint32(b[4:])
		}
		if b[1] == 4 && binary.LittleEndian.Uint32(b[9:]) == s.ids[1] {
			rune = id
		}
	}
	if x == 0 || potion == 0 || next == 0 || rune == 0 || past == 0 {
		t.Fatal("missing stash or supplies")
	}
	send := func(pkt []byte) {
		t.Helper()
		raw := translateC2SUPDTo114d(pkt)
		if !isStashBeltMove(raw) || !p.transferInventory(raw) {
			t.Fatal("transfer")
		}
	}
	check := func(page, col, row, other uint8) {
		t.Helper()
		hero, ok := findCharacter("owner", c.ID)
		if !ok {
			t.Fatal("missing character")
		}
		items, ok := s.restore(hero)
		if !ok || len(items) != 5 {
			t.Fatal("lost items")
		}
		want := map[string][3]byte{"hbl": {1, 0, 0}, "hp1": {page, col, row}, "mp1": {2, other, 0}, "r01": {7, 0, 0}, "hp2": {2, 3, 0}}
		for _, it := range items {
			pos, exists := want[it.Code]
			if !exists || pos != [3]byte{it.Container, it.X, it.Y} {
				t.Fatalf("%s at %d/%d/%d want %v", it.Code, it.Container, it.X, it.Y, pos)
			}
			delete(want, it.Code)
		}
	}
	const cell = 3 | 4<<16
	owner := s.ids[1]
	deposit := func(tab, pos uint32) []byte {
		b := append(goldRequest(0x5e, potion, tab, pos), 4, 1)
		b = binary.LittleEndian.AppendUint32(b, next)
		return append(b, 5, 1, 255, 255, 255, 255, 0, 0, 255, 255, 255, 255, 0, 0)
	}
	engineClientPos(555, 1, x+1, y)
	hold := func(id, tab, pos uint32) {
		t.Helper()
		if !p.transferInventory(translateC2SUPDTo114d(goldRequest(0x46, id, tab, pos))) {
			t.Fatal("select shared potion")
		}
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9c && b[1] == 1 && binary.LittleEndian.Uint32(b[4:]) == id {
				return
			}
		}
		t.Fatal("missing cursor")
	}
	if manual {
		hold(past, s.past.ids[0], 0)
		// A swap would deposit into a withdrawal-only tab. Keep the cursor.
		send(goldRequest(0x25, past, potion, 1))
		send(goldRequest(0x23, past, 3))
		check(2, 1, 0, 5)
	}
	// The shortcut also tests replay after a manual withdrawal.
	send(goldRequest(0x53, past, s.past.ids[0], 4, 0, 3))
	send(deposit(s.past.ids[0], cell))
	check(2, 1, 0, 5)
	engineClientPos(555, 1, x+65, y)
	send(deposit(owner, cell))
	check(2, 1, 0, 5)
	engineClientPos(555, 1, x+1, y)
	send(deposit(owner, 0))
	send(deposit(owner, 10))
	send(deposit(0, cell))
	stale := deposit(owner, cell)
	stale[20] = 2
	send(stale)
	check(2, 1, 0, 5)
	send(deposit(owner, cell))
	send(deposit(owner, cell))
	check(7, 3, 4, 1)
	verify := func(action byte, expected uint32) {
		t.Helper()
		var seen int
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9d && b[1] == action && binary.LittleEndian.Uint32(b[4:]) == potion && binary.LittleEndian.Uint32(b[9:]) == expected {
				seen++
			}
		}
		if seen != 1 {
			t.Fatalf("placement count %d", seen)
		}
	}
	verify(4, owner)
	send(goldRequest(0x53, rune, owner, 4, 0, 2))
	send(goldRequest(0x53, potion, owner, 4, cell, 1))
	send(goldRequest(0x53, potion, s.ids[0], 4, cell, 2))
	send(goldRequest(0x53, potion, owner, 4, cell+1, 2))
	check(7, 3, 4, 1)
	hold(potion, owner, cell)
	engineClientPos(555, 1, x+65, y)
	send(goldRequest(0x25, potion, next, 1))
	check(7, 3, 4, 1)
	engineClientPos(555, 1, x+1, y)
	send(goldRequest(0x25, potion, past, 1))
	send(goldRequest(0x23, potion, 1))
	check(7, 3, 4, 1)
	send(goldRequest(0x25, potion, next, 1))
	send(goldRequest(0x25, potion, next, 1))
	verifySwap := func(incoming, displaced uint32) {
		t.Helper()
		var steps []string
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0x0a:
				if b[1] == 4 && binary.LittleEndian.Uint32(b[2:]) == displaced {
					steps = append(steps, "remove")
				}
			case 0x9c, 0x9d:
				id := binary.LittleEndian.Uint32(b[4:])
				if id != incoming && id != displaced {
					continue
				}
				pkt := translateS2C114dToUPD(b, player, false)
				switch {
				case id == incoming && len(pkt) >= 18 && pkt[0] == 0x9c && pkt[1] == 13:
					steps = append(steps, "belt")
				case id == displaced && len(pkt) >= 18 && pkt[0] == 0x9c && pkt[1] == 1 && readBitsLE(pkt[8:], 42, 3) == 4:
					steps = append(steps, "cursor")
				default:
					t.Fatalf("unexpected swap update %x", pkt)
				}
			}
		}
		if !reflect.DeepEqual(steps, []string{"remove", "belt", "cursor"}) {
			t.Fatalf("swap updates %v", steps)
		}
	}
	verifySwap(potion, next)
	hero, ok := findCharacter("owner", c.ID)
	if !ok {
		t.Fatal("missing hero")
	}
	saved, ok := s.restore(hero)
	if !ok || len(saved) != 5 {
		t.Fatal("swap lost items")
	}
	var onBelt, reserved bool
	for _, it := range saved {
		if it.Code == "hp1" && it.Container == 2 && it.X == 1 {
			onBelt = true
		}
		if it.Code == "mp1" && it.Container == 0 && it.X == 9 && it.Y == 3 {
			reserved = true
		}
	}
	if !onBelt || !reserved {
		t.Fatal("swap did not reserve the held potion in the backpack")
	}
	// Exchange again directly from the cursor. Only an explicit placement
	// should return the displaced item to Shared.
	send(goldRequest(0x25, next, potion, 1))
	verifySwap(next, potion)
	if !p.transferInventory(translateC2SUPDTo114d(goldRequest(0x45, potion, owner, cell))) {
		t.Fatal("place swapped potion")
	}
	verify(4, owner)
	check(7, 3, 4, 1)
	send(goldRequest(0x53, potion, owner, 4, cell, 2))
	send(goldRequest(0x53, potion, owner, 4, cell, 2))
	check(2, 2, 0, 1)
	verify(14, player)
}

func TestSharedGearStaleOwner(t *testing.T) {
	for _, op := range []byte{0x56, 0x57, 0x5c} {
		t.Run(fmt.Sprintf("%02x", op), func(t *testing.T) {
			seedJoinRoster(t)
			defer resetCharacters()
			t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
			c, _ := addCharacter("owner", d2rCharacter{Name: "Wardrobe", Field4: 2, Level: 50, Strength: 80, StarterReceived: true})
			s := acquireStash("owner", c)
			defer s.release()
			player := startProgressMode(t, c, 0x01403123, 0, 0).PlayerGUID
			p := &gsPlayer{subject: "owner", charID: c.ID, world: &gsWorld{gameID: 555}, connID: 1, stash: s}
			items := []d2rSavedItem{{Code: "cap", Quality: 2, Container: 6, X: 2, Y: 1}}
			if op == 0x57 {
				items = append(items, d2rSavedItem{Code: "hlm", Quality: 2})
			}
			if !engineLoadTabs(555, 1, items, nil, s) {
				t.Fatal("load")
			}
			var x, y uint16
			var capID, helm uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
					x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
				}
				if b[0] == 0x9d && b[1] == 4 {
					switch binary.LittleEndian.Uint32(b[9:]) {
					case s.ids[0]:
						capID = binary.LittleEndian.Uint32(b[4:])
					case player:
						helm = binary.LittleEndian.Uint32(b[4:])
					}
				}
			}
			if capID == 0 || x == 0 || op == 0x57 && helm == 0 {
				t.Fatal("missing gear or stash")
			}
			engineClientPos(555, 1, x+1, y)
			send := func(op byte, args ...uint32) {
				t.Helper()
				raw := translateC2SUPDTo114d(goldRequest(op, args...))
				if len(raw) == 0 || !p.transferInventory(raw) {
					t.Fatalf("transfer %x", op)
				}
			}
			const cell = 2 | 1<<16
			send(0x56, capID, s.ids[0], 4, cell, 1)
			send(0x58, capID, player, 1, 4, cell)
			if op == 0x57 {
				send(0x56, helm, 0xffffffff, 0, 0, 1)
			}
			check := func(page byte) {
				t.Helper()
				hero, ok := findCharacter("owner", c.ID)
				if !ok {
					t.Fatal("hero")
				}
				for _, it := range hero.Items {
					if it.Code == "cap" && it.Container == page && (page != 4 || it.X == 2 && it.Y == 1) {
						return
					}
				}
				t.Fatalf("missing cap on page %d", page)
			}
			check(4)
			act := func(owner uint32) {
				switch op {
				case 0x56:
					send(op, capID, owner, 4, cell, 1)
				case 0x57:
					send(op, capID, helm, owner, 4, cell, 1, cell)
				case 0x5c:
					send(op, capID, owner, 4, cell)
				}
			}
			collectGamePackets(t)
			act(s.ids[0])
			check(4)
			for _, b := range collectGamePackets(t) {
				if (b[0] == 0x9c || b[0] == 0x9d) && binary.LittleEndian.Uint32(b[4:]) == capID || b[0] == 0x0a && b[1] == 4 && binary.LittleEndian.Uint32(b[2:]) == capID {
					t.Fatalf("stale owner caused item update %x", b[:2])
				}
			}
			act(player)
			if op == 0x5c {
				checkDropPackets(t, capID)
			} else {
				check(1)
			}
		})
	}
}

func TestSharedGear(t *testing.T) {
	for _, manual := range []bool{false, true} {
		mode := "quick"
		if manual {
			mode = "held"
		}
		t.Run(mode, func(t *testing.T) {
			c := seedPast(t)
			c.Level, c.Strength = 50, 80
			sharedTabs["owner"]["0:7"].Items[0].Code = "cap"
			s := acquireStash("owner", c)
			if s == nil || s.past == nil {
				t.Fatal("tabs")
			}
			defer s.release()
			player := startProgressMode(t, c, 0x01403123, 0, 0).PlayerGUID
			p := &gsPlayer{subject: "owner", charID: c.ID, world: &gsWorld{gameID: 555}, connID: 1, stash: s}
			if !engineLoadTabs(555, 1, []d2rSavedItem{
				{Code: "aqv", Quantity: 136, Quality: 2, Container: 6, X: 2, Y: 1},
				{Code: "hlm", Quality: 2, Container: 7},
				{Code: "cap", Quantity: 1, Quality: 2, Container: 9},
				{Code: "skp", Quality: 2, Container: 1, BodyLoc: 1},
			}, nil, s) {
				t.Fatal("load")
			}
			var x, y uint16
			var arrows, capID, helm, current uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
					x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
				}
				if b[0] != 0x9d {
					continue
				}
				id := binary.LittleEndian.Uint32(b[4:])
				switch binary.LittleEndian.Uint32(b[9:]) {
				case s.ids[0]:
					arrows = id
				case s.ids[1]:
					current = id
				case s.past.ids[0]:
					capID = id
				case player:
					if b[1] == 6 {
						helm = id
					}
				}
			}
			if current == 0 || arrows == 0 || capID == 0 || helm == 0 || x == 0 {
				t.Fatal("missing gear")
			}
			send := func(op byte, args ...uint32) {
				t.Helper()
				raw := translateC2SUPDTo114d(goldRequest(op, args...))
				if len(raw) == 0 || (op != 0x46 && !isStashEquip(raw)) || !p.transferInventory(raw) {
					t.Fatalf("transfer %#x", op)
				}
			}
			check := func(code string, page, loc byte) {
				t.Helper()
				hero, ok := findCharacter("owner", c.ID)
				if !ok {
					t.Fatal("hero")
				}
				got, ok := s.restore(hero)
				if !ok || len(got) != 4 {
					t.Fatal("lost items")
				}
				for _, it := range got {
					if it.Code == code && it.Container == page && it.BodyLoc == loc && (code != "aqv" || it.Quantity == 136) {
						return
					}
				}
				t.Fatalf("%s not at %d/%d", code, page, loc)
			}
			const cell = 2 | 1<<16
			engineClientPos(555, 1, x+1, y)
			send(0x1a, arrows, 5)
			send(0x56, arrows, s.ids[1], 4, cell, 5)
			send(0x56, arrows, s.ids[0], 4, cell+1, 5)
			check("aqv", 6, 0)
			if manual {
				send(0x46, arrows, s.ids[0], cell)
			}
			equip := func() {
				if manual {
					send(0x1a, arrows, 5)
				} else {
					send(0x56, arrows, s.ids[0], 4, cell, 5)
				}
			}
			engineClientPos(555, 1, x+65, y)
			equip()
			check("aqv", 6, 0)
			engineClientPos(555, 1, x+1, y)
			equip()
			equip()
			check("aqv", 1, 5)
			seen := 0
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 6 && binary.LittleEndian.Uint32(b[4:]) == arrows && binary.LittleEndian.Uint32(b[9:]) == player {
					seen++
				}
			}
			if seen != 1 {
				t.Fatalf("equipped %d times", seen)
			}
			deposit := func(owner, slot, pos uint32) { send(0x58, arrows, owner, slot, 4, pos) }
			engineClientPos(555, 1, x+65, y)
			deposit(s.ids[0], 5, cell)
			engineClientPos(555, 1, x+1, y)
			deposit(s.ids[0], 4, cell)
			deposit(s.ids[0], 5, 10)
			deposit(s.ids[1], 5, 0)
			deposit(s.past.ids[0], 5, cell)
			deposit(0xfffffffe, 5, cell)
			check("aqv", 1, 5)
			deposit(s.ids[0], 5, cell)
			deposit(s.ids[0], 5, cell)
			check("aqv", 6, 0)
			removed, inserted := 0, 0
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x0a && b[1] == 4 && binary.LittleEndian.Uint32(b[2:]) == arrows {
					removed++
				}
				if b[0] == 0x9d && b[1] == 4 && binary.LittleEndian.Uint32(b[4:]) == arrows && binary.LittleEndian.Uint32(b[9:]) == s.ids[0] {
					if removed != 1 {
						t.Fatal("deposit before removal")
					}
					inserted++
				}
			}
			if removed != 1 || inserted != 1 {
				t.Fatal("missing or repeated handoff")
			}
			if manual {
				send(0x46, arrows, s.ids[0], cell)
			}
			equip()
			check("aqv", 1, 5)
			if manual {
				send(0x46, capID, s.past.ids[0], 0)
				send(0x1d, capID, arrows, 1)
				check("cap", 9, 0)
				send(0x1d, capID, helm, 1)
			} else {
				send(0x57, capID, arrows, s.past.ids[0], 4, 0, 1, 0)
				check("cap", 9, 0)
				send(0x57, capID, helm, s.past.ids[0], 4, 0, 1, 0)
			}
			check("cap", 1, 1)
			check("skp", 0, 0)
			if !manual {
				send(0x57, current, capID, s.ids[1], 4, 0, 1, 0)
				check("hlm", 1, 1)
				check("cap", 7, 0)
				// Same hand and target cell as the live backpack command.
				// A stale request for the opposite hand must leave it equipped.
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x58, arrows, 0xffffffff, 4, 0, 9)))
				p.checkpointInventory()
				check("aqv", 1, 5)
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x58, arrows, 0xffffffff, 5, 0, 9)))
				p.checkpointInventory()
				check("aqv", 0, 0)
			}
		})
	}
}

func TestSharedGearBeltOverflow(t *testing.T) {
	for _, mode := range []string{"space", "full"} {
		t.Run(mode, func(t *testing.T) {
			seedJoinRoster(t)
			defer resetCharacters()
			t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
			c, _ := addCharacter("owner", d2rCharacter{Name: "Supplies", Field4: 2, Level: 50, Strength: 80, StarterReceived: true})
			s := acquireStash("owner", c)
			defer s.release()
			startProgressMode(t, c, 0x01403123, 0, 0)
			p := &gsPlayer{subject: "owner", charID: c.ID, world: &gsWorld{gameID: 555}, connID: 1, stash: s}
			items := []d2rSavedItem{{Code: "hbl", Quality: 2, Container: 1, BodyLoc: 8}, {Code: "hp1", Quality: 2, Container: 2, X: 2}, {Code: "mp1", Quality: 2, Container: 2, X: 14}}
			if mode == "full" {
				for i := range 40 {
					items = append(items, d2rSavedItem{Code: "rin", Quality: 2, X: uint8(i % 10), Y: uint8(i / 10)})
				}
			}
			if !engineLoadTabs(555, 1, items, nil, s) {
				t.Fatal("load")
			}
			var x, y uint16
			var belt uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
					x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
				}
				if b[0] == 0x9d && b[1] == 6 {
					belt = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if belt == 0 || x == 0 {
				t.Fatal("missing belt or stash")
			}
			engineClientPos(555, 1, x+1, y)
			raw := translateC2SUPDTo114d(goldRequest(0x58, belt, s.ids[2], 8, 4, 1))
			if !p.transferInventory(raw) {
				t.Fatal("deposit")
			}
			hero, _ := findCharacter("owner", c.ID)
			got, ok := s.restore(hero)
			if !ok || len(got) != len(items) {
				t.Fatal("lost items")
			}
			want := map[string]byte{"hbl": 8, "mp1": 0, "hp1": 2}
			if mode == "full" {
				want["hbl"], want["mp1"] = 1, 2
			}
			for _, it := range got {
				if page, ok := want[it.Code]; ok {
					if it.Container != page || it.Container == 2 && it.X%4 != 2 {
						t.Fatalf("unexpected %s on page %d at %d", it.Code, it.Container, it.X)
					}
					delete(want, it.Code)
				}
			}
			if len(want) != 0 {
				t.Fatalf("missing %v", want)
			}
		})
	}
}

func TestSharedGearLayout(t *testing.T) {
	s := &stashLease{ids: [3]uint32{123456, 123457, 123458}, past: &stashLease{ids: [3]uint32{123459, 123460, 123461}}}
	for _, tc := range []struct {
		pkt  []byte
		want string
	}{
		{goldRequest(0x58, 999999, 123456, 5, 4, 0x10002), "unequip owner=current page=4 slot=5 cell=2,1"},
		{goldRequest(0x55, 999999, 123459, 255, 5, 4, 0, 0), "transfer owner=past from=255 at=5,0 to=4 cell=0,0 direction=0"},
		{goldRequest(0x57, 999999, 777777, 555555, 4, 0, 5, 0), "placement op=0x57 owner=other page=4 at=0,0 slot=5"},
		{goldRequest(0x58, 999999, 0, 999999, 999999, 0xffffffff), "unequip owner=none page=other slot=other cell=auto,auto"},
		{goldRequest(0x17, 999999), ""},
	} {
		if got := s.transferLayout(tc.pkt); got != tc.want {
			t.Fatalf("got %q want %q", got, tc.want)
		}
		for i := range tc.pkt {
			if s.transferLayout(tc.pkt[:i]) != "" {
				t.Fatal("logged partial command")
			}
		}
	}
}

func TestSharedGearHands(t *testing.T) {
	for _, mode := range []string{"quick", "held", "past", "full", "cursor", "opposite"} {
		t.Run(mode, func(t *testing.T) {
			c := seedPast(t)
			c.Class, c.Level, c.Strength, c.Dexterity = 3, 75, 90, 90
			past, held := mode == "past", mode == "held" || mode == "full" || mode == "cursor"
			page := byte(7)
			if past {
				page = 9
				sharedTabs["owner"]["0:7"].Items[0].Code = "gix"
			}
			s := acquireStash("owner", c)
			if s == nil || s.past == nil {
				t.Fatal("tabs")
			}
			defer s.release()
			player := startProgressMode(t, c, 0x01403123, 0, 0).PlayerGUID
			p := &gsPlayer{subject: "owner", charID: c.ID, world: &gsWorld{gameID: 555}, connID: 1, stash: s}
			items := []d2rSavedItem{
				{Code: "hax", Container: 1, BodyLoc: 4, Quality: 2},
				{Code: "buc", Container: 1, BodyLoc: 5, Quality: 2},
				{Code: "gix", Container: page, Quality: 2, Quantity: 1},
			}
			if !past {
				items = append(items, d2rSavedItem{Code: "r01", Container: 9, Quality: 2, Quantity: 1})
			}
			if mode == "full" || mode == "cursor" {
				// Leave a 2x2 opening for the shield only in the cursor case.
				for i := range 40 {
					if i%10 >= 2 || i >= 20 || mode == "full" && i == 1 {
						items = append(items, d2rSavedItem{Code: "hp1", Quality: 2, X: uint8(i % 10), Y: uint8(i / 10)})
					}
				}
			}
			if !engineLoadTabs(555, 1, items, nil, s) {
				t.Fatal("load")
			}
			owner := s.ids[1]
			if past {
				owner = s.past.ids[0]
			}
			var x, y uint16
			var axe, right, left uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
					x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
				}
				if b[0] != 0x9d {
					continue
				}
				id := binary.LittleEndian.Uint32(b[4:])
				if b[1] == 4 && binary.LittleEndian.Uint32(b[9:]) == owner {
					axe = id
				}
				if b[1] == 6 {
					switch readBitsLE(b[13:], 45, 4) {
					case 4:
						right = id
					case 5:
						left = id
					}
				}
			}
			if x == 0 || axe == 0 || right == 0 || left == 0 {
				t.Fatal("missing gear")
			}
			send := func(op byte, args ...uint32) {
				t.Helper()
				raw := translateC2SUPDTo114d(goldRequest(op, args...))
				if len(raw) == 0 || (op != 0x46 && op != 0x18 && !isStashEquip(raw)) || !p.transferInventory(raw) {
					t.Fatalf("transfer %#x", op)
				}
			}
			check := func(positions map[string][2]byte) []d2rSavedItem {
				t.Helper()
				hero, ok := findCharacter("owner", c.ID)
				if !ok {
					t.Fatal("missing hero")
				}
				got, ok := s.restore(hero)
				if !ok || len(got) != len(items) {
					t.Fatal("missing items")
				}
				seen := map[string]bool{}
				for _, it := range got {
					pos, gear := positions[it.Code]
					if !gear {
						continue
					}
					coord := it.X
					if it.Container == 1 {
						coord = it.BodyLoc
					}
					if seen[it.Code] || it.Container != pos[0] || coord != pos[1] || it.Container != 1 && it.Y != 0 {
						t.Fatalf("unexpected %s in %d at %d,%d", it.Code, it.Container, coord, it.Y)
					}
					seen[it.Code] = true
				}
				if len(seen) != 3 {
					t.Fatal("missing gear")
				}
				return got
			}
			original := map[string][2]byte{"hax": {1, 4}, "buc": {1, 5}, "gix": {page, 0}}
			engineClientPos(555, 1, x+1, y)
			send(0x5a, axe, right, left, s.ids[0], 4, 0, 4, 0, 2)
			send(0x5a, axe, right, left, owner, 4, 1, 4, 0, 2)
			send(0x5a, axe, right, left, owner, 4, 0, 4, 0, 1)
			send(0x5a, axe, right, left+77, owner, 4, 0, 4, 0, 2)
			send(0x1e, axe, right, left, 4, 0)
			check(original)
			if held {
				send(0x46, axe, owner, 0)
			}
			move := func() {
				if held {
					send(0x1e, axe, right, left, 4, 0)
				} else {
					send(0x5a, axe, right, left, owner, 4, 0, 4, 0, 2)
				}
			}
			engineClientPos(555, 1, x+65, y)
			move()
			check(original)
			engineClientPos(555, 1, x+1, y)
			collectGamePackets(t)
			move()
			move()
			if mode == "full" {
				check(original)
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x9d || b[0] == 0x0a && b[1] == 4 {
						t.Fatal("partial exchange")
					}
				}
				return
			}
			dest, recipient := page, owner
			if held || past {
				dest, recipient = 0, player
			}
			if held && mode != "cursor" {
				send(0x18, right, 2, 0, 0)
			}
			swapped := map[string][2]byte{"hax": {dest, 2}, "buc": {dest, 0}, "gix": {1, 4}}
			if mode == "cursor" {
				swapped["hax"] = [2]byte{handContainer, 0}
			}
			saved := check(swapped)
			puts := map[uint32]int{}
			for _, b := range collectGamePackets(t) {
				if mode == "cursor" && b[0] == 0x9c && b[1] == 1 && readBitsLE(b[8:], 42, 3) == 4 {
					puts[binary.LittleEndian.Uint32(b[4:])]++
				}
				if b[0] != 0x9d {
					continue
				}
				id := binary.LittleEndian.Uint32(b[4:])
				if b[1] == 4 && (id == left || id == right) {
					if binary.LittleEndian.Uint32(b[9:]) != recipient {
						t.Fatal("wrong owner")
					}
					puts[id]++
				}
				if b[1] == 6 && id == axe {
					puts[id]++
				}
			}
			wantRight := 1
			if held && mode != "cursor" {
				wantRight++ // Placed again after leaving the cursor.
			}
			if puts[left] != 1 || puts[right] != wantRight || puts[axe] != 1 {
				t.Fatalf("bad handoff %v", puts)
			}
			if mode == "opposite" {
				send(0x57, left, axe, owner, 4, 0, 5, 2)
				check(swapped)
				send(0x57, left, axe, owner, 4, 0, 5, 4)
				check(map[string][2]byte{"hax": {7, 2}, "buc": {1, 5}, "gix": {7, 4}})
				return
			}
			engineRemoveClient(555, 1)
			if _, ok := engineAddClient(555, 1, c); !ok || !engineLoadTabs(555, 1, saved, nil, s) {
				t.Fatal("reload")
			}
			p.checkpointInventory()
			check(swapped)
		})
	}
}

func TestHeldBeltScroll(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%t", full), func(t *testing.T) {
			seedJoinRoster(t)
			defer resetCharacters()
			t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
			hero, _ := addCharacter("owner", d2rCharacter{Name: "Supplies", Field4: 2, StarterReceived: true})
			s := acquireStash("owner", hero)
			if s == nil {
				t.Fatal("stash lease")
			}
			defer s.release()
			startProgressMode(t, hero, 0x01403123, 0, 0)
			p := &gsPlayer{subject: "owner", charID: hero.ID, world: &gsWorld{gameID: 555}, connID: 1, stash: s}
			items := []d2rSavedItem{
				{Code: "tsc", Quality: 2, Container: 6, X: 9, Y: 9},
				{Code: "hp1", Quality: 2, Container: 2},
				{Code: "isc", Quality: 2, X: 9, Y: 2},
			}
			if full {
				for i := uint8(0); i < 40; i++ {
					if i != 29 {
						items = append(items, d2rSavedItem{Code: "r02", Quality: 2, X: i % 10, Y: i / 10})
					}
				}
			}
			if !engineLoadTabs(555, 1, items, nil, s) {
				t.Fatal("load")
			}
			var x, y uint16
			var scroll, potion uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
					x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
				}
				if b[0] != 0x9d {
					continue
				}
				if b[1] == 14 {
					potion = binary.LittleEndian.Uint32(b[4:])
				}
				if b[1] == 4 && binary.LittleEndian.Uint32(b[9:]) == s.ids[0] {
					scroll = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if x == 0 || scroll == 0 || potion == 0 {
				t.Fatal("missing supplies")
			}
			engineClientPos(555, 1, x+1, y)
			send := func(op byte, args ...uint32) {
				t.Helper()
				if !p.transferInventory(translateC2SUPDTo114d(goldRequest(op, args...))) {
					t.Fatal("transfer")
				}
			}
			check := func(container, col, row uint8) {
				t.Helper()
				c, ok := findCharacter("owner", hero.ID)
				if !ok {
					t.Fatal("missing character")
				}
				got, ok := s.restore(c)
				if !ok || len(got) != len(items) {
					t.Fatalf("saved %d items", len(got))
				}
				var belt, held int
				for _, it := range got {
					if it.Code == "tsc" && it.Container == 2 && it.X == 0 {
						belt++
					}
					if it.Code == "hp1" && it.Container == container && it.X == col && it.Y == row {
						held++
					}
				}
				if belt != 1 || held != 1 {
					t.Fatalf("scroll on belt=%d, potion at %d/%d/%d=%d", belt, container, col, row, held)
				}
			}
			send(0x46, scroll, s.ids[0], 9|9<<16)
			send(0x25, scroll, potion, 0)
			if full {
				check(6, 9, 9)
			} else {
				check(0, 9, 3)
			}
			// The displaced item follows the cursor to another tab without
			// requiring a second pickup from its saved location.
			send(0x45, potion, s.ids[1], 1|2<<16)
			check(7, 1, 2)
		})
	}
}
