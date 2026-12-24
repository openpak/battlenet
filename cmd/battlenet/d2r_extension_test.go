package main

import (
	"encoding/binary"
	"net/http"
	"net/http/httptest"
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
	send(0x53, ids[0], ids[1], 2)
	check("hp1", 3)
	take := make([]byte, 24)
	take[0] = 0x24
	binary.LittleEndian.PutUint32(take[1:], ids[0])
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
		return ids
	}
	move := func(id, page uint32, x, y uint16) {
		p := make([]byte, 21)
		p[0] = 0x54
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
	gear := []d2rSavedItem{{Code: "box", Quality: 2, ItemLevel: 1}}
	for i := 0; i < 12; i++ {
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
