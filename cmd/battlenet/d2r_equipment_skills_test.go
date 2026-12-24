package main

import (
	"encoding/binary"
	"testing"
)

func TestEquipmentSkills(t *testing.T) {
	enigma := d2rSavedItem{Code: "ltp", Container: 1, BodyLoc: 3, Quality: 2, Sockets: 3, Runeword: 32, ItemLevel: 90, Fillers: [6]socketFiller{{Code: "r31", Quality: 2}, {Code: "r06", Quality: 2}, {Code: "r30", Quality: 2}}}
	warpspear := d2rSavedItem{Code: "8bs", Container: 1, BodyLoc: 4, Quality: 7, UniqueID: 188, ItemLevel: 80}
	jordan := d2rSavedItem{Code: "rin", Container: 1, BodyLoc: 6, Quality: 7, UniqueID: 123, ItemLevel: 80}
	tab := d2rSavedItem{Code: "sst", Container: 1, BodyLoc: 4, Quality: 4, PrefixID: 450, ItemLevel: 80}
	for _, tc := range []struct {
		name    string
		class   uint64
		trained bool
		items   []d2rSavedItem
		rank    uint32
	}{
		{"runeword", 4, false, []d2rSavedItem{enigma}, 3},
		{"native", 1, false, []d2rSavedItem{warpspear, jordan}, 7},
		{"wrong class", 4, false, []d2rSavedItem{warpspear, jordan}, 0},
		{"single bonus with foreign grant", 4, false, []d2rSavedItem{warpspear, enigma}, 6},
		{"tree", 1, true, []d2rSavedItem{tab, jordan}, 4},
		{"tree alone", 1, false, []d2rSavedItem{tab, jordan}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Travel", Class: tc.class, Level: 90, Mana: 200, MaxMana: 200, HP: 900, MaxHP: 900, Strength: 150, SkillPts: 2, StarterReceived: true}
			if tc.trained {
				hero.Skills = map[uint16]uint8{43: 1, 54: 1}
			}
			startProgressGame(t, hero)
			if !engineLoadState(555, 1, tc.items, nil) {
				t.Fatal("load")
			}
			var source uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 6 && readBitsLE(b[13:], 45, 4) == uint32(tc.items[0].BodyLoc) {
					source = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if source == 0 {
				t.Fatal("missing source")
			}
			engineClientWarp(555, 1, 2)
			_, rooms, _ := engineTickAll(555)
			if len(rooms) == 0 {
				t.Fatal("warp")
			}
			collectGamePackets(t)
			spell := binary.LittleEndian.AppendUint16([]byte{0x0c}, rooms[0].X+2)
			spell = binary.LittleEndian.AppendUint16(spell, rooms[0].Y)
			cast := func(rank uint32) {
				t.Helper()
				selectSkill := translateC2SUPDTo114d(goldRequest(0x3c, 54, 0xffffffff))
				engineClientCmd(555, 1, selectSkill)
				selected := false
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x23 && b[7] == 54 {
						selected = true
					}
				}
				if selected != (rank > 0) {
					t.Fatalf("selection %v for expected rank %d", selected, rank)
				}
				before, ok := engineSnapshot(555, 1, engOpQuerySnap)
				if !ok {
					t.Fatal("snapshot")
				}
				engineClientCmd(555, 1, spell)
				after, ok := engineSnapshot(555, 1, engOpQuerySnap)
				if !ok {
					t.Fatal("snapshot")
				}
				want := uint32(0)
				if rank > 0 {
					want = 25 - rank
				}
				if spent := before.Mana - after.Mana; spent != want {
					t.Fatalf("mana spent %d want %d at rank %d", spent, want, rank)
				}
			}
			cast(tc.rank)
			if tc.trained {
				if snap, ok := engineClientStat(555, 1, 0x8000|54, 2); !ok || snap.SkillPts != 1 {
					t.Fatal("equipment affected training", snap)
				}
			} else if tc.class == 1 {
				// Warpspear grants Telekinesis, but it does not meet the hard-point prerequisite.
				if snap, ok := engineClientStat(555, 1, 0x8000|54, 1); !ok || snap.SkillPts != 2 {
					t.Fatal("granted prerequisite accepted", snap)
				}
			}
			if tc.name == "single bonus with foreign grant" {
				return
			}
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x58, source, 0, 0, uint32(tc.items[0].BodyLoc), 0)))
			gear, _, ok := engineQueryState(555, 1)
			if !ok || len(gear) != len(tc.items) {
				t.Fatal("query")
			}
			removed := false
			for _, it := range gear {
				if it.Code == tc.items[0].Code && it.Container == 0 {
					removed = true
				}
			}
			if !removed {
				t.Fatal("unequip failed")
			}
			for range 25 {
				engineTickAll(555)
			}
			collectGamePackets(t)
			if tc.trained {
				cast(3)
			} else {
				cast(0)
			}
		})
	}
}

func TestEquipmentSkillSwap(t *testing.T) {
	hero := d2rCharacter{Name: "Switch", Class: 1, Level: 90, Mana: 120, MaxMana: 120, HP: 900, MaxHP: 900, Strength: 150, Dexterity: 150, StarterReceived: true}
	startProgressGame(t, hero)
	gear := []d2rSavedItem{{Code: "8bs", Container: 1, BodyLoc: 11, Quality: 7, UniqueID: 188, ItemLevel: 80}}
	load := func() uint32 {
		t.Helper()
		if !engineLoadState(555, 1, gear, nil) {
			t.Fatal("load")
		}
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9d && b[1] == 6 {
				return binary.LittleEndian.Uint32(b[4:])
			}
		}
		t.Fatal("missing gear")
		return 0
	}
	const empty = 0xffffffff
	selectTeleport := func(want bool) {
		t.Helper()
		engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x3c, 54, empty)))
		got := false
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x23 && b[7] == 54 {
				got = true
			}
		}
		if got != want {
			t.Fatalf("Teleport availability %v want %v", got, want)
		}
	}
	swap := func(active, reserve uint32, flag byte) {
		t.Helper()
		cmd := append(goldRequest(0x50, empty, active, empty, reserve, empty, empty, 0x00ff00fe), flag)
		engineClientCmd(555, 1, translateC2SUPDTo114d(cmd))
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x97 {
				return
			}
		}
		t.Fatal("missing weapon switch")
	}
	id := load()
	selectTeleport(false)
	swap(empty, id, 0)
	selectTeleport(true)
	swap(id, empty, 1)
	selectTeleport(false)
	_, saved, _, ok := d2Engine.checkpoint(555, 1, true)
	if !ok || len(saved) != 1 || saved[0].BodyLoc != 11 {
		t.Fatalf("inactive gear %+v", saved)
	}
	gear = saved
	if _, ok := engineAddClient(555, 1, hero); !ok {
		t.Fatal("rejoin")
	}
	id = load()
	selectTeleport(false)
	swap(empty, id, 0)
	selectTeleport(true)
}
