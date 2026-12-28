package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"reflect"
	"testing"
)

type checkpointWriter struct{ bytes.Buffer }

func (*checkpointWriter) Close() error { return nil }

func TestLeaveCheckpoint(t *testing.T) {
	for _, wrong := range []bool{false, true} {
		var replies bytes.Buffer
		write := func(op byte, n int) {
			b := make([]byte, n)
			binary.LittleEndian.PutUint32(b, 555)
			binary.LittleEndian.PutUint32(b[4:], 1)
			if wrong && op == engRepClientState {
				b[4] = 2
			}
			if op == engRepClientSnap {
				b[8] = 21
				b[21] = 40
			}
			replies.Write(binary.LittleEndian.AppendUint32(nil, uint32(n+1)))
			replies.WriteByte(op)
			replies.Write(b)
		}
		write(engRepClientState, 11)
		write(engRepClientSnap, 54)
		// Simulate losing the connection immediately after the engine removes the player.
		p := &d2EngineProc{alive: true, stdin: &checkpointWriter{}, stdout: bufio.NewReader(&replies)}
		snap, items, _, ok := p.checkpoint(555, 1, true)
		if wrong && ok {
			t.Fatal("accepted inventory from another connection")
		}
		if !wrong && (!ok || snap.Level != 21 || snap.HP != 0 || snap.MaxHP != 40 || len(items) != 0) {
			t.Fatalf("lost checkpoint %+v", snap)
		}
		if p.alive {
			t.Fatal("expected closed engine")
		}
	}
}

func TestTransmute(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inputs []string
		want   string
		ladder bool
	}{
		{"potion", []string{"rvs", "rvs", "rvs"}, "rvl", false},
		{"mixed", []string{"hp1", "mp2", "mp3", "hp2", "hp3", "mp1", "gcv"}, "rvs", false},
		{"gem", []string{"gcv", "gcv", "gcv"}, "gfv", false},
		{"rune", []string{"r01", "r01", "r01"}, "r02", false},
		{"ladder", []string{"r17", "gfv", "r17", "r17"}, "r18", true},
		{"pastSeason", []string{"r17", "gfv", "r17", "r17"}, "", true},
		{"locked", []string{"r17", "gfv", "r17", "r17"}, "", false},
		{"invalid", []string{"r01", "r02", "r01"}, "", false},
		{"ring", []string{"rin", "rin", "rin"}, "amu", false},
		{"repair", []string{"r08", "cap"}, "cap", false},
		{"unsocket", []string{"cap", "r15", "tsc"}, "cap", false},
		{"socket", []string{"cap", "r08", "r10", "gpb"}, "cap", false},
		{"staff", []string{"vip", "msf"}, "hst", false},
		{"flail", []string{"qhr", "qey", "qbr", "qf1"}, "qf2", false},
		{"ethereal", []string{"r08", "cap"}, "", false},
		{"craft", []string{"amu", "jew", "r08", "gpv"}, "amu", false},
		{"upgrade", []string{"cap", "r08", "r10", "gpv"}, "xap", false},
		{"elite", []string{"xap", "r18", "r21", "gpv"}, "uap", true},
		{"recharge", []string{"cap", "r08", "gfv"}, "cap", false},
		{"cow", []string{"leg", "tbk"}, "portal", false},
		{"keys", []string{"pk1", "pk2", "pk3"}, "portal", false},
		{"organs", []string{"dhn", "bey", "mbr"}, "portal", false},
		{"wrongTown", []string{"pk1", "pk2", "pk3"}, "", false},
		{"unsupported", []string{"leg", "tbk"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Recipe", Level: 50, HP: 100, MaxHP: 100, StarterReceived: true}
			if tc.ladder {
				hero.Flags |= 64
				hero.Season = currentLadderSeason()
				if tc.name == "pastSeason" {
					t.Setenv("BATTLENET_D2_SEASON", "2")
					hero.Season = 1
				}
			}
			var act, diff byte
			if tc.name == "cow" {
				hero.Flags |= 32
				hero.Quests[80] = 1
			}
			if tc.name == "keys" || tc.name == "organs" || tc.name == "wrongTown" {
				hero.Flags |= 32
				diff = 2
				if tc.name != "wrongTown" {
					act = 4
				}
			}
			startProgressMode(t, hero, 0x01403123, diff, act)
			engineTickAll(555)
			gear := []d2rSavedItem{{Code: "box", Quality: 2, ItemLevel: 1}}
			for i, code := range tc.inputs {
				it := d2rSavedItem{Code: code, Quality: 2, ItemLevel: 40, Container: 3, X: uint8(i % 3), Y: uint8(i / 3)}
				if i == 0 && (tc.name == "upgrade" || tc.name == "elite") {
					it.Quality = 6
					it.ItemSeed = 123
				}
				if code == "rin" || code == "amu" {
					it.Quality = 4
					it.PrefixID = 1
				}
				if code == "cap" {
					it.Wear = 5
					if tc.name == "unsocket" {
						it.Sockets = 2
						it.Fillers[0] = socketFiller{Code: "r09", Quality: 2}
						it.Fillers[1] = socketFiller{Code: "r12", Quality: 2}
						it.Runeword = 75
					}
					it.Ethereal = tc.name == "ethereal"
				}
				gear = append(gear, it)
			}
			if !engineLoadState(555, 1, gear, nil) {
				t.Fatal("load")
			}
			var ids []uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 {
					ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
				}
			}
			before, _, ok := engineQueryState(555, 1)
			if !ok || len(before) != len(gear) || len(ids) != len(gear) {
				t.Fatalf("load %v %+v", ids, before)
			}
			packet := binary.LittleEndian.AppendUint32([]byte{0x20}, ids[0])
			packet = append(packet, 0, 0, byte(len(ids)-2))
			for i := len(ids) - 1; i >= 1; i-- {
				packet = binary.LittleEndian.AppendUint32(packet, ids[i])
				packet = append(packet, before[i].X|before[i].Y<<4)
			}
			if translateC2SUPDTo114d(packet[:len(packet)-1]) != nil {
				t.Fatal("accepted truncated recipe")
			}
			if n, _, _ := clientPacketLen(packet[0], packet); n != len(packet) {
				t.Fatal("framing")
			}
			send := func(b []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(b)) }
			bad := bytes.Clone(packet)
			bad[12] ^= 1
			send(bad)
			bad = bytes.Clone(packet)
			copy(bad[8:13], bad[13:18])
			send(bad)
			if a, _, ok := engineQueryState(555, 1); !ok || len(a) != len(gear) {
				t.Fatal("consumed stale inputs")
			}
			send(packet)
			send(packet)
			if tc.want == "portal" {
				town := byte(1)
				if act == 4 {
					town = 109
				}
				use := func(packets [][]byte, back bool) [][]byte {
					for _, b := range packets {
						if b[0] != 0x51 || binary.LittleEndian.Uint16(b[6:]) != 60 {
							continue
						}
						to := b[13]
						if back && to != town || !back && !(tc.name == "cow" && to == 39 || tc.name == "keys" && to >= 133 && to <= 135 || tc.name == "organs" && to == 136) {
							continue
						}
						engineClientPos(555, 1, binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:]))
						engineClientCmd(555, 1, append([]byte{0x13, 2, 0, 0, 0}, b[2:6]...))
						pkts, rooms, _ := engineTickAll(555)
						if len(rooms) == 0 || rooms[0].LevelID != uint16(to) || len(rooms[0].Rooms) == 0 {
							t.Fatalf("missing destination %d", to)
						}
						var result [][]byte
						for _, p := range pkts {
							for raw := p.Raw114d; len(raw) > 0; {
								n := s2cPacketLen114d(raw)
								if n <= 0 || n > len(raw) {
									t.Fatal("portal framing")
								}
								result = append(result, raw[:n])
								raw = raw[n:]
							}
						}
						return result
					}
					t.Fatalf("no portal (return=%v)", back)
					return nil
				}
				use(use(collectGamePackets(t), false), true)
			}
			snap, items, _, ok := d2Engine.checkpoint(555, 1, true)
			if !ok || snap == nil {
				t.Fatal("checkpoint")
			}
			if tc.want == "portal" {
				if len(items) != 1 || items[0].Code != "box" {
					t.Fatal("portal inputs")
				}
				return
			}
			if tc.want == "" {
				if len(items) != len(gear) {
					t.Fatal("unexpected recipe")
				}
				return
			}
			if len(items) != 2 || items[1].Container != 3 || items[1].Code != tc.want {
				t.Fatalf("got %+v", items)
			}
			out := items[1]
			if tc.name == "unsocket" && (out.Sockets != 2 || out.Fillers != [6]socketFiller{} || out.Runeword != 0) {
				t.Fatalf("unsocket %+v", out)
			}
			if tc.name == "craft" && (out.CraftRecipe != 89 || out.Quality != 8 || out.ItemLevel != 45) {
				t.Fatalf("craft %+v", out)
			}
			if tc.name == "recharge" && (!out.Recharged || out.Wear != 0) {
				t.Fatal("recharge")
			}
			if (tc.name == "upgrade" || tc.name == "elite") && (out.ItemSeed != 123 || out.Quality != 6 || out.LevelPenalty != map[string]uint8{"upgrade": 5, "elite": 7}[tc.name]) {
				t.Fatalf("tier %+v", out)
			}
			if tc.name == "socket" && (out.Sockets == 0 || out.Sockets > 2) {
				t.Fatalf("socket count %d", out.Sockets)
			}
			if tc.name == "repair" && out.Wear != 0 {
				t.Fatal("repair")
			}
			if tc.name == "ring" && (out.Quality != 4 || out.ItemLevel != 37) {
				t.Fatalf("amulet %+v", out)
			}
			if _, ok := engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, items, nil) {
				t.Fatal("rejoin")
			}
			got, _, ok := engineQueryState(555, 1)
			if !ok || len(got) != 2 || got[1] != out {
				t.Fatalf("result changed after load %+v -> %+v", out, got)
			}
		})
	}
}

func TestQuestCheckpointReload(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
	resetCharacters()
	defer resetCharacters()
	hero, _ := addCharacter("owner", d2rCharacter{Name: "Journey"})
	snap := charSnapshot{CurrentAct: 1}
	snap.Stages[10] = 7
	snap.Completed[1] = 4
	gear := []d2rSavedItem{{Code: "box", Quality: 2}, {Code: "cap", Container: 3, Sockets: 2, Ethereal: true, Quality: 2}}
	if !saveCharacterSnapshot("owner", hero.ID, &snap, 0, &gear, nil, 1) {
		t.Fatal("save")
	}
	resetCharacters()
	loadCharacters()
	c, ok := findCharacter("owner", hero.ID)
	if !ok || len(c.Items) != 2 || c.Items[1] != gear[1] || c.Quests[20] != 0 || c.HigherQuests[0][20] != 1 || c.QuestStages[1][10] != 7 || c.QuestStages[0][10] != 0 {
		t.Fatal("lost items or quest state across reload")
	}
}

func TestScrollToBook(t *testing.T) {
	for _, test := range []struct {
		name, scroll, book string
		qty                int32
		ok                 bool
	}{
		{"portal", "tsc", "tbk", 19, true},
		{"identify", "isc", "ibk", 0, true},
		{"full", "tsc", "tbk", 20, false},
		{"wrong", "isc", "tbk", 1, false},
		{"other", "hp1", "ibk", 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Scroll", Level: 5, StarterReceived: true}
			startProgressGame(t, hero)
			engineTickAll(555)
			gear := []d2rSavedItem{{Code: test.scroll, Quality: 2, Quantity: 1, ItemLevel: 1}, {Code: test.book, Quality: 2, Quantity: test.qty, X: 2, Y: 1, ItemLevel: 1}}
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
				t.Fatal("missing items")
			}
			before, _, ok := engineQueryState(555, 1)
			if !ok || len(before) != 2 || before[1].Quantity != test.qty {
				t.Fatalf("before %+v", before)
			}
			b := []byte{0x29}
			for _, v := range []uint32{ids[0], ids[1], 0, uint32(before[1].X), uint32(before[1].Y)} {
				b = binary.LittleEndian.AppendUint32(b, v)
			}
			if translateC2SUPDTo114d(b[:20]) != nil {
				t.Fatal("truncated packet")
			}
			engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{0x19}, ids[0]))
			for _, i := range []int{1, 5, 9, 13, 17} {
				bad := bytes.Clone(b)
				bad[i] ^= 8
				engineClientCmd(555, 1, translateC2SUPDTo114d(bad))
				if got, _, ok := engineQueryState(555, 1); !ok || len(got) != 2 || got[1].Quantity != test.qty {
					t.Fatal("accepted stale packet")
				}
			}
			for i := 0; i < 2; i++ {
				engineClientCmd(555, 1, translateC2SUPDTo114d(b))
			}
			items, _, ok := engineQueryState(555, 1)
			if !ok {
				t.Fatal("state")
			}
			if !test.ok {
				if len(items) != 2 || items[1].Quantity != test.qty {
					t.Fatalf("invalid refill %+v", items)
				}
			} else if len(items) != 1 || items[0].Quantity != test.qty+1 || items[0].Code != test.book {
				t.Fatalf("refill %+v", items)
			}
		})
	}
}

func TestEmptyTomePersistence(t *testing.T) {
	hero := d2rCharacter{Name: "Portal", Level: 4, StarterReceived: true}
	startProgressGame(t, hero)
	engineTickAll(555)
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "tbk", Quantity: 1, Quality: 2, ItemLevel: 1}}, nil) {
		t.Fatal("load")
	}
	engineClientWarp(555, 1, 2)
	engineTickAll(555)
	engineClientCmd(555, 1, []byte{0x3c, 220, 0, 0, 0, 255, 255, 255, 255})
	cast := func() bool {
		engineClientCmd(555, 1, []byte{0x0c, 1, 0, 1, 0})
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x60 {
				return true
			}
		}
		return false
	}
	if !cast() || cast() {
		t.Fatal("expected one portal")
	}
	_, items, _, ok := d2Engine.checkpoint(555, 1, true)
	if !ok || len(items) != 1 || items[0].Code != "tbk" || items[0].Quantity != 0 {
		t.Fatalf("last charge %+v", items)
	}
	if _, ok := engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, items, nil) {
		t.Fatal("rejoin")
	}
	if got, _, ok := engineQueryState(555, 1); !ok || len(got) != 1 || got[0] != items[0] {
		t.Fatalf("empty tome recharged %+v", got)
	}
}

func TestSocketContents(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		word                bool
	}{
		{"lore", "r09", "r12", true}, {"reversed", "r12", "r09", false}, {"jewel", "jew", "gpr", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Socket", Level: 70, StarterReceived: true}
			startProgressGame(t, hero)
			engineTickAll(555)
			gear := []d2rSavedItem{
				{Code: "cap", Quality: 2, Sockets: 2, ItemLevel: 45, ItemSeed: 678},
				{Code: tc.first, Quality: 2, ItemLevel: 36, X: 3, ItemSeed: 111},
				{Code: tc.second, Quality: 2, ItemLevel: 36, X: 4, ItemSeed: 222},
				{Code: "r01", Quality: 2, ItemLevel: 1, X: 5},
				{Code: "hp1", Quality: 2, ItemLevel: 1, X: 6},
			}
			if tc.first == "jew" {
				gear[1].Quality = 4
				gear[1].PrefixID = 1
			}
			if !engineLoadState(555, 1, gear, nil) {
				t.Fatal("load")
			}
			var ids []uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 {
					ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
				}
			}
			if len(ids) != len(gear) {
				t.Fatalf("missing items %v", ids)
			}
			insert := func(src int, x byte) {
				b := binary.LittleEndian.AppendUint32([]byte{0x28}, ids[src])
				b = binary.LittleEndian.AppendUint32(b, ids[0])
				b = append(b, make([]byte, 12)...)
				b[17] = x
				engineClientCmd(555, 1, translateC2SUPDTo114d(b))
			}
			insert(4, 0)
			insert(2, 1)
			if got, _, ok := engineQueryState(555, 1); !ok || len(got) != 5 {
				t.Fatal("invalid socket input accepted")
			}
			insert(1, 0)
			insert(1, 0)
			insert(2, 0)
			insert(3, 0)
			got, _, ok := engineQueryState(555, 1)
			if !ok || len(got) != 3 || got[0].Fillers[0].Code != tc.first || got[0].Fillers[1].Code != tc.second || got[0].Fillers[0].ItemSeed != 111 || got[0].Fillers[0].Prefix != gear[1].PrefixID || (got[0].Runeword != 0) != tc.word {
				t.Fatalf("insert %+v", got)
			}
			cap := got[0]
			engineClientCmd(555, 1, selectItemDrop(ids[0]))
			collectGamePackets(t)
			engineClientCmd(555, 1, translateC2SUPDTo114d(binary.LittleEndian.AppendUint32([]byte{0x43, 4, 0, 0, 0}, ids[0])))
			var attachments int
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 0x13 && b[8] == 4 && binary.LittleEndian.Uint32(b[9:]) == ids[0] {
					attachments++
				}
			}
			if attachments != 2 {
				t.Fatalf("pickup attachments %d", attachments)
			}
			_, saved, _, ok := d2Engine.checkpoint(555, 1, true)
			if !ok || len(saved) != 3 || saved[2].Fillers != cap.Fillers || saved[2].Runeword != cap.Runeword {
				t.Fatal("dropped gear changed")
			}
			raw, err := json.Marshal(saved)
			var restored []d2rSavedItem
			if err != nil || json.Unmarshal(raw, &restored) != nil {
				t.Fatal("socket save round trip")
			}
			if _, ok := engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, restored, nil) {
				t.Fatal("reload")
			}
			if items, _, ok := engineQueryState(555, 1); !ok || len(items) != 3 || items[2] != saved[2] {
				t.Fatal("reloaded gear changed")
			}
			var owner uint32
			var children []uint32
			for _, b := range collectGamePackets(t) {
				if b[0] != 0x9d {
					continue
				}
				if len(b) < 25 || len(b) > 252 {
					t.Fatalf("item size %d", len(b))
				}
				id := binary.LittleEndian.Uint32(b[4:])
				body := b[13:]
				if b[1] == 4 && readBitsLE(body, 60, 24) == 0x706163 {
					if readBitsLE(body, 92, 3) != 2 {
						t.Fatal("missing socket count")
					}
					owner = id
				}
				if b[1] == 0x13 {
					if owner == 0 || b[8] != 4 || binary.LittleEndian.Uint32(b[9:]) != owner || id == owner || id == 0 || body[5]>>2&7 != 6 || int(body[6]>>1&15) != len(children) {
						t.Fatalf("bad socket attachment %x", b)
					}
					children = append(children, id)
				}
			}
			if len(children) != 2 || children[0] == children[1] {
				t.Fatalf("children %v", children)
			}
		})
	}
}

func TestStackAndCubeController(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Stacks", Level: 10, StarterReceived: true})
	engineTickAll(555)
	gear := []d2rSavedItem{
		{Code: "key", Quality: 2, Quantity: 5},
		{Code: "key", Quality: 2, Quantity: 10, X: 1},
		{Code: "box", Quality: 2, Quantity: 1, X: 2},
		{Code: "key", Quality: 2, Quantity: 1, X: 4},
	}
	if !engineLoadState(555, 1, gear, nil) {
		t.Fatal("load")
	}
	var ids []uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
		}
	}
	if len(ids) != len(gear) {
		t.Fatal(ids)
	}
	send := func(op byte, src, dst int, boxX, x, y byte) {
		b := binary.LittleEndian.AppendUint32([]byte{op}, ids[src])
		b = binary.LittleEndian.AppendUint32(b, ids[dst])
		b = append(b, make([]byte, 12)...)
		b[13], b[17], b[19] = boxX, x, y
		engineClientCmd(555, 1, translateC2SUPDTo114d(b))
	}
	send(0x21, 0, 1, 0, 2, 0)
	send(0x21, 2, 1, 0, 1, 0)
	send(0x2a, 1, 2, 3, 1, 1)
	send(0x2a, 1, 0, 0, 1, 1)
	if a, _, ok := engineQueryState(555, 1); !ok || len(a) != 4 || a[0].Quantity != 5 || a[1].Quantity != 10 || a[1].Container != 0 {
		t.Fatal("bad target accepted")
	}
	send(0x21, 0, 1, 0, 1, 0)
	send(0x21, 0, 1, 0, 1, 0)
	if a, _, ok := engineQueryState(555, 1); !ok || len(a) != 4 || a[0].Quantity != 3 || a[1].Quantity != 12 {
		t.Fatalf("partial merge %+v", a)
	}
	send(0x21, 0, 3, 0, 4, 0)
	send(0x2a, 3, 2, 2, 1, 1)
	send(0x2a, 3, 2, 2, 0, 0)
	a, _, ok := engineQueryState(555, 1)
	if !ok || len(a) != 3 || a[2].Container != 3 || a[2].X != 1 || a[2].Y != 1 || a[2].Quantity != 4 {
		t.Fatalf("cube move %+v", a)
	}
}

func TestStashedCube(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Bank", Level: 30, StarterReceived: true})
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
			x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
		}
	}
	if x == 0 {
		t.Fatal("missing stash")
	}
	gear := []d2rSavedItem{{Code: "key", Quality: 2, ItemLevel: 1, Quantity: 3}, {Code: "box", Quality: 2, ItemLevel: 1, Container: 4, X: 2, Y: 1}, {Code: "key", Quality: 2, ItemLevel: 1, Container: 4, X: 6, Quantity: 2}}
	for i := range 3 {
		gear = append(gear, d2rSavedItem{Code: "rvs", Quality: 2, ItemLevel: 1, Container: 3, X: uint8(i)})
	}
	if !engineLoadState(555, 1, gear, nil) {
		t.Fatal("load")
	}
	var box, src, dst uint32
	var inputs [3]uint32
	for _, b := range collectGamePackets(t) {
		if b[0] != 0x9d || b[1] != 4 {
			continue
		}
		id := binary.LittleEndian.Uint32(b[4:])
		col := readBitsLE(b[13:], 49, 4)
		switch readBitsLE(b[13:], 57, 3) {
		case 1:
			src = id
		case 4:
			inputs[col] = id
		case 5:
			if col == 2 {
				box = id
			} else {
				dst = id
			}
		}
	}
	if box == 0 || src == 0 || dst == 0 || inputs[0] == 0 || inputs[1] == 0 || inputs[2] == 0 {
		t.Fatalf("missing ids %d %d %d %v", box, src, dst, inputs)
	}
	state := func() []d2rSavedItem {
		a, _, ok := engineQueryState(555, 1)
		if !ok {
			t.Fatal("query")
		}
		return a
	}
	before := state()
	packet := append(goldRequest(0x20, box), 4, 0x12, 2)
	for i, id := range inputs {
		packet = binary.LittleEndian.AppendUint32(packet, id)
		packet = append(packet, byte(i))
	}
	send := func(b []byte) {
		p := translateC2SUPDTo114d(b)
		if p == nil {
			t.Fatalf("bad packet %x", b)
		}
		engineClientCmd(555, 1, p)
	}
	merge := goldRequest(0x21, src, dst, 0, 4, 6)
	engineClientPos(555, 1, x+65, y)
	for _, p := range [][]byte{packet, goldRequest(0x18, box, 0, 1, 0), goldRequest(0x54, src, 0, 0, 4, 0), goldRequest(0x5c, inputs[0], 0, 3, 0), merge} {
		send(p)
		if !reflect.DeepEqual(before, state()) {
			t.Fatalf("remote action accepted %x", p)
		}
	}
	engineClientPos(555, 1, x+1, y)
	for _, offset := range []int{5, 6} {
		bad := bytes.Clone(packet)
		bad[offset] = 0
		send(bad)
	}
	if !reflect.DeepEqual(before, state()) {
		t.Fatal("stale Cube location accepted")
	}
	send(packet)
	send(packet)
	send(merge)
	after := state()
	if len(after) != 3 {
		t.Fatalf("unexpected result %+v", after)
	}
	for _, it := range after {
		switch it.Code {
		case "rvl":
			if it.Container != 3 {
				t.Fatal("result outside Cube")
			}
		case "box":
			if it.Container != 4 {
				t.Fatal("Cube moved")
			}
		case "key":
			if it.Container != 4 || it.Quantity != 5 {
				t.Fatal("merge failed")
			}
		default:
			t.Fatalf("unexpected item %s", it.Code)
		}
	}
}

func TestStorageCursorActions(t *testing.T) {
	for name, page := range map[string]uint8{"cube": 3, "stash": 4} {
		for _, tc := range []struct {
			name, src, dst    string
			op                byte
			start, want, left int32
		}{
			{"partial", "key", "key", 0x21, 10, 12, 3},
			{"merge", "key", "key", 0x21, 1, 6, 0},
			{"socket", "r01", "cap", 0x28, 1, 1, 0},
			{"scroll", "tsc", "tbk", 0x29, 19, 20, 0},
			{"stored-tome", "isc", "ibk", 0x29, 0, 1, 0},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				startProgressGame(t, d2rCharacter{Name: "Storage", Level: 70, StarterReceived: true})
				var x, y uint16
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
						x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
					}
				}
				gear := []d2rSavedItem{
					{Code: tc.src, Container: page, X: 1, Y: 1, Quality: 2, Quantity: 1, ItemLevel: 1, ItemSeed: 321},
					{Code: tc.dst, X: 3, Y: 1, Quality: 2, Quantity: tc.start, ItemLevel: 45},
					{Code: "box", Quality: 2, Quantity: 1, ItemLevel: 1},
				}
				if tc.name == "stored-tome" {
					gear[1].Container = page
					gear[1].X = 2
				}
				col := uint32(gear[1].X)
				if tc.op == 0x21 {
					gear[0].Quantity = 5
				}
				if tc.op == 0x28 {
					gear[1].Sockets = 2
				}
				if x == 0 || !engineLoadState(555, 1, gear, nil) {
					t.Fatal("load")
				}
				var src, dst uint32
				for _, b := range collectGamePackets(t) {
					if b[0] != 0x9d || b[1] != 4 {
						continue
					}
					switch readBitsLE(b[13:], 49, 4) {
					case 1:
						src = binary.LittleEndian.Uint32(b[4:])
					case col:
						dst = binary.LittleEndian.Uint32(b[4:])
					}
				}
				if src == 0 || dst == 0 {
					t.Fatal("missing items")
				}
				send := func(op byte, words ...uint32) {
					engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(op, words...)))
				}
				act := func(col uint32) {
					if tc.op == 0x29 {
						send(tc.op, src, dst, uint32(gear[1].Container), col, 1)
					} else {
						send(tc.op, src, dst, 0, 0, col|1<<16)
					}
				}
				before, _, ok := engineQueryState(555, 1)
				if !ok || len(before) != 3 {
					t.Fatal("initial state")
				}
				if page == 4 {
					engineClientPos(555, 1, x+65, y)
					act(col)
				}
				engineClientPos(555, 1, x+1, y)
				send(0x19, src, 1, 1, uint32(page))
				act(col + 1)
				if got, _, ok := engineQueryState(555, 1); !ok || !reflect.DeepEqual(got, before) {
					t.Fatal("invalid request changed items")
				}
				collectGamePackets(t)
				act(col)
				act(col)
				restored := false
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x9d && b[1] == 4 && binary.LittleEndian.Uint32(b[4:]) == src && readBitsLE(b[13:], 57, 3) == uint32(page+1) {
						restored = true
					}
				}
				if !restored {
					t.Error("cursor origin not restored")
				}
				_, saved, _, ok := d2Engine.checkpoint(555, 1, true)
				if !ok {
					t.Fatal("checkpoint")
				}
				var found bool
				var left int32
				for _, it := range saved {
					if it.Container == page && it.X == 1 {
						left = it.Quantity
						if it.Code != tc.src || it.X != 1 || it.Y != 1 {
							t.Fatal("source moved")
						}
					}
					if it.Code == tc.dst && it.Container == gear[1].Container {
						found = it.Quantity == tc.want
						if tc.op == 0x28 {
							found = it.Fillers[0].Code == tc.src && it.Fillers[0].ItemSeed == 321 && it.Fillers[1].Code == ""
						}
					}
				}
				if !found || left != tc.left {
					t.Fatalf("destination correct %v, remaining %d want %d", found, left, tc.left)
				}
			})
		}
	}
}
