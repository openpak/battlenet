package main

import (
	"encoding/binary"
	"testing"
)

func TestQuestServiceFlags(t *testing.T) {
	c := d2rCharacter{}
	c.HigherQuests[0][70] = 1
	c.QuestStages[0][35] = 128
	c = c.forDifficulty(1)
	if c.clientQuests()[70] != 2 || c.Quests[70] != 1 {
		t.Fatal("pending reward")
	}
	c.QuestStages[1][35] = 128
	if c.clientQuests()[70] != 1 {
		t.Fatal("spent reward")
	}
	for _, size := range []int{1, 20, 22} {
		b := make([]byte, size)
		b[0] = 0x2e
		if translateC2SUPDTo114d(b) != nil {
			t.Fatal("invalid packet length")
		}
	}
}

func TestQuestService(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		npc                      uint16
		service                  uint32
		slot, act, ilvl, sockets byte
	}{
		{"imbue", 154, 1, 3, 0, 25, 0},
		{"socket25", 511, 2, 35, 4, 25, 3},
		{"socket26", 511, 2, 35, 4, 26, 4},
		{"socket40", 511, 2, 35, 4, 40, 4},
		{"socket41", 511, 2, 35, 4, 41, 6},
		{"personalize", 512, 3, 38, 4, 25, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Raven", Level: 32, Flags: 32, StarterReceived: true}
			hero.Quests[tc.slot*2] = 1
			if tc.service == 3 {
				hero.Quests[74] = 1
				hero.QuestStages[0][37] = 128 // Anya’s rescue reward already collected.
			}
			join := startProgressMode(t, hero, 0x01403123, 0, tc.act)
			var npc uint32
			var x, y uint16
			for i := -1; i < len(join.Rooms) && npc == 0; i++ {
				if i >= 0 {
					r := join.Rooms[i]
					engineClientPos(555, 1, r.TileX*5+uint16(r.TileW)*2, r.TileY*5+uint16(r.TileH)*2)
				}
				for _, b := range collectGamePackets(t) {
					if b[0] == 0xac && tc.act == 4 {
						id := binary.LittleEndian.Uint16(b[5:])
						if (tc.service == 2 && id == 512) || (tc.service == 3 && id == 514) {
							t.Fatalf("unexpected town NPC %d", id)
						}
					}
					if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == tc.npc {
						npc = binary.LittleEndian.Uint32(b[1:])
						x = binary.LittleEndian.Uint16(b[7:])
						y = binary.LittleEndian.Uint16(b[9:])
					}
				}
			}
			if npc == 0 {
				t.Fatal("missing NPC")
			}
			gear := []d2rSavedItem{{Code: "crs", Quality: 2, ItemLevel: tc.ilvl, Ethereal: true}, {Code: "cap", X: 3, Quality: 2, ItemLevel: 10}}
			if !engineLoadState(555, 1, gear, nil) {
				t.Fatal("load")
			}
			var ids []uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 {
					ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
				}
			}
			if len(ids) != 2 {
				t.Fatal(ids)
			}
			send := func(op byte, words ...uint32) {
				cmd := translateC2SUPDTo114d(goldRequest(op, words...))
				if cmd == nil {
					t.Fatal("untranslated")
				}
				engineClientCmd(555, 1, cmd)
			}
			submit := func(id uint32) { send(0x2e, tc.service, npc, id, 0, 0) }
			submit(ids[0])
			standNear(t, 555, 1, join.LevelID, x+1, y, 8)
			send(0x2f, npc)
			send(0x2e, tc.service+1, npc, ids[0], 0, 0)
			send(0x2e, tc.service, npc, ids[0], 1, 65535)
			submit(ids[0] + 300)
			standAwayFromNPC(t, join.LevelID, x, y)
			submit(ids[0])
			if snap, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || snap.Stages[tc.slot]&128 != 0 {
				t.Fatal("invalid service spent reward")
			}
			standNear(t, 555, 1, join.LevelID, x+1, y, 8)
			if tc.service == 1 {
				send(0x2e, tc.service, npc, ids[0], 1, 6)
			} else {
				submit(ids[0])
			}
			submit(ids[1])
			snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
			if !ok || len(items) != 2 || snap.Stages[tc.slot]&128 == 0 {
				t.Fatal("missing service result")
			}
			got := items[0]
			if !got.Ethereal || got.Code != "crs" || got.Sockets != tc.sockets || items[1].Quality != 2 || items[1].Sockets != 0 || items[1].Personalized != "" {
				t.Fatalf("bad result %s sockets %d quality %d", got.Code, got.Sockets, got.Quality)
			}
			if tc.service == 1 && (got.Quality != 6 || got.ItemLevel != 36 || got.ItemSeed == 0 || got.X != 6) {
				t.Fatal("rare roll")
			}
			if tc.service == 3 {
				if got.Personalized != "Raven" {
					t.Fatal("missing name")
				}
				found := false
				for _, b := range collectGamePackets(t) {
					if b[0] != 0x9d || b[1] != 4 || binary.LittleEndian.Uint32(b[4:]) != ids[0] {
						continue
					}
					if readBitsLE(b[13:], 24, 1) != 1 {
						t.Fatal("personalization flag")
					}
					for i, ch := range []byte("Raven\x00") {
						if readBitsLE(b[13:], 108+i*8, 8) != uint32(ch) {
							t.Fatal("name encoding")
						}
					}
					found = true
				}
				if !found {
					t.Fatal("no item update")
				}
			}
			if _, ok := engineRemoveClient(555, 1); !ok {
				t.Fatal("leave")
			}
			hero.QuestStages[0] = snap.Stages
			if _, ok := engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, items, nil) {
				t.Fatal("rejoin")
			}
			again, _, ok := engineQueryState(555, 1)
			if !ok || len(again) != 2 || again[0] != got {
				t.Fatal("item changed after reload")
			}
			if s, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || s.Stages[tc.slot]&128 == 0 {
				t.Fatal("reward reset on reload")
			}
		})
	}
}

func TestNPCTravel(t *testing.T) {
	for _, tc := range []struct {
		name             string
		act              byte
		npc, dest        uint16
		completion       byte
		classic, blocked bool
	}{
		{"east", 0, 155, 40, 6, true, false},
		{"west", 1, 175, 1, 0, true, false},
		{"sail", 1, 210, 75, 14, false, false},
		{"return", 2, 264, 40, 0, false, false},
		{"harrogath", 3, 367, 109, 26, false, false},
		{"classic", 3, 367, 109, 26, true, true},
		{"beforeAndariel", 0, 155, 40, 0, false, true},
		{"beforeDuriel", 1, 210, 75, 0, false, true},
		{"beforeDiablo", 3, 367, 109, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := d2rCharacter{Name: "Travel", Level: 32, StarterReceived: true}
			if !tc.classic {
				c.Flags = 32
			}
			if tc.completion != 0 {
				c.Quests[tc.completion*2] = 1
			}
			join := startProgressMode(t, c, 0x01403123, 0, tc.act)
			var id uint32
			var x, y uint16
			for i := -1; i < len(join.Rooms) && id == 0; i++ {
				if i >= 0 {
					r := join.Rooms[i]
					if uint16(r.Area) != join.LevelID {
						continue
					}
					engineClientPos(555, 1, r.TileX*5+uint16(r.TileW)*2, r.TileY*5+uint16(r.TileH)*2)
				}
				for _, b := range collectGamePackets(t) {
					if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == tc.npc {
						id = binary.LittleEndian.Uint32(b[1:])
						x = binary.LittleEndian.Uint16(b[7:])
						y = binary.LittleEndian.Uint16(b[9:])
					}
				}
			}
			if id == 0 {
				t.Fatalf("missing NPC %d in %d", tc.npc, join.LevelID)
			}
			send := func(op byte, v ...uint32) {
				cmd := translateC2SUPDTo114d(goldRequest(op, v...))
				if cmd == nil {
					t.Fatalf("untranslated %x", op)
				}
				engineClientCmd(555, 1, cmd)
			}
			trip := func() { send(0x37, id, uint32(tc.dest)) }
			talk := func() { send(0x2f, id); send(0x30, id) }
			standNear(t, 555, 1, join.LevelID, x+1, y, 8)
			trip()
			talk()
			send(0x37, id, uint32(tc.dest)+65536)
			trip()
			talk()
			standAwayFromNPC(t, join.LevelID, x, y)
			trip()
			standNear(t, 555, 1, join.LevelID, x+1, y, 8)
			if _, lr, _ := engineTickAll(555); len(lr) != 0 {
				t.Fatal("invalid route or remote transit")
			}
			if tc.name == "east" {
				talk()
				for range 51 {
					engineTickAll(555)
				}
				trip()
				if _, lr, _ := engineTickAll(555); len(lr) != 0 {
					t.Fatal("expired travel request")
				}
			}
			talk()
			trip()
			trip()
			_, lr, _ := engineTickAll(555)
			if tc.blocked {
				if len(lr) != 0 {
					t.Fatal("locked route")
				}
				return
			}
			if len(lr) != 1 || lr[0].LevelID != tc.dest || len(lr[0].Rooms) == 0 {
				t.Fatalf("expected one arrival in %d, received %d room sets", tc.dest, len(lr))
			}
			s, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || s.CurrentAct != lr[0].Act || s.CurrentAct == tc.act {
				t.Fatal("act snapshot")
			}
		})
	}
}

func talkToRewardNPC(t *testing.T, join *engineJoinResult, id uint16) uint32 {
	t.Helper()
	for i := -1; i < len(join.Rooms); i++ {
		if i >= 0 {
			r := join.Rooms[i]
			engineClientPos(555, 1, r.TileX*5+uint16(r.TileW)*2, r.TileY*5+uint16(r.TileH)*2)
		}
		for _, b := range collectGamePackets(t) {
			if b[0] != 0xac || binary.LittleEndian.Uint16(b[5:]) != id {
				continue
			}
			guid := binary.LittleEndian.Uint32(b[1:])
			standNear(t, 555, 1, join.LevelID, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]), 8)
			for range 2 {
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x2f, guid)))
			}
			return guid
		}
	}
	t.Fatal("missing NPC", id)
	return 0
}

func TestTownRewards(t *testing.T) {
	talk := talkToRewardNPC
	for _, mode := range []string{"locked", "free", "revivable"} {
		t.Run(mode, func(t *testing.T) {
			hero := d2rCharacter{Name: "Burial", Level: 8, Gold: 5000, StarterReceived: true}
			if mode != "locked" {
				hero.Quests[4] = 1
			}
			join := startProgressMode(t, hero, 0x01403123, 0, 0)
			if mode == "revivable" && !engineLoadState(555, 1, nil, &d2rMerc{Kind: 338, Level: 7, NameID: 1019, HireID: 1019}) {
				t.Fatal("load")
			}
			npc := talk(t, join, 150)
			if mode == "locked" {
				engineClientCmd(555, 1, goldRequest(0x36, npc, 3411))
			}
			snap, _, merc, ok := d2Engine.checkpoint(555, 1, false)
			if !ok || snap.Gold != 5000 || (snap.Stages[2]&128 != 0) != (mode != "locked") {
				t.Fatal("claim or price")
			}
			switch mode {
			case "locked":
				if merc != nil {
					t.Fatal("premature hire")
				}
			case "free":
				if merc == nil || merc.Kind != 271 || !merc.Alive || merc.Level != 8 {
					t.Fatal("no free rogue")
				}
			case "revivable":
				if merc == nil || merc.Kind != 338 || merc.Alive {
					t.Fatal("lost mercenary")
				}
			}
		})
	}
	for class, prefix := range []string{"am", "ob", "ne", "pa", "ba", "dr", "claw"} {
		t.Run(prefix, func(t *testing.T) {
			hero := d2rCharacter{Name: "Rescue", Level: 40, Class: uint64(class), StarterReceived: true}
			hero.Quests[74] = 1
			join := startProgressMode(t, hero, 0x01403123, 0, 4)
			talk(t, join, 512)
			snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
			if !ok || snap.Stages[37]&128 == 0 || len(items) != 1 || items[0].Quality != 6 || items[0].ItemSeed == 0 {
				t.Fatal("rare reward missing or duplicated", items)
			}
			code := items[0].Code
			if class == 6 {
				switch code {
				case "ktr", "wrb", "axf", "ces", "clw", "btl", "skr", "9ar", "9wb", "9xf", "9cs", "9lw", "9tw", "9qr":
				default:
					t.Fatal("expected claw", code)
				}
			} else if len(code) != 3 || code[:2] != prefix {
				t.Fatal("wrong class", code)
			}
			if _, ok := engineRemoveClient(555, 1); !ok {
				t.Fatal("leave")
			}
			hero.QuestStages[0] = snap.Stages
			join, ok = engineAddClient(555, 1, hero)
			if !ok || !engineLoadState(555, 1, items, nil) {
				t.Fatal("rejoin")
			}
			talk(t, join, 512)
			again, _, ok := engineQueryState(555, 1)
			if !ok || len(again) != 1 || again[0] != items[0] {
				t.Fatal("changed on rejoin", again)
			}
		})
	}
}

func standAwayFromNPC(t *testing.T, level, x, y uint16) {
	t.Helper()
	for d := uint16(30); d <= 60; d++ {
		for _, pt := range [][2]uint16{{x + d, y}, {x - d, y}, {x, y + d}, {x, y - d}} {
			ax, ay, ok := engineAnalogPosition(555, 1, level, pt[0], pt[1], 0)
			if !ok {
				t.Fatalf("level changed while positioning on %d", level)
			}
			if ax == pt[0] && ay == pt[1] {
				return
			}
		}
	}
	t.Fatalf("no distant ground around %d,%d", x, y)
}

func TestQuestConsumables(t *testing.T) {
	for _, tc := range []struct {
		code      string
		slot, act byte
		npc       uint16
	}{{"ass", 9, 1, 176}, {"xyz", 20, 2, 254}, {"tr2", 37, 4, 513}} {
		t.Run(tc.code, func(t *testing.T) {
			t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
			resetCharacters()
			defer resetCharacters()
			hero := d2rCharacter{Name: "Reward", Level: 40, HP: 80, MaxHP: 100, StarterReceived: true, SkillPts: 3, Field4: 2}
			hero.HigherQuests[0][tc.slot*2] = 1
			hero.QuestStages[1][tc.slot] = 8
			if tc.slot == 20 {
				hero.QuestStages[1][20] |= 39
			}
			if tc.slot == 37 {
				hero.QuestStages[1][37] |= 7 | 128
			}
			hero, _ = addCharacter("owner", hero)
			join := startProgressMode(t, hero.forDifficulty(1), 0x01403123, 1, tc.act)
			talkToRewardNPC(t, join, tc.npc)
			snap, items, _, ok := d2Engine.checkpoint(555, 1, true)
			if !ok || len(items) != 1 || items[0].Code != tc.code || items[0].ItemLevel != 2 || snap.SkillPts != 3 {
				t.Fatalf("pending reward %+v %+v", snap, items)
			}
			if !saveCharacterSnapshot("owner", hero.ID, snap, 0, &items, nil, 1) {
				t.Fatal("save pending")
			}
			reload := func() d2rCharacter {
				resetCharacters()
				loadCharacters()
				saved, ok := findCharacter("owner", hero.ID)
				if !ok {
					t.Fatal("reload")
				}
				return saved.forDifficulty(1)
			}
			view := reload()
			if view.anyaRewards != 0 || len(view.Items) != 1 {
				t.Fatal("granted early")
			}
			join, ok = engineAddClient(555, 1, view)
			if !ok || !engineLoadState(555, 1, view.Items, nil) {
				t.Fatal("rejoin")
			}
			var guid uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 {
					guid = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if guid == 0 {
				t.Fatal("missing carried reward")
			}
			for range 2 {
				engineClientCmd(555, 1, goldRequest(0x20, guid, 0, 0))
			}
			snap, items, _, ok = d2Engine.checkpoint(555, 1, false)
			want := uint16(3)
			if tc.slot == 9 {
				want++
			}
			if !ok || len(items) != 0 || snap.SkillPts != want || snap.Stages[tc.slot]&24 != 24 {
				t.Fatalf("immediate snapshot %+v %+v", snap, items)
			}
			if tc.slot == 20 {
				if snap.MaxHP != 120 || snap.HP != 100 {
					t.Fatal("potion must grant life once", snap)
				}
				if !saveCharacterSnapshot("owner", hero.ID, snap, 0, nil, nil, 1) {
					t.Fatal("progress save")
				}
				partial := reload()
				if partial.MaxHP != 100 || partial.HP != 80 || len(partial.Items) != 1 || partial.QuestStages[1][20]&16 != 0 {
					t.Fatal("partial save duplicated potion credit")
				}
			}
			_, _, events := engineTickAll(555)
			notified := false
			for _, e := range events {
				if e.Kind == engEventQuest && e.Arg1 == uint32(tc.slot) && e.Arg2 == uint32(want) {
					notified = true
				}
			}
			if !notified {
				t.Fatal("no quest update after use")
			}
			if !saveCharacterSnapshot("owner", hero.ID, snap, 0, &items, nil, 1) {
				t.Fatal("save used")
			}
			view = reload()
			if len(view.Items) != 0 || view.SkillPts != want || (view.anyaRewards == 1) != (tc.slot == 37) || view.QuestStages[0][tc.slot] != 0 {
				t.Fatal("incorrect saved bonus")
			}
			if tc.slot == 20 && (view.MaxHP != 120 || view.HP != 100) {
				t.Fatal("missing saved life bonus")
			}
			if _, ok = engineRemoveClient(555, 1); !ok {
				t.Fatal("leave")
			}
			join, ok = engineAddClient(555, 1, view)
			if !ok {
				t.Fatal("final rejoin")
			}
			talkToRewardNPC(t, join, tc.npc)
			if again, _, ok := engineQueryState(555, 1); !ok || len(again) != 0 {
				t.Fatal("reissued spent item")
			}
		})
	}
}

func TestMalahLegacyReward(t *testing.T) {
	c := d2rCharacter{}
	c.Quests[74] = 1
	c.HigherQuests[0][74] = 1
	c.HigherQuests[1][74] = 1
	c.QuestStages[0][37] = 7 | 128
	c.QuestStages[1][37] = 7 | 8
	c.QuestStages[2][37] = 7 | 8 | 16
	for d := range byte(3) {
		if c.forDifficulty(d).anyaRewards != 2 {
			t.Fatal("wrong cross-difficulty reward", d)
		}
	}
}

func TestMalahScroll(t *testing.T) {
	hero := d2rCharacter{Name: "Thaw", Level: 40, StarterReceived: true, Field4: 2}
	hero.QuestStages[0][37] = 7
	join := startProgressMode(t, hero, 0x01403123, 0, 4)
	talkToRewardNPC(t, join, 513)
	engineTickAll(555)
	snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
	if !ok || snap.Completed[4]&32 == 0 || snap.Stages[37] != 15 || len(items) != 1 || items[0].Code != "tr2" {
		t.Fatal("missing Malah scroll", snap, items)
	}
	talkToRewardNPC(t, join, 512)
	snap, items, _, ok = d2Engine.checkpoint(555, 1, false)
	if !ok || snap.Stages[37] != 143 || len(items) != 2 {
		t.Fatal("Anya should still grant the class item", snap, items)
	}
}

func TestRadamentBook(t *testing.T) {
	hero := d2rCharacter{Name: "Sewers", Level: 80, Class: 4, Strength: 60000, Dexterity: 60000, HP: 60000, MaxHP: 60000, StarterReceived: true}
	startProgressMode(t, hero, 0x01403123, 0, 1)
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "gix", Container: 1, BodyLoc: 4, Quality: 2}}, nil) {
		t.Fatal("gear")
	}
	engineTickAll(555)
	engineClientWarp(555, 1, 49)
	pkts, rooms, _ := engineTickAll(555)
	if len(rooms) != 1 {
		t.Fatal("sewers")
	}
	var guid uint32
	var x, y uint16
	for i := -1; i < len(rooms[0].Rooms) && guid == 0; i++ {
		if i >= 0 {
			r := rooms[0].Rooms[i]
			engineClientPos(555, 1, r.TileX*5+uint16(r.TileW)*2, r.TileY*5+uint16(r.TileH)*2)
			pkts, _, _ = engineTickAll(555)
		}
		for _, b := range splitGamePackets(t, pkts) {
			if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 229 {
				guid = binary.LittleEndian.Uint32(b[1:])
				x = binary.LittleEndian.Uint16(b[7:])
				y = binary.LittleEndian.Uint16(b[9:])
			}
		}
	}
	if guid == 0 {
		t.Fatal("missing Radament")
	}
	standNear(t, 555, 1, 49, x+1, y, 4)
	for range 100 {
		engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(6, 1, guid)))
		_, _, evs := engineTickAll(555)
		for _, ev := range evs {
			if ev.Kind != engEventQuest || ev.Arg1 != 9 {
				continue
			}
			snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
			if !ok || snap.SkillPts != 0 || snap.Stages[9] != 8 || len(items) != 2 {
				t.Fatal("unexpected sewer reward", snap, items)
			}
			for _, item := range items {
				if item.Code == "ass" {
					return
				}
			}
			t.Fatal("missing Book of Skill", items)
		}
	}
	t.Fatal("no Radament kill credit")
}

func TestBookPartialSave(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	c, _ := addCharacter("owner", d2rCharacter{Name: "Book", Level: 10, SkillPts: 1})
	snap := charSnapshot{Level: 10, SkillPts: 2, Skills: map[uint16]uint8{36: 1}}
	snap.Stages[9] = 24
	snap.Completed[1] = 2
	if !saveCharacterSnapshot("owner", c.ID, &snap, 0, nil, nil, 1) {
		t.Fatal("progress")
	}
	if setCharacterSkills("owner", c.ID, snap.Skills, 2, 1, 24) {
		t.Fatal("detached skill write")
	}
	saved, _ := findCharacter("owner", c.ID)
	if saved.SkillPts != 1 || saved.Skills[36] != 0 {
		t.Fatal("saved book credit without consumption")
	}
	items := []d2rSavedItem{}
	if !saveCharacterSnapshot("owner", c.ID, &snap, 0, &items, nil, 1) || !setCharacterSkills("owner", c.ID, snap.Skills, 2, 1, 24) {
		t.Fatal("complete save")
	}
	saved, _ = findCharacter("owner", c.ID)
	if saved.SkillPts != 2 || saved.Skills[36] != 1 || saved.QuestStages[1][9] != 24 {
		t.Fatal("lost book credit")
	}
}

func TestGoldenBirdDrop(t *testing.T) {
	hero := d2rCharacter{Name: "Figurine", Level: 80, Class: 4, Strength: 60000, Dexterity: 60000, HP: 60000, MaxHP: 60000, StarterReceived: true}
	startProgressMode(t, hero, 0x01403123, 0, 2)
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "gix", Container: 1, BodyLoc: 4, Quality: 2}}, nil) {
		t.Fatal("gear")
	}
	engineTickAll(555)
	engineClientWarp(555, 1, 83)
	pkts, rooms, _ := engineTickAll(555)
	if len(rooms) != 1 {
		t.Fatal("Travincal")
	}
	var guid uint32
	var x, y uint16
	for i := -1; i < len(rooms[0].Rooms) && guid == 0; i++ {
		if i >= 0 {
			r := rooms[0].Rooms[i]
			engineClientPos(555, 1, r.TileX*5+uint16(r.TileW)*2, r.TileY*5+uint16(r.TileH)*2)
			pkts, _, _ = engineTickAll(555)
		}
		for _, b := range splitGamePackets(t, pkts) {
			if b[0] == 0xac && len(b) > 14 && readBitsLE(b[13:], 6, 2) != 0 {
				guid = binary.LittleEndian.Uint32(b[1:])
				x = binary.LittleEndian.Uint16(b[7:])
				y = binary.LittleEndian.Uint16(b[9:])
				break
			}
		}
	}
	if guid == 0 {
		t.Fatal("no elite")
	}
	standNear(t, 555, 1, 83, x+1, y, 4)
	for range 120 {
		engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(6, 1, guid)))
		for _, b := range collectGamePackets(t) {
			if b[0] != 0x9c || b[1] != 0 || readBitsLE(b[8:], 77, 24) != 0x34336a {
				continue
			}
			snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || snap.Stages[20] != 0 {
				t.Fatal("credit before pickup")
			}
			id := binary.LittleEndian.Uint32(b[4:])
			engineClientCmd(555, 1, goldRequest(0x16, 4, id, 0))
			snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
			if !ok || snap.Stages[20] != 33 {
				t.Fatal("pickup", snap, items)
			}
			for _, item := range items {
				if item.Code == "j34" && item.ItemLevel == 1 {
					return
				}
			}
			t.Fatal("missing figurine", items)
		}
	}
	t.Fatal("no Jade Figurine", guid, x, y)
}

func TestGoldenBirdExchange(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "carried"
		if legacy {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Bird", Level: 40, StarterReceived: true, HP: 80, MaxHP: 100}
			hero.QuestStages[0][20] = 1
			if !legacy {
				hero.QuestStages[0][20] |= 32
			}
			join := startProgressMode(t, hero, 0x01403123, 0, 2)
			if !legacy && !engineLoadState(555, 1, []d2rSavedItem{{Code: "j34", Quality: 2, ItemLevel: 1, X: 7, Y: 2}}, nil) {
				t.Fatal("load jade")
			}
			talkToRewardNPC(t, join, 264)
			snap, items, _, ok := d2Engine.checkpoint(555, 1, true)
			if !ok || snap.Stages[20] != 35 || len(items) != 1 || items[0].Code != "g34" || (!legacy && (items[0].X != 7 || items[0].Y != 2)) {
				t.Fatal("exchange", snap, items)
			}
			hero.QuestStages[0] = snap.Stages
			join, ok = engineAddClient(555, 1, hero)
			if !ok || !engineLoadState(555, 1, items, nil) {
				t.Fatal("rejoin")
			}
			talkToRewardNPC(t, join, 254)
			engineTickAll(555)
			snap, items, _, ok = d2Engine.checkpoint(555, 1, false)
			if !ok || snap.Stages[20] != 47 || snap.Completed[2]&16 == 0 || snap.MaxHP != 100 || len(items) != 1 || items[0].Code != "xyz" {
				t.Fatal("potion", snap, items)
			}
		})
	}
}

func TestKurastDrops(t *testing.T) {
	for _, tc := range []struct {
		area, obj   uint16
		code        string
		slot, stage byte
	}{{94, 193, "bbb", 17, 33}, {78, 252, "g33", 19, 35}} {
		t.Run(tc.code, func(t *testing.T) {
			hero := d2rCharacter{Name: "Temple", Level: 80, Class: 4, Strength: 60000, Dexterity: 60000, HP: 60000, MaxHP: 60000, StarterReceived: true}
			startProgressMode(t, hero, 0x01403123, 0, 2)
			if !engineLoadState(555, 1, []d2rSavedItem{{Code: "gix", Container: 1, BodyLoc: 4, Quality: 2}}, nil) {
				t.Fatal("gear")
			}
			engineTickAll(555)
			engineClientWarp(555, 1, tc.area)
			pkts, rooms, _ := engineTickAll(555)
			if len(rooms) != 1 {
				t.Fatal("area", tc.area)
			}
			var obj uint32
			var x, y uint16
			for i := -1; i < len(rooms[0].Rooms) && obj == 0; i++ {
				if i >= 0 {
					r := rooms[0].Rooms[i]
					engineClientPos(555, 1, r.TileX*5+uint16(r.TileW)*2, r.TileY*5+uint16(r.TileH)*2)
					pkts, _, _ = engineTickAll(555)
				}
				for _, b := range splitGamePackets(t, pkts) {
					if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == tc.obj {
						obj = binary.LittleEndian.Uint32(b[2:])
						x = binary.LittleEndian.Uint16(b[8:])
						y = binary.LittleEndian.Uint16(b[10:])
						break
					}
				}
			}
			if obj == 0 {
				t.Fatal("missing selectable object", tc.obj)
			}
			standNear(t, 555, 1, tc.area, x, y, 5)
			for range 2 {
				engineClientCmd(555, 1, goldRequest(0x13, 2, obj))
			}
			var guard, drop uint32
			for frame := 0; frame < 140 && drop == 0; frame++ {
				for _, b := range collectGamePackets(t) {
					if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 141 && len(b) > 14 && readBitsLE(b[13:], 6, 2) != 0 {
						if guard != 0 || frame < 6 {
							t.Fatal("duplicate or premature guardian")
						}
						guard = binary.LittleEndian.Uint32(b[1:])
						standNear(t, 555, 1, tc.area, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]), 4)
					}
					if b[0] == 0x9c && b[1] == 0 && readBitsLE(b[8:], 77, 24) == binary.LittleEndian.Uint32([]byte(tc.code+"\x00")) {
						if drop != 0 || tc.slot == 19 && guard == 0 {
							t.Fatal("duplicate or premature quest drop")
						}
						drop = binary.LittleEndian.Uint32(b[4:])
					}
				}
				if guard != 0 && drop == 0 {
					engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(6, 1, guard)))
				}
			}
			if drop == 0 {
				t.Fatal("no quest drop", obj, x, y, guard)
			}
			snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || snap.Stages[tc.slot] == tc.stage {
				t.Fatal("credit before pickup")
			}
			engineClientCmd(555, 1, goldRequest(0x16, 4, drop, 0))
			snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
			if !ok || snap.Stages[tc.slot] != tc.stage {
				t.Fatal("pickup", snap, items)
			}
			for _, item := range items {
				if item.Code == tc.code && item.ItemLevel == 1 {
					return
				}
			}
			t.Fatal("missing quest item", items)
		})
	}
}

func TestKurastTome(t *testing.T) {
	for _, mode := range []string{"carried", "legacy", "missing", "stashed", "wrong difficulty", "already done"} {
		t.Run(mode, func(t *testing.T) {
			hero := d2rCharacter{Name: "Tome", Level: 24, StatPts: 2, StarterReceived: true}
			hero.QuestStages[0][17] = 33
			if mode == "legacy" {
				hero.QuestStages[0][17] = 1
			}
			if mode == "already done" {
				hero.Quests[34] = 1
			}
			join := startProgressMode(t, hero, 0x01403123, 0, 2)
			if mode != "legacy" && mode != "missing" {
				item := d2rSavedItem{Code: "bbb", Quality: 2, ItemLevel: 1}
				if mode == "wrong difficulty" {
					item.ItemLevel = 2
				}
				if mode == "stashed" {
					item.Container = 4
				}
				if !engineLoadState(555, 1, []d2rSavedItem{item}, nil) {
					t.Fatal("load")
				}
			}
			talkToRewardNPC(t, join, 254)
			snap, items, _, ok := d2Engine.checkpoint(555, 1, true)
			if !ok {
				t.Fatal("checkpoint")
			}
			if mode == "carried" || mode == "legacy" {
				if snap.StatPts != 7 || snap.Completed[2]&2 == 0 || len(items) != 0 {
					t.Fatal("reward", snap, items)
				}
			} else if snap.StatPts != 2 || mode != "missing" && len(items) != 1 {
				t.Fatal("unexpected claim", snap, items)
			}
		})
	}
}

func TestKurastBlade(t *testing.T) {
	for diff, ilvl := range []uint8{21, 35, 75} {
		t.Run([]string{"normal", "nightmare", "hell"}[diff], func(t *testing.T) {
			hero := d2rCharacter{Name: "Blade", Level: 55, Gold: 900, StarterReceived: true, Field4: 2}
			hero.QuestStages[diff][19] = 35
			hero = hero.forDifficulty(byte(diff))
			join := startProgressMode(t, hero, 0x01403123, byte(diff), 2)
			items := []d2rSavedItem{{Code: "g33", Quality: 2, ItemLevel: byte(diff + 1)}}
			var merc *d2rMerc
			if diff == 1 {
				merc = &d2rMerc{Kind: 338, Level: 7, NameID: 1019, HireID: 1019}
			}
			if !engineLoadState(555, 1, items, merc) {
				t.Fatal("load")
			}
			for i, npc := range []uint16{255, 252, 255, 255} {
				if npc == 252 {
					standNear(t, 555, 1, 75, 5034, 5090, 6)
				}
				talkToRewardNPC(t, join, npc)
				engineTickAll(555)
				snap, inventory, hire, ok := d2Engine.checkpoint(555, 1, true)
				if !ok || snap.Gold != 900 || snap.Stages[19]&4 == 0 {
					t.Fatal("hand-in", i, snap)
				}
				if i >= 1 {
					if hire == nil || diff == 1 && (hire.Kind != 338 || hire.Alive) || diff != 1 && (hire.Kind != 359 || !hire.Alive) {
						t.Fatal("hireling", hire)
					}
				}
				if i < 2 {
					if len(inventory) != 0 || snap.Completed[2]&8 != 0 {
						t.Fatal("premature ring", i, inventory)
					}
				} else if snap.Completed[2]&8 == 0 || len(inventory) != 1 || inventory[0].Code != "rin" || inventory[0].Quality != 6 || inventory[0].ItemLevel != ilvl {
					t.Fatal("ring", i, inventory)
				}
				hero.QuestStages[diff] = snap.Stages
				hero.Quests[38] = snap.Completed[2] >> 3 & 1
				join, ok = engineAddClient(555, 1, hero)
				if !ok || !engineLoadState(555, 1, inventory, hire) {
					t.Fatal("rejoin", i)
				}
			}
		})
	}
}

func TestKurastTomeSave(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	c, _ := addCharacter("owner", d2rCharacter{Name: "Learn", Level: 20, Strength: 30})
	snap := charSnapshot{Level: 20, Strength: 35, HP: 100, MaxHP: 100}
	snap.Stages[17] = 37
	snap.Completed[2] = 2
	if saveCharacterSnapshot("owner", c.ID, &snap, 0, nil, nil, 1) {
		t.Fatal("partial save granted spent points")
	}
	items := []d2rSavedItem{}
	if !saveCharacterSnapshot("owner", c.ID, &snap, 0, &items, nil, 1) {
		t.Fatal("inventory save")
	}
	resetCharacters()
	loadCharacters()
	saved, ok := findCharacter("owner", c.ID)
	if !ok || saved.Strength != 35 || saved.QuestStages[1][17] != 37 || saved.HigherQuests[0][34]&1 == 0 || saved.Quests[34] != 0 {
		t.Fatal("lost tome reward")
	}
	if !saveCharacterSnapshot("owner", c.ID, &snap, 0, nil, nil, 1) {
		t.Fatal("progress remains blocked after full save")
	}
}

func TestPrisonRescue(t *testing.T) {
	hero := d2rCharacter{Name: "Rescue", Level: 80, Class: 4, Strength: 60000, Dexterity: 60000, HP: 60000, MaxHP: 60000, StarterReceived: true}
	startProgressMode(t, hero, 0x01403123, 0, 4)
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "gix", Container: 1, BodyLoc: 4, Quality: 2}}, nil) {
		t.Fatal("gear")
	}
	engineTickAll(555)
	engineClientWarp(555, 1, 111)
	pkts, rooms, _ := engineTickAll(555)
	if len(rooms) != 1 {
		t.Fatal("highlands")
	}
	doors := map[uint32][2]uint16{}
	prisoners := map[uint32]bool{}
	for i := -1; i < len(rooms[0].Rooms); i++ {
		if i >= 0 {
			r := rooms[0].Rooms[i]
			engineClientPos(555, 1, r.TileX*5+uint16(r.TileW)*2, r.TileY*5+uint16(r.TileH)*2)
			pkts, _, _ = engineTickAll(555)
		}
		for _, b := range splitGamePackets(t, pkts) {
			if b[0] != 0xac {
				continue
			}
			id := binary.LittleEndian.Uint32(b[1:])
			switch binary.LittleEndian.Uint16(b[5:]) {
			case 434:
				doors[id] = [2]uint16{binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])}
			case 534:
				prisoners[id] = true
			}
		}
		if len(doors) == 3 && len(prisoners) == 15 {
			break
		}
	}
	if len(doors) != 3 || len(prisoners) != 15 {
		t.Fatal(doors, len(prisoners))
	}
	count := 0
	for id, pt := range doors {
		standNear(t, 555, 1, 111, pt[0]+1, pt[1], 5)
		// Let the client learn the door GUID before the first hit can remove it.
		engineTickAll(555)
		var portal, mode uint32
		opened, closed := false, false
		walked := map[uint32]bool{}
		for frame := 0; frame < 300 && !closed; frame++ {
			if !opened {
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(6, 1, id)))
			}
			for _, b := range collectGamePackets(t) {
				switch b[0] {
				case 0x0a:
					guid := binary.LittleEndian.Uint32(b[2:])
					if guid == id {
						opened = true
					}
					if portal != 0 && guid == portal && b[1] == 2 {
						closed = true
					}
				case 0x0e:
					if portal != 0 && binary.LittleEndian.Uint32(b[2:]) == portal {
						next := binary.LittleEndian.Uint32(b[8:])
						if next != mode+1 {
							t.Fatal("portal mode", mode, next)
						}
						mode = next
					}
				case 0x51:
					if binary.LittleEndian.Uint16(b[6:]) == 189 {
						if portal != 0 {
							t.Fatal("duplicate escape portal")
						}
						portal = binary.LittleEndian.Uint32(b[2:])
						mode = uint32(b[12])
						if mode != 1 {
							t.Fatal("portal did not open", mode)
						}
						snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
						if !ok || snap.Stages[36] == 7 {
							t.Fatal("early credit")
						}
						engineClientCmd(555, 1, goldRequest(0x13, 2, portal))
					}
				case 0x67:
					guid := binary.LittleEndian.Uint32(b[1:])
					if prisoners[guid] {
						for _, off := range []int{6, 8} {
							step := int(binary.LittleEndian.Uint16(b[off:])) - int(binary.LittleEndian.Uint16(b[off+4:]))
							if step < -1 || step > 1 {
								t.Fatal("prisoner jumped", step)
							}
						}
						walked[guid] = true
					}
				}
			}
		}
		if !opened || !closed || mode != 3 || len(walked) != 5 {
			t.Fatal("escape", id, pt, opened, portal, mode, closed, walked)
		}
		count++
		snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
		if !ok || (snap.Stages[36] == 7) != (count == 3) {
			t.Fatal("credit", count, snap.Stages[36])
		}
	}
}

func TestPrisonReward(t *testing.T) {
	for _, mode := range []string{"partial", "rescued", "claimed"} {
		t.Run(mode, func(t *testing.T) {
			hero := d2rCharacter{Name: "Rescue", Level: 40, Gold: 200000, StarterReceived: true}
			hero.QuestStages[0][36] = 7
			if mode == "partial" {
				hero.QuestStages[0][36] = 3
			}
			if mode == "claimed" {
				hero.Quests[72] = 1
			}
			join := startProgressMode(t, hero, 0x01403123, 0, 4)
			npc := talkToRewardNPC(t, join, 515)
			engineTickAll(555)
			snap, items, merc, ok := d2Engine.checkpoint(555, 1, false)
			if !ok || merc != nil || (snap.Completed[4]&16 != 0) != (mode != "partial") {
				t.Fatal("completion", snap.Completed, merc)
			}
			if mode == "rescued" {
				if len(items) != 3 || items[0].Code != "r09" || items[1].Code != "r08" || items[2].Code != "r07" {
					t.Fatal("runes", items)
				}
			} else if len(items) != 0 {
				t.Fatal("unexpected reward", items)
			}
			engineClientCmd(555, 1, goldRequest(0x36, npc, 22751))
			_, _, merc, ok = d2Engine.checkpoint(555, 1, false)
			if !ok || (merc != nil) != (mode != "partial") || merc != nil && merc.Kind != 561 {
				t.Fatal("hire", merc)
			}
		})
	}
}

func TestFrozenRiverRescue(t *testing.T) {
	hero := d2rCharacter{Name: "Thaw", Level: 70, Class: 4, StarterReceived: true, HP: 60000, MaxHP: 60000}
	startProgressMode(t, hero, 0x01403123, 0, 4)
	engineTickAll(555)
	visit := func(thaw bool) {
		engineClientWarp(555, 1, 114)
		pkts, rooms, _ := engineTickAll(555)
		if len(rooms) != 1 {
			t.Fatal("river")
		}
		// Approach from several directions in case a stationary pack occupies the center.
		for i := -1; i < 4*len(rooms[0].Rooms); i++ {
			if i >= 0 {
				r := rooms[0].Rooms[i/4]
				engineClientPos(555, 1, r.TileX*5+uint16(r.TileW)*uint16(1+2*(i%2)), r.TileY*5+uint16(r.TileH)*uint16(1+2*(i/2%2)))
				pkts, _, _ = engineTickAll(555)
			}
			for _, b := range splitGamePackets(t, pkts) {
				if b[0] != 0x51 || binary.LittleEndian.Uint16(b[6:]) != 558 {
					continue
				}
				id := binary.LittleEndian.Uint32(b[2:])
				x, y := binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
				standNear(t, 555, 1, 114, x+1, y, 4)
				for range 2 {
					engineClientCmd(555, 1, goldRequest(0x13, 2, id))
				}
				freed := 0
				for _, pkt := range collectGamePackets(t) {
					if pkt[0] == 0x0e && binary.LittleEndian.Uint32(pkt[2:]) == id && binary.LittleEndian.Uint32(pkt[8:]) == 2 {
						freed++
					}
				}
				snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
				if !ok || len(items) != 0 || snap.Stages[37]&1 == 0 || (snap.Stages[37]&4 != 0) != thaw || freed > 1 || (freed == 1) != thaw {
					t.Fatal("ice", x, y, freed, snap.Stages[37], items)
				}
				return
			}
		}
		t.Fatal("missing ice", thaw, len(rooms[0].Rooms))
	}
	visit(false)
	town := func() {
		engineClientWarp(555, 1, 109)
		_, rooms, _ := engineTickAll(555)
		if len(rooms) != 1 {
			t.Fatal("town")
		}
		talkToRewardNPC(t, &engineJoinResult{LevelID: rooms[0].LevelID, Rooms: rooms[0].Rooms}, 513)
		engineTickAll(555)
	}
	town()
	snap, items, _, ok := d2Engine.checkpoint(555, 1, true)
	if !ok || snap.Stages[37]&7 != 3 || len(items) != 1 || items[0].Code != "ice" || items[0].ItemLevel != 1 {
		t.Fatal("potion", snap.Stages[37], items)
	}
	hero.QuestStages[0] = snap.Stages
	if _, ok = engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, items, nil) {
		t.Fatal("rejoin")
	}
	engineTickAll(555)
	visit(true)
	town()
	snap, items, _, ok = d2Engine.checkpoint(555, 1, false)
	if !ok || snap.Completed[4]&32 == 0 || len(items) != 1 || items[0].Code != "tr2" {
		t.Fatal("scroll", snap.Stages[37], items)
	}
}

func TestMalahPotionRecovery(t *testing.T) {
	for _, mode := range []string{"undiscovered", "lost", "stored", "wrong difficulty"} {
		t.Run(mode, func(t *testing.T) {
			hero := d2rCharacter{Name: "Potion", Level: 40, StarterReceived: true}
			if mode != "undiscovered" {
				hero.QuestStages[0][37] = 3
			}
			join := startProgressMode(t, hero, 1, 0, 4)
			if mode == "stored" || mode == "wrong difficulty" {
				item := d2rSavedItem{Code: "ice", Quality: 2, ItemLevel: 1, Container: 4}
				if mode == "wrong difficulty" {
					item.ItemLevel = 2
				}
				if !engineLoadState(555, 1, []d2rSavedItem{item}, nil) {
					t.Fatal("load")
				}
			}
			talkToRewardNPC(t, join, 513)
			_, items, _, ok := d2Engine.checkpoint(555, 1, false)
			want := map[string]int{"undiscovered": 0, "lost": 1, "stored": 1, "wrong difficulty": 2}[mode]
			if !ok || len(items) != want {
				t.Fatal("replacement", items)
			}
		})
	}
}

func TestNihlathakGamble(t *testing.T) {
	hero := d2rCharacter{Name: "Gambler", Level: 40, StarterReceived: true}
	join := startProgressMode(t, hero, 1, 0, 4)
	id := talkToRewardNPC(t, join, 514)
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x38, 2, id)))
	offers := 0
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9c && b[1] == 11 {
			offers++
		}
	}
	if offers != 14 {
		t.Fatal("offers", offers)
	}
	engineClientWarp(555, 1, 113)
	engineTickAll(555)
	engineClientWarp(555, 1, 109)
	for _, r := range join.Rooms {
		engineClientPos(555, 1, r.TileX*5+uint16(r.TileW)*2, r.TileY*5+uint16(r.TileH)*2)
		for _, b := range collectGamePackets(t) {
			if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 514 {
				t.Fatal("still present")
			}
		}
	}
}

func TestMalusReturn(t *testing.T) {
	for _, mode := range []string{"carried", "legacy", "missing", "stashed", "wrong difficulty", "too young", "completed"} {
		t.Run(mode, func(t *testing.T) {
			hero := d2rCharacter{Name: "Smith", Level: 8, StarterReceived: true}
			hero.QuestStages[0][3] = 33
			switch mode {
			case "legacy":
				hero.QuestStages[0][3] = 1
			case "too young":
				hero.Level = 7
			case "completed":
				hero.Quests[6] = 1
				hero.QuestStages[0][3] |= 128
			}
			join := startProgressMode(t, hero, 0x01403123, 0, 0)
			if mode != "legacy" && mode != "missing" {
				item := d2rSavedItem{Code: "hdm", Quality: 2, ItemLevel: 1}
				if mode == "stashed" {
					item.Container = 4
				}
				if mode == "wrong difficulty" {
					item.ItemLevel = 2
				}
				if !engineLoadState(555, 1, []d2rSavedItem{item}, nil) {
					t.Fatal("load")
				}
			}
			talkToRewardNPC(t, join, 154)
			snap, items, _, ok := d2Engine.checkpoint(555, 1, true)
			if !ok {
				t.Fatal("checkpoint")
			}
			if mode == "carried" || mode == "legacy" {
				if snap.Completed[0]&8 == 0 || snap.Stages[3] != 37 || len(items) != 0 {
					t.Fatal("hand-in", snap.Stages[3], snap.Completed, items)
				}
				hero.Quests[6] = 1
				hero.QuestStages[0] = snap.Stages
				view := hero.forDifficulty(0)
				if view.clientQuests()[6] != 2 {
					t.Fatal("imbue not offered")
				}
			} else if snap.Stages[3] != hero.QuestStages[0][3] || snap.Completed[0]&8 != hero.Quests[6]<<3 || mode != "missing" && len(items) != 1 {
				t.Fatal("wrong turn-in", snap.Stages[3], snap.Completed, items)
			}
		})
	}
}

func TestStaffModsImbueAndRejoin(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
	resetCharacters()
	defer resetCharacters()
	hero := d2rCharacter{Name: "Gale", Class: 1, Flags: 32, StarterReceived: true}
	hero.Quests[6] = 1
	hero, _ = addCharacter("owner", hero)
	hero.Level = 95
	join := startProgressMode(t, hero, 0x01403123, 0, 0)
	npc := talkToRewardNPC(t, join, 154)
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "sst", Quality: 2, ItemLevel: 1}}, nil) {
		t.Fatal("load")
	}
	var guid uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			guid = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if guid == 0 {
		t.Fatal("missing staff")
	}
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x2e, 1, npc, guid, 0, 0)))
	snap, items, _, ok := d2Engine.checkpoint(555, 1, true)
	if !ok || len(items) != 1 || snap.Stages[3]&128 == 0 {
		t.Fatal("imbue", items)
	}
	got := items[0]
	if got.Quality != 6 || got.ItemLevel != 99 || got.Ethereal || !got.fitsEngineRecord() {
		t.Fatal(got)
	}
	for _, entry := range got.StaffMods {
		if entry&511 < 46 || entry&511 > 65 {
			t.Fatal("skill tier", got.StaffMods)
		}
	}
	if !saveCharacterSnapshot("owner", hero.ID, snap, 0, &items, nil, 0) {
		t.Fatal("save")
	}
	resetCharacters()
	loadCharacters()
	saved, ok := findCharacter("owner", hero.ID)
	if !ok || len(saved.Items) != 1 || saved.Items[0] != got {
		t.Fatal("roster", saved.Items)
	}
	if _, ok = engineAddClient(555, 1, saved.forDifficulty(0)); !ok || !engineLoadState(555, 1, saved.Items, nil) {
		t.Fatal("restore")
	}
	for _, mods := range [][3]uint16{{66 | 512}, {36 | 512, 36 | 1024}, {0, 36 | 512}, {36 | 2048}} {
		bad := got
		bad.StaffMods = mods
		if engineLoadState(555, 1, []d2rSavedItem{bad}, nil) {
			t.Fatal("accepted", mods)
		}
	}
	again, _, ok := engineQueryState(555, 1)
	if !ok || len(again) != 1 || again[0] != got {
		t.Fatal("changed on rejoin", again)
	}
}

// The service returns a two-column sword at x=1. It can reuse its own
// second column, but it cannot overwrite the cap starting at x=3.
func TestQuestServicePlacement(t *testing.T) {
	for _, tc := range []struct {
		name      string
		npc       uint16
		service   uint32
		slot, act byte
		held      bool
	}{
		{"overlap", 154, 1, 3, 0, false},
		{"heldImbue", 154, 1, 3, 0, true},
		{"heldSockets", 511, 2, 35, 4, true},
		{"heldName", 512, 3, 38, 4, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Raven", Level: 32, Flags: 32, StarterReceived: true}
			hero.Quests[tc.slot*2] = 1
			if tc.service == 3 {
				hero.Quests[74] = 1
				hero.QuestStages[0][37] = 128
			}
			join := startProgressMode(t, hero, 0x01403123, 0, tc.act)
			npc := talkToRewardNPC(t, join, tc.npc)
			gear := []d2rSavedItem{{Code: "crs", Quality: 2, ItemLevel: 25, ItemSeed: 473}, {Code: "cap", X: 3, Quality: 2, ItemLevel: 10, ItemSeed: 395}}
			if tc.held {
				gear[0].Container = handContainer
			}
			if !engineLoadState(555, 1, gear, nil) {
				t.Fatal("load")
			}
			var guid uint32
			for _, b := range collectGamePackets(t) {
				held := b[0] == 0x9c && b[1] == 1 && readBitsLE(b[8:], 42, 3) == 4
				bag := b[0] == 0x9d && b[1] == 4 && readBitsLE(b[13:], 49, 4) == 0
				if tc.held && held || !tc.held && bag {
					guid = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if guid == 0 {
				t.Fatal("missing sword")
			}
			submit := func(place, cell uint32) {
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x2e, tc.service, npc, guid, place, cell)))
			}
			if tc.held {
				submit(0, 0)
				submit(1, 2)
				submit(1, 9)
				snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
				if !ok || len(items) != 2 || snap.Stages[tc.slot]&128 != 0 || items[1].Container != handContainer || items[1].ItemSeed != 473 {
					t.Fatal("unplaceable reward changed ownership or spent reward")
				}
			}
			submit(1, 1)
			submit(1, 6)
			snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
			if !ok || len(items) != 2 || snap.Stages[tc.slot]&128 == 0 {
				t.Fatal("missing reward")
			}
			var sword d2rSavedItem
			for _, it := range items {
				if it.Container != 0 || it.Y != 0 {
					t.Fatal("wrong destination")
				}
				switch it.Code {
				case "cap":
					if it.X != 3 || it.ItemSeed != 395 {
						t.Fatal("cap moved")
					}
				case "crs":
					sword = it
				}
			}
			if sword.X != 1 || tc.service == 1 && sword.Quality != 6 || tc.service == 2 && sword.Sockets != 3 || tc.service == 3 && sword.Personalized != "Raven" {
				t.Fatalf("invalid result x=%d quality=%d sockets=%d name=%q", sword.X, sword.Quality, sword.Sockets, sword.Personalized)
			}
			puts := 0
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 && binary.LittleEndian.Uint32(b[4:]) == guid {
					puts++
					if readBitsLE(b[13:], 49, 4) != 1 {
						t.Fatal("wrong return cell")
					}
				}
			}
			if puts != 1 {
				t.Fatalf("sword placements %d", puts)
			}
			engineRemoveClient(555, 1)
			hero.QuestStages[0] = snap.Stages
			if _, ok := engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, items, nil) {
				t.Fatal("reload")
			}
			again, _, ok := engineQueryState(555, 1)
			if !ok || len(again) != 2 || again[0] != items[0] || again[1] != items[1] {
				t.Fatal("gear changed on reload")
			}
		})
	}
}
