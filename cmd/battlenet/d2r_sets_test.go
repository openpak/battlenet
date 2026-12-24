package main

import (
	"encoding/binary"
	"testing"
)

func TestSetEquipment(t *testing.T) {
	// Trang-Oul's Avatar grants a skill at each tier, and switches the
	// wearer's appearance only when all five pieces are equipped.
	hero := d2rCharacter{Name: "Avatar", Class: 2, Level: 90, Mana: 180, MaxMana: 180, HP: 900, MaxHP: 900, Strength: 175, Dexterity: 100, StarterReceived: true}
	startProgressGame(t, hero)
	gear := []d2rSavedItem{}
	for i, code := range []string{"uh9", "xul", "ne9", "xmg", "utc"} {
		gear = append(gear, d2rSavedItem{Code: code, Quality: 5, SetID: uint16(87 + i), Container: 1, BodyLoc: []byte{1, 3, 5, 10, 8}[i], ItemLevel: 90, ItemSeed: 55})
	}
	if !engineLoadState(555, 1, gear, nil) {
		t.Fatal("load")
	}
	var ids [11]uint32
	state := func(want byte) {
		t.Helper()
		var seen byte
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9d && b[1] == 6 {
				ids[readBitsLE(b[13:], 45, 4)] = binary.LittleEndian.Uint32(b[4:])
			}
			if (b[0] == 0xa7 || b[0] == 0xa9) && b[1] == 0 && b[6] == 176 {
				upd := translateS2C114dToUPD(b, 1, false)
				if len(upd) != 8 || binary.LittleEndian.Uint16(upd[6:]) != 176 {
					t.Fatal("state translation")
				}
				if seen != 0 {
					t.Fatal("duplicate state change")
				}
				seen = b[0]
			}
		}
		if seen != want {
			t.Fatalf("appearance %#x want %#x", seen, want)
		}
	}
	check := func(count int) {
		t.Helper()
		for i, skill := range []uint32{47, 51, 56, 61} {
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x3c, skill, 0xffffffff)))
			got := false
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x23 && binary.LittleEndian.Uint16(b[7:]) == uint16(skill) {
					got = true
				}
			}
			if got != (count >= i+2) {
				t.Fatalf("skill %d with %d pieces selected %v", skill, count, got)
			}
		}
		snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
		if !ok || len(items) != 5 || snap.Strength != hero.Strength || snap.MaxHP != hero.MaxHP || snap.MaxMana != hero.MaxMana {
			t.Fatalf("bonus leaked into save %+v", snap)
		}
	}
	state(0xa7)
	check(5)
	for i, slot := range []uint32{1, 3, 5, 10} {
		if ids[slot] == 0 {
			t.Fatal("missing slot", slot)
		}
		engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x58, ids[slot], 0, 0, slot, uint32(2*i))))
		if i == 0 {
			state(0xa9)
		} else {
			state(0)
		}
		check(4 - i)
	}
	_, saved, _, ok := d2Engine.checkpoint(555, 1, true)
	if !ok {
		t.Fatal("leave")
	}
	if _, ok := engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, saved, nil) {
		t.Fatal("rejoin")
	}
	state(0)
	check(1)
}
