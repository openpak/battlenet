package main

import (
	"encoding/binary"
	"testing"
)

func TestHirelingGear(t *testing.T) {
	hero := d2rCharacter{Name: "Hire", Class: 3, Level: 60, StarterReceived: true, Gold: 200000}
	startProgressGame(t, hero)
	items := []d2rSavedItem{{Code: "cap", Quality: 2}, {Code: "qui", Quality: 2, X: 2}, {Code: "sbw", Quality: 2, X: 4, Sockets: 1, Fillers: [6]socketFiller{{Code: "r11", Quality: 2}}}, {Code: "ssd", Quality: 2, X: 6}, {Code: "skp", Quality: 2, X: 7}}
	merc := &d2rMerc{Kind: 271, Level: 60, HireID: 3411, NameID: 3411, Seed: 123, Alive: true}
	invalid := items[0]
	invalid.Container = 5
	invalid.BodyLoc = 1
	if engineLoadState(555, 1, []d2rSavedItem{invalid}, nil) || engineLoadState(555, 1, []d2rSavedItem{items[1], invalid, invalid}, merc) {
		t.Fatal("accepted orphan or duplicate")
	}
	if !engineLoadState(555, 1, items, merc) {
		t.Fatal("load")
	}
	var hire, kashya uint32
	var x, y uint16
	ids := map[uint32]uint32{}
	read := binary.LittleEndian.Uint32
	receive := func(want int) {
		t.Helper()
		count := 0
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0x81:
				hire = read(b[8:])
			case 0xac:
				if binary.LittleEndian.Uint16(b[5:]) == 150 {
					kashya = read(b[1:])
					x = binary.LittleEndian.Uint16(b[7:]) + 1
					y = binary.LittleEndian.Uint16(b[9:])
				}
			case 0x9d:
				if b[1] == 4 {
					ids[readBitsLE(b[13:], 49, 4)] = read(b[4:])
				}
				if b[1] == 6 && b[8] == 1 {
					if hire == 0 || read(b[9:]) != hire {
						t.Fatal("gear before assignment or wrong owner")
					}
					count++
				}
			}
		}
		if count != want {
			t.Fatalf("received %d equips, want %d", count, want)
		}
	}
	receive(0)
	if hire == 0 || len(ids) != 5 {
		t.Fatalf("hire %d items %v", hire, ids)
	}
	send := func(op byte, v ...uint32) {
		t.Helper()
		cmd := translateC2SUPDTo114d(goldRequest(op, v...))
		if len(cmd) == 0 {
			t.Fatalf("untranslated %x", op)
		}
		engineClientCmd(555, 1, cmd)
	}
	check := func(want map[string]uint8) {
		t.Helper()
		got, m, ok := engineQueryState(555, 1)
		if !ok || m == nil || len(got) != len(items) {
			t.Fatal("lost items or mercenary")
		}
		for _, it := range got {
			slot := want[it.Code]
			if slot == 0 && it.Container != 0 || slot != 0 && (it.Container != 5 || it.BodyLoc != slot) {
				t.Fatalf("unexpected %s container %d slot %d", it.Code, it.Container, it.BodyLoc)
			}
			if it.Code == "sbw" && it.Fillers[0].Code != "r11" {
				t.Fatal("lost socket")
			}
		}
	}
	const empty = 0xffffffff
	send(0x5b, ids[0], hire+1, empty, 1, 0, 0)
	send(0x5b, ids[0], hire, empty, 1, 1, 0)
	send(0x5b, ids[6], hire, empty, 4, 6, 0)
	send(0x51, ids[2], hire, empty, 3)
	check(nil)
	send(0x5b, ids[0], hire, empty, 1, 0, 0)
	send(0x5b, ids[4], hire, empty, 4, 4, 0)
	send(0x19, ids[2], 2, 0, 0)
	send(0x51, ids[2], hire, empty, 3)
	receive(3)
	send(0x5b, ids[7], hire, ids[0], 1, 7, 6)
	send(0x5b, ids[7], hire, empty, 1, 7, 0)
	check(map[string]uint8{"cap": 1, "qui": 3, "sbw": 4})
	send(0x5b, ids[7], hire, ids[0], 1, 7, 0)
	send(0x51, empty, hire, ids[7], 1)
	send(0x18, ids[7], 7, 0, 0)
	check(map[string]uint8{"qui": 3, "sbw": 4})
	receive(1)
	for _, alive := range []bool{true, false} {
		_, saved, m, ok := d2Engine.checkpoint(555, 1, true)
		if !ok || m == nil {
			t.Fatal("checkpoint")
		}
		m.Alive = alive
		hire, kashya = 0, 0
		if _, ok = engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, saved, m) {
			t.Fatal("restore")
		}
		if !alive {
			receive(0)
			if hire != 0 || kashya == 0 {
				t.Fatal("dead hireling assigned or missing captain")
			}
			engineClientPos(555, 1, x, y)
			send(0x2f, kashya)
			send(0x62, kashya)
		}
		receive(2)
		check(map[string]uint8{"qui": 3, "sbw": 4})
	}
}

func TestHirelingGearReplacement(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(map[bool]string{true: "full", false: "room"}[full], func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Hire", Class: 3, Level: 60, StarterReceived: true, Gold: 200000})
			items := []d2rSavedItem{{Code: "cap", Quality: 2, Container: 5, BodyLoc: 1}, {Code: "qui", Quality: 2, Container: 5, BodyLoc: 3}}
			if full {
				// Space for only the first item. The second must roll back the entire exchange.
				for y := uint8(0); y < 4; y++ {
					for x := uint8(0); x < 10; x++ {
						if x >= 2 || y >= 2 {
							items = append(items, d2rSavedItem{Code: "hp1", Quality: 2, X: x, Y: y})
						}
					}
				}
			}
			if !engineLoadState(555, 1, items, &d2rMerc{Kind: 271, Level: 60, HireID: 3411, NameID: 3411, Seed: 123, Alive: true}) {
				t.Fatal("load")
			}
			for _, b := range collectGamePackets(t) {
				if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 150 {
					npc := binary.LittleEndian.Uint32(b[1:])
					engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
					engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x2f, npc)))
					engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x36, npc, 3412, 0, 0)))
					got, m, ok := engineQueryState(555, 1)
					if !ok || m == nil || len(got) != len(items) || full != (m.HireID == 3411) {
						t.Fatalf("items %d merc %+v", len(got), m)
					}
					for _, it := range got {
						if it.Code != "hp1" && full != (it.Container == 5) {
							t.Fatalf("wrong owner %s", it.Code)
						}
					}
					snap, ok := engineRemoveClient(555, 1)
					if !ok || full != (snap.Gold == 200000) {
						t.Fatal("incorrect hire charge")
					}
					return
				}
			}
			t.Fatal("missing captain")
		})
	}
}

func TestHirelingExperience(t *testing.T) {
	hero := d2rCharacter{Name: "Hire", Level: 5, Class: 4, Strength: 90, Dexterity: 90, HP: 500, MaxHP: 500, StarterReceived: true}
	startProgressGame(t, hero)
	merc := &d2rMerc{Kind: 271, Level: 3, HireID: 3411, NameID: 3411, Seed: 123, Alive: true, XP: 7999}
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "gix", Quality: 2, Container: 1, BodyLoc: 4}, {Code: "cap", Quality: 2, Container: 5, BodyLoc: 1}}, merc) {
		t.Fatal("load")
	}
	var hire, target uint32
	read := binary.LittleEndian.Uint32
	var xp uint32
	var level byte
	scan := func(field bool) {
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0x81:
				hire = read(b[8:])
			case 0x9e:
				if b[1] == 12 && read(b[2:]) == hire {
					level = b[6]
				}
			case 0xa0:
				if b[1] == 13 && read(b[2:]) == hire {
					xp = read(b[6:])
				}
			case 0xac:
				if field && target == 0 && read(b[1:]) != hire {
					target = read(b[1:])
					engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
				}
			}
		}
	}
	scan(false)
	if hire == 0 || level != 3 || xp != 7999 {
		t.Fatalf("initial hire %d level %d xp %d", hire, level, xp)
	}
	engineClientWarp(555, 1, 2)
	for i := 0; i < 150 && level == 3; i++ {
		scan(true)
		if target != 0 {
			engineClientCmd(555, 1, goldRequest(6, 1, target))
		}
	}
	// The position jump can leave the hireling outside visibility.
	// Re-enter town to check assignment from the authoritative state.
	engineClientWarp(555, 1, 1)
	scan(false)
	if level != 4 || xp < 8000 {
		_, m, _ := engineQueryState(555, 1)
		s, _ := engineSnapshot(555, 1, engOpQuerySnap)
		t.Logf("xp %d hire %d target %d m %+v", s.XP, hire, target, m)
		t.Fatalf("after fight level %d xp %d", level, xp)
	}
	snap, items, saved, ok := d2Engine.checkpoint(555, 1, true)
	if !ok || snap.XP == 0 || saved == nil || saved.XP != xp || saved.Level != level || len(items) != 2 {
		t.Fatalf("checkpoint %+v", saved)
	}
	if _, ok = engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, items, saved) {
		t.Fatal("restore")
	}
	xp, level = 0, 0
	scan(false)
	if xp != saved.XP || level != 4 {
		t.Fatalf("restored level %d xp %d", level, xp)
	}
}
