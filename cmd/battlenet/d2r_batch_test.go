package main

import (
	"encoding/binary"
	"slices"
	"testing"
)

func TestControllerBatchFraming(t *testing.T) {
	for _, tc := range []struct {
		op, count byte
		n         int
		valid     bool
	}{
		{0x4e, 0, 12, true}, {0x4e, 99, 507, true}, {0x4e, 100, 512, false}, {0x4e, 255, 1287, false},
		{0x5d, 0, 98, false}, {0x5d, 1, 98, true}, {0x5d, 16, 98, true}, {0x5d, 17, 98, false},
	} {
		b := make([]byte, tc.n)
		b[0] = tc.op
		if tc.op == 0x4e {
			b[6] = tc.count
		} else {
			b[1] = tc.count
		}
		n, _, ok := clientPacketLen(tc.op, b[:7])
		if !ok || n != tc.n || (translateC2SUPDTo114d(b) != nil) != tc.valid {
			t.Fatal(tc)
		}
		for _, bad := range [][]byte{b[:1], b[:tc.n-1], append(b, 0)} {
			if translateC2SUPDTo114d(bad) != nil {
				t.Fatal("bad length", tc)
			}
		}
	}
}

func TestControllerBatchMoves(t *testing.T) {
	hero := d2rCharacter{Name: "Arrange", Level: 35, StarterReceived: true}
	join := startProgressMode(t, hero, 0x01403123, 0, 0)
	gear := []d2rSavedItem{
		{Code: "hp1", Quality: 2, X: 0, Y: 1}, {Code: "mp1", Quality: 2, X: 1, Y: 1},
		{Code: "cap", Quality: 6, ItemLevel: 25, ItemSeed: 55, X: 2}, {Code: "box", Quality: 2, X: 5},
		{Code: "rin", Quality: 2, X: 0, Container: 3}, {Code: "amu", Quality: 2, X: 0, Container: 4},
		{Code: "hp2", Quality: 2, X: 2, Container: 2}, {Code: "lbl", Quality: 2, Container: 1, BodyLoc: 8},
	}
	if !engineLoadState(555, 1, gear, nil) {
		t.Fatal("load")
	}
	var ids []uint32
	var cube, stash uint32
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
			x = binary.LittleEndian.Uint16(b[8:])
			y = binary.LittleEndian.Uint16(b[10:])
		}
		if b[0] == 0x9d && b[1] == 4 {
			id := binary.LittleEndian.Uint32(b[4:])
			switch readBitsLE(b[13:], 57, 3) {
			case 4:
				cube = id
			case 5:
				stash = id
			default:
				ids = append(ids, id)
			}
		}
	}
	if len(ids) != 4 || cube == 0 || stash == 0 || x == 0 {
		t.Fatal("missing items", ids, cube, stash, x)
	}
	query := func() []d2rSavedItem {
		t.Helper()
		items, _, ok := engineQueryState(555, 1)
		if !ok || len(items) != len(gear) {
			t.Fatal("inventory count", len(items))
		}
		return items
	}
	send := func(b []byte) {
		t.Helper()
		raw := translateC2SUPDTo114d(b)
		if raw == nil {
			t.Fatal("translation")
		}
		engineClientCmd(555, 1, raw)
	}
	reject := func(b []byte) {
		t.Helper()
		before := query()
		send(b)
		if !slices.Equal(before, query()) {
			t.Fatal("partial commit", b)
		}
	}
	type move struct {
		id   uint32
		cell byte
	}
	arrange := func(page byte, owner uint32, moves ...move) []byte {
		b := binary.LittleEndian.AppendUint32([]byte{0x4e, page}, owner)
		b = append(b, byte(len(moves)-1))
		for _, m := range moves {
			b = append(binary.LittleEndian.AppendUint32(b, m.id), m.cell)
		}
		return b
	}
	check := func(code string, page, col, row byte) {
		t.Helper()
		for _, it := range query() {
			if it.Code == code && it.Container == page && it.X == col && it.Y == row {
				return
			}
		}
		t.Fatal("wrong position", code, page, col, row)
	}
	owner := join.PlayerGUID
	swap := move{ids[0], 0x11}
	reject(arrange(0, owner+1, move{ids[0], 0x20}))
	reject(arrange(0, owner, swap))
	reject(arrange(0, owner, swap, move{ids[1], 0x11}))
	reject(arrange(0, owner, swap, move{ids[0], 0x12}))
	reject(arrange(0, owner, swap, move{ids[1], 0x13}))
	reject(arrange(0, owner, move{ids[2], 0x39}))
	reject(arrange(0, owner, move{ids[0], 0x20}, move{stash, 0x21}))
	sort := arrange(0, owner, swap, move{ids[1], 0x10}, move{ids[2], 0x28})
	send(sort)
	check("hp1", 0, 1, 1)
	check("mp1", 0, 0, 1)
	check("cap", 0, 8, 2)
	var actions []byte
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d {
			actions = append(actions, b[1])
		}
	}
	if !slices.Equal(actions, []byte{5, 5, 5, 4, 4, 4}) {
		t.Fatal(actions)
	}
	reject(sort)
	send(arrange(3, owner, move{cube, 0x32}))
	check("rin", 3, 2, 3)
	engineClientPos(555, 1, x+65, y)
	store := arrange(4, owner, move{stash, 0x99})
	reject(store)
	engineClientPos(555, 1, x+1, y)
	send(store)
	check("amu", 4, 9, 9)
	refill := func(second uint32, source, slot byte) []byte {
		b := make([]byte, 98)
		b[0], b[1] = 0x5d, 2
		binary.LittleEndian.PutUint32(b[2:], ids[0])
		b[6], b[7] = 0x11, 0
		binary.LittleEndian.PutUint32(b[8:], second)
		b[12], b[13] = source, slot
		return b
	}
	reject(refill(ids[0], 0x11, 1))
	reject(refill(ids[1], 0x10, 0))
	reject(refill(ids[1], 0x10, 2))
	reject(refill(ids[1], 0x10, 8))
	reject(refill(ids[1], 0x11, 1))
	reject(refill(ids[2], 0x28, 1))
	reject(refill(stash, 0x99, 1))
	belt := refill(ids[1], 0x10, 4)
	send(belt)
	check("hp1", 2, 0, 0)
	check("mp1", 2, 4, 0)
	check("hp2", 2, 2, 0)
	reject(belt)
	_, items, merc, ok := d2Engine.checkpoint(555, 1, true)
	if !ok {
		t.Fatal("save")
	}
	if _, ok := engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, items, merc) {
		t.Fatal("reload")
	}
	if !slices.Equal(items, query()) {
		t.Fatal("changed on rejoin")
	}
}

func TestControllerBatchHands(t *testing.T) {
	for _, mode := range []string{"quick", "cursor", "weak", "full"} {
		t.Run(mode, func(t *testing.T) {
			hero := d2rCharacter{Name: "Hands", Class: 3, Level: 35, Strength: 90, Dexterity: 60, StarterReceived: true}
			if mode == "weak" {
				hero.Strength = 69
			}
			join := startProgressMode(t, hero, 0x01403123, 0, 0)
			items := []d2rSavedItem{
				{Code: "hax", Container: 1, BodyLoc: 4, Quality: 2}, {Code: "buc", Container: 1, BodyLoc: 5, Quality: 2},
				{Code: "gix", Quality: 2, X: 0, Y: 0}, {Code: "cap", Quality: 2, X: 8, Y: 1},
			}
			if mode == "full" {
				for y := byte(0); y < 4; y++ {
					for x := byte(0); x < 10; x++ {
						if (x < 2 && y < 3) || (x >= 8 && (y == 1 || y == 2)) {
							continue
						}
						items = append(items, d2rSavedItem{Code: "hp1", Quality: 2, X: x, Y: y})
					}
				}
			}
			if !engineLoadState(555, 1, items, nil) {
				t.Fatal("gear")
			}
			var incoming, right, left uint32
			for _, b := range collectGamePackets(t) {
				if b[0] != 0x9d {
					continue
				}
				id := binary.LittleEndian.Uint32(b[4:])
				if b[1] == 4 && readBitsLE(b[13:], 49, 8) == 0 {
					incoming = id
				}
				if b[1] == 6 {
					switch readBitsLE(b[13:], 45, 4) {
					case 4:
						right = id
					case 5:
						left = id
					}
				}
			}
			if incoming == 0 || right == 0 || left == 0 {
				t.Fatal("missing gear", incoming, right, left)
			}
			send := func(op byte, v ...uint32) {
				t.Helper()
				b := translateC2SUPDTo114d(goldRequest(op, v...))
				if len(b) == 0 {
					t.Fatal("translation")
				}
				engineClientCmd(555, 1, b)
			}
			query := func() []d2rSavedItem {
				t.Helper()
				gear, _, ok := engineQueryState(555, 1)
				if !ok || len(gear) != len(items) {
					t.Fatal("lost items")
				}
				return gear
			}
			before := query()
			owner := join.PlayerGUID
			send(0x5a, incoming, right, left, owner, 0, 0, 4, 0, 1)
			send(0x5a, incoming, right, left, owner, 0, 0, 4, 0, 8)
			send(0x5a, incoming, right, left+77, owner, 0, 0, 4, 0, 2)
			send(0x5a, incoming, right, left, owner+1, 0, 0, 4, 0, 2)
			send(0x5a, incoming, right, left, owner, 0, 1, 4, 0, 2)
			send(0x1e, incoming, right, left, 4, 0)
			if !slices.Equal(before, query()) {
				t.Fatal("invalid exchange mutated gear")
			}
			if mode == "cursor" {
				send(0x19, incoming, 0, 0, 0)
				send(0x1e, incoming, right, left, 4, 0)
				send(0x18, right, 2, 0, 0)
			} else {
				send(0x5a, incoming, right, left, owner, 0, 0, 4, 0, 2)
			}
			after := query()
			if mode == "weak" || mode == "full" {
				if !slices.Equal(before, after) {
					t.Fatal("invalid displacement")
				}
				return
			}
			for _, it := range after {
				switch it.Code {
				case "gix":
					if it.Container != 1 || it.BodyLoc != 4 {
						t.Fatal("axe not equipped")
					}
				case "buc":
					if it.Container != 0 || it.X != 0 || it.Y != 0 {
						t.Fatal("wrong shield location")
					}
				case "hax":
					if it.Container != 0 || it.X != 2 || it.Y != 0 {
						t.Fatal("wrong hand axe location")
					}
				}
			}
			send(0x5a, incoming, right, left, owner, 0, 0, 4, 0, 2)
			if !slices.Equal(after, query()) {
				t.Fatal("replayed")
			}
		})
	}
}

func TestControllerBatchPairRules(t *testing.T) {
	for _, tc := range []struct {
		name            string
		class           uint64
		incoming, other string
		slot            byte
		allowed         bool
	}{
		{"shield", 3, "hax", "buc", 4, true},
		{"shieldAndAxe", 3, "gix", "buc", 4, false},
		{"twoShields", 3, "buc", "buc", 5, false},
		{"paladinSwords", 3, "2hs", "hax", 4, false},
		{"barbarianSwords", 4, "2hs", "hax", 4, true},
		{"alternateHands", 4, "gix", "hax", 11, false},
		{"alternateSwords", 4, "2hs", "hax", 12, true},
		{"claws", 6, "ktr", "ktr", 5, true},
		{"mixed", 6, "hax", "ktr", 4, false},
		{"arrows", 0, "sbw", "aqv", 4, true},
		{"bolts", 0, "sbw", "cqv", 4, false},
		{"bow", 0, "aqv", "sbw", 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Pair", Class: tc.class, Level: 60, Strength: 120, Dexterity: 120, StarterReceived: true})
			opposite := byte(9)
			if tc.slot > 10 {
				opposite = 23
			}
			if !engineLoadState(555, 1, []d2rSavedItem{{Code: tc.incoming, Quality: 2}, {Code: tc.other, Container: 1, BodyLoc: opposite - tc.slot, Quality: 2}}, nil) {
				t.Fatal("load")
			}
			var id uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 {
					id = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if id == 0 {
				t.Fatal("no bag item")
			}
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x56, id, 0, 0, 0, uint32(tc.slot))))
			items, _, ok := engineQueryState(555, 1)
			if !ok || len(items) != 2 {
				t.Fatal("lost items")
			}
			equipped := false
			for _, item := range items {
				if item.Container == 1 && item.BodyLoc == tc.slot && item.Code == tc.incoming {
					equipped = true
				}
			}
			if equipped != tc.allowed {
				t.Fatal("equipped", equipped)
			}
		})
	}
}
