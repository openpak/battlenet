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

func TestHirelingProfiles(t *testing.T) {
	hero := d2rCharacter{Name: "Captain", Level: 88, Gold: 200000, StarterReceived: true, Flags: 0x20}
	startProgressGame(t, hero)
	for _, tc := range []struct {
		kind, name    uint16
		profile, desc byte
		rate          uint32
	}{
		{271, 3411, 4, 3, 115}, {338, 1019, 11, 10, 120}, {359, 1040, 53, 22, 140}, {561, 22751, 30, 29, 140}, {338, 1019, 0, 6, 110},
	} {
		for _, alive := range []bool{false, true} {
			m := &d2rMerc{Kind: tc.kind, NameID: tc.name, HireID: tc.name, Profile: tc.profile, Seed: 8585, Level: 80, Alive: alive}
			if !engineLoadState(555, 1, nil, m) {
				t.Fatalf("load %+v", m)
			}
			assigned := false
			for _, b := range collectGamePackets(t) {
				if b[0] != 0x81 {
					continue
				}
				upd := translateS2C114dToUPD(b, 0, false)
				if len(upd) != 24 || binary.LittleEndian.Uint32(upd[12:]) != uint32(tc.desc) || binary.LittleEndian.Uint32(upd[20:]) != uint32(tc.name) {
					t.Fatalf("assignment %x", upd)
				}
				assigned = true
			}
			_, saved, ok := engineQueryState(555, 1)
			m.XP = tc.rate * 80 * 80 * 81
			if !ok || saved == nil || *saved != *m || assigned != alive {
				t.Fatalf("want %+v, got %+v assigned %v", m, saved, assigned)
			}
			if _, ok := engineRemoveClient(555, 1); !ok {
				t.Fatal("leave")
			}
			if _, ok := engineAddClient(555, 1, hero); !ok {
				t.Fatal("rejoin")
			}
		}
	}
	for _, profile := range []byte{7, 61, 128} {
		if engineLoadState(555, 1, nil, &d2rMerc{Kind: 271, Profile: profile, Level: 20, Alive: true}) {
			t.Fatalf("accepted invalid Rogue profile %d", profile)
		}
	}
}

func TestHirelingPrayer(t *testing.T) {
	hero := d2rCharacter{Name: "Guard", Level: 45, HP: 40, MaxHP: 200, Mana: 12, MaxMana: 100, StarterReceived: true, Flags: 0x20}
	join := startProgressMode(t, hero, 0x01403123, 0, 0)
	if !engineLoadState(555, 1, nil, &d2rMerc{Kind: 338, NameID: 1019, HireID: 1019, Seed: 7, Profile: 7, Level: 45, Alive: true}) {
		t.Fatal("load guard")
	}
	seen := map[uint32]bool{}
	var guard uint32
	for range 50 {
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0x81:
				guard = binary.LittleEndian.Uint32(b[8:])
			case 0xa7:
				upd := translateS2C114dToUPD(b, join.PlayerGUID, false)
				if len(upd) == 8 && binary.LittleEndian.Uint16(upd[2:]) == 34 {
					seen[binary.LittleEndian.Uint32(upd[4:])] = true
				}
			}
		}
	}
	snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
	if !ok || !seen[join.PlayerGUID] || guard == 0 || !seen[guard] || snap.HP <= 40 || snap.Mana < 12 {
		t.Fatalf("guard %d player %d Prayer %v HP %d mana %d", guard, join.PlayerGUID, seen, snap.HP, snap.Mana)
	}
	t.Logf("Prayer after 50 frames HP %d mana %d", snap.HP, snap.Mana)
}

func TestHirelingPartyPrayer(t *testing.T) {
	hero := d2rCharacter{Name: "Guard", Level: 45, HP: 40, MaxHP: 200, Mana: 12, MaxMana: 100, StarterReceived: true, Flags: 0x20}
	host := startProgressMode(t, hero, 0x01403123, 0, 0)
	owners := []uint32{host.PlayerGUID}
	for i, name := range []string{"Ally", "Other"} {
		hero.Name = name
		join, ok := engineAddClient(555, uint32(i+2), hero)
		if !ok {
			t.Fatal("join", name)
		}
		owners = append(owners, join.PlayerGUID)
	}
	engineParty(555, 1, 1)
	engineParty(555, 2, 1)
	for id := uint32(1); id <= 3; id++ {
		m := &d2rMerc{Kind: 271, NameID: 3411, HireID: 3411, Seed: 7, Profile: 2, Level: 45, Alive: true}
		if id == 1 {
			m.Kind, m.NameID, m.HireID, m.Profile = 338, 1019, 1019, 7
		}
		if !engineLoadState(555, id, nil, m) {
			t.Fatal("load", id)
		}
	}
	merc := map[uint32]uint32{}
	states := map[uint32]bool{}
	tick := func() {
		for range 5 {
			for _, b := range collectGamePackets(t) {
				switch b[0] {
				case 0x81:
					merc[binary.LittleEndian.Uint32(b[4:])] = binary.LittleEndian.Uint32(b[8:])
				case 0xa7, 0xa9:
					if b[6] == 34 {
						states[binary.LittleEndian.Uint32(b[2:])] = b[0] == 0xa7
					}
				}
			}
		}
	}
	check := func(member int) {
		t.Helper()
		tick()
		for i, owner := range owners {
			want := i == 0 || i == member
			if merc[owner] == 0 || states[owner] != want || states[merc[owner]] != want {
				t.Fatalf("party member %d owners %v merc %v Prayer %v", member, owners, merc, states)
			}
		}
	}
	check(1)
	engineParty(555, 2, 0xffff)
	engineParty(555, 3, 1)
	check(2)
}

func TestHirelingWalk(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Captain", Class: 3, Level: 60, StarterReceived: true})
	merc := &d2rMerc{Kind: 271, Level: 60, HireID: 3411, NameID: 3411, Seed: 123, Alive: true}
	if !engineLoadState(555, 1, nil, merc) {
		t.Fatal("load")
	}
	var id uint32
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		switch b[0] {
		case 0x81:
			id = binary.LittleEndian.Uint32(b[8:])
		case 0xac:
			if binary.LittleEndian.Uint16(b[5:]) == merc.Kind {
				x = binary.LittleEndian.Uint16(b[7:])
				y = binary.LittleEndian.Uint16(b[9:])
			}
		}
	}
	if id == 0 || x == 0 || y == 0 {
		t.Fatalf("missing Rogue assignment %d at %d,%d", id, x, y)
	}
	engineClientPos(555, 1, x+18, y)
	last, walks := -10, 0
	for tick := 0; tick < 45; tick++ {
		for _, b := range collectGamePackets(t) {
			if b[0] != 0x67 || binary.LittleEndian.Uint32(b[1:]) != id {
				continue
			}
			checkBloodMoorWalk(t, b)
			if tick-last < 2 {
				t.Fatalf("Rogue walked on consecutive frames %d and %d", last, tick)
			}
			last = tick
			walks++
		}
	}
	if walks < 3 {
		t.Fatalf("only %d Rogue steps", walks)
	}
}

func TestHirelingAuraCredit(t *testing.T) {
	longRangeEncounter(t)
	hero := d2rCharacter{Name: "Guard", Level: 70, HP: 9999, MaxHP: 9999, StarterReceived: true, Flags: 0x20}
	startProgressGame(t, hero)
	guard := &d2rMerc{Kind: 338, NameID: 1019, HireID: 1019, Seed: 7, Profile: 11, Level: 60, XP: 26352000, Alive: true}
	if !engineLoadState(555, 1, nil, guard) {
		t.Fatal("load Holy Freeze guard")
	}
	engineTickAll(555)
	engineClientWarp(555, 1, 3)
	found := false
	for _, b := range collectGamePackets(t) {
		if (encounterTarget{43, 5299, 5688}).matches(b) {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("missing Cold Plains encounter")
	}
	engineClientPos(555, 1, 5303, 5688)
	for tick := 3; tick < 50; tick++ {
		engineTickAll(555)
	}
	before, ok := engineSnapshot(555, 1, engOpQuerySnap)
	_, merc, loaded := engineQueryState(555, 1)
	// One kill precedes the pulse. Count the actual victims on both
	// pulses so a change in pursuit cannot mask missing or duplicate XP.
	if !ok || !loaded || before.XP != 31 || merc == nil || merc.XP != guard.XP+1 {
		t.Fatalf("unexpected pre-pulse credit: hero %+v guard %+v", before, merc)
	}
	dead := make(map[uint32]bool)
	for tick := 50; tick <= 100; tick++ {
		for _, b := range collectGamePackets(t) {
			if b[0] != 0x69 || b[5] != 8 {
				continue
			}
			id := binary.LittleEndian.Uint32(b[1:])
			if dead[id] || tick%50 != 0 {
				t.Fatalf("unexpected death at tick %d for %d", tick, id)
			}
			dead[id] = true
		}
		if tick == 50 {
			first, ok := engineSnapshot(555, 1, engOpQuerySnap)
			_, current, loaded := engineQueryState(555, 1)
			if !ok || !loaded || len(dead) != 1 || first.XP != 62 || current == nil || current.XP != merc.XP+1 {
				t.Fatalf("first pulse victims=%v hero=%+v guard=%+v", dead, first, current)
			}
		}
	}
	after, _, saved, ok := d2Engine.checkpoint(555, 1, true)
	// The Corrupt Rogue at (5293, 5718) now pursues the visible target and
	// reaches the second pulse. Each kill grants 31 hero XP and 1 guard XP.
	if !ok || len(dead) != 4 || !dead[218] || saved == nil || after.XP != 155 || saved.XP != merc.XP+4 || saved.XP != guard.XP+5 {
		t.Fatalf("Holy Freeze victims=%v before %+v after %+v, hero %+v", dead, merc, saved, after)
	}
}
func TestAttractHirelingCredit(t *testing.T) {
	hero := d2rCharacter{Name: "Guard", Level: 70, HP: 9999, MaxHP: 9999, StarterReceived: true, Flags: 0x20}
	startProgressGame(t, hero)
	guard := &d2rMerc{Kind: 338, NameID: 1019, HireID: 1019, Seed: 7, Profile: 11, Level: 60, XP: 26352000, Alive: true}
	if !engineLoadState(555, 1, nil, guard) {
		t.Fatal("load Holy Freeze guard")
	}
	engineTickAll(555)
	engineClientWarp(555, 1, 3)
	var target uint32
	for _, b := range collectGamePackets(t) {
		if (encounterTarget{43, 5287, 5772}).matches(b) {
			target = binary.LittleEndian.Uint32(b[1:])
		}
	}
	if target == 0 {
		t.Fatal("no target")
	}
	engineClientPos(555, 1, 5303, 5688)
	for tick := 3; tick <= 46; tick++ {
		engineTickAll(555)
	}
	if _, ok := engineAddClient(555, 2, d2rCharacter{Name: "Caster", Class: 2, Level: 40, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{86: 1}}); !ok {
		t.Fatal("join")
	}
	engineTickAll(555)
	engineClientWarp(555, 2, 3)
	engineTickAll(555)
	standNear(t, 555, 2, 3, 5287, 5772, 2)
	engineClientCmd(555, 2, []byte{0x3c, 86, 0, 0, 0, 255, 255, 255, 255})
	engineClientCmd(555, 2, translateC2SUPDTo114d(goldRequest(0x0d, 1, target)))
	// The two players are outside each other's party. Both see the curse
	// on frame 49 and the victim die on the guard's frame 50 pulse.
	var cursed, dead int
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xa7 && b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == target && b[6] == 57 {
			cursed++
		}
	}
	before, ok := engineSnapshot(555, 1, engOpQuerySnap)
	if !ok || before.XP != 31 || cursed != 2 {
		t.Fatalf("before pulse hero=%+v curse reports=%d", before, cursed)
	}
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x69 && b[5] == 8 && binary.LittleEndian.Uint32(b[1:]) == target {
			dead++
		}
	}
	owner, _, merc, ok := d2Engine.checkpoint(555, 1, false)
	caster, _, _, joined := d2Engine.checkpoint(555, 2, false)
	if dead != 2 || !ok || !joined || owner.XP != 62 || merc == nil || merc.XP != guard.XP+2 || caster.XP != 0 {
		t.Fatalf("death reports=%d owner=%+v guard=%+v caster=%+v", dead, owner, merc, caster)
	}
}

func TestHirelingFullBagCursor(t *testing.T) {
	for _, mode := range []string{"remove", "swap"} {
		t.Run(mode, func(t *testing.T) {
			hero := d2rCharacter{Name: "Hire", Class: 3, Level: 60, StarterReceived: true}
			startProgressGame(t, hero)
			merc := &d2rMerc{Kind: 271, Level: 60, HireID: 3411, NameID: 3411, Seed: 123, Alive: true}
			items := []d2rSavedItem{{Code: "cap", Quality: 2, Container: 5, BodyLoc: 1, ItemSeed: 395}}
			if mode == "swap" {
				items = append(items, d2rSavedItem{Code: "skp", Quality: 2, Container: handContainer, ItemSeed: 473})
			}
			for i := range 40 {
				items = append(items, d2rSavedItem{Code: "isc", Quality: 2, Quantity: 1, X: uint8(i % 10), Y: uint8(i / 10)})
			}
			if !engineLoadState(555, 1, items, merc) {
				t.Fatal("load")
			}
			var hire, worn uint32
			incoming := uint32(0xffffffff)
			read := binary.LittleEndian.Uint32
			for _, b := range collectGamePackets(t) {
				switch b[0] {
				case 0x81:
					hire = read(b[8:])
				case 0x9d:
					if b[1] == 6 && b[8] == 1 {
						worn = read(b[4:])
					}
				case 0x9c:
					if b[1] == 1 && readBitsLE(b[8:], 42, 3) == 4 {
						incoming = read(b[4:])
					}
				}
			}
			if hire == 0 || worn == 0 || (incoming != 0xffffffff) != (mode == "swap") {
				t.Fatal("missing gear")
			}
			send := func(op byte, v ...uint32) { engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(op, v...))) }
			send(0x5b, 0xffffffff, hire, worn, 1, 0, 0)
			send(0x51, incoming, hire, worn+1, 1)
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9c || b[0] == 0x9d {
					t.Fatal("invalid transfer")
				}
			}
			send(0x51, incoming, hire, worn, 1)
			send(0x51, incoming, hire, worn, 1)
			for pass := range 2 {
				var held uint32
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x9c && b[1] == 1 && readBitsLE(b[8:], 42, 3) == 4 {
						if held != 0 {
							t.Fatal("duplicate cursor")
						}
						held = read(b[4:])
					}
				}
				if held == 0 || pass == 0 && held != worn {
					t.Fatalf("missing displaced cap on pass %d", pass)
				}
				got, m, ok := engineQueryState(555, 1)
				if !ok || m == nil || len(got) != len(items) {
					t.Fatal("missing state")
				}
				var bag, capCount, skull int
				for _, it := range got {
					switch {
					case it.Code == "isc" && it.Container == 0:
						bag++
					case it.Code == "cap" && it.Container == handContainer && it.ItemSeed == 395:
						capCount++
					case it.Code == "skp" && it.Container == 5 && it.BodyLoc == 1 && it.ItemSeed == 473:
						skull++
					default:
						t.Fatalf("unexpected %s in %d", it.Code, it.Container)
					}
				}
				if bag != 40 || capCount != 1 || skull != len(items)-41 {
					t.Fatal("wrong ownership")
				}
				if pass == 0 {
					engineRemoveClient(555, 1)
					if _, ok := engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, got, m) {
						t.Fatal("reload")
					}
				} else {
					engineClientCmd(555, 1, selectItemDrop(held))
					if after, _, ok := engineQueryState(555, 1); !ok || len(after) != len(items)-1 {
						t.Fatal("cannot drop recovered item")
					}
				}
			}
		})
	}
}
