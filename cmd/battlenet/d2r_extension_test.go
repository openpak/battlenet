package main

import (
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestClubFeed(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/", 302)
			return
		}
		w.Write([]byte(`{"42":["subject"]}`))
	}))
	defer server.Close()
	old := clubClient.Transport
	clubClient.Transport = server.Client().Transport
	defer func() { clubClient.Transport = old }()
	t.Setenv("BATTLENET_D2_CLUBS_URL", server.URL)
	t.Setenv("BATTLENET_D2_CLUBS_TOKEN", "test")
	if got := loadClubs()["42"]; len(got) != 1 || got[0] != "subject" {
		t.Fatal("club lookup")
	}
	t.Setenv("BATTLENET_D2_CLUBS_URL", server.URL+"/redirect")
	if loadClubs() != nil {
		t.Fatal("followed redirect")
	}
}

func TestBeltMoves(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Belt", Level: 5, HP: 10, MaxHP: 90, StarterReceived: true})
	mods := [11]uint16{1, 2, 3, 4, 5, 6, 7, 8, 0, 0, 0}
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "hp1", Quality: 2}, {Code: "mp1", Quality: 2, X: 1}, {Code: "cap", Quality: 6, X: 2, Modifiers: mods, ItemLevel: 20}}, nil) {
		t.Fatal("load")
	}
	var ids []uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
		}
	}
	if len(ids) < 3 {
		t.Fatal("no bag items")
	}
	send := func(op byte, id, old, slot uint32) {
		n, _, ok := clientPacketLen(op, nil)
		if !ok {
			t.Fatal("framing")
		}
		b := make([]byte, n)
		b[0] = op
		binary.LittleEndian.PutUint32(b[1:], id)
		binary.LittleEndian.PutUint32(b[5:], old)
		binary.LittleEndian.PutUint32(b[n-4:], slot)
		engineClientCmd(555, 1, translateC2SUPDTo114d(b))
	}
	check := func(code string, count int) {
		t.Helper()
		items, _, ok := engineQueryState(555, 1)
		if !ok || len(items) != count {
			t.Fatalf("state %+v", items)
		}
		var found string
		for _, item := range items {
			if item.Container == 2 {
				if item.X != 2 {
					t.Fatal("wrong slot")
				}
				found = item.Code
			}
			if item.Code == "cap" && item.Modifiers != mods {
				t.Fatalf("lost modifiers %+v", item)
			}
		}
		if found != code {
			t.Fatalf("expected %q got %q", code, found)
		}
	}
	send(0x23, ids[0], 0, 4)
	check("", 3)
	send(0x23, ids[0], 0, 2)
	check("hp1", 3)
	send(0x53, ids[1], ids[2], 2)
	check("hp1", 3)
	send(0x25, ids[1], ids[0], 2)
	check("mp1", 3)
	send(0x25, ids[0], ids[1], 2)
	check("hp1", 3)
	take := make([]byte, 24)
	take[0] = 0x24
	for _, offset := range []int{6, 12, 18} {
		binary.LittleEndian.PutUint32(take[offset:], 0xffffffff)
	}
	binary.LittleEndian.PutUint32(take[1:], ids[0])
	take[5] = 3
	engineClientCmd(555, 1, translateC2SUPDTo114d(take))
	check("hp1", 3)
	take[5] = 2
	engineClientCmd(555, 1, translateC2SUPDTo114d(take))
	check("", 3)
	send(0x23, ids[0], 0, 2)
	engineClientWarp(555, 1, 2)
	engineTickAll(555)
	check("hp1", 3)
	use := make([]byte, 36)
	use[0] = 0x26
	binary.LittleEndian.PutUint32(use[10:], ids[0])
	for range 2 {
		engineClientCmd(555, 1, translateC2SUPDTo114d(use))
	}
	check("", 2)
}

func TestPrayerPulse(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Prayer", Class: 3, Level: 10, HP: 10, MaxHP: 90, Mana: 12, MaxMana: 12, Skills: map[uint16]uint8{99: 1}})
	engineClientCmd(555, 1, []byte{0x3c, 99, 0, 0, 0, 255, 255, 255, 255})
	for range 50 {
		engineTickAll(555)
	}
	snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
	if !ok || snap.HP != 12 || snap.Mana != 11 {
		t.Fatalf("Prayer pulse %+v", snap)
	}
	engineClientCmd(555, 1, []byte{0x3c, 0, 0, 0, 0, 255, 255, 255, 255})
	for range 50 {
		engineTickAll(555)
	}
	snap, ok = engineSnapshot(555, 1, engOpQuerySnap)
	if !ok || snap.HP != 12 || snap.Mana != 11 {
		t.Fatalf("inactive Prayer %+v", snap)
	}
}

func TestVendorStock(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Smith", Level: 55, Gold: 500000, StarterReceived: true})
	var smith uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 154 {
			smith = binary.LittleEndian.Uint32(b[1:])
			engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
		}
	}
	send := func(raw []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(raw)) }
	send(binary.LittleEndian.AppendUint32([]byte{0x2f}, smith))
	send(binary.LittleEndian.AppendUint32([]byte{0x38, 1, 0, 0, 0}, smith))
	var stock []uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9c && b[1] == 11 {
			stock = append(stock, binary.LittleEndian.Uint32(b[4:]))
		}
	}
	if len(stock) <= 6 {
		t.Fatalf("smith stock %d", len(stock))
	}
	trade := make([]byte, 24)
	trade[0] = 0x32
	binary.LittleEndian.PutUint32(trade[5:], stock[6])
	binary.LittleEndian.PutUint32(trade[9:], smith)
	send(trade)
	send(trade)
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 1 || items[0].ItemLevel != 12 {
		t.Fatalf("incorrect equipment level or replayed offer %+v", items)
	}
}

func TestBeltReloadAndShift(t *testing.T) {
	hero := d2rCharacter{Name: "Restore", Class: 4, Level: 30, HP: 40, MaxHP: 90, StarterReceived: true, Skills: map[uint16]uint8{153: 3, 157: 2}}
	startProgressGame(t, hero)
	mods := [11]uint16{1, 2, 3, 4, 5, 6, 7, 8, 0, 0, 0}
	gear := []d2rSavedItem{{Code: "lbl", Quality: 2, Container: 1, BodyLoc: 8}, {Code: "hp1", Quality: 2, Container: 2, X: 0}, {Code: "mp1", Quality: 2, Container: 2, X: 4}, {Code: "cap", Quality: 6, Modifiers: mods, ItemLevel: 20}}
	if !engineLoadState(555, 1, gear, nil) {
		t.Fatal("load")
	}
	engineTickAll(555)
	saved, _, ok := engineQueryState(555, 1)
	if !ok || len(saved) != 4 {
		t.Fatal("query")
	}
	if _, ok := engineRemoveClient(555, 1); !ok {
		t.Fatal("leave")
	}
	if _, ok := engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, saved, nil) {
		t.Fatal("rejoin")
	}
	var potion uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 14 {
			potion = binary.LittleEndian.Uint32(b[4:])
			break
		}
	}
	if potion == 0 {
		t.Fatal("belt missing")
	}
	use := make([]byte, 13)
	use[0] = 0x20
	binary.LittleEndian.PutUint32(use[1:], potion)
	engineClientCmd(555, 1, use)
	loaded, _, ok := engineQueryState(555, 1)
	if !ok || len(loaded) != 3 {
		t.Fatalf("items after consume %+v", loaded)
	}
	var shifted, rare bool
	for _, it := range loaded {
		if it.Code == "mp1" && it.Container == 2 && it.X == 0 {
			shifted = true
		}
		if it.Code == "cap" && it.Modifiers == mods {
			rare = true
		}
	}
	if !shifted || !rare {
		t.Fatalf("restore %+v", loaded)
	}
}

func TestCubeStorage(t *testing.T) {
	hero := d2rCharacter{Name: "Cube", Level: 20, HP: 100, MaxHP: 100, StarterReceived: true}
	startProgressGame(t, hero)
	engineTickAll(555)
	sources := map[uint32][2]uint32{}
	load := func(items []d2rSavedItem) []uint32 {
		t.Helper()
		if !engineLoadState(555, 1, items, nil) {
			t.Fatal("load")
		}
		var ids []uint32
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9d && b[1] == 4 {
				ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
			}
		}
		if len(ids) != len(items) {
			t.Fatalf("expected %d items got %v", len(items), ids)
		}
		for i, id := range ids {
			item := items[i]
			sources[id] = [2]uint32{uint32(item.Container), uint32(item.X) | uint32(item.Y)<<16}
		}
		return ids
	}
	move := func(id, page uint32, x, y uint16) {
		p := make([]byte, 21)
		p[0] = 0x54
		binary.LittleEndian.PutUint32(p[5:], sources[id][0])
		binary.LittleEndian.PutUint32(p[9:], sources[id][1])
		binary.LittleEndian.PutUint32(p[1:], id)
		binary.LittleEndian.PutUint32(p[13:], page)
		binary.LittleEndian.PutUint16(p[17:], x)
		binary.LittleEndian.PutUint16(p[19:], y)
		engineClientCmd(555, 1, translateC2SUPDTo114d(p))
	}
	check := func(count, n int) []d2rSavedItem {
		t.Helper()
		items, _, ok := engineQueryState(555, 1)
		cells := map[[2]byte]bool{}
		for _, it := range items {
			if it.Container != 3 {
				continue
			}
			cell := [2]byte{it.X, it.Y}
			if it.Code != "rin" || it.X >= 3 || it.Y >= 4 || cells[cell] {
				t.Fatalf("invalid Cube contents %+v", it)
			}
			cells[cell] = true
		}
		if !ok || len(items) != count || len(cells) != n {
			t.Fatalf("items=%d Cube=%d, expected %d/%d", len(items), len(cells), count, n)
		}
		return items
	}
	ring := d2rSavedItem{Code: "rin", Quality: 2, ItemLevel: 2}
	first := load([]d2rSavedItem{ring})[0]
	move(first, 3, 2, 3)
	check(1, 0)
	gear := []d2rSavedItem{{Code: "box", X: 1, Quality: 2, ItemLevel: 1}}
	for i := 0; i < 12; i++ {
		ring.X = uint8(3 + i%7)
		ring.Y = uint8(i / 7)
		gear = append(gear, ring)
	}
	ids := load(gear)
	move(ids[0], 3, 0, 0)
	check(14, 0)
	move(first, 3, 2, 3)
	saved := check(14, 1)
	if it := saved[len(saved)-1]; it.X != 2 || it.Y != 3 {
		t.Fatal("requested slot lost")
	}
	for _, id := range ids[1:] {
		move(id, 3, 2, 3)
	}
	engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{0x17}, ids[0]))
	saved = check(14, 12)
	if _, ok := engineRemoveClient(555, 1); !ok {
		t.Fatal("leave")
	}
	if _, ok := engineAddClient(555, 1, hero); !ok {
		t.Fatal("rejoin")
	}
	ids = load(saved)
	check(14, 12)
	move(ids[len(ids)-1], 0, 9, 3)
	check(14, 11)
}

func TestBeltResize(t *testing.T) {
	for _, mode := range []string{"remove", "quick", "drop", "smaller", "full", "fullswap"} {
		t.Run(mode, func(t *testing.T) {
			hero := d2rCharacter{Name: "Belts", Level: 50, Strength: 80, StarterReceived: true}
			startProgressGame(t, hero)
			gear := []d2rSavedItem{
				{Code: "hbl", Container: 1, BodyLoc: 8, Quality: 2},
				{Code: "hp1", Container: 2, X: 0, Quality: 2},
				{Code: "mp1", Container: 2, X: 4, Quality: 2},
				{Code: "hp2", Container: 2, X: 12, Quality: 2},
				{Code: "lbl", Quality: 2},
			}
			full := mode == "full" || mode == "fullswap"
			if full {
				for i := 2; i < 40; i++ {
					gear = append(gear, d2rSavedItem{Code: "isc", Quality: 2, X: uint8(i % 10), Y: uint8(i / 10)})
				}
			}
			if !engineLoadState(555, 1, gear, nil) {
				t.Fatal("load")
			}
			var worn, small uint32
			slots := map[uint32]int{}
			for _, b := range collectGamePackets(t) {
				if b[0] != 0x9d {
					continue
				}
				if b[1] == 14 {
					slots[binary.LittleEndian.Uint32(b[4:])] = int(readBitsLE(b[13:], 49, 4))
				}
				if b[1] == 6 {
					worn = binary.LittleEndian.Uint32(b[4:])
				}
				if b[1] == 4 && small == 0 {
					small = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if small == 0 || worn == 0 || len(slots) != 3 {
				t.Fatal("belt ids")
			}
			var req []byte
			switch mode {
			case "remove":
				req = goldRequest(0x1c, worn, 8)
			case "quick":
				req = goldRequest(0x58, worn, 0, 8, 0, 2)
			case "drop", "full":
				req = goldRequest(0x5c, worn, 0, 255, 8)
			default:
				req = goldRequest(0x57, small, worn, 0, 0, 0, 8, 0)
			}
			for range 2 {
				engineClientCmd(555, 1, translateC2SUPDTo114d(req))
			}
			check := func() []d2rSavedItem {
				t.Helper()
				got, _, ok := engineQueryState(555, 1)
				want := len(gear)
				if mode == "drop" {
					want--
				}
				if !ok || len(got) != want {
					t.Fatalf("items %d want %d", len(got), want)
				}
				cells := map[int]bool{}
				for _, it := range got {
					container := uint8(0)
					switch it.Code {
					case "hp1":
						container = 2
					case "mp1":
						if full || mode == "smaller" {
							container = 2
						}
					case "hp2":
						if full {
							container = 2
						}
					case "hbl":
						if full {
							container = 1
						}
					case "lbl":
						if mode == "smaller" {
							container = 1
						}
					}
					if it.Container != container {
						t.Fatalf("%s container %d want %d", it.Code, it.Container, container)
					}
					if it.Container == 0 {
						width := 1
						if it.Code == "hbl" || it.Code == "lbl" {
							width = 2
						}
						for x := int(it.X); x < int(it.X)+width; x++ {
							at := int(it.Y)*10 + x
							if x >= 10 || it.Y >= 4 || cells[at] {
								t.Fatalf("invalid backpack cell %d", at)
							}
							cells[at] = true
						}
					}
				}
				return got
			}
			type event struct {
				item   string
				action byte
			}
			var events []event
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x0a && b[1] == 4 && binary.LittleEndian.Uint32(b[2:]) == worn {
					events = append(events, event{"retire", 0x0a})
					continue
				}
				if b[0] != 0x9d && b[0] != 0x9c {
					continue
				}
				id := binary.LittleEndian.Uint32(b[4:])
				if slot, ok := slots[id]; ok {
					events = append(events, event{map[int]string{4: "middle", 12: "top"}[slot], b[1]})
				} else if id == worn {
					events = append(events, event{"old", b[1]})
				} else if id == small && b[1] == 6 {
					events = append(events, event{"new", 6})
				}
			}
			wantEvents := []event{{"top", 15}, {"top", 4}}
			if mode != "smaller" {
				wantEvents = append(wantEvents, event{"middle", 15}, event{"middle", 4})
			}
			switch mode {
			case "drop":
				wantEvents = append(wantEvents, event{"retire", 0x0a}, event{"old", 0})
			case "full", "fullswap":
				wantEvents = nil
			default:
				wantEvents = append(wantEvents, event{"old", 8}, event{"old", 4})
				if mode == "smaller" {
					wantEvents = append(wantEvents, event{"new", 6})
				}
			}
			if !slices.Equal(events, wantEvents) {
				t.Fatalf("events %v want %v", events, wantEvents)
			}
			items := check()
			if _, ok := engineRemoveClient(555, 1); !ok {
				t.Fatal("leave")
			}
			if _, ok := engineAddClient(555, 1, hero); !ok || !engineLoadState(555, 1, items, nil) {
				t.Fatal("rejoin")
			}
			check()
		})
	}
}

func TestStorageEquip(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Gear", Level: 50, Strength: 70, StarterReceived: true})
	if !engineLoadState(555, 1, []d2rSavedItem{
		{Code: "box", Quality: 2}, {Code: "qui", Quality: 2, Container: 1, BodyLoc: 3},
		{Code: "ful", Container: 3, Quality: 2}, {Code: "lea", Container: 4, Quality: 2},
		{Code: "ful", Container: 4, Quality: 2, Ethereal: true, X: 2},
	}, nil) {
		t.Fatal("load")
	}
	var x, y uint16
	var ids []uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
			x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
		}
		if b[0] == 0x9d && b[1] == 4 && readBitsLE(b[13:], 57, 3) > 1 {
			ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
		}
	}
	if x == 0 || len(ids) != 3 {
		t.Fatal(ids)
	}
	equip := func(id uint32, page, xy uint32) {
		engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x56, id, 0, page, xy, 3)))
	}
	check := func(worn string, prev string, page uint8) {
		t.Helper()
		got, _, ok := engineQueryState(555, 1)
		if !ok || len(got) != 5 {
			t.Fatal("missing items")
		}
		var found, displaced bool
		for _, it := range got {
			if it.Container == 1 && it.BodyLoc == 3 && it.Code == worn && (worn != "ful" || it.Ethereal) {
				found = true
			}
			if it.Code == prev && it.Container == page {
				displaced = true
			}
		}
		if !found || !displaced {
			t.Fatalf("want %s worn and %s on page %d", worn, prev, page)
		}
	}
	engineClientPos(555, 1, x+65, y)
	equip(ids[0], 3, 0)
	equip(ids[1], 4, 0)
	check("qui", "lea", 4)
	engineClientPos(555, 1, x+1, y)
	equip(ids[1], 4, 0)
	check("lea", "qui", 4)
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x19, ids[2], 2, 0, 4)))
	engineClientPos(555, 1, x+65, y)
	equip(ids[2], 4, 2)
	check("ful", "lea", 0)
}

func TestEquipmentRequirements(t *testing.T) {
	for _, tc := range []struct {
		name     string
		slot     uint8
		strength uint16
		rune     string
		want     bool
	}{
		{"alternate", 11, 70, "", false}, {"active", 4, 70, "", true}, {"outgoing", 3, 70, "", false},
		{"reduced", 11, 68, "r15", true}, {"insufficient", 11, 67, "r15", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Armor", Strength: tc.strength, Level: 75, StarterReceived: true})
			worn := d2rSavedItem{Code: "hax", Container: 1, BodyLoc: tc.slot, Quality: 2, Sockets: 1, Fillers: [6]socketFiller{{Code: "r19", Quality: 2}}}
			if tc.slot == 3 {
				worn.Code = "qui"
			}
			armor := d2rSavedItem{Code: "ful", Quality: 2, Container: 3}
			if tc.rune != "" {
				armor.Sockets = 1
				armor.Fillers[0] = socketFiller{Code: tc.rune, Quality: 2}
			}
			if !engineLoadState(555, 1, []d2rSavedItem{{Code: "box", Quality: 2}, worn, armor}, nil) {
				t.Fatal("load")
			}
			var guid uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 && readBitsLE(b[13:], 57, 3) == 4 {
					guid = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if guid == 0 {
				t.Fatal("cube gear")
			}
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x56, guid, 0, 3, 0, 3)))
			items, _, ok := engineQueryState(555, 1)
			if !ok || len(items) != 3 {
				t.Fatal("lost items")
			}
			for _, it := range items {
				if it.Code == "ful" && (it.Container == 1 && it.BodyLoc == 3) != tc.want {
					t.Fatalf("armor on page %d, want worn %v", it.Container, tc.want)
				}
			}
			if snap, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || snap.Strength != tc.strength {
				t.Fatal("base strength changed")
			}
		})
	}
}

func TestBeltStorageSwap(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Supplies", Level: 10, StarterReceived: true})
	if !engineLoadState(555, 1, []d2rSavedItem{
		{Code: "box", Quality: 2}, {Code: "hp1", Quality: 2, Container: 2},
		{Code: "mp1", Quality: 2, Container: 3}, {Code: "hp2", Quality: 2, Container: 4},
	}, nil) {
		t.Fatal("load")
	}
	var x, y uint16
	var belt, cube, stash uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
			x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
		}
		if b[0] != 0x9d {
			continue
		}
		id := binary.LittleEndian.Uint32(b[4:])
		if b[1] == 14 {
			belt = id
		}
		if b[1] == 4 {
			switch readBitsLE(b[13:], 57, 3) {
			case 4:
				cube = id
			case 5:
				stash = id
			}
		}
	}
	if x == 0 || belt == 0 || cube == 0 || stash == 0 {
		t.Fatal("missing potion or stash")
	}
	send := func(op byte, v ...uint32) { engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(op, v...))) }
	check := func(code string, container uint8) {
		t.Helper()
		got, _, ok := engineQueryState(555, 1)
		if !ok || len(got) != 4 {
			t.Fatal("item count")
		}
		for _, it := range got {
			if it.Code == code && it.Container == container {
				return
			}
		}
		t.Fatalf("missing %s from %d", code, container)
	}
	engineClientPos(555, 1, x+65, y)
	send(0x53, stash, 0xffffffff, 4, 0, 1)
	check("hp1", 2)
	send(0x25, cube, belt, 0)
	check("hp1", 3)
	check("mp1", 2)
	engineClientPos(555, 1, x+1, y)
	send(0x19, stash, 0, 0, 4)
	engineClientPos(555, 1, x+65, y)
	send(0x25, stash, cube, 0)
	check("mp1", 0)
	check("hp2", 2)
}

func TestQuickGearLocation(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Move", Level: 50, Strength: 70, StarterReceived: true})
	if !engineLoadState(555, 1, []d2rSavedItem{
		{Code: "box", Quality: 2}, {Code: "qui", Quality: 2, Container: 1, BodyLoc: 3},
		{Code: "lea", Quality: 2, X: 5, Y: 1},
	}, nil) {
		t.Fatal("load")
	}
	var x, y uint16
	var worn, bag uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
			x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
		}
		if b[0] != 0x9d {
			continue
		}
		if b[1] == 6 {
			worn = binary.LittleEndian.Uint32(b[4:])
		}
		if b[1] == 4 && readBitsLE(b[13:], 49, 4) == 5 {
			bag = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if x == 0 || worn == 0 || bag == 0 {
		t.Fatal("missing gear")
	}
	send := func(op byte, v ...uint32) {
		t.Helper()
		raw := translateC2SUPDTo114d(goldRequest(op, v...))
		if len(raw) == 0 {
			t.Fatal("translation")
		}
		engineClientCmd(555, 1, raw)
	}
	check := func(code string, page, x, y byte) {
		t.Helper()
		items, _, ok := engineQueryState(555, 1)
		if !ok || len(items) != 3 {
			t.Fatal("lost items")
		}
		for _, it := range items {
			if it.Code == code && it.Container == page && (page == 1 && it.BodyLoc == 3 || page != 1 && it.X == x && it.Y == y) {
				return
			}
		}
		t.Fatalf("%s not at page %d (%d,%d)", code, page, x, y)
	}
	engineClientPos(555, 1, x+65, y)
	send(0x58, worn, 0, 3, 4, 1)
	check("qui", 1, 0, 0)
	send(0x57, bag, worn, 0, 0, 5, 3, 0)
	send(0x56, bag, 0, 3, 65541, 3)
	send(0x54, bag, 0, 5, 3, 1)
	check("lea", 0, 5, 1)
	send(0x54, bag, 0, 65541, 3, 1)
	send(0x54, bag, 0, 65541, 0, 2)
	check("lea", 3, 1, 0)
	engineClientPos(555, 1, x+1, y)
	send(0x58, worn, 0, 3, 4, 65539)
	check("qui", 4, 3, 1)
	send(0x56, bag, 0, 3, 1, 3)
	check("lea", 1, 0, 0)
	send(0x57, worn, bag, 0, 4, 65539, 3, 0)
	check("qui", 1, 0, 0)
	check("lea", 4, 3, 1)
	send(0x58, worn, 0, 3, 3, 0)
	check("qui", 3, 0, 0)
}

func TestBeltQuickTransfer(t *testing.T) {
	hero := d2rCharacter{Name: "Supplies", Level: 50, Strength: 80, StarterReceived: true}
	startProgressGame(t, hero)
	if !engineLoadState(555, 1, []d2rSavedItem{
		{Code: "box", Quality: 2},
		{Code: "hbl", Quality: 2, Container: 1, BodyLoc: 8},
		{Code: "hp1", Quality: 2, Container: 2, X: 1},
		{Code: "mp1", Quality: 2, Container: 2, X: 9},
		{Code: "hp2", Quality: 2, Container: 2, X: 13},
		{Code: "mp2", Quality: 2, Container: 2, X: 2},
	}, nil) {
		t.Fatal("load")
	}
	var ids [16]uint32
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
			x, y = binary.LittleEndian.Uint16(b[8:]), binary.LittleEndian.Uint16(b[10:])
		}
		if b[0] == 0x9d && b[1] == 14 {
			ids[readBitsLE(b[13:], 49, 4)] = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if x == 0 || ids[1] == 0 || ids[9] == 0 || ids[13] == 0 || ids[2] == 0 {
		t.Fatalf("missing belt or stash %v", ids)
	}
	check := func(code string, page, col, row uint8, count int) {
		t.Helper()
		items, _, ok := engineQueryState(555, 1)
		if !ok || len(items) != count {
			t.Fatalf("item count %d want %d", len(items), count)
		}
		for _, it := range items {
			if it.Code == code && it.Container == page && it.X == col && it.Y == row {
				return
			}
		}
		t.Fatalf("%s missing from page %d cell %d,%d", code, page, col, row)
	}
	request := func(id uint32, slot, page, col, row byte) []byte {
		p := goldRequest(0x5e, id, 0xffffffff, uint32(col)|uint32(row)<<16)
		p = append(p, page, slot)
		for i := 0; i < 3; i++ {
			p = append(p, 255, 255, 255, 255, 0, 0)
		}
		return p
	}
	send := func(p []byte) {
		t.Helper()
		raw := translateC2SUPDTo114d(p)
		if len(raw) != len(p) {
			t.Fatalf("lost belt fields in %#x", p[0])
		}
		engineClientCmd(555, 1, raw)
	}
	drop := request(ids[1], 1, 255, 0, 0)
	if translateC2SUPDTo114d(drop[:32]) != nil {
		t.Fatal("short drop")
	}
	send(drop)
	check("hp1", 2, 1, 0, 6)
	binary.LittleEndian.PutUint32(drop[15:], ids[9])
	drop[19], drop[20] = 9, 1
	binary.LittleEndian.PutUint32(drop[21:], ids[13])
	drop[25], drop[26] = 13, 9
	send(drop)
	check("hp1", 2, 1, 0, 6)
	drop[26] = 5
	send(drop)
	send(drop)
	check("mp1", 2, 1, 0, 5)
	check("hp2", 2, 5, 0, 5)
	check("mp2", 2, 2, 0, 5)
	checkDropPackets(t, ids[1])
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x43, 4, ids[1])))
	check("hp1", 2, 0, 0, 6) // Empty hotkey after the previous column shifted to mana.
	send(request(ids[1], 0, 0, 2, 0))
	check("hp1", 0, 2, 0, 6)
	send(request(ids[2], 2, 0, 0, 0))
	check("mp2", 2, 2, 0, 6)
	send(request(ids[2], 2, 3, 2, 3))
	check("mp2", 3, 2, 3, 6)
	engineClientPos(555, 1, x+65, y)
	bank := request(ids[13], 5, 4, 9, 9)
	send(bank)
	check("hp2", 2, 5, 0, 6)
	engineClientPos(555, 1, x+1, y)
	binary.LittleEndian.PutUint32(bank[5:], 123456)
	send(bank)
	check("hp2", 2, 5, 0, 6)
	send(request(ids[13], 5, 4, 9, 9))
	check("hp2", 4, 9, 9, 6)
	send(request(ids[9], 1, 0, 9, 3))
	check("mp1", 0, 9, 3, 6)
	// Quick placement must never swap a different item or use stale grid data.
	for _, p := range [][]byte{
		goldRequest(0x53, ids[13], 0xffffffff, 4, 9, 1),
		goldRequest(0x53, ids[13], 123456, 4, 9|9<<16, 1),
		goldRequest(0x53, ids[13], 0xffffffff, 0, 9|9<<16, 1),
	} {
		send(p)
		check("hp2", 4, 9, 9, 6)
	}
	send(goldRequest(0x53, ids[13], 0xffffffff, 4, 9|9<<16, 1))
	check("hp2", 2, 1, 0, 6)
	send(goldRequest(0x53, ids[9], 0xffffffff, 0, 9|3<<16, 1))
	check("mp1", 0, 9, 3, 6)
	send(goldRequest(0x53, ids[9], 0xffffffff, 0, 9|3<<16, 5))
	check("mp1", 2, 5, 0, 6)
	take := append(goldRequest(0x24, ids[13]), 1)
	take = binary.LittleEndian.AppendUint32(take, ids[9])
	take = append(take, 5, 0, 255, 255, 255, 255, 0, 0, 255, 255, 255, 255, 0, 0)
	send(take)
	check("hp2", 2, 1, 0, 6)
	take[11] = 1
	send(take)
	check("mp1", 2, 1, 0, 6)
	check("hp2", 0, 3, 0, 6)
}
