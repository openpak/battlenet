package main

import (
	"encoding/binary"
	"testing"
)

func TestItemCharges(t *testing.T) {
	// Level 1 Teleport has 33 charges on this staff. One missing costs
	// ((90000 / 1024) * 640 + 16000) / 33 = 2172 gold.
	staff := d2rSavedItem{Code: "sst", Quality: 4, ItemLevel: 24, SuffixID: 533, Container: 1, BodyLoc: 4, Recharged: true, ItemSeed: 17, Personalized: "Wanderer"}
	staff.ChargeUses[0] = 32
	t.Run("cast", func(t *testing.T) {
		startProgressGame(t, d2rCharacter{Name: "Blink", Class: 4, Level: 60, Mana: 1, MaxMana: 1, StarterReceived: true})
		collectGamePackets(t)
		spare := staff
		spare.BodyLoc = 11
		if !engineLoadState(555, 1, []d2rSavedItem{staff, spare}, nil) {
			t.Fatal("load")
		}
		var ids []uint32
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9d && b[1] == 6 {
				ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
			}
		}
		if len(ids) != 2 {
			t.Fatalf("gear %v", ids)
		}
		engineClientWarp(555, 1, 2)
		_, rooms, _ := engineTickAll(555)
		if len(rooms) == 0 {
			t.Fatal("warp")
		}
		collectGamePackets(t)
		choose := func(id uint32) bool {
			engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{0x3c, 54, 0, 0, 0}, id))
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x23 && b[7] == 54 && binary.LittleEndian.Uint32(b[9:]) == id {
					return true
				}
			}
			return false
		}
		if choose(0xffffffff) || choose(ids[0]+999) || choose(ids[1]) || !choose(ids[0]) {
			t.Fatalf("selection %v", ids)
		}
		spell := binary.LittleEndian.AppendUint16([]byte{0x0c}, rooms[0].X+2)
		spell = binary.LittleEndian.AppendUint16(spell, rooms[0].Y)
		check := func(uses uint8) {
			t.Helper()
			gear, _, ok := engineQueryState(555, 1)
			if !ok || len(gear) != 2 {
				t.Fatal("query")
			}
			for _, it := range gear {
				want := uint8(32)
				if it.BodyLoc == 4 {
					want = uses
				}
				if it.ChargeUses[0] != want || it.Personalized != "Wanderer" {
					t.Fatalf("slot %d used %d want %d name %q", it.BodyLoc, it.ChargeUses[0], want, it.Personalized)
				}
			}
		}
		engineClientCmd(555, 1, []byte{0x0c, 0, 0, 0, 0})
		check(32)
		engineClientCmd(555, 1, spell)
		check(33)
		moved, updated := false, false
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x15 {
				moved = true
			}
			if b[0] == 0x9d && b[1] == 6 && binary.LittleEndian.Uint32(b[4:]) == ids[0] {
				updated = true
			}
		}
		if !moved || !updated || choose(ids[0]) || choose(0xffffffff) {
			t.Fatalf("move %v refresh %v or accepted empty skill", moved, updated)
		}
		for range 30 {
			engineTickAll(555)
		}
		engineClientCmd(555, 1, spell)
		check(33)
		if snap, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || snap.Mana != 1 {
			t.Fatalf("mana %d", snap.Mana)
		}
	})
	t.Run("left hand rejoin", func(t *testing.T) {
		char := d2rCharacter{Name: "Bolts", Class: 4, Level: 60, Mana: 1, MaxMana: 1, StarterReceived: true}
		startProgressGame(t, char)
		item := staff
		item.SuffixID = 501 // Fire Bolt
		item.ChargeUses = [8]uint8{}
		item.Recharged = false
		for used := uint8(1); used <= 2; used++ {
			collectGamePackets(t)
			if !engineLoadState(555, 1, []d2rSavedItem{item}, nil) {
				t.Fatal("load")
			}
			var id uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 6 {
					id = binary.LittleEndian.Uint32(b[4:])
				}
			}
			engineClientWarp(555, 1, 2)
			_, rooms, _ := engineTickAll(555)
			if len(rooms) == 0 || id == 0 {
				t.Fatal("warp or staff")
			}
			engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{0x3c, 36, 0, 0, 128}, id))
			spell := binary.LittleEndian.AppendUint16([]byte{0x05}, rooms[0].X+2)
			engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(spell, rooms[0].Y))
			snap, gear, _, ok := d2Engine.checkpoint(555, 1, true)
			if !ok || snap == nil {
				t.Fatal("checkpoint")
			}
			if len(gear) != 1 || gear[0].ChargeUses[0] != used || snap.Mana != 1 {
				t.Fatalf("checkpoint %d mana %d gear %+v", used, snap.Mana, gear)
			}
			item = gear[0]
			if used == 1 {
				if _, ok := engineAddClient(555, 1, char); !ok {
					t.Fatal("rejoin")
				}
			}
		}
	})
	for _, gold := range []uint32{2171, 2172} {
		name := "one short"
		if gold == 2172 {
			name = "exact"
		}
		t.Run(name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Repair", Level: 60, Gold: gold, StarterReceived: true})
			var smith uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 154 {
					smith = binary.LittleEndian.Uint32(b[1:])
					engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
				}
			}
			item := staff
			item.ChargeUses[0] = 1
			if smith == 0 || !engineLoadState(555, 1, []d2rSavedItem{item}, nil) {
				t.Fatal("setup")
			}
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x2f, smith)))
			req := make([]byte, 16)
			req[0] = 0x35
			binary.LittleEndian.PutUint32(req[4:], smith)
			binary.LittleEndian.PutUint32(req[12:], 0xffffffff)
			for range 2 {
				engineClientCmd(555, 1, translateC2SUPDTo114d(req))
			}
			gear, _, ok := engineQueryState(555, 1)
			if !ok || len(gear) != 1 {
				t.Fatal("query")
			}
			want := uint8(1)
			if gold == 2172 {
				gold = 0
				want = 0
			}
			snap, ok := engineRemoveClient(555, 1)
			if !ok || snap.Gold != gold || gear[0].ChargeUses[0] != want {
				t.Fatalf("gold %d uses %d want %d/%d", snap.Gold, gear[0].ChargeUses[0], gold, want)
			}
		})
	}
}
