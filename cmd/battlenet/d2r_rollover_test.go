package main

import (
	"context"
	"encoding/binary"
	"os"
	"testing"
)

func seedPast(t *testing.T) d2rCharacter {
	t.Helper()
	seedJoinRoster(t)
	t.Cleanup(resetCharacters)
	t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
	t.Setenv("BATTLENET_D2_SEASON", "7")
	c, _ := addCharacter("owner", d2rCharacter{Name: "Alpha", Field4: 2, Flags: 64, StarterReceived: true, Gold: 500})
	lease := acquireStash("owner", c)
	defer lease.release()
	if lease == nil || lease.past != nil {
		t.Fatal("ladder tabs")
	}
	p := &gsPlayer{subject: "owner", charID: c.ID, stash: lease, world: &gsWorld{}}
	if !p.saveInventory(&charSnapshot{Level: 1, Gold: 500, SharedGold: &tabGold{100, 0, 500}}, []d2rSavedItem{{Code: "r01", Quality: 2, Quantity: 1, Container: 6}}, nil, 0, nil) {
		t.Fatal("seed ladder")
	}
	t.Setenv("BATTLENET_D2_SEASON", "8")
	before := acquireStash("owner", c)
	if before == nil || before.past != nil {
		t.Fatal("overlapping lease")
	}
	before.release()
	return c
}

func TestPastStashRollover(t *testing.T) {
	c := seedPast(t)
	for _, tc := range []struct {
		sub           string
		flags, season uint64
	}{{"other", 0, 0}, {"owner", 4, 0}, {"owner", 64, 8}} {
		other := c
		other.Flags, other.Season = tc.flags, tc.season
		s := acquireStash(tc.sub, other)
		if s == nil || s.past != nil {
			t.Fatal("incorrect mode")
		}
		s.release()
	}
	lease := acquireStash("owner", c)
	defer lease.release()
	if lease == nil || lease.past == nil || lease.mode != "0:0" || lease.past.mode != "0:7" {
		t.Fatal("missing past")
	}
	if items, ok := lease.restore(c); !ok || len(items) != 1 || items[0].Container != 9 {
		t.Fatal("past container")
	}
	p := &gsPlayer{subject: "owner", charID: c.ID, world: &gsWorld{}, stash: lease}
	snap := &charSnapshot{Level: 1, Gold: 500, SharedGold: &tabGold{}}
	if p.saveInventory(snap, nil, nil, 0, nil) {
		t.Fatal("incomplete checkpoint")
	}
	snap.PastGold = &tabGold{101, 0, 500}
	if p.saveInventory(snap, nil, nil, 0, nil) {
		t.Fatal("past gold increased")
	}
	snap.PastGold = &tabGold{100, 0, 500}
	if p.saveInventory(snap, []d2rSavedItem{{Code: "r01", Container: 10}}, nil, 0, nil) {
		t.Fatal("past item inserted")
	}
	for _, changed := range []d2rSavedItem{
		{Code: "r01", Quality: 2, Quantity: 2, Container: 9},
		{Code: "r01", Quality: 2, Quantity: 1, Container: 9, ItemSeed: 99},
		{Code: "r01", Quality: 2, Quantity: 1, Container: 9, Sockets: 1, Fillers: [6]socketFiller{{Code: "r02"}}},
	} {
		if p.saveInventory(snap, []d2rSavedItem{changed}, nil, 0, nil) {
			t.Fatal("past item changed in place")
		}
	}
	// Season 9 starts while the outgoing game is still in progress.
	t.Setenv("BATTLENET_D2_SEASON", "9")
	snap.Gold = 501
	snap.PastGold = &tabGold{99, 0, 500}
	path := charStorePath()
	t.Setenv("BATTLENET_CHARACTER_STORE", path+"/invalid")
	if p.saveInventory(snap, nil, nil, 0, nil) {
		t.Fatal("failed save accepted")
	}
	if sharedTabs["owner"]["0:7"].Gold[0] != 100 || len(sharedTabs["owner"]) != 1 || lease.version != 0 || lease.past.version != 1 {
		t.Fatal("file rollback")
	}
	t.Setenv("BATTLENET_CHARACTER_STORE", path)
	if !p.saveInventory(snap, []d2rSavedItem{{Code: "r01", Quality: 2, Quantity: 1, Container: 9}}, nil, 0, nil) {
		t.Fatal("rollover checkpoint")
	}
	lease.release()
	resetCharacters()
	loadCharacters()
	s := acquireStash("owner", c)
	defer s.release()
	if s.past != nil || sharedTabs["owner"]["0:7"].Gold[0] != 99 {
		t.Fatal("expired tabs exposed or active lease redirected")
	}
}

func TestPastStashEngine(t *testing.T) {
	c := seedPast(t)
	s := acquireStash("owner", c)
	defer s.release()
	if s == nil || s.past == nil {
		t.Fatal("no past")
	}
	hero := startProgressMode(t, c, 0x01403123, 0, 0).PlayerGUID
	p := &gsPlayer{subject: "owner", charID: c.ID, world: &gsWorld{gameID: 555}, connID: 1, stash: s}
	items, ok := s.restore(c)
	if !ok || !engineLoadTabs(555, 1, items, nil, s) {
		t.Fatal("restore")
	}
	burst := s.registration(hero, 100, 100)
	if len(burst) != 6*103 {
		t.Fatal("owner count")
	}
	for group, l := range s.groups() {
		for i, id := range l.ids {
			bind := burst[(group*3+i)*103+79:][:24]
			if bind[0] != 0x83 || bind[17] != byte(group) || bind[23] != 0 || binary.LittleEndian.Uint32(bind[19:]) != uint32(i) || binary.LittleEndian.Uint32(bind[5:]) != id || id == 0 {
				t.Fatal("bad binding")
			}
		}
	}
	var x, y uint16
	var id uint32
	owner := s.past.ids[0]
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
			x = binary.LittleEndian.Uint16(b[8:])
			y = binary.LittleEndian.Uint16(b[10:])
		}
		if b[0] == 0x9d && b[1] == 4 && binary.LittleEndian.Uint32(b[9:]) == owner {
			id = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if x == 0 || id == 0 {
		t.Fatal("missing owner item or town stash")
	}
	engineClientPos(555, 1, x+1, y)
	send := func(op byte, words ...uint32) {
		t.Helper()
		raw := translateC2SUPDTo114d(goldRequest(op, words...))
		if raw == nil || !p.transferInventory(raw) {
			t.Fatal("shared move")
		}
	}
	send(0x46, id, owner, 0)
	send(0x45, id, owner, 1)
	send(0x45, id, s.past.ids[1], 0)
	send(0x45, id, owner, 0)
	if saved := sharedTabs["owner"]["0:7"]; len(saved.Items) != 1 || saved.Items[0].Container != 6 || saved.Items[0].X != 0 {
		t.Fatal("past cursor reservation changed")
	}
	send(0x27, owner, 100, 500, 0xffffffff)
	send(0x27, owner, 100, 500, 99)
	send(0x27, owner, 100, 500, 99)
	send(0x55, id, s.ids[0], 4, 0, 0, 0, 1)
	send(0x55, id, owner, 4, 0, 0, 0, 1)
	send(0x55, id, owner, 4, 0, 0, 0, 1)
	send(0x55, id, owner, 0, 0, 4, 0, 0)
	send(0x27, owner, 0, 600, 0xffffffff)
	if got, _ := findCharacter("owner", c.ID); len(got.Items) != 1 || got.Items[0].Container != 0 || got.Gold != 600 {
		t.Fatal("withdraw or deposit enforcement")
	}
	send(0x55, id, s.ids[0], 0, 0, 4, 0, 0)
	send(0x27, s.ids[0], 0, 600, 0xffffffff)
	send(0x27, s.past.ids[2], 500, 599, 499)
	s.release()
	resetCharacters()
	loadCharacters()
	saved, _ := findCharacter("owner", c.ID)
	if len(saved.Items) != 0 || saved.Gold != 1099 {
		t.Fatal("wrong hero balance")
	}
	other, _ := addCharacter("owner", d2rCharacter{Name: "Bravo", Field4: 2})
	next := acquireStash("owner", other)
	defer next.release()
	if next.past != nil || next.initialGold != (tabGold{1, 0, 0}) {
		t.Fatal("empty past tabs or wrong balances")
	}
	if got, ok := next.restore(other); !ok || len(got) != 1 || got[0].Code != "r01" || got[0].Container != 6 {
		t.Fatal("missing current stash item")
	}
}

func TestPastStashPostgres(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("requires PostgreSQL")
	}
	c := seedPast(t)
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
	lease := acquireStash("owner", c)
	defer lease.release()
	p := &gsPlayer{subject: "owner", charID: c.ID, world: &gsWorld{}, stash: lease}
	snap := &charSnapshot{Level: 1, Gold: 550, SharedGold: &tabGold{50}, PastGold: &tabGold{0, 0, 500}}
	if _, err = st.pool.Exec(ctx, "UPDATE d2r_shared_stash SET version=version+1 WHERE mode='0:7'"); err != nil {
		t.Fatal(err)
	}
	if p.saveInventory(snap, []d2rSavedItem{{Code: "r01", Container: 6}}, nil, 0, nil) {
		t.Fatal("stale withdrawal committed")
	}
	for range 2 {
		saved, _ := findCharacter("owner", c.ID)
		if saved.Gold != 500 || len(sharedTabs["owner"]) != 1 || sharedTabs["owner"]["0:7"].Gold[0] != 100 {
			t.Fatal("partial transaction")
		}
		resetCharacters()
		loadCharacters()
	}
	lease.release()
	p.stash = acquireStash("owner", c)
	defer p.stash.release()
	if !p.saveInventory(snap, []d2rSavedItem{{Code: "r01", Container: 6}}, nil, 0, nil) {
		t.Fatal("valid withdrawal failed")
	}
	resetCharacters()
	loadCharacters()
	saved, _ := findCharacter("owner", c.ID)
	past, current := sharedTabs["owner"]["0:7"], sharedTabs["owner"]["0:0"]
	if saved.Gold != 550 || len(past.Items) != 0 || past.Gold != (tabGold{0, 0, 500}) || len(current.Items) != 1 || current.Gold[0] != 50 {
		t.Fatal("wrong committed balances")
	}
	if _, err = eraseAccount(ctx, fakeLinks{eraseA: {nil, {"owner"}}}, eraseA); err != nil {
		t.Fatal(err)
	}
	resetCharacters()
	loadCharacters()
	if len(sharedTabs) > 0 {
		t.Fatal("account erase left old tabs")
	}
}
