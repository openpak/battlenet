package main

import (
	"encoding/binary"
	"os"
	"testing"
	"time"
)

func TestMultiplayerDropSave(t *testing.T) {
	for _, kind := range []string{"item", "cursor", "gold", "belt"} {
		for _, mode := range []string{"saved", "rejected", "pickup-outage", "redrop-outage", "walk-redrop-outage"} {
			name := kind + "/" + mode
			fail := mode == "rejected"
			walk := mode == "walk-redrop-outage"
			outage := mode == "pickup-outage" || mode == "redrop-outage" || walk
			t.Run(name, func(t *testing.T) {
				seedJoinRoster(t)
				defer resetCharacters()
				t.Setenv("BATTLENET_D2_SHARED_STASH", "0")
				if kind == "item" || kind == "cursor" {
					t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
				}
				it := d2rSavedItem{Code: "hp1", Quality: 2, Quantity: 1}
				if walk && kind == "item" {
					it.Code, it.ItemLevel = "cap", 1
				}
				if kind == "belt" {
					it.Container = 2
				}
				hero, _ := addCharacter("owner", d2rCharacter{Name: "Giver", Field4: 2, StarterReceived: true, Gold: 125, Items: []d2rSavedItem{it}})
				ally, _ := addCharacter("ally", d2rCharacter{Name: "Picker", Field4: 2, StarterReceived: true})
				s := acquireStash("owner", hero)
				defer s.release()
				j := startProgressMode(t, hero, 0x01403123, 0, 0)
				w := &gsWorld{gameID: 555, engineBacked: true, players: map[uint32]*gsPlayer{}}
				p := &gsPlayer{id: 1, subject: "owner", charID: hero.ID, world: w, connID: 1, stash: s, char: hero, out: make(chan []byte, 8)}
				peer := &gsPlayer{id: 2, subject: "ally", charID: ally.ID, world: w, connID: 2, char: ally, out: make(chan []byte, 8)}
				w.players[1] = p
				w.players[2] = peer
				if !engineLoadTabs(555, 1, hero.Items, nil, s) {
					t.Fatal("load owner")
				}
				var id uint32
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x9d {
						id = binary.LittleEndian.Uint32(b[4:])
					}
				}
				if id == 0 {
					t.Fatal("missing item")
				}
				if _, ok := engineAddClient(555, 2, ally); !ok || !engineLoadState(555, 2, nil, nil) {
					t.Fatal("join ally")
				}
				engineClientPos(555, 2, j.X, j.Y)
				collectGamePackets(t)
				raw := selectItemDrop(id)
				switch kind {
				case "cursor":
					engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x19, id, 0, 0, 0)))
					raw = translateC2SUPDTo114d(goldRequest(0x5c, id, 0xffffffff, 255, 0))
				case "gold":
					raw = goldRequest(0x47, 125, 75)
				case "belt":
					raw = append(goldRequest(0x5e, id, 0xffffffff, 0), 255, 0)
					for range 3 {
						raw = append(raw, 255, 255, 255, 255, 0, 0)
					}
				}
				path := charStorePath()
				if fail {
					t.Setenv("BATTLENET_CHARACTER_STORE", path+"/invalid")
				}
				if p.transferInventory(raw) == fail {
					t.Fatal("unexpected checkpoint result")
				}
				if fail && kind == "belt" {
					t.Setenv("BATTLENET_CHARACTER_STORE", path)
				}
				p.leave()
				t.Setenv("BATTLENET_CHARACTER_STORE", path)
				var ground uint32
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x9c && b[1] == 0 {
						ground = binary.LittleEndian.Uint32(b[4:])
					}
				}
				if fail && ground != 0 {
					t.Error("unsaved drop became visible to another player")
				}
				if !fail && ground == 0 {
					t.Fatal("saved drop missing")
				}
				if kind == "gold" {
					id = ground
				}
				restart := walk && (kind == "gold" || kind == "cursor")
				if restart {
					// Fail the primary write while keeping the retry directory writable.
					if err := os.Mkdir(path+".tmp", 0700); err != nil {
						t.Fatal(err)
					}
				} else if outage {
					t.Setenv("BATTLENET_CHARACTER_STORE", path+"/invalid")
				}
				if walk {
					// Let the player send another command before the tick
					// worker has checkpointed the completed walk pickup.
					engineClientPos(555, 2, j.X-13, j.Y)
					engineClientCmd(555, 2, translateC2SUPDTo114d(goldRequest(0x43, 4, id)))
					completed := false
					for range 6 {
						_, _, events := engineTickAll(555)
						for _, ev := range events {
							if ev.ConnID == 2 && ev.Kind == engEventPickup {
								completed = true
							}
						}
					}
					if !completed {
						t.Fatal("no walk pickup event")
					}
				} else {
					for range 2 {
						engineClientCmd(555, 2, goldRequest(0x16, 4, id, 0))
					}
					peer.checkpointInventory()
				}
				if outage {
					key := characterKey{"ally", ally.ID}
					playingCharacters.Store(key, struct{}{})
					defer playingCharacters.Delete(key)
					if mode == "redrop-outage" || walk {
						again := selectItemDrop(id)
						if walk && (kind == "cursor" || kind == "belt") {
							again = append(goldRequest(0x5e, id, 0xffffffff, 0), 255, 0)
							for range 3 {
								again = append(again, 255, 255, 255, 255, 0, 0)
							}
						}
						if kind == "gold" {
							again = goldRequest(0x47, 75, 25)
						}
						if peer.transferInventory(again) {
							t.Fatal("redrop during outage")
						}
					}
					if walk {
						// A late tick worker must not replace the rollback checkpoint.
						peer.checkpointInventory()
					}
					peer.leave()
					if _, busy := playingCharacters.Load(key); !busy {
						t.Fatal("picker released with an unsaved pickup")
					}
					retryInventories(time.Now())
					if _, busy := playingCharacters.Load(key); !busy {
						t.Fatal("failed retry released picker")
					}
					if restart {
						if err := os.Remove(path + ".tmp"); err != nil {
							t.Fatal(err)
						}
						playingCharacters.Delete(key)
						resetCharacters()
						if gateway := os.Getenv("CHECK_GATEWAY"); gateway != "" {
							runRecoveryGateway(t, gateway, path)
						} else {
							loadCharacters()
							restoreFinalInventories()
						}
						if _, err := os.Stat(inventoryFile(key.id)); !os.IsNotExist(err) {
							t.Fatal("unsettled retry journal")
						}
					} else {
						t.Setenv("BATTLENET_CHARACTER_STORE", path)
						retryInventories(time.Now().Add(time.Minute))
					}
					if _, busy := playingCharacters.Load(key); busy {
						t.Fatal("successful retry retained picker")
					}
				}
				resetCharacters()
				loadCharacters()
				a, _ := findCharacter("owner", hero.ID)
				b, _ := findCharacter("ally", ally.ID)
				if len(a.Items)+len(b.Items) != 1 || a.Gold+b.Gold != 125 {
					t.Fatalf("items %d+%d gold %d+%d", len(a.Items), len(b.Items), a.Gold, b.Gold)
				}
				if fail && (len(a.Items) != 1 || a.Gold != 125) {
					t.Fatal("disconnect overwrote owner's saved inventory")
				}
				if !fail && ((kind == "gold" && b.Gold != 75) || (kind != "gold" && len(b.Items) != 1)) {
					t.Fatal("peer pickup not saved")
				}
			})
		}
	}
}

func TestMultiplayerDropVisibility(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	hero, _ := addCharacter("owner", d2rCharacter{Name: "Giver", StarterReceived: true, Items: []d2rSavedItem{{Code: "cap", Quality: 2, Quantity: 1, ItemLevel: 1}}})
	j := startProgressMode(t, hero, 0x01403123, 0, 0)
	if !engineLoadState(555, 1, hero.Items, nil) {
		t.Fatal("load owner")
	}
	var id uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			id = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if id == 0 {
		t.Fatal("missing cap")
	}
	w := &gsWorld{gameID: 555, engineBacked: true}
	players := []*gsPlayer{{world: w, subject: "owner", charID: hero.ID, connID: 1, char: hero}}
	for i, name := range []string{"First", "Second"} {
		conn := uint32(i + 2)
		ally, _ := addCharacter(name, d2rCharacter{Name: name, StarterReceived: true})
		if _, ok := engineAddClient(555, conn, ally); !ok || !engineLoadState(555, conn, nil, nil) {
			t.Fatal("join", name)
		}
		engineClientPos(555, conn, j.X, j.Y)
		players = append(players, &gsPlayer{world: w, subject: name, charID: ally.ID, connID: conn, char: ally})
	}
	collectGamePackets(t)
	countAdds := func() int {
		n := 0
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9c && b[1] == 0 && binary.LittleEndian.Uint32(b[4:]) == id {
				if binary.LittleEndian.Uint32(b[8:])&0x2000 == 0 || readBitsLE(b[8:], 42, 3) != 3 {
					t.Fatal("published drop missing fresh ground flag or location")
				}
				n++
			}
		}
		return n
	}
	raw := selectItemDrop(id)
	if changed, ok := d2Engine.dropCommand(engOpStageDrop, 555, 1, raw); !changed || !ok {
		t.Fatal("stage")
	}
	pickup := goldRequest(0x16, 4, id, 0)
	engineClientCmd(555, 2, pickup)
	if countAdds() != 0 {
		t.Fatal("premature ground broadcast")
	}
	if items, _, ok := engineQueryState(555, 2); !ok || len(items) != 0 {
		t.Fatal("early pickup")
	}
	players[0].checkpointInventory()
	if owner, ok := findCharacter("owner", hero.ID); !ok || len(owner.Items) != 0 {
		t.Fatal("owner save")
	}
	if changed, ok := d2Engine.dropCommand(engOpPublishDrop, 555, 1, nil); !changed || !ok {
		t.Fatal("publish")
	}
	if _, ok := d2Engine.dropCommand(engOpPublishDrop, 555, 1, nil); ok {
		t.Fatal("published twice")
	}
	if changed, ok := d2Engine.dropCommand(engOpStageDrop, 555, 1, raw); changed || !ok {
		t.Fatal("drop replay")
	}
	if n := countAdds(); n != 3 {
		t.Fatalf("ground broadcasts %d, want 3", n)
	}
	for _, p := range players[1:] {
		engineClientCmd(555, p.connID, pickup)
	}
	for _, p := range players[1:] {
		p.checkpointInventory()
	}
	resetCharacters()
	loadCharacters()
	copies := 0
	for _, p := range players {
		c, ok := findCharacter(p.subject, p.charID)
		if !ok {
			t.Fatal("missing character", p.subject)
		}
		copies += len(c.Items)
	}
	if copies != 1 {
		t.Fatalf("saved copies %d, want 1", copies)
	}
}

func TestBeltGroundPickup(t *testing.T) {
	for _, tc := range []struct {
		name, code, base string
		waist            bool
		container, x, y  uint8
	}{
		{"empty", "hp1", "", false, 2, 0, 0},
		{"next", "mp2", "hp1", false, 2, 1, 0},
		{"upgrade", "hp4", "hp1", true, 2, 4, 0},
		{"rejuvenation", "rvl", "rvs", true, 2, 4, 0},
		{"matching-scroll", "tsc", "tsc", true, 2, 4, 0},
		{"other-scroll", "isc", "tsc", true, 0, 9, 3},
		{"loose-scroll", "isc", "", false, 0, 9, 3},
		{"antidote", "yps", "", false, 0, 0, 0},
		{"full-belt", "hp2", "hp1", false, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := startProgressMode(t, d2rCharacter{Name: "Gather", StarterReceived: true, Level: 60, Strength: 85}, 0x01403123, 0, 0)
			gear := []d2rSavedItem{{Code: tc.code, Quantity: 1, Quality: 2, ItemLevel: 1}}
			if tc.waist {
				gear = append(gear, d2rSavedItem{Code: "hbl", Container: 1, BodyLoc: 8, Quality: 2})
			}
			if tc.base != "" {
				n := 1
				if tc.name == "full-belt" {
					n = 4
				}
				for i := 0; i < n; i++ {
					gear = append(gear, d2rSavedItem{Code: tc.base, Container: 2, X: uint8(i), Quality: 2, Quantity: 1})
				}
			}
			if !engineLoadState(555, 1, gear, nil) {
				t.Fatal("load")
			}
			var id uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 {
					id = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if id == 0 {
				t.Fatal("missing source")
			}
			engineClientCmd(555, 1, selectItemDrop(id))
			collectGamePackets(t)
			for range 2 {
				engineClientCmd(555, 1, goldRequest(0x16, 4, id, 0))
			}
			sounds, puts := 0, 0
			removed := false
			for _, b := range collectGamePackets(t) {
				switch b[0] {
				case 0x2c:
					if b[1] == 0 && binary.LittleEndian.Uint32(b[2:]) == j.PlayerGUID && binary.LittleEndian.Uint16(b[6:]) == 1 {
						sounds++
					}
				case 0x0a:
					if b[1] == 4 && binary.LittleEndian.Uint32(b[2:]) == id {
						removed = true
					}
				case 0x9d:
					if b[1] == 14 && binary.LittleEndian.Uint32(b[4:]) == id {
						out := translateS2C114dToUPD(b, j.PlayerGUID, false)
						if !removed || len(out) < 18 || out[0] != 0x9c || out[1] != 13 || readBitsLE(out[8:], 42, 3) != 2 {
							t.Fatal("ground removal and belt order")
						}
						puts++
					}
				}
			}
			if sounds != 1 || puts > 1 || (puts == 1) != (tc.container == 2) {
				t.Errorf("sounds=%d belt puts=%d", sounds, puts)
			}
			got, _, ok := engineQueryState(555, 1)
			if !ok || len(got) != len(gear) {
				t.Fatal("item count", len(got))
			}
			for _, it := range got {
				if it.Code == tc.code && it.Container == tc.container && it.X == tc.x && it.Y == tc.y {
					return
				}
			}
			t.Errorf("wrong destination for %s", tc.code)
		})
	}
}

// A full backpack must allow a belt pickup but leave ordinary loot on
// the ground. Only a successful picker hears the event, even on retry.
func TestBeltGroundPickupFullBag(t *testing.T) {
	host := startProgressMode(t, d2rCharacter{Name: "Giver", StarterReceived: true}, 0x01403123, 0, 0)
	peer, ok := engineAddClient(555, 2, d2rCharacter{Name: "Picker", StarterReceived: true})
	if !ok {
		t.Fatal("join picker")
	}
	engineClientPos(555, 2, host.X, host.Y)
	var bag []d2rSavedItem
	for i := range 40 {
		bag = append(bag, d2rSavedItem{Code: "isc", Quality: 2, Quantity: 1, X: uint8(i % 10), Y: uint8(i / 10)})
	}
	if !engineLoadState(555, 2, bag, nil) {
		t.Fatal("load full backpack")
	}
	collectGamePackets(t)
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "gcg", Quality: 2, Quantity: 1}, {Code: "hp1", Quality: 2, X: 1, Quantity: 1}}, nil) {
		t.Fatal("load drops")
	}
	var ids []uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
		}
	}
	if len(ids) != 2 {
		t.Fatal("source count", len(ids))
	}
	for i, id := range ids {
		engineClientCmd(555, 1, selectItemDrop(id))
		collectGamePackets(t)
		for range 2 {
			engineClientCmd(555, 2, goldRequest(0x16, 4, id, 0))
		}
		packets, _, _ := engineTickAll(555)
		sounds := 0
		for _, pkt := range packets {
			for b := pkt.Raw114d; len(b) > 0; {
				n := s2cPacketLen114d(b)
				if n <= 0 || n > len(b) {
					t.Fatal("invalid packet")
				}
				if b[0] == 0x2c && b[1] == 0 {
					if pkt.ConnID != 2 || binary.LittleEndian.Uint32(b[2:]) != peer.PlayerGUID || binary.LittleEndian.Uint16(b[6:]) != 1 {
						t.Fatal("wrong pickup recipient")
					}
					sounds++
				}
				b = b[n:]
			}
		}
		got, _, ok := engineQueryState(555, 2)
		if !ok || len(got) != 40+i || sounds != i {
			t.Fatalf("drop %d items %d sounds %d", i, len(got), sounds)
		}
	}
	engineClientCmd(555, 1, goldRequest(0x16, 4, ids[0], 0))
	got, _, ok := engineQueryState(555, 1)
	if !ok || len(got) != 1 || got[0].Code != "gcg" {
		t.Fatal("rejected gem lost")
	}
}

func TestWalkPickupRetarget(t *testing.T) {
	j := startProgressMode(t, d2rCharacter{Name: "Gather", StarterReceived: true}, 0x01403123, 0, 0)
	if !engineLoadState(555, 1, []d2rSavedItem{
		{Code: "cap", Quality: 2, ItemLevel: 1},
		{Code: "gcg", Quality: 2, ItemLevel: 1, X: 3},
	}, nil) {
		t.Fatal("load")
	}
	var ids []uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
		}
	}
	if len(ids) != 2 {
		t.Fatal("source items", ids)
	}
	engineClientCmd(555, 1, selectItemDrop(ids[0]))
	engineTickAll(555)
	engineClientPos(555, 1, j.X-13, j.Y)
	engineClientCmd(555, 1, selectItemDrop(ids[1]))
	engineTickAll(555)
	// Same west approach as TestWalkPickupCheckpoint. Change targets
	// before the first movement timer has a chance to fire.
	for _, id := range ids {
		engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x43, 4, id)))
	}
	for range 6 {
		_, _, events := engineTickAll(555)
		for _, ev := range events {
			if ev.Kind == engEventPickup {
				t.Fatal("superseded walk completed")
			}
		}
	}
	if items, _, ok := engineQueryState(555, 1); !ok || len(items) != 1 || items[0].Code != "gcg" {
		t.Fatalf("expected only the nearby gem, got %+v", items)
	}
}

func TestControllerCursorDrop(t *testing.T) {
	for name, page := range map[string]uint8{"backpack": 0, "cube": 3, "personal": 4} {
		t.Run(name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Cursor", Level: 30, StarterReceived: true})
			var x, y uint16
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
					x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
				}
			}
			items := []d2rSavedItem{{Code: "key", Quality: 2, ItemLevel: 1, Quantity: 3, Container: page, X: 2, Y: 1}}
			if page == 3 {
				items = append(items, d2rSavedItem{Code: "box", Quality: 2, ItemLevel: 1})
			}
			if x == 0 || !engineLoadState(555, 1, items, nil) {
				t.Fatal("load at stash")
			}
			var id uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 && readBitsLE(b[13:], 49, 4) == 2 {
					id = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if id == 0 {
				t.Fatal("missing keys")
			}
			engineClientPos(555, 1, x+1, y)
			send := func(op byte, words ...uint32) {
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(op, words...)))
			}
			send(0x5c, id, 0xffffffff, 255, 0)
			checkDropSequence(t, id, "")
			send(0x19, id, 2, 1, uint32(page))
			held := false
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 5 && binary.LittleEndian.Uint32(b[4:]) == id {
					held = true
				}
			}
			if !held {
				t.Fatal("cursor pickup failed")
			}
			send(0x5c, id, 0xffffffff, 255, 1)
			send(0x5c, id, 0xffffffff, uint32(page), 0)
			send(0x5c, id, 99999, 255, 0)
			checkDropSequence(t, id, "")
			send(0x5c, id, 0xffffffff, 255, 0)
			send(0x5c, id, 0xffffffff, 255, 0)
			checkDropSequence(t, id, "place remove ground ")
			if saved, _, ok := engineQueryState(555, 1); !ok || len(saved) != len(items)-1 {
				t.Fatalf("unexpected state after drop %+v", saved)
			}
			send(0x16, id, uint32(x+1), uint32(y), 1)
			saved, _, ok := engineQueryState(555, 1)
			if !ok || len(saved) != len(items) {
				t.Fatal("pickup failed")
			}
			for _, it := range saved {
				if it.Code == "key" && it.Container == 0 && it.Quantity == 3 {
					return
				}
			}
			t.Fatal("missing key stack after pickup")
		})
	}
}

func TestLockedChest(t *testing.T) {
	for _, tc := range []struct {
		name            string
		class           uint8
		keys, remaining int32
	}{{"stack", 3, 2, 1}, {"last", 0, 1, 0}, {"assassin", 6, 0, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Opener", Class: uint64(tc.class), Level: 60, StarterReceived: true, HP: 5000, MaxHP: 5000}
			startProgressGame(t, hero)
			hero.Name = "Viewer"
			hero.Class = 3
			if _, ok := engineAddClient(555, 2, hero); !ok {
				t.Fatal("join")
			}
			if tc.keys > 0 && !engineLoadState(555, 1, []d2rSavedItem{{Code: "key", Quantity: tc.keys, Quality: 2, ItemLevel: 1}}, nil) {
				t.Fatal("load keys")
			}
			engineTickAll(555)
			const x, y = 5409, 5663
			for conn := uint32(1); conn <= 2; conn++ {
				engineClientWarp(555, conn, 2)
				standNear(t, 555, conn, 2, x, y, 4)
			}
			find := func(mode, flags byte) uint32 {
				packets, _, _ := engineTickAll(555)
				var chest uint32
				for _, p := range packets {
					if p.ConnID != 1 {
						continue
					}
					for _, b := range splitGamePackets(t, []engineS2C{p}) {
						if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 139 && binary.LittleEndian.Uint16(b[8:]) == x && binary.LittleEndian.Uint16(b[10:]) == y {
							if b[12] != mode || b[13] != flags {
								t.Fatalf("mode and flags %x", b)
							}
							chest = binary.LittleEndian.Uint32(b[2:])
						}
					}
				}
				if chest == 0 {
					t.Fatal("missing Blood Moor chest")
				}
				return chest
			}
			id := find(0, 128)
			open := translateC2SUPDTo114d(goldRequest(0x41, id, 0, 0))
			engineClientCmd(555, 2, open)
			engineClientCmd(555, 1, open)
			engineClientCmd(555, 1, open)
			engineClientCmd(555, 2, open)
			packets, _, events := engineTickAll(555)
			var opens [3]int
			for _, p := range packets {
				for _, b := range splitGamePackets(t, []engineS2C{p}) {
					if b[0] == 0x0e && binary.LittleEndian.Uint32(b[2:]) == id && binary.LittleEndian.Uint32(b[8:]) == 2 {
						opens[p.ConnID]++
					}
				}
			}
			if opens != [3]int{0, 1, 1} {
				t.Fatalf("opens %v", opens)
			}
			saves := 0
			for _, ev := range events {
				if ev.Kind == engEventPickup {
					if ev.ConnID != 1 {
						t.Fatal("saved wrong player")
					}
					saves++
				}
			}
			if (tc.keys == 0 && saves != 0) || (tc.keys > 0 && saves != 1) {
				t.Fatalf("checkpoints %d", saves)
			}
			_, items, _, ok := d2Engine.checkpoint(555, 1, false)
			wantItems := 0
			if tc.remaining > 0 {
				wantItems = 1
			}
			if !ok || len(items) != wantItems {
				t.Fatalf("saved %d items, want %d", len(items), wantItems)
			}
			if wantItems == 1 && (items[0].Code != "key" || items[0].Quantity != tc.remaining) {
				t.Fatalf("remaining keys %+v", items)
			}
			engineClientWarp(555, 1, 1)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			standNear(t, 555, 1, 2, x, y, 4)
			if find(2, 0) != id {
				t.Fatal("chest replaced")
			}
		})
	}
}

func TestBarrelEncounter(t *testing.T) {
	for _, tc := range []struct {
		name        string
		class, x, y uint16
		frames      int
	}{{"explosive", 11, 10145, 5086, 10}, {"ordinary", 7, 10150, 5131, 11}} {
		t.Run(tc.name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Opener", Class: 3, Dexterity: 1, Level: 60, StarterReceived: true, HP: 5000, MaxHP: 5000}
			startProgressGame(t, hero)
			hero.Name = "Viewer"
			if _, ok := engineAddClient(555, 2, hero); !ok {
				t.Fatal("join")
			}
			engineTickAll(555)
			for conn := uint32(1); conn <= 2; conn++ {
				engineClientWarp(555, conn, 18)
				ax, ay := standNear(t, 555, conn, 18, tc.x, tc.y, 3)
				if ax == int(tc.x) && ay == int(tc.y) {
					t.Fatal("intact barrel should occupy its tile")
				}
			}
			packets, _, _ := engineTickAll(555)
			var id uint32
			for _, p := range packets {
				for _, b := range splitGamePackets(t, []engineS2C{p}) {
					if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == tc.class && binary.LittleEndian.Uint16(b[8:]) == tc.x && binary.LittleEndian.Uint16(b[10:]) == tc.y {
						id = binary.LittleEndian.Uint32(b[2:])
					}
				}
			}
			if id == 0 {
				t.Fatal("missing barrel")
			}
			hp := func(conn uint32) uint32 {
				s, ok := engineSnapshot(555, conn, engOpQuerySnap)
				if !ok {
					t.Fatal("snapshot")
				}
				return s.HP
			}
			before := [2]uint32{hp(1), hp(2)}
			cmd := translateC2SUPDTo114d(goldRequest(0x41, id, 0, 0))
			if tc.class == 11 {
				cmd = translateC2SUPDTo114d(goldRequest(6, 2, id))
			}
			engineClientCmd(555, 1, cmd)
			after := [2]uint32{hp(1), hp(2)}
			for i := range after {
				if (after[i] < before[i]) != (tc.class == 11) {
					t.Errorf("player %d life %d -> %d", i+1, before[i], after[i])
				}
			}
			engineClientCmd(555, 2, translateC2SUPDTo114d(goldRequest(0x41, id, 0, 0)))
			if hp(1) != after[0] || hp(2) != after[1] {
				t.Fatal("second explosion")
			}
			for frame := 1; frame <= tc.frames+1; frame++ {
				packets, _, _ = engineTickAll(555)
				var count [3]int
				for _, p := range packets {
					for _, b := range splitGamePackets(t, []engineS2C{p}) {
						if b[0] != 0x0e || binary.LittleEndian.Uint32(b[2:]) != id {
							continue
						}
						mode := binary.LittleEndian.Uint32(b[8:])
						if !(frame == 1 && mode == 1 || frame == tc.frames && mode == 2) {
							t.Fatalf("frame %d mode %d", frame, mode)
						}
						count[p.ConnID]++
					}
				}
				if (frame == 1 || frame == tc.frames) && count != [3]int{0, 1, 1} {
					t.Fatalf("frame %d updates %v", frame, count)
				}
			}
			standNear(t, 555, 1, 18, tc.x, tc.y, 0)
		})
	}
}

func TestControllerCursorTravel(t *testing.T) {
	for name, page := range map[string]uint8{"backpack": 0, "cube": 3, "personal": 4, "shared": 8} {
		t.Run(name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Travel", Field4: 2, Level: 30, HP: 500, MaxHP: 500, StarterReceived: true}
			player := startProgressMode(t, hero, 0x01403123, 0, 0).PlayerGUID
			items := []d2rSavedItem{
				{Code: "key", Quality: 2, ItemLevel: 1, Quantity: 3, Container: page, X: 2, Y: 1},
				{Code: "r01", Quality: 2, ItemLevel: 1, X: 4, Y: 1},
			}
			owner := player
			if page == 8 {
				seedJoinRoster(t)
				defer resetCharacters()
				t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
				registered, _ := addCharacter("owner", hero)
				s := acquireStash("owner", registered)
				if s == nil {
					t.Fatal("stash lease")
				}
				defer s.release()
				if !engineLoadTabs(555, 1, items, nil, s) {
					t.Fatal("load shared")
				}
				owner = s.ids[2]
			} else {
				if page == 3 {
					items = append(items, d2rSavedItem{Code: "box", Quality: 2, ItemLevel: 1})
				}
				if !engineLoadState(555, 1, items, nil) {
					t.Fatal("load items")
				}
			}
			var held, other uint32
			var x, y uint16
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
					x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
				}
				if b[0] != 0x9d || b[1] != 4 {
					continue
				}
				switch readBitsLE(b[13:], 49, 4) {
				case 2:
					held = binary.LittleEndian.Uint32(b[4:])
				case 4:
					other = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if x == 0 || held == 0 || other == 0 {
				t.Fatal("missing items or stash")
			}
			engineClientPos(555, 1, x+1, y)
			send := func(op byte, words ...uint32) {
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(op, words...)))
			}
			if page == 8 {
				send(0x46, held, owner, 2|1<<16)
			} else {
				send(0x19, held, 2, 1, uint32(page))
			}
			selected := false
			for _, b := range collectGamePackets(t) {
				if ((b[0] == 0x9d && b[1] == 5) || (b[0] == 0x9c && b[1] == 1)) && binary.LittleEndian.Uint32(b[4:]) == held {
					selected = true
				}
			}
			if !selected {
				t.Fatal("cursor pickup")
			}
			engineClientWarp(555, 1, 73) // quest locked
			send(0x5c, other, 0xffffffff, 0, 4|1<<16)
			checkDropSequence(t, other, "")
			engineClientWarp(555, 1, 2)
			restored := 0
			for tick := 0; tick < 2; tick++ {
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x9d && b[1] == 4 && binary.LittleEndian.Uint32(b[4:]) == held && binary.LittleEndian.Uint32(b[9:]) == owner && readBitsLE(b[13:], 49, 4) == 2 && readBitsLE(b[13:], 53, 4) == 1 {
						restored++
					}
				}
			}
			if restored != 1 {
				t.Fatalf("original cell restored %d times", restored)
			}
			if page == 0 {
				// Interrupt another pickup on the return trip before either release arrives.
				send(0x19, other, 4, 1, 0)
				picked := false
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x9d && b[1] == 5 && binary.LittleEndian.Uint32(b[4:]) == other {
						picked = true
					}
				}
				if !picked {
					t.Fatal("second pickup missing")
				}
				engineClientWarp(555, 1, 1)
				returned := map[uint32]int{}
				for tick := 0; tick < 2; tick++ {
					for _, b := range collectGamePackets(t) {
						if b[0] == 0x9d && b[1] == 4 {
							returned[binary.LittleEndian.Uint32(b[4:])]++
						}
					}
				}
				if returned[held] != 1 || returned[other] != 1 {
					t.Fatalf("return placements %v", returned)
				}
				engineClientCmd(555, 1, selectItemDrop(other))
				checkDropSequence(t, other, "")
			}
			send(0x5c, held, owner, 255, 0) // delayed release of the former selection
			engineClientCmd(555, 1, selectItemDrop(held))
			checkDropSequence(t, held, "")
			send(0x5c, other, 0xffffffff, 0, 4|1<<16)
			checkDropPackets(t, other)
			saved, _, ok := engineQueryState(555, 1)
			if !ok || len(saved) != len(items)-1 {
				t.Fatalf("checkpoint %v", saved)
			}
			for _, it := range saved {
				if it.Code == "key" && it.Container == page && it.X == 2 && it.Y == 1 && it.Quantity == 3 {
					if page == 0 {
						send(0x19, held, 2, 1, 0)
						collectGamePackets(t)
						engineClientCmd(555, 1, selectItemDrop(held))
						checkDropSequence(t, held, "place remove ground ")
					}
					return
				}
			}
			t.Fatal("missing original stack")
		})
	}
}

// A walk that reaches a second item while the first drop is still private
// must leave the pickup on the ground until the drop has been saved.
func TestMultiplayerDropInFlight(t *testing.T) {
	hero := d2rCharacter{Name: "Gather", StarterReceived: true, Gold: 125}
	j := startProgressMode(t, hero, 0x01403123, 0, 0)
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "cap", Quality: 2, ItemLevel: 1}}, nil) {
		t.Fatal("load")
	}
	var id uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			id = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if id == 0 {
		t.Fatal("missing cap")
	}
	engineClientCmd(555, 1, selectItemDrop(id))
	engineTickAll(555)
	engineClientPos(555, 1, j.X-13, j.Y)
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x43, 4, id)))
	if changed, ok := d2Engine.dropCommand(engOpStageDrop, 555, 1, goldRequest(0x47, 125, 75)); !changed || !ok {
		t.Fatal("stage")
	}
	check := func(want int) {
		t.Helper()
		n := 0
		for range 6 {
			_, _, events := engineTickAll(555)
			for _, ev := range events {
				if ev.Kind == engEventPickup {
					n++
				}
			}
		}
		items, _, ok := engineQueryState(555, 1)
		if !ok || len(items) != want || n != want {
			t.Fatalf("items=%d pickup events=%d want %d", len(items), n, want)
		}
	}
	check(0)
	if _, ok := d2Engine.dropCommand(engOpPublishDrop, 555, 1, nil); !ok {
		t.Fatal("publish")
	}
	check(1)
}

func TestPositionedPickup(t *testing.T) {
	j := startProgressMode(t, d2rCharacter{Name: "Gather", StarterReceived: true}, 0x01403123, 0, 0)
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "cap", Quality: 2, ItemLevel: 1}}, nil) {
		t.Fatal("load")
	}
	var id uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			id = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if id == 0 {
		t.Fatal("missing cap")
	}
	drop := func() {
		t.Helper()
		engineClientCmd(555, 1, selectItemDrop(id))
		checkDropSequence(t, id, "remove ground ")
	}
	check := func(n int) {
		t.Helper()
		items, _, ok := engineQueryState(555, 1)
		if !ok || len(items) != n || n == 1 && items[0].Code != "cap" {
			t.Fatalf("inventory after pickup %v want %d cap", items, n)
		}
	}
	pick := func(x, y uint16, flag uint32) {
		engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x16, id, uint32(x), uint32(y), flag)))
	}
	drop()
	pick(j.X, j.Y, 1)
	check(1)
	engineTickAll(555)
	engineClientPos(555, 1, j.X-1, j.Y)
	drop()
	// The same ID now refers to a different pile. Ignore both stale axes.
	pick(j.X, j.Y, 1)
	pick(j.X-1, j.Y+1, 0)
	check(0)
	engineClientPos(555, 1, j.X-6, j.Y)
	pick(j.X-1, j.Y, 1)
	check(0)
	events := 0
	for range 40 {
		_, _, evs := engineTickAll(555)
		for _, ev := range evs {
			if ev.Kind == engEventPickup {
				events++
			}
		}
	}
	if events != 1 {
		t.Fatalf("pickup completions %d", events)
	}
	check(1)
	engineClientPos(555, 1, j.X, j.Y)
	drop()
	engineClientPos(555, 1, j.X-4, j.Y)
	pick(j.X, j.Y, 0)
	check(1)

	cursor := false
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9c && b[1] == 1 && binary.LittleEndian.Uint32(b[4:]) == id && readBitsLE(b[8:], 42, 3) == 4 {
			cursor = true
		}
	}
	if !cursor {
		t.Fatal("missing cursor pickup")
	}
	engineClientCmd(555, 1, selectItemDrop(id))
	checkDropSequence(t, id, "place remove ground ")
	check(0)
}

func TestGroundCursorReservation(t *testing.T) {
	j := startProgressMode(t, d2rCharacter{Name: "Gather", StarterReceived: true}, 0x01403123, 0, 0)
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "hp1", Quantity: 1, Quality: 2, ItemLevel: 1}, {Code: "hp2", Quantity: 1, Quality: 2, ItemLevel: 1, X: 1}}, nil) {
		t.Fatal("load")
	}
	var ids []uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
		}
	}
	if len(ids) != 2 {
		t.Fatal("missing potions")
	}
	for _, id := range ids {
		engineClientCmd(555, 1, selectItemDrop(id))
		checkDropSequence(t, id, "remove ground ")
	}
	pick := func(id, flag uint32) {
		engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x16, id, uint32(j.X), uint32(j.Y), flag)))
	}
	engineClientPos(555, 1, j.X-8, j.Y)
	pick(ids[0], 0)
	cursor := false
	for range 40 {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9c && b[1] == 1 && binary.LittleEndian.Uint32(b[4:]) == ids[0] && readBitsLE(b[8:], 42, 3) == 4 {
				cursor = true
			}
		}
	}
	if !cursor {
		t.Fatal("walk lost cursor selection")
	}
	pick(ids[1], 0)
	if items, _, ok := engineQueryState(555, 1); !ok || len(items) != 1 || items[0].Container != 0 {
		t.Fatal("cursor reservation was replaced or sent to belt")
	}
	engineClientCmd(555, 1, selectItemDrop(ids[0]))
	checkDropSequence(t, ids[0], "place remove ground ")
	pick(ids[1], 1)
	if items, _, ok := engineQueryState(555, 1); !ok || len(items) != 1 || items[0].Container != 2 {
		t.Fatal("automatic pickup missed belt")
	}
}

func TestFullBagHeldLoot(t *testing.T) {
	host := startProgressMode(t, d2rCharacter{Name: "Giver", StarterReceived: true}, 0x01403123, 0, 0)
	hero := d2rCharacter{Name: "Picker", StarterReceived: true}
	if _, ok := engineAddClient(555, 2, hero); !ok {
		t.Fatal("join")
	}
	engineClientPos(555, 2, host.X, host.Y)
	var bag []d2rSavedItem
	for i := range 40 {
		bag = append(bag, d2rSavedItem{Code: "isc", Quality: 2, Quantity: 1, X: uint8(i % 10), Y: uint8(i / 10)})
	}
	if !engineLoadState(555, 2, bag, nil) {
		t.Fatal("load bag")
	}
	collectGamePackets(t)
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "cap", Quality: 2, Quantity: 1, ItemSeed: 563}}, nil) {
		t.Fatal("load cap")
	}
	var id uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			id = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if id == 0 {
		t.Fatal("missing cap")
	}
	engineClientCmd(555, 1, selectItemDrop(id))
	collectGamePackets(t)
	pick := translateC2SUPDTo114d(goldRequest(0x16, id, uint32(host.X), uint32(host.Y), 0))
	engineClientCmd(555, 2, pick)
	engineClientCmd(555, 2, pick)
	engineClientCmd(555, 2, goldRequest(0x18, id, 0, 0, 0))
	saved, _, ok := engineQueryState(555, 2)
	if !ok || len(saved) != 41 || saved[40].Container != handContainer || saved[40].Code != "cap" || saved[40].ItemSeed != 563 {
		t.Fatalf("full backpack lost held cap, got %d items", len(saved))
	}
	player := &gsPlayer{world: &gsWorld{}, stash: &stashLease{}}
	checkpoint := player.inventoryCheckpoint(&charSnapshot{SharedGold: &tabGold{}}, append(saved, d2rSavedItem{Container: 6, Code: "key"}), nil, 0, nil)
	if checkpoint == nil || len(checkpoint.Items) != 41 || checkpoint.Items[40].Container != handContainer || len(checkpoint.writes) != 1 || len(checkpoint.writes[0].data.Items) != 1 || checkpoint.writes[0].data.Items[0].Code != "key" {
		t.Fatal("held item crossed shared stash boundary")
	}
	if _, ok := engineRemoveClient(555, 2); !ok {
		t.Fatal("remove")
	}
	if _, ok := engineAddClient(555, 2, hero); !ok {
		t.Fatal("rejoin")
	}
	if engineLoadState(555, 2, append(saved, saved[40]), nil) {
		t.Fatal("loaded multiple held items")
	}
	hero.Items = saved
	items, ok := (*stashLease)(nil).restore(hero)
	if !ok || !engineLoadState(555, 2, items, nil) {
		t.Fatal("reload")
	}
	packets, _, _ := engineTickAll(555)
	var restored uint32
	for _, pkt := range packets {
		if pkt.ConnID != 2 {
			continue
		}
		for b := pkt.Raw114d; len(b) > 0; {
			n := s2cPacketLen114d(b)
			if n <= 0 || n > len(b) {
				t.Fatal("malformed replay")
			}
			if b[0] == 0x9c && b[1] == 1 && readBitsLE(b[8:n], 42, 3) == 4 {
				restored = binary.LittleEndian.Uint32(b[4:])
			}
			b = b[n:]
		}
	}
	if restored == 0 {
		t.Fatal("cursor missing on reload")
	}
	engineClientCmd(555, 2, selectItemDrop(restored))
	left, _, ok := engineQueryState(555, 2)
	if !ok || len(left) != 40 {
		t.Fatal("held drop failed")
	}
	for _, it := range left {
		if it.Code != "isc" || it.Container != 0 {
			t.Fatal("changed backpack")
		}
	}
}

func TestHeldLootTravel(t *testing.T) {
	startProgressMode(t, d2rCharacter{Name: "Gather", StarterReceived: true}, 0x01403123, 0, 0)
	item := d2rSavedItem{Code: "hp1", Container: handContainer, Quantity: 1, Quality: 2}
	bad := item
	bad.X = 1
	if engineLoadState(555, 1, []d2rSavedItem{bad}, nil) {
		t.Fatal("cursor with grid coordinates")
	}
	if !engineLoadState(555, 1, []d2rSavedItem{item}, nil) {
		t.Fatal("load")
	}
	collectGamePackets(t)
	engineClientWarp(555, 1, 2)
	var id uint32
	for range 2 {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9c && b[1] == 1 && readBitsLE(b[8:], 42, 3) == 4 {
				if id != 0 {
					t.Fatal("duplicate cursor replay")
				}
				id = binary.LittleEndian.Uint32(b[4:])
			}
		}
	}
	if id == 0 {
		t.Fatal("held item missing after travel")
	}
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x5c, id, 0xffffffff, 0, 0)))
	if got, _, ok := engineQueryState(555, 1); !ok || len(got) != 1 || got[0].Container != handContainer {
		t.Fatal("stale grid drop consumed cursor")
	}
	engineClientCmd(555, 1, goldRequest(0x18, id, 3, 2, 0))
	if got, _, ok := engineQueryState(555, 1); !ok || len(got) != 1 || got[0].Container != 0 || got[0].X != 3 || got[0].Y != 2 {
		t.Fatal("manual placement after travel")
	}
}

func TestHeldLootEquip(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Gather", Level: 12, Strength: 45, StarterReceived: true})
	items := []d2rSavedItem{{Container: handContainer, Code: "cap", ItemLevel: 1, Quality: 2, Quantity: 1, ItemSeed: 395}, {Container: 1, BodyLoc: 1, Code: "hlm", ItemLevel: 1, Quality: 2, Quantity: 1, ItemSeed: 473}}
	for i := range 40 {
		items = append(items, d2rSavedItem{Code: "isc", Quality: 2, Quantity: 1, X: uint8(i % 10), Y: uint8(i / 10)})
	}
	if !engineLoadState(555, 1, items, nil) {
		t.Fatal("load")
	}
	var id uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9c && b[1] == 1 && readBitsLE(b[8:], 42, 3) == 4 {
			id = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if id == 0 {
		t.Fatal("held cap missing")
	}
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x1a, id, 1)))
	got, _, ok := engineQueryState(555, 1)
	if !ok || len(got) != 42 {
		t.Fatal("gear lost")
	}
	var worn, held bool
	for _, it := range got {
		if it.Container == 1 && it.BodyLoc == 1 && it.Code == "cap" && it.ItemSeed == 395 {
			worn = true
		}
		if it.Container == handContainer && it.Code == "hlm" && it.ItemSeed == 473 {
			held = true
		}
	}
	if !worn || !held {
		t.Fatal("equipment exchange with full backpack failed")
	}
}

func TestHeroFullBagSwap(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Gather", Class: 3, Level: 75, Strength: 90, Dexterity: 90, StarterReceived: true})
	items := []d2rSavedItem{{Code: "gix", Container: 1, BodyLoc: 4, Quality: 2}, {Code: "hax", Quality: 2}}
	for i := range 40 {
		if i%10 != 0 {
			items = append(items, d2rSavedItem{Code: "isc", Quality: 2, Quantity: 1, X: uint8(i % 10), Y: uint8(i / 10)})
		}
	}
	if !engineLoadState(555, 1, items, nil) {
		t.Fatal("load")
	}
	var id uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 && readBitsLE(b[13:], 49, 4) == 0 {
			id = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if id == 0 {
		t.Fatal("missing axe")
	}
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x19, id, 0, 0, 0)))
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x1a, id, 4)))
	got, _, ok := engineQueryState(555, 1)
	var held, worn bool
	for _, it := range got {
		held = held || it.Code == "gix" && it.Container == handContainer
		worn = worn || it.Code == "hax" && it.Container == 1 && it.BodyLoc == 4
	}
	if !ok || len(got) != len(items) || !held || !worn {
		t.Fatal("displaced weapon did not reach cursor")
	}
}
