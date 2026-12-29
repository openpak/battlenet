package main

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestCastCostsAndLight(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Caster", Class: 1, Level: 5, Mana: 5, MaxMana: 50, Skills: map[uint16]uint8{36: 1}})
	var light bool
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x53 && len(b) == 10 && b[1] == 2 {
			light = true
		}
	}
	if !light {
		t.Fatal("missing initial light")
	}
	engineClientWarp(555, 1, 2)
	_, rooms, _ := engineTickAll(555)
	if len(rooms) == 0 {
		t.Fatal("warp")
	}
	engineClientCmd(555, 1, []byte{0x3c, 36, 0, 0, 0, 255, 255, 255, 255})
	spell := binary.LittleEndian.AppendUint16([]byte{0x0c}, rooms[0].X+2)
	spell = binary.LittleEndian.AppendUint16(spell, rooms[0].Y)
	for _, want := range []uint32{3, 1, 1} {
		engineClientCmd(555, 1, spell)
		snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
		if !ok || snap.Mana != want {
			t.Fatalf("expected %d mana, got %+v", want, snap)
		}
	}
}

func TestRecoverGear(t *testing.T) {
	join := startProgressMode(t, d2rCharacter{Name: "Recover", Class: 1, Level: 1, HP: 1, MaxHP: 40, StarterReceived: true}, 0x01403123, 0, 0)
	if !engineLoadState(555, 1, []d2rSavedItem{
		{Code: "hp1", Container: 2, Quality: 2},
		{Code: "mp1", Container: 2, X: 4, Quality: 2},
		{Code: "lbl", Container: 1, BodyLoc: 8, Quality: 2},
		{Code: "qui", Container: 1, BodyLoc: 3, Quality: 2, ItemLevel: 1},
	}, nil) {
		t.Fatal("load")
	}
	var bottom, upper uint32
	equipped := 0
	for _, b := range collectGamePackets(t) {
		if b[0] != 0x9d {
			continue
		}
		if b[1] == 6 {
			equipped++
		}
		if b[1] == 14 {
			id := binary.LittleEndian.Uint32(b[4:])
			if readBitsLE(b[13:], 49, 4) == 4 {
				if equipped != 2 {
					t.Error("upper potion arrived before belt")
				}
				upper = id
			} else {
				bottom = id
			}
		}
	}
	if bottom == 0 || upper == 0 {
		t.Fatal("missing belt contents")
	}
	engineClientWarp(555, 1, 2)
	var px, py uint16
	retired := 0
	dead := false
	for i := 0; i < 300 && !dead; i++ {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0xac && px == 0 {
				px = binary.LittleEndian.Uint16(b[7:]) + 1
				py = binary.LittleEndian.Uint16(b[9:])
				engineClientPos(555, 1, px, py)
			}
			if b[0] == 0x0a && b[1] == 4 && binary.LittleEndian.Uint32(b[2:]) == upper {
				retired++
			}
			if b[0] == 0x0d && b[1] == 0 && b[6] == 8 {
				dead = true
				px = binary.LittleEndian.Uint16(b[7:])
				py = binary.LittleEndian.Uint16(b[9:])
			}
		}
	}
	if !dead {
		t.Fatal("no death")
	}
	engineReturnTown(555, 1)
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 14 && binary.LittleEndian.Uint32(b[4:]) == upper {
			t.Error("upper potion visible without belt")
		}
		if b[0] == 0x9d && b[1] == 6 {
			t.Fatal("premature equip")
		}
	}
	if retired != 1 {
		t.Errorf("upper potion removed %d times", retired)
	}
	take := func(id uint32, slot byte) {
		cmd := append(goldRequest(0x24, id), slot)
		for range 3 {
			cmd = append(cmd, 255, 255, 255, 255, 0, 0)
		}
		engineClientCmd(555, 1, translateC2SUPDTo114d(cmd))
	}
	check := func() {
		t.Helper()
		items, _, ok := engineQueryState(555, 1)
		if !ok || len(items) != 4 {
			t.Fatal("gear lost on save")
		}
		for _, it := range items {
			if it.Code == "hp1" && it.Container != 0 {
				t.Error("active row blocked by hidden potion")
			}
			if it.Code == "mp1" && (it.Container != 2 || it.X != 4) {
				t.Error("hidden potion moved")
			}
			if (it.Code == "lbl" || it.Code == "qui") && it.Container != 1 {
				t.Error("gear lost")
			}
		}
	}
	take(bottom, 0)
	check()
	take(upper, 4)
	check()
	// A delayed drop for the old belt must not reach the ground in town.
	drop := append(goldRequest(0x5e, upper, 0xffffffff, 0), 255, 4)
	for range 3 {
		drop = append(drop, 255, 255, 255, 255, 0, 0)
	}
	engineClientCmd(555, 1, translateC2SUPDTo114d(drop))
	check()
	engineClientWarp(555, 1, 2)
	var corpse uint32
	linked, prone := false, false
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x59 && binary.LittleEndian.Uint32(b[1:]) != join.PlayerGUID {
			corpse = binary.LittleEndian.Uint32(b[1:])
		}
		if b[0] == 0x0d && b[1] == 0 && (b[6] == 8 || b[6] == 9) {
			wire := translateS2C114dToUPD(b, join.PlayerGUID, false)
			if corpse == 0 || prone || linked || !bytes.Equal(wire, playerStopMode(corpse, px, py, 9, 0)) {
				t.Fatalf("unexpected death action on return %x", wire)
			}
			prone = true
		}
		if b[0] == 0x74 {
			if !prone {
				t.Fatal("body linked before entering dead mode")
			}
			wire := translateS2C114dToUPD(b, join.PlayerGUID, false)
			if len(wire) != 10 || wire[1] != 0 || binary.LittleEndian.Uint32(wire[2:]) != join.PlayerGUID || corpse == 0 || binary.LittleEndian.Uint32(wire[6:]) != corpse || linked {
				t.Fatalf("invalid post-respawn corpse link %x", wire)
			}
			linked = true
		}
	}
	if !linked {
		t.Fatal("no corpse on return")
	}
	engineClientPos(555, 1, px, py)
	restored, removed, returned := 0, 0, 0
	for i := 0; i < 3; i++ {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x0a && b[1] == 0 && binary.LittleEndian.Uint32(b[2:]) == corpse {
				removed++
			}
			if b[0] == 0x74 {
				t.Fatal("corpse linked twice")
			}
			if b[0] == 0x9d && b[1] == 6 {
				restored++
			}
			if b[0] == 0x9d && b[1] == 14 && binary.LittleEndian.Uint32(b[4:]) == upper {
				if restored != 2 {
					t.Fatal("potion returned before gear")
				}
				returned++
			}
		}
	}
	check()
	if returned != 1 {
		t.Fatalf("upper potion restored %d times", returned)
	}
	if restored != 2 || removed != 1 {
		t.Fatalf("restored gear %d times, removed body %d times", restored, removed)
	}
}

func TestCampaignStages(t *testing.T) {
	testCampaignStages(t, 0x01403123, 66)
}

func TestCainRewardReroll(t *testing.T) {
	// Both affix rolls miss on the first attempt for this seed.
	testCampaignStages(t, 65535, 71)
}

func TestHellforgePlacement(t *testing.T) {
	// The act graph puts the original entry west of the playable rooms.
	testCampaignStages(t, 3689921436, 66)
}

func testCampaignStages(t *testing.T, seed uint32, tomb uint16) {
	t.Helper()
	hero := d2rCharacter{Name: "Journey", Level: 70, MaxHP: 9999, HP: 9999, StarterReceived: true}
	hero.QuestStages[0][27] = 3 // Both kills on a save predating quest items.
	hero.QuestStages[0][18] = 15
	startProgressGameSeed(t, hero, seed)
	engineTickAll(555)
	type unit struct {
		guid uint32
		x, y uint16
	}
	locate := func(level uint16, ids ...uint16) map[uint16]unit {
		t.Helper()
		engineClientWarp(555, 1, level)
		pkts, rooms, _ := engineTickAll(555)
		found := make(map[uint16]unit)
		scan := func(pkts []engineS2C) {
			for _, p := range pkts {
				for b := p.Raw114d; len(b) > 0; {
					n := s2cPacketLen114d(b)
					if n <= 0 || n > len(b) {
						t.Fatalf("invalid packet %x", b[0])
					}
					if b[0] == 0x51 {
						found[binary.LittleEndian.Uint16(b[6:])] = unit{binary.LittleEndian.Uint32(b[2:]), binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])}
					}
					if b[0] == 0xac {
						found[1000+binary.LittleEndian.Uint16(b[5:])] = unit{binary.LittleEndian.Uint32(b[1:]), binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])}
					}
					b = b[n:]
				}
			}
		}
		scan(pkts)
		if len(rooms) == 0 {
			t.Fatalf("no map %d", level)
		}
		for _, r := range rooms[0].Rooms {
			all := true
			for _, id := range ids {
				if found[id].guid == 0 {
					all = false
				}
			}
			if all {
				break
			}
			if uint16(r.Area) != level {
				continue
			}
			engineClientPos(555, 1, r.TileX*5+uint16(r.TileW)*2, r.TileY*5+uint16(r.TileH)*2)
			pkts, _, _ = engineTickAll(555)
			scan(pkts)
		}
		for _, id := range ids {
			if found[id].guid == 0 {
				t.Errorf("level %d missing %d", level, id)
			}
		}
		return found
	}
	var travel []engineLevelRooms
	var issued []uint32
	var staff uint32
	var staffEvents string
	record := func(b []byte) {
		if staff != 0 {
			switch {
			case b[0] == 0x9d && binary.LittleEndian.Uint32(b[4:]) == staff:
				switch b[1] {
				case 5:
					staffEvents += "hold "
				case 4:
					staffEvents += "place "
				}
			case b[0] == 0x0a && b[1] == 4 && binary.LittleEndian.Uint32(b[2:]) == staff:
				staffEvents += "remove "
			}
		}
		if b[0] == 0x0a && b[1] == 4 {
			id := binary.LittleEndian.Uint32(b[2:])
			for i, guid := range issued {
				if guid == id {
					issued[i] = 0
				}
			}
		}
		if b[0] == 0x9d && b[1] == 4 {
			issued = append(issued, binary.LittleEndian.Uint32(b[4:]))
		}
	}
	newest := func() uint32 {
		t.Helper()
		if len(issued) == 0 {
			t.Fatal("missing item packet")
		}
		var guid uint32
		for _, id := range issued {
			guid = max(guid, id)
		}
		return guid
	}

	interact := func(u unit, kind byte, want byte, slot, bits uint32) {
		t.Helper()
		engineClientPos(555, 1, u.x, u.y)
		engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{0x13, kind, 0, 0, 0}, u.guid))
		pkts, next, events := engineTickAll(555)
		issued = nil
		for _, p := range pkts {
			for b := p.Raw114d; len(b) > 0; {
				n := s2cPacketLen114d(b)
				if n <= 0 || n > len(b) {
					t.Fatalf("invalid packet %x", b[0])
				}
				record(b[:n])
				b = b[n:]
			}
		}
		travel = next
		for _, ev := range events {
			if ev.Kind == want && ev.Arg1 == slot && (want == engEventQuest || ev.Arg2 == bits) {
				return
			}
		}
		t.Fatalf("unit %+v expected %d/%d/%d got %+v", u, want, slot, bits, events)
	}
	interact(locate(5, 30)[30], 2, engEventStage, 4, 1)
	interact(locate(1, 1148)[1148], 1, engEventStage, 4, 3)
	stones := locate(4, 17, 18, 19, 20, 21)
	for i := range 5 {
		interact(stones[17+uint16(i)], 2, engEventStage, 4, 4<<(i+1)-1)
	}
	if len(travel) == 0 || travel[0].LevelID != 38 {
		t.Fatal("Tristram travel failed")
	}
	engineClientWarp(555, 1, 1)
	engineTickAll(555)
	interact(locate(38, 26, 60)[26], 2, engEventStage, 4, 255)
	akara := locate(1, 1148)[1148]
	interact(akara, 1, engEventQuest, 4, 0)
	engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{0x13, 1, 0, 0, 0}, akara.guid))
	_, _, events := engineTickAll(555)
	for _, ev := range events {
		if ev.Kind == engEventQuest {
			t.Fatal("duplicate completion")
		}
	}
	items, _, ok := engineQueryState(555, 1)
	rings := 0
	for _, it := range items {
		if it.Code == "rin" {
			rings++
		}
	}
	if !ok || rings != 1 {
		t.Fatalf("Cain reward rings %d", rings)
	}
	stand := locate(28, 108)[108]
	standNear(t, 555, 1, 28, stand.x+1, stand.y, 5)
	for range 2 {
		engineClientCmd(555, 1, goldRequest(0x13, 2, stand.guid))
	}
	var malusID uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9c && b[1] == 0 && readBitsLE(b[8:], 77, 24) == binary.LittleEndian.Uint32([]byte("hdm\x00")) {
			if malusID != 0 {
				t.Fatal("duplicate Malus")
			}
			malusID = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if malusID == 0 {
		t.Fatal("missing Malus", stand)
	}
	if snap, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || snap.Stages[3] != 0 {
		t.Fatal("credit before pickup")
	}
	engineClientCmd(555, 1, goldRequest(0x16, 4, malusID, 0))
	if snap, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || snap.Stages[3] != 33 {
		t.Fatal("missing Malus pickup")
	}
	interact(locate(1, 1154)[1154], 1, engEventQuest, 3, 0)
	chest := locate(60, 354)[354]
	interact(chest, 2, engEventStage, 10, 1)
	box := newest()
	engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{0x13, 2, 0, 0, 0}, chest.guid))
	engineTickAll(555)
	owned, _, ok := engineQueryState(555, 1)
	boxes := 0
	for _, it := range owned {
		if it.Code == "box" && it.Container == 0 {
			boxes++
		}
	}
	if !ok || boxes != 1 {
		t.Fatalf("expected one Cube, got %d", boxes)
	}
	interact(locate(64, 356)[356], 2, engEventStage, 10, 3)
	shaft := newest()
	interact(locate(61, 149)[149], 2, engEventStage, 10, 7)
	amulet := newest()
	checkStaff := func(want int) {
		t.Helper()
		snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
		if !ok || snap.Stages[10] != 7 || (snap.Completed[1]&4 != 0) != (want == 0) {
			t.Fatalf("staff state %+v", snap)
		}
		n := 0
		for _, it := range items {
			if it.Code == "msf" || it.Code == "vip" || it.Code == "hst" {
				n++
			}
		}
		if n != want {
			t.Fatalf("staff components %d, want %d", n, want)
		}
	}
	checkStaff(2)
	deny := func(u unit) {
		t.Helper()
		engineClientPos(555, 1, u.x, u.y)
		engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{0x13, 2, 0, 0, 0}, u.guid))
		_, next, ev := engineTickAll(555)
		if len(next) != 0 {
			t.Fatal("unexpected travel")
		}
		for _, e := range ev {
			if e.Kind == engEventQuest {
				t.Fatalf("unexpected completion %+v", e)
			}
		}
	}
	pos := func(code string) uint32 {
		t.Helper()
		items, _, ok := engineQueryState(555, 1)
		for _, it := range items {
			if ok && it.Code == code && it.Container == 0 {
				return uint32(it.X) | uint32(it.Y)<<16
			}
		}
		t.Fatalf("missing %s", code)
		return 0
	}
	send := func(b []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(b)) }
	holder := locate(tomb, 152)[152]
	deny(holder)
	checkStaff(2)
	send(goldRequest(0x54, shaft, 0, pos("msf"), 3, 0))
	send(goldRequest(0x54, amulet, 0, pos("vip"), 3, 1))
	collectGamePackets(t)
	xy := pos("box")
	recipe := binary.LittleEndian.AppendUint32([]byte{0x20}, box)
	recipe = append(recipe, 0, byte(xy)|byte(xy>>16)<<4, 1)
	recipe = binary.LittleEndian.AppendUint32(recipe, shaft)
	recipe = append(recipe, 0)
	recipe = binary.LittleEndian.AppendUint32(recipe, amulet)
	send(append(recipe, 1))
	issued = nil
	for _, b := range collectGamePackets(t) {
		record(b)
	}
	checkStaff(1)
	staffID := newest()
	send(goldRequest(0x54, staffID, 3, 0, 0, 9))
	cell := pos("hst")
	if seed == 0x01403123 {
		// Pick up the completed staff before using the holder. Its cursor
		// must be cleared before the transition to Duriel's chamber.
		collectGamePackets(t)
		staff = staffID
		send(goldRequest(0x19, staff, cell&0xffff, cell>>16, 0))
	}
	interact(holder, 2, engEventQuest, 10, 0)
	if staff != 0 && staffEvents != "hold place remove " {
		t.Fatalf("staff turn-in order %q", staffEvents)
	}
	staff = 0
	checkStaff(0)
	if len(travel) == 0 || travel[0].LevelID != 73 {
		t.Fatal("missing Duriel chamber")
	}
	orb := locate(83, 404)[404]
	deny(orb)
	pos("qf1")
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "qf2", Container: 1, BodyLoc: 4, Quality: 2, ItemLevel: 1}}, nil) {
		t.Fatal("load Will")
	}
	interact(orb, 2, engEventQuest, 18, 0)
	deny(orb)
	forge := locate(107, 376, 1409)[376]
	interact(forge, 2, engEventStage, 27, 7)
	hammer := newest()
	deny(forge)
	snap, before, _, ok := d2Engine.checkpoint(555, 1, false)
	if !ok || snap.Stages[27] != 7 || snap.Completed[3]&8 != 0 {
		t.Fatal("stone placement")
	}
	for _, it := range before {
		switch it.Code {
		case "mss", "qf1", "qf2":
			t.Fatalf("retained %s", it.Code)
		}
	}
	send(goldRequest(0x56, hammer, 0, 0, pos("hfh"), 4))
	if items, _, _ := engineQueryState(555, 1); len(items) > 0 {
		for _, it := range items {
			if it.Code == "hfh" && it.Container != 1 {
				t.Fatalf("hammer equip failed %d from %v", hammer, issued)
			}
		}
	}
	interact(forge, 2, engEventQuest, 27, 0)
	deny(forge)
	snap, after, _, ok := d2Engine.checkpoint(555, 1, false)
	if !ok || snap.Completed[3]&8 == 0 || len(after) != len(before)+4 {
		t.Fatalf("forge rewards %d -> %d", len(before), len(after))
	}
	for _, it := range after {
		if it.Code == "hfh" {
			t.Fatal("retained hammer")
		}
	}
	seals := locate(108, 392, 393, 394, 395, 396)
	if seals[1243].guid != 0 {
		t.Fatal("early Diablo")
	}
	for id := uint16(392); id <= 397; id++ {
		u := seals[min(id, 396)]
		engineClientPos(555, 1, u.x, u.y)
		engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{0x13, 2, 0, 0, 0}, u.guid))
		spawns := 0
		for _, b := range collectGamePackets(t) {
			if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 243 {
				spawns++
			}
		}
		if spawns != 0 {
			t.Fatalf("seal %d spawned %d", id, spawns)
		}
	}
	summit := locate(120, 546, 547)
	for id := uint16(1540); id <= 1542; id++ {
		if summit[id].guid != 0 {
			t.Fatal("guardian before altar")
		}
	}
}

func TestQuestVendorDiscount(t *testing.T) {
	c := d2rCharacter{Name: "Discount", Level: 10, Gold: 100}
	c.Quests[4*2] = 1
	startProgressGame(t, c)
	var npc, offer uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 148 {
			npc = binary.LittleEndian.Uint32(b[1:])
			engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
		}
	}
	send := func(b []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(b)) }
	send(binary.LittleEndian.AppendUint32([]byte{0x2f}, npc))
	send(binary.LittleEndian.AppendUint32([]byte{0x38, 1, 0, 0, 0}, npc))
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9c && b[1] == 0xb {
			offer = binary.LittleEndian.Uint32(b[4:])
			break
		}
	}
	buy := make([]byte, 24)
	buy[0] = 0x32
	binary.LittleEndian.PutUint32(buy[5:], offer)
	binary.LittleEndian.PutUint32(buy[9:], npc)
	send(buy)
	s, ok := engineSnapshot(555, 1, engOpQuerySnap)
	if !ok || s.Gold != 73 {
		t.Fatalf("expected 27 gold after Cain discount, got %+v", s)
	}
}

func TestEclipseAndDifficulty(t *testing.T) {
	c := d2rCharacter{Name: "Light", Level: 40, HP: 900, MaxHP: 900}
	c.QuestStages[1][11] = 1
	c.Skills = map[uint16]uint8{36: 1}
	startProgressGame(t, c.forDifficulty(1))
	engineTickAll(555)
	engineClientWarp(555, 1, 40)
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x53 && b[9] == 1 && binary.LittleEndian.Uint32(b[5:]) == 60 {
			return
		}
	}
	t.Fatal("missing restored eclipse")
}

func TestIdleActReturn(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Return", Level: 70, MaxHP: 9999, HP: 9999})
	engineTickAll(555)
	engineClientWarp(555, 1, 40)
	for range 145 {
		engineTickAll(555)
	}
	engineClientWarp(555, 1, 1)
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 148 {
			return
		}
	}
	t.Fatal("Akara missing after regenerating a released act")
}

func TestQuickUnequipByID(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Gear", Level: 5, StarterReceived: true})
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "qui", Container: 1, BodyLoc: 3, Quality: 2, ItemLevel: 1}, {Code: "cap", Container: 1, BodyLoc: 1, Quality: 2, ItemLevel: 1}}, nil) {
		t.Fatal("load gear")
	}
	var worn []uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 6 {
			worn = append(worn, binary.LittleEndian.Uint32(b[4:]))
		}
	}
	if len(worn) < 2 {
		t.Fatal("missing equipment")
	}
	cmd := make([]byte, 21)
	cmd[0] = 0x58
	binary.LittleEndian.PutUint32(cmd[1:], worn[0])
	cmd[9] = 3
	cmd[17], cmd[19] = 5, 1
	engineClientCmd(555, 1, translateC2SUPDTo114d(cmd))
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 && binary.LittleEndian.Uint32(b[4:]) == worn[0] {
			return
		}
	}
	t.Fatal("selected gear was not moved into inventory")
}

func TestSummitWaypoint(t *testing.T) {
	for _, slot := range []int{39, 40} {
		p := gsPlayer{waypointOpen: true}
		discoverWaypoint(&p.char.Waypoints, 129)
		if p.takeWaypoint(129) {
			t.Fatal("waypoint bypassed Summit")
		}
		p.char.Quests[slot*2] = 1
		if !p.takeWaypoint(129) {
			t.Fatal("lost access", slot)
		}
	}
}

func TestSummitEncounter(t *testing.T) {
	for diff, tc := range []struct {
		level    uint64
		xp, gain uint32
	}{
		{20, 537513, 167973}, {40, 17270791, 2141263}, {60, 117772849, 12000515},
	} {
		t.Run([]string{"normal", "nightmare", "hell"}[diff], func(t *testing.T) {
			hero := d2rCharacter{Name: "Summit", Level: tc.level, XP: tc.xp, Class: 4, Strength: 60000, Dexterity: 60000, HP: 60000, MaxHP: 60000, StarterReceived: true}
			startProgressMode(t, hero, 0x01403123, byte(diff), 4)
			if !engineLoadState(555, 1, []d2rSavedItem{{Code: "gix", Container: 1, BodyLoc: 4, Quality: 2}, {Code: "tsc", Quality: 2}}, nil) {
				t.Fatal("gear")
			}
			var scroll uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 {
					scroll = binary.LittleEndian.Uint32(b[4:])
				}
			}
			engineClientWarp(555, 1, 120)
			type point struct {
				guid uint32
				x, y uint16
			}
			var altar, door point
			guardians := map[uint16]point{}
			scan := func() {
				t.Helper()
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0x51:
						obj := point{binary.LittleEndian.Uint32(b[2:]), binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])}
						switch binary.LittleEndian.Uint16(b[6:]) {
						case 546:
							altar = obj
						case 547:
							door = obj
						}
					case 0xac:
						id := binary.LittleEndian.Uint16(b[5:])
						if id >= 540 && id <= 542 {
							if guardians[id].guid != 0 {
								t.Fatal("duplicate Ancient")
							}
							guardians[id] = point{binary.LittleEndian.Uint32(b[1:]), binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])}
						}
					}
				}
			}
			scan()
			if altar.guid != 0 && door.guid == 0 {
				engineClientPos(555, 1, altar.x, altar.y)
				scan()
			}
			if len(guardians) != 0 || altar.guid == 0 || door.guid == 0 || scroll == 0 {
				t.Fatalf("before encounter altar=%v door=%v guardians=%v scroll=%d", altar, door, guardians, scroll)
			}
			use := func(o point) {
				standNear(t, 555, 1, 120, o.x, o.y, 5)
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x41, o.guid, 0, 0)))
			}
			use(door)
			if _, rooms, _ := engineTickAll(555); len(rooms) != 0 {
				t.Fatal("premature Keep access")
			}
			use(altar)
			use(altar)
			scan()
			if len(guardians) != 3 {
				t.Fatalf("spawn %v", guardians)
			}
			first := guardians[540].guid
			engineClientCmd(555, 1, goldRequest(0x20, scroll, 0, 0))
			clear(guardians)
			scan()
			use(altar)
			scan()
			if len(guardians) != 3 || guardians[540].guid == first {
				t.Fatalf("portal failed to reset %v", guardians)
			}
			// Party allies in range get an independent quest award. Include
			// a low-level ally, a prior winner and an unrelated bystander.
			engineParty(555, 1, 1)
			for conn := uint32(2); conn <= 5; conn++ {
				ally := hero
				ally.Name = []string{"Ally", "Young", "Veteran", "Solo"}[conn-2]
				if conn == 3 {
					ally.Level--
					ally.XP = 0
				}
				if conn == 4 {
					ally.Quests[78] = 1
				}
				if _, ok := engineAddClient(555, conn, ally); !ok {
					t.Fatal("party join")
				}
				if conn != 5 {
					engineParty(555, conn, 1)
				}
				engineClientWarp(555, conn, 120)
				engineClientPos(555, conn, altar.x, altar.y)
			}
			// Give each swing time to recover and collect quest events on every tick.
			var awards int
			for frame := 0; frame < 150 && awards == 0; frame++ {
				id := uint16(540 + frame%3)
				g := guardians[id]
				engineClientPos(555, 1, g.x+1, g.y)
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(6, 1, g.guid)))
				packets, _, events := engineTickAll(555)
				// Follow the position seen by the attacker. An Ancient can
				// walk or leap away from the original assignment during combat.
				for _, pkt := range packets {
					if pkt.ConnID != 1 {
						continue
					}
					for _, b := range splitGamePackets(t, []engineS2C{pkt}) {
						var guid uint32
						switch b[0] {
						case 0x67:
							guid = binary.LittleEndian.Uint32(b[1:])
						case 0x15:
							if b[1] != 1 {
								continue
							}
							guid = binary.LittleEndian.Uint32(b[2:])
						default:
							continue
						}
						for class, guardian := range guardians {
							if guardian.guid == guid {
								guardian.x = binary.LittleEndian.Uint16(b[6:])
								guardian.y = binary.LittleEndian.Uint16(b[8:])
								guardians[class] = guardian
							}
						}
					}
				}
				for _, ev := range events {
					if ev.Kind == engEventQuest && ev.Arg1 == 39 {
						awards++
					}
				}
			}
			s, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || s.XP != tc.xp+tc.gain || s.Completed[4]&128 == 0 || s.Level != tc.level+1 || s.StatPts != 5 || s.SkillPts != 1 || awards != 2 {
				t.Fatalf("reward %+v awards %d", s, awards)
			}
			for conn := uint32(2); conn <= 5; conn++ {
				ally, ok := engineSnapshot(555, conn, engOpQuerySnap)
				if !ok || (ally.Completed[4]&128 != 0) != (conn == 2 || conn == 4) || (conn == 2 && ally.XP != s.XP) || (conn == 3 && ally.XP != 0) || (conn >= 4 && ally.XP != tc.xp) {
					t.Fatalf("party %d %+v", conn, ally)
				}
			}
			engineClientWarp(555, 3, 129)
			if _, rooms, _ := engineTickAll(555); len(rooms) != 0 {
				t.Fatal("underlevel waypoint bypass")
			}
			clear(guardians)
			use(altar)
			scan()
			if len(guardians) != 0 {
				t.Fatal("duplicate encounter")
			}
			use(door)
			if _, rooms, _ := engineTickAll(555); len(rooms) == 0 || rooms[0].LevelID != 128 {
				t.Fatal("Keep locked")
			}
			t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
			resetCharacters()
			defer resetCharacters()
			saved, _ := addCharacter("summit", hero)
			snap, items, merc, ok := d2Engine.checkpoint(555, 1, true)
			if !ok || !saveCharacterSnapshot("summit", saved.ID, snap, 0, &items, merc, byte(diff)) {
				t.Fatal("save")
			}
			resetCharacters()
			loadCharacters()
			saved, _ = findCharacter("summit", saved.ID)
			view := saved.forDifficulty(byte(diff))
			if view.Quests[78]&1 == 0 || saved.forDifficulty(byte((diff + 1) % 3)).Quests[78]&1 != 0 || view.XP != s.XP {
				t.Fatal("saved quest or XP")
			}
			if _, ok := engineAddClient(555, 1, view); !ok {
				t.Fatal("rejoin")
			}
			engineTickAll(555)
			engineClientWarp(555, 1, 129)
			if _, rooms, _ := engineTickAll(555); len(rooms) == 0 || rooms[0].LevelID != 129 {
				t.Fatal("Keep locked after rejoin")
			}

		})
	}
}

func TestSummitAttacks(t *testing.T) {
	hero := d2rCharacter{Name: "Summit", Level: 80, Class: 4, HP: 30000, MaxHP: 30000, StarterReceived: true}
	startProgressMode(t, hero, 0x01403123, 0, 4)
	engineClientWarp(555, 1, 120)
	var altar uint32
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 546 {
			altar = binary.LittleEndian.Uint32(b[2:])
			x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
		}
	}
	if altar == 0 {
		t.Fatal("missing altar")
	}
	standNear(t, 555, 1, 120, x, y, 5)
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x41, altar, 0, 0)))
	classes := map[uint32]uint16{}
	var spin, leap, shout, axe, spinning bool
	for frame := 0; frame < 600; frame++ {
		for _, raw := range collectGamePackets(t) {
			if raw[0] == 0xac {
				classes[binary.LittleEndian.Uint32(raw[1:])] = binary.LittleEndian.Uint16(raw[5:])
				continue
			}
			b := translateS2C114dToUPD(raw, 1, false)
			if len(b) < 7 {
				continue
			}
			switch b[0] {
			case 0x4d:
				if b[1] != 1 {
					continue
				}
				cls := classes[binary.LittleEndian.Uint32(b[2:])]
				skill := binary.LittleEndian.Uint32(b[6:])
				spin = spin || cls == 540 && skill == 151 && b[10] == 15
				leap = leap || cls == 542 && skill == 143 && b[10] == 5
			case 0xa7:
				if len(b) != 8 {
					t.Fatalf("bad state %x", b)
				}
				cls := classes[binary.LittleEndian.Uint32(b[4:])]
				state := binary.LittleEndian.Uint16(b[2:])
				shout = shout || cls == 541 && state == 26
				spinning = spinning || cls == 540 && state == 174
			case 0x6c:
				axe = axe || classes[binary.LittleEndian.Uint32(b[1:])] == 541 && b[5] == 10
			}
		}
		if spin && leap && shout && axe && spinning {
			return
		}
		if frame%70 == 69 {
			off := [4][2]int{{10, 0}, {0, -10}, {-10, 0}, {0, 10}}[(frame/70)%4]
			standNear(t, 555, 1, 120, uint16(int(x)+off[0]), uint16(int(y)+off[1]), 6)
		}
	}
	t.Fatalf("guardians %v spin=%t leap=%t shout=%t axe=%t spinning=%t", classes, spin, leap, shout, axe, spinning)
}

func TestBaalTaunt(t *testing.T) {
	for diff, area := range []uint16{128, 129, 130} {
		t.Run([]string{"normal", "nightmare", "hell"}[diff], func(t *testing.T) {
			hero := d2rCharacter{Name: "Keeper", Level: 90, HP: 60000, MaxHP: 60000, StarterReceived: true}
			hero.Quests[39*2] = 1
			startProgressMode(t, hero, 0x01403123, byte(diff), 4)
			engineClientWarp(555, 1, area)
			var actor uint32
			var pos uint32
			start := -1
			for frame := 0; frame < 640; frame++ {
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0xac:
						if binary.LittleEndian.Uint16(b[5:]) != 545 {
							continue
						}
						if actor != 0 || frame < 250 {
							t.Fatalf("duplicate or premature taunt %x at %d", b, frame)
						}
						actor = binary.LittleEndian.Uint32(b[1:])
						pos = binary.LittleEndian.Uint32(b[7:])
					case 0x4d:
						if binary.LittleEndian.Uint32(b[6:]) != 284 {
							continue
						}
						if actor == 0 || start != -1 || binary.LittleEndian.Uint32(b[2:]) != actor || b[10] != []byte{1, 4, 8}[diff] || binary.LittleEndian.Uint32(b[11:]) != pos || binary.LittleEndian.Uint32(b[15:]) != pos {
							t.Fatalf("bad taunt %x", b)
						}
						if len(translateS2C114dToUPD(b, 1, false)) != 21 {
							t.Fatal("taunt dropped")
						}
						if len(translateS2C114dToUPDGuarded(b, 1, false, func(x, y uint16) ([]byte, bool) { return nil, false })) != 0 {
							t.Fatal("unloaded room")
						}
						bad := append([]byte(nil), b...)
						bad[11] ^= 1
						if len(translateS2C114dToUPD(bad, 1, false)) != 0 {
							t.Fatal("moving taunt")
						}
						start = frame
					case 0x0a:
						if actor != 0 && b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == actor {
							if start < 0 || frame-start != 75 || len(translateS2C114dToUPD(b, 1, false)) != 6 {
								t.Fatalf("removal at %d after %d", frame, start)
							}
							return
						}
					}
				}
			}
			t.Fatalf("missing taunt or cleanup in %d actor=%d cast=%d", area, actor, start)
		})
	}
}
