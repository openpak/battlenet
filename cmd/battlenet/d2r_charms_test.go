package main

import (
	"encoding/binary"
	"testing"
)

func TestCarriedCharms(t *testing.T) {
	for _, tc := range []struct {
		name  string
		level uint64
		page  uint32
		cost  uint32
	}{
		{"backpack", 42, 0, 23}, {"underlevel", 41, 0, 24}, {"cube", 90, 3, 24}, {"cursor", 90, 255, 24}, {"returned", 90, 1, 23}, {"travel", 90, 0, 23}, {"torch", 90, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Charm", Level: tc.level, Class: 1, Mana: 200, MaxMana: 200, HP: 900, MaxHP: 900, StarterReceived: true, Skills: map[uint16]uint8{54: 1}})
			collectGamePackets(t)
			charm := d2rSavedItem{Code: "cm3", X: 3, Quality: 4, PrefixID: 444, ItemLevel: 90}
			if tc.name == "torch" {
				charm = d2rSavedItem{Code: "cm2", X: 3, Quality: 7, UniqueID: 402, ItemLevel: 99, ItemSeed: 77}
			}
			if !engineLoadState(555, 1, []d2rSavedItem{{Code: "box", Quality: 2}, charm}, nil) {
				t.Fatal("load")
			}
			var id uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 {
					id = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if id == 0 {
				t.Fatal("missing charm")
			}
			if tc.name == "travel" {
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x19, id, 3, 0, 0)))
				selected := false
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x9d && b[1] == 5 && binary.LittleEndian.Uint32(b[4:]) == id {
						selected = true
					}
				}
				if !selected {
					t.Fatal("charm not selected")
				}
			}
			engineClientWarp(555, 1, 2)
			_, rooms, _ := engineTickAll(555)
			if len(rooms) == 0 {
				t.Fatal("warp")
			}
			collectGamePackets(t)
			move := func(from, x, to, y uint32) {
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x54, id, from, x, to, y)))
			}
			switch tc.page {
			case 3:
				move(0, 3, 3, 0)
			case 1:
				move(0, 3, 3, 0)
				move(3, 0, 0, 3)
			case 255:
				engineClientCmd(555, 1, goldRequest(0x17, id))
			}
			collectGamePackets(t)
			skill, source := uint32(54), uint32(0xffffffff)
			if tc.name == "torch" {
				skill, source = 62, id
			}
			selectSkill := translateC2SUPDTo114d(goldRequest(0x3c, skill, source))
			engineClientCmd(555, 1, selectSkill)
			selected := false
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x23 && b[7] == byte(skill) {
					selected = true
				}
			}
			if !selected {
				t.Fatal("selection")
			}
			spell := binary.LittleEndian.AppendUint16([]byte{0x0c}, rooms[0].X+2)
			spell = binary.LittleEndian.AppendUint16(spell, rooms[0].Y)
			before, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok {
				t.Fatal("snapshot")
			}
			engineClientCmd(555, 1, spell)
			after, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || before.Mana-after.Mana != tc.cost {
				t.Fatalf("mana spent %d want %d", before.Mana-after.Mana, tc.cost)
			}
			if tc.name == "torch" {
				updated := false
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x9d && b[1] == 4 && binary.LittleEndian.Uint32(b[4:]) == id {
						updated = true
					}
				}
				gear, _, ok := engineQueryState(555, 1)
				if !updated || !ok || len(gear) != 2 || gear[1].ChargeUses[0] != 1 {
					t.Fatal("missing charge update", updated, gear)
				}
				move(0, 3, 3, 0)
				collectGamePackets(t)
				engineClientCmd(555, 1, selectSkill)
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x23 && b[7] == 62 {
						t.Fatal("stored charge accepted")
					}
				}
			}
		})
	}
}
