package main

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestDeathCosts(t *testing.T) {
	// Level 2 spans 500..1499 XP in Experience.txt.
	for _, tc := range []struct {
		name                      string
		difficulty                byte
		xp, after, recovered      uint32
		carried, bank, left, drop uint32
		classic                   bool
	}{
		{"normal", 0, 900, 900, 900, 800, 200, 200, 780, false},
		{"nightmare", 1, 900, 850, 887, 800, 200, 200, 780, false},
		{"hell", 2, 900, 800, 875, 5, 995, 980, 0, false},
		{"floor", 2, 521, 500, 515, 0, 1000, 980, 0, false},
		{"exit", 2, 900, 800, 800, 0, 0, 0, 0, false},
		{"classic", 1, 900, 850, 850, 0, 0, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedJoinRoster(t)
			defer resetCharacters()
			hero, _ := addCharacter("owner", d2rCharacter{Name: "Return", Class: 1, HP: 1, MaxHP: 500, StarterReceived: true, XP: tc.xp, Gold: tc.carried, StashGold: tc.bank})
			hero.Level = 2
			hero.HP = 1
			if !tc.classic {
				hero.Field4 = 2
			}
			startProgressMode(t, hero, 1, tc.difficulty, 0)
			if !engineLoadState(555, 1, nil, nil) {
				t.Fatal("load")
			}
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			var x, y uint16
			var change engineEvent
			dead := false
			for tick := 0; tick < 500 && !dead; tick++ {
				packets, _, events := engineTickAll(555)
				for _, ev := range events {
					if ev.Kind == engEventDeathChange {
						change = ev
					}
				}
				for _, msg := range packets {
					for b := msg.Raw114d; len(b) > 0; {
						n := s2cPacketLen114d(b)
						if n <= 0 || n > len(b) {
							t.Fatal("framing")
						}
						if b[0] == 0xac && x == 0 {
							x = binary.LittleEndian.Uint16(b[7:]) + 1
							y = binary.LittleEndian.Uint16(b[9:])
							engineClientPos(555, 1, x, y)
						}
						if b[0] == 0x0d && b[6] == 8 {
							dead = true
							x = binary.LittleEndian.Uint16(b[7:])
							y = binary.LittleEndian.Uint16(b[9:])
						}
						b = b[n:]
					}
				}
			}
			if !dead {
				st, _ := engineSnapshot(555, 1, engOpQuerySnap)
				t.Fatalf("no death x=%d y=%d hp=%d", x, y, st.HP)
			}
			for range 4 {
				collectGamePackets(t)
			}
			snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || snap.HP != 0 || snap.XP != tc.after || snap.Gold != 0 || snap.StashGold != tc.left {
				t.Fatalf("death xp=%d carried=%d bank=%d, want %d/0/%d", snap.XP, snap.Gold, snap.StashGold, tc.after, tc.left)
			}
			if change.Kind != engEventDeathChange {
				t.Fatal("missing change")
			}
			w := &gsWorld{gameID: 555, difficulty: tc.difficulty, engineBacked: true}
			p := &gsPlayer{world: w, connID: 1, subject: "owner", charID: hero.ID, char: hero, out: make(chan []byte, 8)}
			w.byConn = map[uint32]*gsPlayer{1: p}
			worldsMu.Lock()
			old := worlds[555]
			worlds[555] = w
			worldsMu.Unlock()
			defer func() {
				worldsMu.Lock()
				defer worldsMu.Unlock()
				delete(worlds, 555)
				if old != nil {
					worlds[555] = old
				}
			}()
			if (change.Arg2 != 0) != (tc.drop > 0) {
				t.Fatal("wrong pile token")
			}
			if tc.drop > 0 {
				path := charStorePath()
				t.Setenv("BATTLENET_CHARACTER_STORE", path+"/invalid")
				dispatchAndWait(change)
				if saved, _ := findCharacter("owner", hero.ID); saved.Gold != tc.carried {
					t.Fatal("rejected debit visible")
				}
				var retry bool
				for range 25 {
					pkts, _, events := engineTickAll(555)
					for _, msg := range pkts {
						for b := msg.Raw114d; len(b) > 0; {
							n := s2cPacketLen114d(b)
							if n <= 0 || n > len(b) {
								t.Fatal("framing")
							}
							if b[0] == 0x9c && b[1] == 0 && readBitsLE(b[8:n], 77, 24) == 0x646c67 {
								t.Fatal("uncommitted gold visible")
							}
							b = b[n:]
						}
					}
					for _, ev := range events {
						if ev == change {
							retry = true
						}
					}
				}
				if !retry {
					t.Fatal("no retry")
				}
				t.Setenv("BATTLENET_CHARACTER_STORE", path)
			}
			dispatchAndWait(change)
			if len(p.out) == 0 || !bytes.Equal(<-p.out, buildStatU32(statExperience, tc.after)) {
				t.Fatal("XP update missing")
			}
			if saved, _ := findCharacter("owner", hero.ID); saved.XP != tc.after || saved.Gold != 0 || saved.StashGold != tc.left {
				t.Fatal("penalty not saved")
			}
			if tc.drop > 0 {
				if _, ok := d2Engine.dropCommand(engOpDeathGold, 555, 1, binary.LittleEndian.AppendUint32(nil, change.Arg2)); ok {
					t.Fatal("duplicate publish")
				}
			}
			var dropped uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9c && b[1] == 0 && readBitsLE(b[8:], 77, 24) == 0x646c67 {
					dropped += readBitsLE(b[8:], 110, 32)
				}
			}
			if dropped != tc.drop {
				t.Fatalf("drop %d want %d", dropped, tc.drop)
			}
			if tc.name == "exit" {
				p.leave()
				resetCharacters()
				loadCharacters()
				saved, ok := findCharacter("owner", hero.ID)
				if !ok || saved.XP != tc.after || !engineCreateGame(555, 1, tc.difficulty, 0) {
					t.Fatal("exit save")
				}
				if _, ok := engineAddClient(555, 1, saved); !ok || !engineLoadState(555, 1, saved.Items, saved.Merc) {
					t.Fatal("rejoin")
				}
			} else {
				engineReturnTown(555, 1)
			}
			engineTickAll(555)
			if returned, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || returned.HP != returned.MaxHP || returned.XP != tc.after {
				t.Fatal("unexpected town return")
			}
			engineClientWarp(555, 1, 2)
			engineClientPos(555, 1, x, y)
			for range 3 {
				_, _, events := engineTickAll(555)
				for _, ev := range events {
					if ev.Kind == engEventDeathChange {
						dispatchAndWait(ev)
					}
				}
			}
			resetCharacters()
			loadCharacters()
			if saved, _ := findCharacter("owner", hero.ID); saved.XP != tc.recovered {
				t.Errorf("saved XP %d want %d", saved.XP, tc.recovered)
			}
			snap, ok = engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || snap.XP != tc.recovered {
				t.Fatalf("recovered %d want %d", snap.XP, tc.recovered)
			}
		})
	}
}

func TestDeathTravelRace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags uint64
	}{{"regular", 0}, {"hardcore", 4}} {
		t.Run(tc.name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Travel", Class: 1, Level: 1, HP: 1, MaxHP: 40, Flags: tc.flags, StatPts: 1, SkillPts: 1})
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			placed, dead := false, false
			for i := 0; i < 500 && !dead; i++ {
				for _, b := range collectGamePackets(t) {
					if !placed && b[0] == 0xac {
						engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
						placed = true
					}
					if b[0] == 0x0d && b[1] == 0 && b[6] == 8 {
						dead = true
					}
				}
			}
			if !dead {
				t.Fatal("missing death")
			}
			checkDead := func(action string) {
				t.Helper()
				_, rooms, _ := engineTickAll(555)
				s, ok := engineSnapshot(555, 1, engOpQuerySnap)
				if !ok || s.HP != 0 || len(rooms) != 0 {
					t.Fatalf("%s after death: hp=%d rooms=%d", action, s.HP, len(rooms))
				}
			}
			engineClientWarp(555, 1, 3)
			checkDead("field travel")
			engineClientWarp(555, 1, 1)
			checkDead("town waypoint")
			engineClientHeal(555, 1)
			checkDead("healing")
			for _, stat := range []uint16{3, 0x8000 | 36} {
				if _, ok := engineClientStat(555, 1, stat, 1); ok {
					t.Fatalf("accepted allocation %d after death", stat)
				}
			}
			checkDead("allocation")
			s, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || s.StatPts != 1 || s.SkillPts != 1 {
				t.Fatal("points changed after death")
			}
			engineReturnTown(555, 1)
			if tc.flags != 0 {
				checkDead("hardcore recovery")
				return
			}
			_, rooms, _ := engineTickAll(555)
			s, ok = engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || s.HP != s.MaxHP || s.HP == 0 || len(rooms) != 1 || rooms[0].LevelID != 1 {
				t.Fatal("regular hero failed to return to town")
			}
			engineReturnTown(555, 1)
			if _, rooms, _ := engineTickAll(555); len(rooms) != 0 {
				t.Fatal("replayed recovery")
			}
		})
	}
}

func TestHeldLootDeathReturn(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Gather", Class: 1, Level: 1, HP: 1, MaxHP: 40, StarterReceived: true})
	if !engineLoadState(555, 1, []d2rSavedItem{{Container: handContainer, Code: "cap", Quality: 2, Quantity: 1, ItemSeed: 395}}, nil) {
		t.Fatal("load held cap")
	}
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	placed, dead := false, false
	for i := 0; i < 500 && !dead; i++ {
		for _, b := range collectGamePackets(t) {
			if !placed && b[0] == 0xac {
				engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
				placed = true
			}
			if b[0] == 0x0d && b[1] == 0 && b[6] == 8 {
				dead = true
			}
		}
	}
	if !dead {
		t.Fatal("missing death")
	}
	engineReturnTown(555, 1)
	packets, rooms, _ := engineTickAll(555)
	if len(rooms) != 1 || rooms[0].LevelID != 1 {
		t.Fatal("missing town")
	}
	var id uint32
	for _, b := range append(splitGamePackets(t, packets), collectGamePackets(t)...) {
		if b[0] == 0x9c && b[1] == 1 && readBitsLE(b[8:], 42, 3) == 4 {
			if id != 0 {
				t.Fatal("duplicate return")
			}
			id = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if id == 0 {
		t.Fatal("missing held cap on return")
	}
	engineClientCmd(555, 1, selectItemDrop(id))
	if items, _, ok := engineQueryState(555, 1); !ok || len(items) != 0 {
		t.Fatal("cap stuck after death")
	}
}
