package main

import (
	"encoding/binary"
	"slices"
	"testing"
)

func TestSwitchWeaponSet(t *testing.T) {
	for _, mode := range []string{"full", "single", "weak", "empty"} {
		t.Run(mode, func(t *testing.T) {
			hero := d2rCharacter{Name: "Switch", Class: 1, Level: 75, Strength: 90, Dexterity: 90, StarterReceived: true, Skills: map[uint16]uint8{36: 1, 39: 1}}
			if mode == "weak" {
				hero.Strength = 50
			}
			join := startProgressMode(t, hero, 0x01403123, 0, 0)
			items := []d2rSavedItem{
				{Code: "hax", Container: 1, BodyLoc: 4, Quality: 2, Sockets: 1, Fillers: [6]socketFiller{{Code: "r19", Quality: 2}}},
				{Code: "buc", Container: 1, BodyLoc: 5, Quality: 2},
				{Code: "ssd", Container: 1, BodyLoc: 11, Quality: 2},
				{Code: "sml", Container: 1, BodyLoc: 12, Quality: 2},
			}
			switch mode {
			case "weak":
				items = items[:3]
				items[2].Code = "gix"
			case "single":
				items = items[:1]
			case "empty":
				items = nil
			}
			if !engineLoadState(555, 1, items, nil) {
				t.Fatal("load")
			}
			slots := []byte{5, 4, 12, 11}
			var ids [13]uint32
			for i := range ids {
				ids[i] = 0xffffffff
			}
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 6 {
					ids[readBitsLE(b[13:], 45, 4)] = binary.LittleEndian.Uint32(b[4:])
				}
			}
			for _, it := range items {
				if ids[it.BodyLoc] == 0xffffffff {
					t.Fatal("missing slot", it.BodyLoc)
				}
			}
			request := func(flag byte) []byte {
				return append(goldRequest(0x50, ids[5], ids[4], ids[12], ids[11], 0xffffffff, 0xffffffff, 0x00ff00fe), flag)
			}
			verify := func(swapped bool) {
				t.Helper()
				snap, gear, _, ok := d2Engine.checkpoint(555, 1, false)
				if !ok || snap.Strength != hero.Strength || len(gear) != len(items) {
					t.Fatal("checkpoint", snap, gear)
				}
				for _, it := range items {
					if swapped {
						if it.BodyLoc < 11 {
							it.BodyLoc += 7
						} else {
							it.BodyLoc -= 7
						}
					}
					if !slices.ContainsFunc(gear, func(x d2rSavedItem) bool {
						return x.Code == it.Code && x.BodyLoc == it.BodyLoc && x.Container == 1 && x.Fillers[0].Code == it.Fillers[0].Code
					}) {
						t.Fatalf("missing %s at %d: %+v", it.Code, it.BodyLoc, gear)
					}
				}
			}
			send := func(pkt []byte, success bool, left, right uint16) {
				t.Helper()
				cmd := translateC2SUPDTo114d(pkt)
				if len(cmd) != 30 {
					t.Fatal("translation")
				}
				engineClientCmd(555, 1, cmd)
				var acks, removals, adds int
				var selections [][]byte
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0x97:
						acks++
					case 0x23:
						selections = append(selections, b)
					case 0x9d:
						if b[1] == 8 {
							removals++
						}
						if b[1] == 6 {
							if removals != len(items) {
								t.Fatal("placement before removals")
							}
							slot := byte(readBitsLE(b[13:], 45, 4))
							if !slices.Contains(slots, slot) {
								t.Fatal("slot", slot)
							}
							adds++
						}
					}
				}
				if !success {
					if acks+adds+removals+len(selections) != 0 {
						t.Fatal("rejected switch emitted a reply")
					}
					return
				}
				if acks != 1 || adds != len(items) || len(selections) != 2 || !slices.Equal(selections[0], buildActiveSkill23(join.PlayerGUID, 128, left)) || !slices.Equal(selections[1], buildActiveSkill23(join.PlayerGUID, 0, right)) {
					t.Fatal("switch replies", acks, adds, selections)
				}
				ids[5], ids[4], ids[12], ids[11] = ids[12], ids[11], ids[5], ids[4]
			}
			first := request(0)
			for _, bad := range [][]byte{first[:29], append(slices.Clone(first), 0), request(2)} {
				if translateC2SUPDTo114d(bad) != nil {
					t.Fatal("invalid framing accepted")
				}
			}
			send(request(1), false, 0, 0)
			for _, off := range []int{1, 5, 9, 13} {
				bad := slices.Clone(first)
				bad[off] ^= 1
				send(bad, false, 0, 0)
			}
			verify(false)
			if mode == "weak" {
				send(first, false, 0, 0)
				verify(false)
				return
			}
			engineClientCmd(555, 1, goldRequest(0x3c, 0x80000024, 0xffffffff))
			engineClientCmd(555, 1, goldRequest(0x3c, 39, 0xffffffff))
			collectGamePackets(t)
			send(first, true, 0, 0)
			send(first, false, 0, 0)
			verify(true)
			send(request(1), true, 36, 39)
			verify(false)
			send(request(0), true, 0, 0)
			snap, saved, merc, ok := d2Engine.checkpoint(555, 1, true)
			if !ok {
				t.Fatal("leave")
			}
			t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
			resetCharacters()
			defer resetCharacters()
			created, _ := addCharacter("switch", hero)
			if !saveCharacterSnapshot("switch", created.ID, snap, 0, &saved, merc, 0) {
				t.Fatal("save")
			}
			resetCharacters()
			loadCharacters()
			loaded, ok := findCharacter("switch", created.ID)
			if !ok || loaded.WeaponSets == nil || *loaded.WeaponSets != (weaponSets{Alternate: true, ReserveLeft: 36, ReserveRight: 39}) {
				t.Fatal("saved weapon sets", loaded.WeaponSets)
			}
			join, ok = engineAddClient(555, 1, loaded)
			if !ok || !engineLoadState(555, 1, loaded.Items, loaded.Merc) {
				t.Fatal("reload")
			}
			verify(true)
			var restored int
			for i := range ids {
				ids[i] = 0xffffffff
			}
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x97 {
					restored++
				}
				if b[0] == 0x9d && b[1] == 6 {
					ids[readBitsLE(b[13:], 45, 4)] = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if restored != 1 {
				t.Fatal("set indicator", restored)
			}
			send(request(1), true, 36, 39)
			verify(false)
		})
	}
}

func TestOppositeHandExchange(t *testing.T) {
	for _, quick := range []bool{false, true} {
		name := "cursor"
		if quick {
			name = "quick"
		}
		t.Run(name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Shield", Class: 3, Level: 75, Strength: 90, Dexterity: 90, StarterReceived: true})
			if !engineLoadState(555, 1, []d2rSavedItem{
				{Code: "gix", Container: 1, BodyLoc: 4, Quality: 2},
				{Code: "buc", X: 1, Y: 1, Quality: 2},
				{Code: "cap", X: 6, Quality: 2},
			}, nil) {
				t.Fatal("load")
			}
			var axe, shield uint32
			for _, b := range collectGamePackets(t) {
				if b[0] != 0x9d {
					continue
				}
				if b[1] == 6 {
					axe = binary.LittleEndian.Uint32(b[4:])
				}
				if b[1] == 4 && readBitsLE(b[13:], 49, 4) == 1 {
					shield = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if axe == 0 || shield == 0 {
				t.Fatal("missing gear")
			}
			send := func(op byte, v ...uint32) {
				cmd := translateC2SUPDTo114d(goldRequest(op, v...))
				if len(cmd) == 0 {
					t.Fatal("translation")
				}
				engineClientCmd(555, 1, cmd)
			}
			query := func() []d2rSavedItem {
				gear, _, ok := engineQueryState(555, 1)
				if !ok || len(gear) != 3 {
					t.Fatal("missing gear")
				}
				return gear
			}
			before := query()
			send(0x19, shield, 1, 2, 0)
			send(0x19, shield, 1, 1, 4)
			send(0x19, shield, 257, 1, 0)
			send(0x1b, shield, 5, axe)
			send(0x57, shield, axe, 0, 0, 65537, 5, 6)
			send(0x57, shield, axe+1, 0, 0, 65537, 5, 3)
			if !slices.Equal(query(), before) {
				t.Fatal("invalid exchange mutated gear")
			}
			if quick {
				send(0x57, shield, axe, 0, 0, 65537, 5, 3)
			} else {
				send(0x19, shield, 1, 1, 0)
				send(0x1b, shield, 5, axe+1)
				if !slices.Equal(query(), before) {
					t.Fatal("stale hand")
				}
				send(0x1b, shield, 5, axe)
			}
			var cursor bool
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 5 && binary.LittleEndian.Uint32(b[4:]) == axe {
					cursor = true
				}
			}
			if cursor == quick {
				t.Fatal("wrong cursor state")
			}
			if !quick {
				send(0x18, axe, 3, 0, 0)
			}
			for _, item := range query() {
				if item.Code == "buc" && (item.Container != 1 || item.BodyLoc != 5) {
					t.Fatal("shield not equipped")
				}
				if item.Code == "gix" && (item.Container != 0 || item.X != 3 || item.Y != 0) {
					t.Fatal("axe not returned")
				}
			}
		})
	}
}
