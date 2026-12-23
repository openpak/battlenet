package main

import (
	"encoding/binary"
	"os"
	"testing"
)

func TestWaypointProgress(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
	resetCharacters()
	defer resetCharacters()
	c, _ := addCharacter("test", d2rCharacter{Name: "Hero", Gold: 1700, XP: 12345, StatPts: 4, SkillPts: 2})
	p := gsPlayer{char: c, waypointOpen: true}
	if p.takeWaypoint(3) || p.takeWaypoint(2) {
		t.Fatal("unvisited or non-waypoint destination")
	}
	if !discoverWaypoint(&p.char.Waypoints, 3) || !p.takeWaypoint(3) || p.takeWaypoint(3) {
		t.Fatal("activation must permit exactly one trip")
	}
	saveWaypoints("test", c.ID, p.char.Waypoints)
	updateCharacterProgress("test", c.ID, &charSnapshot{CurrentAct: 1}, 0)
	after, _ := findCharacter("test", c.ID)
	if after.Gold != 1700 || after.XP != 12345 || after.StatPts != 4 || after.SkillPts != 2 || after.Waypoints[2]&2 == 0 {
		t.Fatalf("progress lost: %+v", after)
	}
}

func startProgressGame(t *testing.T, c d2rCharacter) {
	t.Helper()
	dir := os.Getenv("BATTLENET_D2_DATA_DIR")
	if dir == "" {
		t.Skip("requires engine tables")
	}
	proc := &d2EngineProc{binPath: resolveEngineBin(), dataDir: dir}
	if err := proc.spawnLocked(); err != nil {
		t.Fatal(err)
	}
	prev := d2Engine
	d2Engine = proc
	t.Cleanup(func() { proc.close(); d2Engine = prev })
	if !engineCreateGame(555, 0x01403123, 0, 0) {
		t.Fatal("create")
	}
	if _, ok := engineAddClient(555, 1, c); !ok {
		t.Fatal("add")
	}
}

func TestCombatAndDeath(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Hero", Level: 1, Class: 1, HP: 1, MaxHP: 40})
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	counts := map[byte]int{}
	placed := false
	for i := 0; i < 500; i++ {
		pkts, _, _ := engineTickAll(555)
		for _, p := range pkts {
			for b := p.Raw114d; len(b) > 0; {
				n := s2cPacketLen114d(b)
				if n <= 0 || n > len(b) {
					t.Fatalf("cannot parse tick %d %x len %d", i, b[0], len(b))
				}
				counts[b[0]]++
				if b[0] == 0xac && !placed {
					engineClientPos(555, 1, uint16(readBitsLE(b, 56, 16))+1, uint16(readBitsLE(b, 72, 16)))
					placed = true
				}
				if b[0] == 0x0d && b[6] != 0 {
					t.Fatalf("unexpected player mode %x", b[:n])
				}
				b = b[n:]
			}
		}
	}
	t.Logf("opcode counts %v", counts)
	if counts[0x67] == 0 || counts[0x6c] == 0 || counts[0x2c] == 0 || counts[0x0d] != 1 {
		t.Error("expected walk, attack and a single death")
	}
	s, ok := engineRemoveClient(555, 1)
	if !ok || s.HP != 0 {
		t.Fatalf("dead player snapshot %+v", s)
	}
}

func TestSkillSpendAndItemDrop(t *testing.T) {
	c := d2rCharacter{Name: "Hero", Class: 1, SkillPts: 2, Level: 5, Gold: 1700}
	startProgressGame(t, c)
	if !engineLoadState(555, 1, nil, nil) {
		t.Fatal("load")
	}
	pkts, _, _ := engineTickAll(555)
	var guid uint32
	for _, p := range pkts {
		for b := p.Raw114d; len(b) > 0; {
			n := s2cPacketLen114d(b)
			if n <= 0 || n > len(b) {
				t.Fatal("bad frame")
			}
			if b[0] == 0x9d {
				guid = binary.LittleEndian.Uint32(b[4:])
			}
			b = b[n:]
		}
	}
	if guid == 0 {
		t.Fatal("missing starter tome")
	}
	drop := binary.LittleEndian.AppendUint32([]byte{0x17}, guid)
	engineClientCmd(555, 1, translateC2SUPDTo114d(drop))
	engineClientCmd(555, 1, translateC2SUPDTo114d(drop))
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 0 {
		t.Fatalf("drop: %+v", items)
	}
	engineTickAll(555)
	pick := binary.LittleEndian.AppendUint32([]byte{0x16, 4, 0, 0, 0}, guid)
	engineClientCmd(555, 1, append(pick, 0, 0, 0, 0))
	items, _, ok = engineQueryState(555, 1)
	if !ok || len(items) != 1 || items[0].Quantity != 20 {
		t.Fatalf("pickup: %+v", items)
	}
	engineClientWarp(555, 1, 2)
	p := gsPlayer{world: &gsWorld{gameID: 555}, connID: 1, char: c, class: 1, out: make(chan []byte, 2)}
	p.learnSkill(36, true)
	_, rooms, _ := engineTickAll(555)
	if len(rooms) == 0 {
		t.Fatal("lost warp before stat reply")
	}
	snap, ok := engineRemoveClient(555, 1)
	if !ok || snap.SkillPts != 1 || snap.Gold != 1700 || p.char.Skills[36] != 1 {
		t.Fatalf("exit %+v skills %v", snap, p.char.Skills)
	}
}

func collectGamePackets(t *testing.T) [][]byte {
	t.Helper()
	var result [][]byte
	pkts, _, _ := engineTickAll(555)
	for _, p := range pkts {
		for b := p.Raw114d; len(b) > 0; {
			n := s2cPacketLen114d(b)
			if n <= 0 || n > len(b) {
				t.Fatalf("bad engine packet %#x (%d bytes)", b[0], len(b))
			}
			result = append(result, b[:n])
			b = b[n:]
		}
	}
	return result
}

func TestVendorPurchaseAndSale(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Buyer", Level: 5, Gold: 1700})
	var npc uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 148 {
			npc = binary.LittleEndian.Uint32(b[1:])
		}
	}
	if npc == 0 {
		t.Fatal("no Akara")
	}
	send := func(raw []byte) {
		t.Helper()
		cmd := translateC2SUPDTo114d(raw)
		if cmd == nil {
			t.Fatalf("untranslated %x", raw)
		}
		engineClientCmd(555, 1, cmd)
	}
	send(binary.LittleEndian.AppendUint32([]byte{0x2f}, npc))
	send(binary.LittleEndian.AppendUint32([]byte{0x38, 1, 0, 0, 0}, npc))
	var offer uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9c && b[1] == 0xb && offer == 0 {
			offer = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if offer == 0 {
		t.Fatal("no supply offer")
	}
	trade := make([]byte, 24)
	trade[0] = 0x32
	binary.LittleEndian.PutUint32(trade[5:], offer)
	binary.LittleEndian.PutUint32(trade[9:], npc)
	send(trade)
	var owned uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			owned = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if owned == 0 {
		t.Fatal("purchase failed")
	}
	trade[0] = 0x33
	binary.LittleEndian.PutUint32(trade[5:], owned)
	send(trade)
	send(trade)
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 0 {
		t.Fatal("item still present after sale")
	}
	s, ok := engineRemoveClient(555, 1)
	if !ok || s.Gold != 1685 {
		t.Fatalf("want 1700-30+15, got %+v", s)
	}
}

func TestLadderSeasonIsolation(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
	resetCharacters()
	defer resetCharacters()
	t.Setenv("BATTLENET_D2_SEASON", "1")
	addCharacter("one", d2rCharacter{Name: "Before", Flags: 0x40})
	t.Setenv("BATTLENET_D2_SEASON", "2")
	addCharacter("two", d2rCharacter{Name: "After", Flags: 0x40})
	if rows := rankedLadderEntries("d2r~seasonid-2"); len(rows) != 1 || rows[0].Char.Name != "After" {
		t.Fatalf("cross-season entries %+v", rows)
	}
	if data := handleBGSLeaderboardRPC(16, pbBytes(1, []byte("d2r~seasonid-2"))); len(data) > 0 {
		t.Fatal("unknown club got global ranks")
	}
}

func TestRepairAndRevival(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Test", Class: 1, Level: 5, Gold: 50})
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "qui", Quality: 2, Container: 1, BodyLoc: 3, ItemLevel: 1, Wear: 4}}, &d2rMerc{Kind: 271, Level: 5, NameID: 3411}) {
		t.Fatal("load")
	}
	var charsi, kashya uint32
	for _, b := range collectGamePackets(t) {
		if b[0] != 0xac {
			continue
		}
		switch binary.LittleEndian.Uint16(b[5:]) {
		case 154:
			charsi = binary.LittleEndian.Uint32(b[1:])
		case 150:
			kashya = binary.LittleEndian.Uint32(b[1:])
		}
	}
	if charsi == 0 || kashya == 0 {
		t.Fatal("no smith or captain")
	}
	send := func(raw []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(raw)) }
	talk := func(id uint32) { send(binary.LittleEndian.AppendUint32([]byte{0x2f}, id)) }
	talk(charsi)
	repair := make([]byte, 16)
	repair[0] = 0x35
	binary.LittleEndian.PutUint32(repair[4:], charsi)
	binary.LittleEndian.PutUint32(repair[12:], 0xffffffff)
	send(repair)
	send(repair)
	talk(kashya)
	send(binary.LittleEndian.AppendUint32([]byte{0x62}, kashya))
	items, merc, ok := engineQueryState(555, 1)
	if !ok || len(items) == 0 || merc == nil || merc.Alive {
		t.Fatalf("free revive or missing state %+v", merc)
	}
	for _, item := range items {
		if item.Wear != 0 {
			t.Fatalf("wear persisted after repair %+v", item)
		}
	}
	s, ok := engineRemoveClient(555, 1)
	if !ok || s.Gold != 46 {
		t.Fatalf("wrong repair charge %+v", s)
	}
}

func TestSkillPrerequisites(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Test", Class: 1, Level: 30, SkillPts: 5})
	if snap, ok := engineClientStat(555, 1, 0x8000|47, 1); !ok || snap.SkillPts != 5 {
		t.Fatalf("learned Fire Ball without Fire Bolt %+v", snap)
	}
	if canTrain(4, 36, 30, 0) || canTrain(1, 36, 1, 1) {
		t.Fatal("invalid class or rank")
	}
}

func TestMovementBatch(t *testing.T) {
	b := make([]byte, 26)
	b[0], b[20] = 0x67, 1
	b = append(b, 0x2c, 1, 2, 0, 0, 0, 3, 0)
	if got := translateS2C114dToUPD(b, 1, false); len(got) != len(b) || got[26] != 0x2c {
		t.Fatalf("lost trailing sound: %x", got)
	}
	if got := translateS2C114dToUPD(b[:25], 1, false); len(got) != 0 {
		t.Fatalf("forwarded incomplete movement: %x", got)
	}
}

func TestRejectInvalidLoad(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Load", Level: 1})
	if engineLoadState(555, 2, nil, nil) || engineLoadState(555, 1, make([]d2rSavedItem, 513), nil) {
		t.Fatal("missing client or truncated inventory accepted")
	}
}

func TestLateSendAfterLeave(t *testing.T) {
	p := &gsPlayer{world: &gsWorld{}, out: make(chan []byte, 1)}
	p.leave()
	p.send([]byte{1})
	if _, ok := <-p.out; ok {
		t.Fatal("late packet")
	}
}

func TestNearbyPartyKillCredit(t *testing.T) {
	c := d2rCharacter{Name: "Hero", Level: 1, Class: 4, Strength: 150, HP: 500, MaxHP: 500}
	startProgressGame(t, c)
	for id := uint32(2); id <= 3; id++ {
		c.Name = []string{"", "", "Ally", "Other"}[id]
		if _, ok := engineAddClient(555, id, c); !ok {
			t.Fatal("join")
		}
	}
	engineParty(555, 1, 1)
	engineParty(555, 2, 1)
	engineTickAll(555)
	for id := uint32(1); id <= 3; id++ {
		engineClientWarp(555, id, 2)
	}
	var target uint32
	for i := 0; i < 200; i++ {
		pkts, _, events := engineTickAll(555)
		if len(events) > 0 {
			s, _ := engineSnapshot(555, 1, engOpQuerySnap)
			if s != nil && s.XP > 0 {
				break
			}
		}
		for _, p := range pkts {
			if p.ConnID != 1 || target != 0 {
				continue
			}
			for b := p.Raw114d; len(b) > 0; {
				n := s2cPacketLen114d(b)
				if n <= 0 || n > len(b) {
					t.Fatal("packet")
				}
				if b[0] == 0xac {
					target = binary.LittleEndian.Uint32(b[1:])
					for id := uint32(1); id <= 3; id++ {
						engineClientPos(555, id, uint16(readBitsLE(b, 56, 16))+uint16(id), uint16(readBitsLE(b, 72, 16)))
					}
					break
				}
				b = b[n:]
			}
		}
		if target != 0 {
			engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{6, 1, 0, 0, 0}, target))
		}
	}
	for id := uint32(1); id <= 3; id++ {
		s, ok := engineSnapshot(555, id, engOpQuerySnap)
		if !ok || (s.XP > 0) != (id != 3) {
			t.Errorf("client %d target %d snapshot %+v", id, target, s)
		}
	}
}
