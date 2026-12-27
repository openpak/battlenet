package main

import (
	"encoding/binary"
	"testing"
	"time"
)

func TestMultiplayerDropSave(t *testing.T) {
	for _, kind := range []string{"item", "gold", "belt"} {
		for _, mode := range []string{"saved", "rejected", "pickup-outage", "redrop-outage"} {
			name := kind + "/" + mode
			fail := mode == "rejected"
			outage := mode == "pickup-outage" || mode == "redrop-outage"
			t.Run(name, func(t *testing.T) {
				seedJoinRoster(t)
				defer resetCharacters()
				t.Setenv("BATTLENET_D2_SHARED_STASH", "0")
				if kind == "item" {
					t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
				}
				it := d2rSavedItem{Code: "hp1", Quality: 2, Quantity: 1}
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
				if outage {
					t.Setenv("BATTLENET_CHARACTER_STORE", path+"/invalid")
				}
				for range 2 {
					engineClientCmd(555, 2, goldRequest(0x16, 4, id, 0))
				}
				peer.checkpointInventory()
				if outage {
					key := characterKey{"ally", ally.ID}
					playingCharacters.Store(key, struct{}{})
					defer playingCharacters.Delete(key)
					if mode == "redrop-outage" {
						again := selectItemDrop(id)
						if kind == "gold" {
							again = goldRequest(0x47, 75, 25)
						}
						if peer.transferInventory(again) {
							t.Fatal("redrop during outage")
						}
					}
					peer.leave()
					if _, busy := playingCharacters.Load(key); !busy {
						t.Fatal("picker released with an unsaved pickup")
					}
					retryInventories(time.Now())
					if _, busy := playingCharacters.Load(key); !busy {
						t.Fatal("failed retry released picker")
					}
					t.Setenv("BATTLENET_CHARACTER_STORE", path)
					retryInventories(time.Now().Add(time.Minute))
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
