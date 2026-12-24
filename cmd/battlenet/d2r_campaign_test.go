package main

import (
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
	startProgressGame(t, d2rCharacter{Name: "Recover", Class: 1, Level: 1, HP: 1, MaxHP: 40, StarterReceived: true})
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "qui", Container: 1, BodyLoc: 3, Quality: 2, ItemLevel: 1}}, nil) {
		t.Fatal("load")
	}
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	var px, py uint16
	dead := false
	for i := 0; i < 300 && !dead; i++ {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0xac && px == 0 {
				px = binary.LittleEndian.Uint16(b[7:]) + 1
				py = binary.LittleEndian.Uint16(b[9:])
				engineClientPos(555, 1, px, py)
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
	engineClientHeal(555, 1)
	engineClientWarp(555, 1, 1)
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 6 {
			t.Fatal("premature equip")
		}
	}
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 1 || items[0].Container != 1 {
		t.Fatal("gear lost on save")
	}
	engineClientWarp(555, 1, 2)
	engineTickAll(555)
	engineClientPos(555, 1, px, py)
	restored := 0
	for i := 0; i < 3; i++ {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9d && b[1] == 6 {
				restored++
			}
		}
	}
	if restored != 1 {
		t.Fatalf("restored %d times", restored)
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
	startProgressGameSeed(t, d2rCharacter{Name: "Journey", Level: 70, MaxHP: 9999, HP: 9999}, seed)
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
	interact := func(u unit, kind byte, want byte, slot, bits uint32) {
		t.Helper()
		engineClientPos(555, 1, u.x, u.y)
		engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{0x13, kind, 0, 0, 0}, u.guid))
		_, next, events := engineTickAll(555)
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
	interact(locate(28, 108)[108], 2, engEventStage, 3, 1)
	interact(locate(1, 1154)[1154], 1, engEventQuest, 3, 0)
	chest := locate(60, 354)[354]
	interact(chest, 2, engEventStage, 10, 1)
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
	interact(locate(61, 149)[149], 2, engEventStage, 10, 7)
	checkStaff := func(want int) {
		t.Helper()
		snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
		if !ok || snap.Stages[10] != 7 || (snap.Completed[1]&4 != 0) != (want == 0) {
			t.Fatalf("staff state %+v", snap)
		}
		n := 0
		for _, it := range items {
			if it.Code == "msf" || it.Code == "vip" {
				n++
			}
		}
		if n != want {
			t.Fatalf("staff components %d, want %d", n, want)
		}
	}
	checkStaff(2)
	interact(locate(tomb, 152)[152], 2, engEventQuest, 10, 0)
	checkStaff(0)
	if len(travel) == 0 || travel[0].LevelID != 73 {
		t.Fatal("missing Duriel chamber")
	}
	locate(107, 376, 1409)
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
		if (spawns == 1) != (id == 396) || spawns > 1 {
			t.Fatalf("seal %d spawned %d", id, spawns)
		}
	}
	locate(120, 1540, 1541, 1542)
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
	cmd[9] = 12
	cmd[17], cmd[19] = 5, 1
	engineClientCmd(555, 1, translateC2SUPDTo114d(cmd))
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 && binary.LittleEndian.Uint32(b[4:]) == worn[0] {
			return
		}
	}
	t.Fatal("selected gear was not moved into inventory")
}
