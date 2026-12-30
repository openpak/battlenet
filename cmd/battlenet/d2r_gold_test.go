package main

import (
	"encoding/binary"
	"maps"
	"testing"
)

func goldRequest(op byte, words ...uint32) []byte {
	b := []byte{op}
	for _, v := range words {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return b
}

func TestPersonalGold(t *testing.T) {
	seedJoinRoster(t)
	hero, _ := addCharacter("bank", d2rCharacter{Name: "Bank", Gold: 90000, StashGold: 2499990})
	hero.Level = 10
	player := startProgressMode(t, hero, 0x01403123, 0, 0).PlayerGUID
	var x, y uint32
	for _, b := range collectGamePackets(t) {
		switch b[0] {
		case 0x51:
			if binary.LittleEndian.Uint16(b[6:]) == 267 {
				x = uint32(binary.LittleEndian.Uint16(b[8:]))
				y = uint32(binary.LittleEndian.Uint16(b[10:]))
			}
		}
	}
	if player == 0 || x == 0 {
		t.Fatalf("missing player %d or stash %d", player, x)
	}
	engineClientPos(555, 1, uint16(x+1), uint16(y))
	check := func(gold, bank uint32) {
		t.Helper()
		s, ok := engineSnapshot(555, 1, engOpQuerySnap)
		if !ok || !s.HasStashGold || s.Gold != gold || s.StashGold != bank {
			t.Fatalf("expected %d / %d got %+v", gold, bank, s)
		}
	}
	send := func(op byte, values ...uint32) {
		t.Helper()
		cmd := translateC2SUPDTo114d(goldRequest(op, values...))
		if cmd == nil {
			t.Fatal("untranslated gold request")
		}
		engineClientCmd(555, 1, cmd)
	}
	deposit := func(id uint32, n int32) { send(0x27, id, 2499990, 90000, uint32(-n)) }
	deposit(player+1, 1)
	deposit(player, 11)
	send(0x27, player, 2499990, 90000, 10000)
	send(0x27, player, 2499990, 90000, 0x80000000)
	send(0x27, player, 2499990, 90000, 0x7fffffff)
	check(90000, 2499990)
	deposit(player, 10)
	deposit(player, 10)
	check(89990, 2500000)
	send(0x27, player, 2500000, 89990, 0)
	check(89991, 2499999)
	send(0x27, player, 2499999, 89991, 10008)
	check(100000, 2489990)
	send(0x47, 100000, 0)
	send(0x47, 99999, 1)
	send(0x47, 100000, 100001)
	check(100000, 2489990)
	send(0x47, 100000, 80000)
	send(0x47, 100000, 80000)
	check(20000, 2489990)
	var pile uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9c && b[1] == 0 && readBitsLE(b[8:], 77, 24) == 0x646c67 {
			if pile != 0 || readBitsLE(b[8:], 109, 1) != 1 || readBitsLE(b[8:], 110, 32) != 80000 {
				t.Fatal("duplicate or truncated gold")
			}
			pile = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if pile == 0 {
		t.Fatal("missing pile")
	}
	send(0x43, 4, pile)
	check(100000, 2489990)
	engineClientWarp(555, 1, 2)
	send(0x27, player, 2489990, 100000, ^uint32(0))
	check(100000, 2489990)
	s, ok := engineRemoveClient(555, 1)
	if !ok || !saveCharacterSnapshot("bank", hero.ID, s, 0, nil, nil, 0) {
		t.Fatal("save")
	}
	resetCharacters()
	loadCharacters()
	saved, ok := findCharacter("bank", hero.ID)
	if !ok || saved.Gold != 100000 || saved.StashGold != 2489990 {
		t.Fatal("balances lost on reload")
	}
}

func TestStashPayment(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Buyer", Level: 5, Gold: 10, StashGold: 29})
	var npc, offer uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 148 {
			npc = binary.LittleEndian.Uint32(b[1:])
			engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
		}
	}
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x2f, npc)))
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x38, 1, npc)))
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9c && b[1] == 0xb {
			offer = binary.LittleEndian.Uint32(b[4:])
			break
		}
	}
	if offer == 0 {
		t.Fatal("no offer")
	}
	trade := make([]byte, 24)
	trade[0] = 0x32
	binary.LittleEndian.PutUint32(trade[5:], offer)
	binary.LittleEndian.PutUint32(trade[9:], npc)
	for range 2 {
		engineClientCmd(555, 1, translateC2SUPDTo114d(trade))
	}
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 1 {
		t.Fatalf("purchases %d", len(items))
	}
	snap, ok := engineRemoveClient(555, 1)
	if !ok || snap.Gold != 0 || snap.StashGold != 9 {
		t.Fatalf("payment %+v", snap)
	}
}

func TestGambleRefresh(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Gambler", Level: 90, Field4: 2, StashGold: 100000, StarterReceived: true})
	var gheed uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 147 {
			gheed = binary.LittleEndian.Uint32(b[1:])
			engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
		}
	}
	send := func(raw []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(raw)) }
	send(goldRequest(0x2f, gheed))
	send(goldRequest(0x38, 2, gheed))
	ring := func() uint32 {
		t.Helper()
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9c && b[1] == 11 {
				return binary.LittleEndian.Uint32(b[4:])
			}
		}
		t.Fatal("no available ring")
		return 0
	}
	buy := func(id uint32) {
		b := make([]byte, 24)
		b[0] = 0x32
		binary.LittleEndian.PutUint32(b[5:], id)
		binary.LittleEndian.PutUint32(b[9:], gheed)
		send(b)
	}
	first := ring()
	buy(first)
	second := ring()
	if first == second {
		t.Fatal("stale offer")
	}
	buy(first)
	buy(second)
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 2 {
		t.Fatalf("expected two rings, got %d", len(items))
	}
	for _, it := range items {
		if it.Code != "rin" || it.ItemLevel < 85 || it.ItemLevel > 94 || it.Quality < 4 {
			t.Fatalf("gamble %+v", it)
		}
	}
	snap, ok := engineRemoveClient(555, 1)
	if !ok || snap.Gold != 0 || snap.StashGold != 0 {
		t.Fatal("gambling payment")
	}
}

func TestLegacyGold(t *testing.T) {
	for _, size := range []int{54, 108} {
		s, ok := parseSnapshotFrame(make([]byte, size))
		if !ok || s.HasStashGold {
			t.Fatal("legacy snapshot overwrites personal stash")
		}
	}
	for _, op := range []byte{0x27, 0x47} {
		for _, n := range []int{clientPacketSizes[op] - 1, clientPacketSizes[op] + 1} {
			b := make([]byte, n)
			b[0] = op
			if translateC2SUPDTo114d(b) != nil {
				t.Fatalf("bad frame %x", op)
			}
		}
	}
}

func TestRepairBackpackAndDistance(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Repairs", Level: 10, Gold: 1, StashGold: 3, StarterReceived: true})
	var smith uint32
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 154 {
			smith = binary.LittleEndian.Uint32(b[1:])
			x, y = binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])
		}
	}
	if smith == 0 || !engineLoadState(555, 1, []d2rSavedItem{
		{Code: "qui", Quality: 2, ItemLevel: 1, Wear: 4},
		{Code: "qui", Quality: 2, ItemLevel: 1, Wear: 4, Container: 1, BodyLoc: 3, Ethereal: true},
	}, nil) {
		t.Fatal("setup")
	}
	var id uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			id = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if id == 0 {
		t.Fatal("missing backpack item")
	}
	send := func(raw []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(raw)) }
	talk := func() { send(goldRequest(0x2f, smith)) }
	repair := func(item uint32, want byte) {
		t.Helper()
		req := make([]byte, 16)
		req[0] = 0x35
		binary.LittleEndian.PutUint32(req[4:], smith)
		binary.LittleEndian.PutUint32(req[12:], item)
		send(req)
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x2a && binary.LittleEndian.Uint32(b[7:]) == item {
				if b[2] != want {
					t.Fatalf("repair %d status %d want %d", item, b[2], want)
				}
				return
			}
		}
		t.Fatal("missing repair result")
	}
	engineClientPos(555, 1, x+1, y)
	talk()
	repair(0xffffffff, 12)
	repair(id+999, 12)
	engineClientPos(555, 1, x+40, y)
	repair(id, 12)
	talk()
	engineClientPos(555, 1, x+1, y)
	repair(id, 12)
	if s, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || s.Gold != 1 || s.StashGold != 3 {
		t.Fatalf("invalid repair charge %+v", s)
	}
	talk()
	repair(id, 0)
	repair(id, 12)
	if s, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || s.Gold != 0 || s.StashGold != 1 {
		t.Fatalf("repair balance %+v", s)
	}
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 2 {
		t.Fatal(items)
	}
	for _, it := range items {
		if it.Ethereal && it.Wear != 4 || !it.Ethereal && it.Wear != 0 {
			t.Fatal(it)
		}
	}
}

func TestVendorDistanceAndTome(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Books", Level: 10, Gold: 500, StarterReceived: true})
	var id uint32
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 148 {
			id = binary.LittleEndian.Uint32(b[1:])
			x, y = binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])
		}
	}
	send := func(raw []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(raw)) }
	open := func() uint32 {
		t.Helper()
		send(goldRequest(0x2f, id))
		send(goldRequest(0x38, 1, id))
		var offers []uint32
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9c && b[1] == 11 {
				offers = append(offers, binary.LittleEndian.Uint32(b[4:]))
			}
		}
		if len(offers) < 6 {
			t.Fatal(offers)
		}
		return offers[4]
	}
	buy := func(offer uint32) {
		req := make([]byte, 24)
		req[0] = 0x32
		binary.LittleEndian.PutUint32(req[5:], offer)
		binary.LittleEndian.PutUint32(req[9:], id)
		send(req)
	}
	engineClientPos(555, 1, x+1, y)
	stale := open()
	engineClientPos(555, 1, x+40, y)
	buy(stale)
	engineClientPos(555, 1, x+1, y)
	buy(stale)
	fresh := open()
	buy(stale)
	buy(fresh)
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 1 || items[0].Code != "tbk" || items[0].Quantity != 5 {
		t.Fatal(items)
	}
	if s, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || s.Gold != 0 {
		t.Fatalf("book charge %+v", s)
	}
}

func TestVendorSupplies(t *testing.T) {
	for _, tc := range []struct {
		name       string
		npc        uint16
		difficulty byte
		buys       []int
		want       map[string]int
		gold       uint32
	}{
		{"smith", 154, 0, []int{0, 1, 0}, map[string]int{"aqv": 400, "cqv": 150}, 10000 - 2*46 - 34},
		{"remedies", 148, 0, []int{6, 7, 8, 9, 9}, map[string]int{"vps": 1, "yps": 1, "wms": 1, "key": 2}, 10000 - 25 - 40 - 25 - 90},
		{"full backpack", 148, 0, []int{9, 9, 0}, map[string]int{"key": 12, "isc": 39}, 9955},
		{"nightmare", 148, 1, []int{0, 1}, map[string]int{"hp4": 1, "mp4": 1}, 9250},
		{"hell", 148, 2, []int{0, 1}, map[string]int{"hp5": 1, "mp5": 1}, 8500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := d2rCharacter{Name: "Supplies", Level: 70, Gold: 10000, StarterReceived: true}
			startProgressMode(t, c.forDifficulty(tc.difficulty), 0x01403123, tc.difficulty, 0)
			if tc.name == "full backpack" {
				gear := []d2rSavedItem{{Code: "key", Quality: 2, Quantity: 11}}
				for i := 1; i < 40; i++ {
					gear = append(gear, d2rSavedItem{Code: "isc", Quality: 2, Quantity: 1, X: uint8(i % 10), Y: uint8(i / 10)})
				}
				if !engineLoadState(555, 1, gear, nil) {
					t.Fatal("load full backpack")
				}
			}
			var npc uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == tc.npc {
					npc = binary.LittleEndian.Uint32(b[1:])
					engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
				}
			}
			if npc == 0 {
				t.Fatal("missing vendor")
			}
			send := func(raw []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(raw)) }
			send(goldRequest(0x2f, npc))
			send(goldRequest(0x38, 1, npc))
			var offers []uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9c && b[1] == 11 {
					offers = append(offers, binary.LittleEndian.Uint32(b[4:]))
				}
			}
			for _, i := range tc.buys {
				if i >= len(offers) {
					t.Fatalf("missing offer %d of %d", i, len(offers))
				}
				buy := make([]byte, 24)
				buy[0] = 0x32
				binary.LittleEndian.PutUint32(buy[5:], offers[i])
				binary.LittleEndian.PutUint32(buy[9:], npc)
				send(buy)
			}
			items, _, ok := engineQueryState(555, 1)
			if !ok {
				t.Fatal("query")
			}
			got := map[string]int{}
			keys := 0
			for _, it := range items {
				got[it.Code] += max(1, int(it.Quantity))
				if it.Code == "key" {
					keys++
				}
			}
			if !maps.Equal(got, tc.want) || keys > 1 {
				t.Fatalf("got %v in %d key stacks, want %v", got, keys, tc.want)
			}
			if snap, ok := engineRemoveClient(555, 1); !ok || snap.Gold != tc.gold {
				t.Fatalf("balance %d want %d", snap.Gold, tc.gold)
			}
		})
	}
}

func TestVendorResale(t *testing.T) {
	for _, tc := range []struct {
		code     string
		quantity int32
		ethereal bool
		gold     uint32
	}{
		{"key", 1, false, 22}, {"key", 12, false, 264},
		{"aqv", 200, false, 25}, {"cqv", 150, false, 18},
		{"tbk", 5, false, 250}, {"ibk", 17, false, 440},
		{"axe", 1, false, 201}, {"axe", 1, true, 50},
		{"tsp", 80, false, 1920}, {"tsp", 60, false, 1800},
		{"am5", 80, false, 480}, {"7ts", 80, false, 5000},
	} {
		t.Run(tc.code, func(t *testing.T) {
			checkResale(t, d2rSavedItem{Code: tc.code, Quantity: tc.quantity, Quality: 2, Ethereal: tc.ethereal}, tc.gold)
		})
	}
}

func TestVendorModifiers(t *testing.T) {
	for _, tc := range []struct {
		name string
		item d2rSavedItem
		gold uint32
	}{
		// Akara pays 512/1024. The normal axe costs 403.
		{"low", d2rSavedItem{Code: "axe", Quality: 1, Modifiers: [11]uint16{10: 1}}, 101},
		{"unique", d2rSavedItem{Code: "axe", Quality: 7, UniqueID: 2, ItemLevel: 50}, 2702},
		// Rings cost 1800. Damage reduction adds 188 plus 200/1024 per point.
		{"health", d2rSavedItem{Code: "rin", Quality: 4, SuffixID: 1, ItemLevel: 20}, 1169},
		{"protection", d2rSavedItem{Code: "rin", Quality: 4, SuffixID: 2, ItemLevel: 20}, 1345},
		{"rare", d2rSavedItem{Code: "rin", Quality: 6, Modifiers: [11]uint16{3: 2, 6: 1, 7: 1}, ItemLevel: 20}, 1345},
	} {
		t.Run(tc.name, func(t *testing.T) { checkResale(t, tc.item, tc.gold) })
	}
}

func TestVendorUnplacedSale(t *testing.T) {
	checkResaleCursor(t, d2rSavedItem{Code: "key", Quantity: 3, Quality: 2, Container: handContainer}, 66, true)
}

func TestVendorHeldSale(t *testing.T) {
	checkResaleCursor(t, d2rSavedItem{Code: "key", Quantity: 3, Quality: 2, X: 2, Y: 1}, 66, true)
}

func checkResale(t *testing.T, gearItem d2rSavedItem, want uint32) {
	t.Helper()
	checkResaleCursor(t, gearItem, want, false)
}

func checkResaleCursor(t *testing.T, gearItem d2rSavedItem, want uint32, held bool) {
	t.Helper()
	startProgressGame(t, d2rCharacter{Name: "Seller", Level: 70, StarterReceived: true})
	if !engineLoadState(555, 1, []d2rSavedItem{gearItem}, nil) {
		t.Fatal("load")
	}
	var npc, item uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 148 {
			npc = binary.LittleEndian.Uint32(b[1:])
			engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
		}
		if (b[0] == 0x9d && b[1] == 4) || (gearItem.Container == handContainer && b[0] == 0x9c && b[1] == 1) {
			item = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if npc == 0 || item == 0 {
		t.Fatal("missing seller or item")
	}
	send := func(raw []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(raw)) }
	send(goldRequest(0x2f, npc))
	send(goldRequest(0x38, 1, npc))
	if held && gearItem.Container != handContainer {
		send(goldRequest(0x19, item, uint32(gearItem.X), uint32(gearItem.Y), 0))
		picked := false
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9d && b[1] == 5 && binary.LittleEndian.Uint32(b[4:]) == item {
				picked = true
			}
		}
		if !picked {
			t.Fatal("missing cursor pickup before sale")
		}
	}
	req := make([]byte, 24)
	req[0] = 0x33
	binary.LittleEndian.PutUint32(req[5:], item)
	binary.LittleEndian.PutUint32(req[9:], npc)
	send(req)
	send(req)
	if held {
		checkDropSequence(t, item, "place remove ")
	} else {
		checkDropSequence(t, item, "remove ")
	}
	gear, _, ok := engineQueryState(555, 1)
	if !ok || len(gear) != 0 {
		t.Fatal("sale failed")
	}
	snap, ok := engineRemoveClient(555, 1)
	if !ok || snap.Gold != want {
		t.Fatalf("resale got %d want %d", snap.Gold, want)
	}
}

func TestVendorRepairTotal(t *testing.T) {
	// 20 missing throwing spears at 6 each and 12/24 wear on a socketed
	// axe (403 + half of 560), which costs another 42 after rounding.
	for _, paid := range []bool{false, true} {
		bank := uint32(61)
		name := "one short"
		if paid {
			bank++
			name = "exact"
		}
		t.Run(name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Repairs", Level: 70, Gold: 100, StashGold: bank, StarterReceived: true})
			var smith uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 154 {
					smith = binary.LittleEndian.Uint32(b[1:])
					engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
				}
			}
			if smith == 0 || !engineLoadState(555, 1, []d2rSavedItem{
				{Code: "tsp", Container: 1, BodyLoc: 4, Quality: 2, Quantity: 60},
				{Code: "axe", Container: 1, BodyLoc: 11, Quality: 2, Wear: 12, Sockets: 1, Fillers: [6]socketFiller{{Code: "r01", Quality: 2}}},
			}, nil) {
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
			if !ok || len(gear) != 2 {
				t.Fatal("items")
			}
			wantQty, wantWear := int32(60), uint8(12)
			gold := uint32(100)
			if paid {
				wantQty, wantWear, gold, bank = 80, 0, 0, 0
			}
			for _, it := range gear {
				if it.Code == "tsp" && it.Quantity != wantQty || it.Code == "axe" && (it.Wear != wantWear || it.Fillers[0].Code != "r01") {
					t.Fatalf("%s qty %d wear %d", it.Code, it.Quantity, it.Wear)
				}
			}
			snap, ok := engineRemoveClient(555, 1)
			if !ok || snap.Gold != gold || snap.StashGold != bank {
				t.Fatalf("balances %d/%d want %d/%d", snap.Gold, snap.StashGold, gold, bank)
			}
		})
	}
}

func TestGambleOffers(t *testing.T) {
	for _, tc := range []struct {
		name         string
		level, price uint32
	}{
		{"early", 1, 2008}, {"late", 90, 166565},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Gambler", Level: uint64(tc.level), Field4: 2, StashGold: tc.price, StarterReceived: true})
			var npc uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 147 {
					npc = binary.LittleEndian.Uint32(b[1:])
					engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
				}
			}
			if npc == 0 {
				t.Fatal("no gambler")
			}
			send := func(raw []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(raw)) }
			send(goldRequest(0x2f, npc))
			send(goldRequest(0x38, 2, npc))
			var offer, ilvl uint32
			seen := map[uint32]bool{}
			for _, b := range collectGamePackets(t) {
				if b[0] != 0x9c || b[1] != 11 {
					continue
				}
				upd := translateS2C114dToUPD(b, 0, false)
				if len(upd) != len(b) || readBitsLE(upd[8:], 4, 1) != 0 {
					t.Fatal("missing or identified offer")
				}
				id := binary.LittleEndian.Uint32(upd[4:])
				if id == 0 || seen[id] {
					t.Fatal("invalid offer ID")
				}
				seen[id] = true
				level := readBitsLE(upd[8:], 95, 7)
				if level < 5 || level+5 < tc.level || level > tc.level+4 {
					t.Fatalf("offer level %d", level)
				}
				// The fixed game seed offers hard leather armor at both levels.
				if readBitsLE(upd[8:], 60, 24) == 0x616c68 {
					offer, ilvl = id, level
				}
			}
			if len(seen) != 14 || offer == 0 {
				t.Fatalf("got %d offers, armor %d", len(seen), offer)
			}
			buy := make([]byte, 24)
			buy[0] = 0x32
			binary.LittleEndian.PutUint32(buy[5:], offer)
			binary.LittleEndian.PutUint32(buy[9:], npc)
			send(buy)
			var refreshed, identified bool
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9c && b[1] == 11 {
					refreshed = !seen[binary.LittleEndian.Uint32(b[4:])] && readBitsLE(b[8:], 4, 1) == 0
				}
				if b[0] == 0x9d && b[1] == 4 {
					identified = readBitsLE(b[13:], 4, 1) == 1
				}
			}
			items, _, ok := engineQueryState(555, 1)
			if !ok || !refreshed || !identified || len(items) != 1 || uint32(items[0].ItemLevel) != ilvl || items[0].Quality < 4 {
				t.Fatalf("offer %d refreshed %v identified %v items %+v", ilvl, refreshed, identified, items)
			}
			snap, ok := engineRemoveClient(555, 1)
			if !ok || snap.Gold != 0 || snap.StashGold != 0 {
				t.Fatalf("incorrect price, expected %d", tc.price)
			}
			t.Logf("level %d, armor price %d, item level %d", tc.level, tc.price, ilvl)
		})
	}
}

func TestPartyGold(t *testing.T) {
	for _, tc := range []struct {
		name          string
		amount, other uint32
		want          [3]uint32
		overflow      uint32
	}{
		{"remainder", 101, 0, [3]uint32{33, 35, 33}, 0},
		{"tiny", 2, 0, [3]uint32{0, 2, 0}, 0},
		{"large", 766, 0, [3]uint32{255, 256, 255}, 0},
		{"cap", 101, 9990, [3]uint32{33, 35, 10000}, 23},
		{"full", 101, 10000, [3]uint32{0, 10000, 10000}, 0},
		{"walk", 101, 9990, [3]uint32{33, 35, 10000}, 23},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedJoinRoster(t)
			defer resetCharacters()
			w := &gsWorld{gameID: 555, engineBacked: true, byConn: map[uint32]*gsPlayer{}}
			var j *engineJoinResult
			for i, name := range []string{"Giver", "Picker", "Member", "Outsider", "Away"} {
				id := uint32(i + 1)
				c := d2rCharacter{Name: name, StarterReceived: true}
				if id == 1 {
					c.Gold = tc.amount
				}
				if id == 3 || id == 2 && tc.name == "full" {
					c.Gold = tc.other
				}
				c, _ = addCharacter(name, c)
				if id == 1 {
					j = startProgressMode(t, c, 0x01403123, 0, 0)
				} else if _, ok := engineAddClient(555, id, c); !ok {
					t.Fatal("join", id)
				}
				if !engineLoadState(555, id, nil, nil) {
					t.Fatal("load", id)
				}
				w.byConn[id] = &gsPlayer{subject: name, charID: c.ID, world: w, connID: id, char: c}
				if id != 4 && !(id == 1 && tc.name == "full") {
					engineParty(555, id, 8)
				}
				if id == 5 {
					engineClientWarp(555, id, 2)
				} else {
					engineClientPos(555, id, j.X, j.Y)
				}
			}
			worldsMu.Lock()
			old := worlds[555]
			worlds[555] = w
			worldsMu.Unlock()
			defer func() {
				worldsMu.Lock()
				defer worldsMu.Unlock()
				delete(worlds, 555)
				if old != nil {
					worlds[555] = old
				}
			}()
			collectGamePackets(t)
			if !w.byConn[1].transferInventory(goldRequest(0x47, tc.amount, tc.amount)) {
				t.Fatal("drop")
			}
			var guid uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9c && b[1] == 0 && readBitsLE(b[8:], 77, 24) == 0x646c67 {
					guid = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if guid == 0 {
				t.Fatal("missing pile")
			}
			if tc.name == "walk" {
				engineClientPos(555, 2, j.X-13, j.Y)
			}
			for range 2 {
				engineClientCmd(555, 2, goldRequest(0x16, 4, guid, 0))
			}
			w.byConn[2].checkpointInventory()
			packets, _, events := engineTickAll(555)
			if tc.name == "walk" {
				for step := 0; step < 125 && len(events) == 0; step++ {
					more, _, ev := engineTickAll(555)
					packets = append(packets, more...)
					events = append(events, ev...)
				}
			}
			for _, ev := range events {
				if ev.Kind == engEventPickup {
					dispatchAndWait(ev)
				}
			}
			var overflow uint32
			credited := map[uint32]uint32{}
			for _, msg := range packets {
				for b := msg.Raw114d; len(b) > 0; {
					n := s2cPacketLen114d(b)
					if n <= 0 || n > len(b) {
						t.Fatal("framing")
					}
					if b[0] == 0x19 {
						credited[msg.ConnID] += uint32(b[1])
					}
					if b[0] == 0x1f && b[1] == 14 {
						credited[msg.ConnID] += binary.LittleEndian.Uint32(b[2:])
					}
					if msg.ConnID == 2 && b[0] == 0x9c && b[1] == 0 && readBitsLE(b[8:n], 77, 24) == 0x646c67 {
						if binary.LittleEndian.Uint32(b[4:]) == guid {
							t.Fatal("reused pile")
						}
						overflow += uint32(readBitsLE(b[8:n], 110, 12))
					}
					b = b[n:]
				}
			}
			resetCharacters()
			loadCharacters()
			for id, p := range w.byConn {
				var want uint32
				if id <= 3 {
					want = tc.want[id-1]
				}
				gain := want
				if id == 3 || id == 2 && tc.name == "full" {
					gain -= tc.other
				}
				if credited[id] != gain {
					t.Errorf("%s credited packet %d want %d", p.subject, credited[id], gain)
				}
				snap, ok := engineSnapshot(555, id, engOpQuerySnap)
				stored, found := findCharacter(p.subject, p.charID)
				if !ok || !found {
					t.Fatal("state", id)
				}
				if stored.Gold != want || snap.Gold != want {
					t.Errorf("%s carried=%d saved=%d want=%d", p.subject, snap.Gold, stored.Gold, want)
				}
			}
			if tc.name == "full" {
				engineClientCmd(555, 4, goldRequest(0x16, 4, guid, 0))
				outsider, ok := engineSnapshot(555, 4, engOpQuerySnap)
				if !ok || outsider.Gold != tc.amount {
					t.Fatal("original pile lost")
				}
			}
			if overflow != tc.overflow {
				t.Errorf("overflow %d want %d", overflow, tc.overflow)
			}
		})
	}
}

func TestBrokenArmorRepair(t *testing.T) {
	checkBrokenRepair(t, "qui", 3, 20, "buc", 5, 7)
}

func TestBrokenWeaponRepair(t *testing.T) {
	checkBrokenRepair(t, "axe", 4, 24, "hax", 11, 15)
}

func checkBrokenRepair(t *testing.T, code string, slot, wear uint8, ethCode string, ethSlot, ethWear uint8) {
	t.Helper()
	startProgressGame(t, d2rCharacter{Name: "Armorer", Level: 10, Gold: 1000, StarterReceived: true})
	var smith uint32
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 154 {
			smith = binary.LittleEndian.Uint32(b[1:])
			x, y = binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])
		}
	}
	gear := []d2rSavedItem{
		{Code: code, Quality: 2, ItemLevel: 1, Container: 1, BodyLoc: slot, Wear: wear},
		{Code: ethCode, Quality: 2, ItemLevel: 1, Container: 1, BodyLoc: ethSlot, Wear: ethWear, Ethereal: true},
	}
	if smith == 0 || !engineLoadState(555, 1, gear, nil) {
		t.Fatal("setup")
	}
	check := func(broken bool, want int) {
		t.Helper()
		count := 0
		for _, b := range collectGamePackets(t) {
			if b[0] != 0x9d || b[1] != 6 {
				continue
			}
			flags := binary.LittleEndian.Uint32(b[13:])
			if (flags&0x100 != 0) != broken || (!broken && flags&0x400000 != 0) {
				t.Fatalf("unexpected equipment flags %x", flags)
			}
			count++
		}
		if count != want {
			t.Fatalf("got %d updates, want %d", count, want)
		}
	}
	check(true, 2)
	engineClientPos(555, 1, x+1, y)
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x2f, smith)))
	req := make([]byte, 16)
	req[0] = 0x35
	binary.LittleEndian.PutUint32(req[4:], smith)
	binary.LittleEndian.PutUint32(req[12:], 0xffffffff)
	engineClientCmd(555, 1, translateC2SUPDTo114d(req))
	check(false, 1)
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 2 {
		t.Fatal("snapshot")
	}
	for _, it := range items {
		if it.Ethereal && it.Wear != ethWear || !it.Ethereal && it.Wear != 0 {
			t.Fatal(it)
		}
	}
}
