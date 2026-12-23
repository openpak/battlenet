package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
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
		{"locked", []string{"r17", "gfv", "r17", "r17"}, "", false},
		{"invalid", []string{"r01", "r02", "r01"}, "", false},
		{"ring", []string{"rin", "rin", "rin"}, "amu", false},
		{"repair", []string{"r08", "cap"}, "cap", false},
		{"socket", []string{"cap", "r08", "r10", "gpb"}, "cap", false},
		{"staff", []string{"vip", "msf"}, "hst", false},
		{"flail", []string{"qhr", "qey", "qbr", "qf1"}, "qf2", false},
		{"ethereal", []string{"r08", "cap"}, "", false},
		{"unsupported", []string{"leg", "tbk"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Recipe", Level: 50, HP: 100, MaxHP: 100, StarterReceived: true}
			if tc.ladder {
				hero.Flags |= 64
			}
			startProgressGame(t, hero)
			engineTickAll(555)
			gear := []d2rSavedItem{{Code: "box", Quality: 2, ItemLevel: 1}}
			for i, code := range tc.inputs {
				it := d2rSavedItem{Code: code, Quality: 2, ItemLevel: 40, Container: 3, X: uint8(i % 3), Y: uint8(i / 3)}
				if code == "rin" {
					it.Quality = 4
					it.PrefixID = 1
				}
				if code == "cap" {
					it.Wear = 5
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
			snap, items, _, ok := d2Engine.checkpoint(555, 1, true)
			if !ok || snap == nil {
				t.Fatal("checkpoint")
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
