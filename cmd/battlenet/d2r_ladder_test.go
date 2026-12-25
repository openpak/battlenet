package main

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestUPDWireTranslationsStashPortalMerc(t *testing.T) {
	// S2C 0x60 TownPortalState: 7B 1.14d -> 12B UPD
	raw60 := []byte{0x60, 0x00, 0x01, 0x78, 0x56, 0x34, 0x12}
	upd60 := translateS2C114dToUPD(raw60, 1, false)
	if len(upd60) != 12 {
		t.Fatalf("0x60 UPD len=%d, want 12", len(upd60))
	}
	if upd60[0] != 0x60 || upd60[2] != 0x01 || binary.LittleEndian.Uint32(upd60[3:7]) != 0x12345678 {
		t.Fatalf("0x60 UPD mismatch: %x", upd60)
	}

	// S2C 0x81 AssignMerc: 20B 1.14d -> 24B UPD
	raw81 := make([]byte, 20)
	raw81[0] = 0x81
	raw81[1] = 0
	binary.LittleEndian.PutUint16(raw81[2:4], 271)
	binary.LittleEndian.PutUint32(raw81[4:8], 42)
	binary.LittleEndian.PutUint32(raw81[8:12], 999)
	binary.LittleEndian.PutUint32(raw81[12:16], 7)
	binary.LittleEndian.PutUint32(raw81[16:20], 0xCAFEBABE)
	upd81 := translateS2C114dToUPD(raw81, 42, false)
	if len(upd81) != 24 {
		t.Fatalf("0x81 UPD len=%d, want 24", len(upd81))
	}
	if binary.LittleEndian.Uint16(upd81[2:4]) != 271 || binary.LittleEndian.Uint32(upd81[8:12]) != 999 {
		t.Fatalf("0x81 UPD mismatch: %x", upd81)
	}

	// S2C 0x82 PortalOwnership: 29B 1.14d -> 80B UPD
	raw82 := make([]byte, 29)
	raw82[0] = 0x82
	binary.LittleEndian.PutUint32(raw82[1:5], 42)
	copy(raw82[5:21], "Hero")
	binary.LittleEndian.PutUint32(raw82[21:25], 101)
	binary.LittleEndian.PutUint32(raw82[25:29], 102)
	upd82 := translateS2C114dToUPD(raw82, 42, false)
	if len(upd82) != 80 {
		t.Fatalf("0x82 UPD len=%d, want 80", len(upd82))
	}
	if string(upd82[5:9]) != "Hero" || binary.LittleEndian.Uint32(upd82[0x42:0x46]) != 101 || binary.LittleEndian.Uint32(upd82[0x46:0x4A]) != 102 {
		t.Fatalf("0x82 UPD mismatch: %x", upd82)
	}

	// C2S 0x54 Controller Quick-Move (21B hosted with source and destination)
	c2s54 := make([]byte, 21)
	c2s54[0] = 0x54
	binary.LittleEndian.PutUint32(c2s54[1:5], 555)
	binary.LittleEndian.PutUint32(c2s54[13:17], 4) // Personal Stash
	binary.LittleEndian.PutUint16(c2s54[17:19], 3) // x=3
	binary.LittleEndian.PutUint16(c2s54[19:21], 7) // y=7
	if got := translateC2SUPDTo114d(c2s54); string(got) != string(c2s54) {
		t.Fatalf("quick-move lost fields %x", got)
	}

	// C2S 0x36 HireMerc (17B UPD) -> 9B 1.14d 0x36
	c2s36 := make([]byte, 17)
	c2s36[0] = 0x36
	binary.LittleEndian.PutUint32(c2s36[1:5], 150)
	binary.LittleEndian.PutUint16(c2s36[5:7], 3)
	out36 := translateC2SUPDTo114d(c2s36)
	if len(out36) != 9 || out36[0] != 0x36 || binary.LittleEndian.Uint32(out36[1:5]) != 150 || binary.LittleEndian.Uint32(out36[5:9]) != 3 {
		t.Fatalf("0x36->0x36 mismatch: %x", out36)
	}

	// C2S 0x20 UseItem -> 13B 1.14d 0x20
	c2s20 := make([]byte, 13)
	c2s20[0] = 0x20
	binary.LittleEndian.PutUint32(c2s20[1:5], 777)
	out20 := translateC2SUPDTo114d(c2s20)
	if len(out20) != 13 || out20[0] != 0x20 || binary.LittleEndian.Uint32(out20[1:5]) != 777 {
		t.Fatalf("0x20->0x20 mismatch: %x", out20)
	}

	// C2S 0x26 Controller UseItem (36B UPD) -> 13B 1.14d 0x20 (itemId at offset 10)
	c2s26 := make([]byte, 36)
	c2s26[0] = 0x26
	binary.LittleEndian.PutUint32(c2s26[10:14], 888)
	out26 := translateC2SUPDTo114d(c2s26)
	if len(out26) != 13 || out26[0] != 0x20 || binary.LittleEndian.Uint32(out26[1:5]) != 888 {
		t.Fatalf("0x26->0x20 mismatch: %x", out26)
	}
}

func TestLadderServicesAndBGSLeaderboard(t *testing.T) {
	// Isolated temp roster store.
	tmp := t.TempDir()
	t.Setenv("BATTLENET_CHARACTER_STORE", filepath.Join(tmp, "chars.json"))
	charMu.Lock()
	origRosters := charRosters
	origNext := charNext
	charRosters = map[string][]d2rCharacter{}
	charNext = 1
	charMu.Unlock()
	t.Cleanup(func() {
		charMu.Lock()
		charRosters = origRosters
		charNext = origNext
		charMu.Unlock()
	})

	// Seed 2 Softcore Expansion Ladder chars, 1 Hardcore Ladder char, 1 Non-Ladder char.
	c1, _ := addCharacter("1001", d2rCharacter{Name: "SorcOne", Class: 1, Flags: 0x40, Field4: 2})
	updateCharacterProgress("1001", c1.ID, &charSnapshot{Level: 12, XP: 85000}, 0)
	c2, _ := addCharacter("1002", d2rCharacter{Name: "BarbTop", Class: 4, Flags: 0x40, Field4: 2})
	updateCharacterProgress("1002", c2.ID, &charSnapshot{Level: 25, XP: 420000}, 0)
	c3, _ := addCharacter("1003", d2rCharacter{Name: "HardcorePal", Class: 3, Flags: 0x44, Field4: 2})
	updateCharacterProgress("1003", c3.ID, &charSnapshot{Level: 18, XP: 190000}, 0)
	_, _ = addCharacter("1004", d2rCharacter{Name: "NonLadder", Class: 0, Flags: 0x00, Field4: 2})

	// 1. D2R-services GetServerTime & GetLeaderboardIds
	sess := &gatewaySession{remote: "test", out: make(chan gatewayFrame, 8), done: make(chan struct{})}
	timeBody, ok := handleD2RLeaderboardRPC(sess, d2rHeader{service: d2rLeaderboardHash, method: d2rLeaderboardServerTime})
	if !ok || len(timeBody) == 0 {
		t.Fatalf("GetServerTime failed: ok=%v len=%d", ok, len(timeBody))
	}
	idsBody, ok := handleD2RLeaderboardRPC(sess, d2rHeader{service: d2rLeaderboardHash, method: d2rLeaderboardGetIds})
	if !ok || len(idsBody) == 0 {
		t.Fatalf("GetLeaderboardIds failed: ok=%v len=%d", ok, len(idsBody))
	}
	pushSeasonInfo(sess)
	select {
	case frame := <-sess.out:
		hdr, ok := parseD2RHeader(frame.data)
		if !ok || hdr.service != d2rLeaderboardHash || hdr.method != d2rLeaderboardSetSeason {
			t.Fatalf("unexpected SetSeasonInfo push: ok=%v svc=%#x m=%#x", ok, hdr.service, hdr.method)
		}
	default:
		t.Fatal("expected SetSeasonInfo push frame")
	}

	// 2. BGS GetRanks (method 11) for Softcore Ladder Overall Season 1
	lbID := "d2r~gamemode-scl.platform-nx.seasonid-1"
	req := pbBytes(1, []byte(lbID))
	req = append(req, pbVarint(2, 0)...)
	req = append(req, pbVarint(3, 50)...)
	resp := handleBGSLeaderboardRPC("1001", 11, req)

	var totalCount uint64
	var rankBlobs [][]byte
	for b := resp; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			t.Fatal("bad GetRanks response tag")
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			totalCount = v
			b = b[m:]
		case num == 3 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			rankBlobs = append(rankBlobs, v)
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			b = b[m:]
		}
	}
	if totalCount != 2 || len(rankBlobs) != 2 {
		t.Fatalf("expected 2 softcore ladder ranks, got total=%d ranks=%d", totalCount, len(rankBlobs))
	}

	// Verify #1 is BarbTop (lvl 25, xp 420000) with valid IEEE754 double score + 0x2114ac0 rank payload.
	var pos uint64
	var scoreVal float64
	var charName, className string
	var payloadXP uint64
	for b := rankBlobs[0]; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		b = b[n:]
		switch {
		case num == 6 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			pos = v
			b = b[m:]
		case num == 7 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			b = b[m:]
			for sb := v; len(sb) > 0; {
				sn, st, snn := protowire.ConsumeTag(sb)
				sb = sb[snn:]
				if sn == 2 && st == protowire.Fixed64Type {
					fv, fm := protowire.ConsumeFixed64(sb)
					scoreVal = math.Float64frombits(fv)
					sb = sb[fm:]
				} else {
					sb = sb[protowire.ConsumeFieldValue(sn, st, sb):]
				}
			}
		case num == 8 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			b = b[m:]
			for pb := v; len(pb) > 0; {
				pn, pt, pnn := protowire.ConsumeTag(pb)
				pb = pb[pnn:]
				if pn == 1 && pt == protowire.BytesType {
					nv, nm := protowire.ConsumeBytes(pb)
					charName = string(nv)
					pb = pb[nm:]
				} else if pn == 3 && pt == protowire.BytesType {
					cv, cm := protowire.ConsumeBytes(pb)
					className = string(cv)
					pb = pb[cm:]
				} else if pn == 4 && pt == protowire.VarintType {
					xv, xm := protowire.ConsumeVarint(pb)
					payloadXP = xv
					pb = pb[xm:]
				} else {
					pb = pb[protowire.ConsumeFieldValue(pn, pt, pb):]
				}
			}
		default:
			b = b[protowire.ConsumeFieldValue(num, typ, b):]
		}
	}
	if pos != 0 || charName != "BarbTop" || className != "barbarian" || payloadXP != 420000 || scoreVal != 420000 {
		t.Fatalf("rank #1 mismatch: pos=%d name=%q class=%q xp=%d score=%v", pos, charName, className, payloadXP, scoreVal)
	}

	// Verify Hardcore filter returns only HardcorePal.
	hcEntries := rankedLadderEntries("d2r~gamemode-hcl.platform-nx.seasonid-1")
	if len(hcEntries) != 1 || hcEntries[0].Char.Name != "HardcorePal" {
		t.Fatalf("hardcore filter mismatch: %+v", hcEntries)
	}
	// Verify Class filter returns only SorcOne.
	sorcEntries := rankedLadderEntries("d2r~class-sorceress.gamemode-scl.platform-nx.seasonid-1")
	if len(sorcEntries) != 1 || sorcEntries[0].Char.Name != "SorcOne" {
		t.Fatalf("sorceress filter mismatch: %+v", sorcEntries)
	}
}

func TestEngineStashTownPortalMercIntegration(t *testing.T) {
	if os.Getenv("BATTLENET_D2_DATA_DIR") == "" {
		t.Skip("BATTLENET_D2_DATA_DIR unset")
	}
	// Ensure d2engine subprocess is running for this test.
	d2EngineOnce = sync.Once{}
	if d2Engine != nil {
		d2Engine.close()
		d2Engine = nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startD2Engine(ctx)
	if !engineAvailable() {
		t.Skip("d2engine binary unavailable")
	}
	defer func() {
		if d2Engine != nil {
			d2Engine.close()
			d2Engine = nil
		}
	}()

	const gameID = uint32(99001)
	if !engineCreateGame(gameID, 0x12345678, 0, 0) {
		t.Fatal("engineCreateGame failed")
	}
	defer engineDestroyGame(gameID)

	hero := d2rCharacter{Name: "PortalHero", Gold: 10000, Class: 1, Level: 9, Flags: 0x40, Field4: 2}.withDefaults()
	joinRes, ok := engineAddClient(gameID, 1, hero)
	if !ok {
		t.Fatal("engineAddClient failed")
	}

	// 1. Load persisted item into Personal Stash (container=4) + starter tbk auto-granted.
	seedItem := d2rSavedItem{
		Container: 4, X: 2, Y: 3, Code: "rin", Quantity: 1,
		Quality: 4, ItemLevel: 10, PrefixID: 12, SuffixID: 5, ItemSeed: 0x11223344,
	}
	if !engineLoadState(gameID, 1, []d2rSavedItem{seedItem}, nil) {
		t.Fatal("engineLoadState failed")
	}
	items, merc, ok := engineQueryState(gameID, 1)
	if !ok {
		t.Fatal("engineQueryState failed")
	}
	if merc != nil {
		t.Fatalf("expected nil merc initially, got %+v", merc)
	}
	var sawStashRing, sawTbk bool
	for _, it := range items {
		if it.Container == 4 && it.Code == "rin" && it.X == 2 && it.Y == 3 && it.ItemSeed == 0x11223344 {
			sawStashRing = true
		}
		if it.Container == 0 && it.Code == "tbk" {
			sawTbk = true
		}
	}
	if !sawStashRing || !sawTbk {
		t.Fatalf("expected persisted stash ring + starter tbk, got items=%+v", items)
	}

	// Flush tick 1 to verify S2C 0x9D packets for stash ring + tbk and find Kashya (150).
	pkts, _, _ := engineTickAll(gameID)
	var kashyaGUID, tbkGUID uint32
	var kashyaX, kashyaY uint16
	for _, p := range pkts {
		if p.ConnID != 1 {
			continue
		}
		for off := 0; off < len(p.Raw114d); {
			n := s2cPacketLen114d(p.Raw114d[off:])
			if n <= 0 || off+n > len(p.Raw114d) {
				break
			}
			pkt := p.Raw114d[off : off+n]
			if pkt[0] == 0x51 && n >= 12 && binary.LittleEndian.Uint16(pkt[6:]) == 267 {
				engineClientPos(gameID, 1, binary.LittleEndian.Uint16(pkt[8:])+1, binary.LittleEndian.Uint16(pkt[10:]))
			}
			if pkt[0] == 0xAC && n >= 11 {
				if binary.LittleEndian.Uint16(pkt[5:7]) == 150 {
					kashyaX, kashyaY = binary.LittleEndian.Uint16(pkt[7:]), binary.LittleEndian.Uint16(pkt[9:])
					kashyaGUID = binary.LittleEndian.Uint32(pkt[1:5])
				}
			}
			if pkt[0] == 0x9D && n >= 13 && pkt[1] == 0x04 {
				// Last owned 0x9D added to inventory is the starter tbk (loaded after stash ring).
				tbkGUID = binary.LittleEndian.Uint32(pkt[4:8])
			}
			off += n
		}
	}
	if tbkGUID == 0 {
		t.Fatal("did not observe S2C 0x9D for starter tbk")
	}

	// 2. Move tbk into Personal Stash via C2S 0x18, query state, then move back to Inventory.
	moveToStash := make([]byte, 17)
	moveToStash[0] = 0x18
	binary.LittleEndian.PutUint32(moveToStash[1:5], tbkGUID)
	binary.LittleEndian.PutUint32(moveToStash[5:9], 0)
	binary.LittleEndian.PutUint32(moveToStash[9:13], 0)
	binary.LittleEndian.PutUint32(moveToStash[13:17], 4)
	engineClientCmd(gameID, 1, moveToStash)
	items, _, _ = engineQueryState(gameID, 1)
	var tbkInStash bool
	for _, it := range items {
		if it.Code == "tbk" && it.Container == 4 {
			tbkInStash = true
		}
	}
	if !tbkInStash {
		t.Fatalf("expected tbk moved to stash (container=4), got %+v", items)
	}
	moveToInv := make([]byte, 17)
	moveToInv[0] = 0x18
	binary.LittleEndian.PutUint32(moveToInv[1:5], tbkGUID)
	binary.LittleEndian.PutUint32(moveToInv[5:9], 0)
	binary.LittleEndian.PutUint32(moveToInv[9:13], 0)
	binary.LittleEndian.PutUint32(moveToInv[13:17], 0)
	engineClientCmd(gameID, 1, moveToInv)

	// 3. Mercenary: talk to Kashya (0x13) -> verify 0x4F + 0x4E; hire merc (0x36) -> verify 0x81 + persisted merc!
	var offerSeed uint32
	if kashyaGUID != 0 {
		engineClientPos(gameID, 1, kashyaX+1, kashyaY)
		talk := make([]byte, 9)
		talk[0] = 0x13
		binary.LittleEndian.PutUint32(talk[1:5], 1)
		binary.LittleEndian.PutUint32(talk[5:9], kashyaGUID)
		engineClientCmd(gameID, 1, talk)
		pkts, _, _ = engineTickAll(gameID)
		var saw4F, saw4E int
		for _, p := range pkts {
			for off := 0; off < len(p.Raw114d); {
				n := s2cPacketLen114d(p.Raw114d[off:])
				if n <= 0 || off+n > len(p.Raw114d) {
					break
				}
				switch p.Raw114d[off] {
				case 0x4F:
					saw4F++
				case 0x4E:
					if binary.LittleEndian.Uint16(p.Raw114d[off+1:]) == 3411 {
						offerSeed = binary.LittleEndian.Uint32(p.Raw114d[off+3:])
					}
					saw4E++
				}
				off += n
			}
		}
		if saw4F == 0 || saw4E < 6 {
			t.Fatalf("expected Kashya merc list 0x4F + 6x 0x4E, got 4F=%d 4E=%d", saw4F, saw4E)
		}
	}

	// This fixture selects the second expansion Rogue profile (Cold Arrow).
	if offerSeed != 0x0f1e2737 {
		t.Fatalf("offer seed %#x", offerSeed)
	}
	beforeHire, ok := engineSnapshot(gameID, 1, engOpQuerySnap)
	if !ok {
		t.Fatal("pre-hire snapshot")
	}
	hire := make([]byte, 9)
	hire[0] = 0x36
	binary.LittleEndian.PutUint32(hire[1:5], kashyaGUID)
	binary.LittleEndian.PutUint32(hire[5:9], 3411) // Aliza (Act I Rogue Scout NameFirst)
	engineClientCmd(gameID, 1, hire)
	pkts, _, _ = engineTickAll(gameID)
	var saw81 bool
	for _, p := range pkts {
		for off := 0; off < len(p.Raw114d); {
			n := s2cPacketLen114d(p.Raw114d[off:])
			if n <= 0 || off+n > len(p.Raw114d) {
				break
			}
			if p.Raw114d[off] == 0x81 {
				pkt := p.Raw114d[off : off+n]
				if pkt[1] != 7 {
					t.Fatalf("expected S2C 0x81 subtype=7 (PETTYPE_HIRELING), got %d", pkt[1])
				}
				upd := translateS2C114dToUPD(pkt, 0, false)
				if len(upd) != 24 || upd[1] != 7 || binary.LittleEndian.Uint32(upd[12:16]) != 1 || binary.LittleEndian.Uint32(upd[16:20]) != offerSeed || binary.LittleEndian.Uint32(upd[20:24]) != 3411 {
					t.Fatalf("unexpected 0x81 UPD translation: %x", upd)
				}
				saw81 = true
			}
			off += n
		}
	}
	if !saw81 {
		t.Fatal("expected S2C 0x81 AssignMerc after hiring mercenary")
	}
	_, merc, ok = engineQueryState(gameID, 1)
	if !ok || merc == nil || merc.Kind != 271 || !merc.Alive || merc.Profile != 2 || merc.Seed != offerSeed || merc.XP != 105*9*9*10 {
		t.Fatalf("expected persisted Act 1 Rogue merc (271, alive), got %+v", merc)
	}

	afterHire, ok := engineSnapshot(gameID, 1, engOpQuerySnap)
	if !ok || beforeHire.Gold-afterHire.Gold != 285 {
		t.Fatalf("level 9 Ice Rogue charge %d", beforeHire.Gold-afterHire.Gold)
	}
	// 4. Town Portals: warp to Blood Moor (level 2), cast Town Portal via C2S 0x20 UseItem on tbk,
	// verify 0x51(class=59) + 0x60 + 0x82 emitted, click portal (0x13) -> returns to Town (level 1)!
	engineClientWarp(gameID, 1, 2)
	_, _, _ = engineTickAll(gameID)

	useTbk := make([]byte, 13)
	useTbk[0] = 0x20
	binary.LittleEndian.PutUint32(useTbk[1:5], tbkGUID)
	engineClientCmd(gameID, 1, useTbk)
	items, _, ok = engineQueryState(gameID, 1)
	charged := false
	for _, item := range items {
		if item.Code == "tbk" && item.Quantity == 19 {
			charged = true
		}
	}
	if !ok || !charged {
		t.Fatalf("expected 19 portal charges after cast, got %+v", items)
	}
	pkts, _, _ = engineTickAll(gameID)

	var portalGUID uint32
	var saw60, saw82 bool
	for _, p := range pkts {
		for off := 0; off < len(p.Raw114d); {
			n := s2cPacketLen114d(p.Raw114d[off:])
			if n <= 0 || off+n > len(p.Raw114d) {
				break
			}
			pkt := p.Raw114d[off : off+n]
			switch pkt[0] {
			case 0x51:
				if binary.LittleEndian.Uint16(pkt[6:8]) == 59 {
					portalGUID = binary.LittleEndian.Uint32(pkt[2:6])
				}
			case 0x60:
				saw60 = true
			case 0x82:
				saw82 = true
			}
			off += n
		}
	}
	if portalGUID == 0 || !saw60 || !saw82 {
		t.Fatalf("expected Blue Portal 0x51(59)+0x60+0x82 in Blood Moor, got guid=%d 60=%v 82=%v", portalGUID, saw60, saw82)
	}

	// Click Blue Portal -> warps back to Rogue Encampment (level 1) and exposes return portal to Blood Moor (level 2)!
	clickPortal := make([]byte, 9)
	clickPortal[0] = 0x13
	binary.LittleEndian.PutUint32(clickPortal[1:5], 2)
	binary.LittleEndian.PutUint32(clickPortal[5:9], portalGUID)
	engineClientCmd(gameID, 1, clickPortal)
	townPkts, rooms, _ := engineTickAll(gameID)
	var warpedToTown bool
	for _, lr := range rooms {
		if lr.LevelID == 1 {
			warpedToTown = true
		}
	}
	if !warpedToTown {
		t.Fatalf("expected Blue Portal click to warp back to level 1 (got rooms=%+v, joinLevel=%d)", rooms, joinRes.LevelID)
	}
	var returnPortalGUID uint32
	var returnPortalDest byte
	for _, p := range townPkts {
		for off := 0; off < len(p.Raw114d); {
			n := s2cPacketLen114d(p.Raw114d[off:])
			if n <= 0 || off+n > len(p.Raw114d) {
				break
			}
			pkt := p.Raw114d[off : off+n]
			if pkt[0] == 0x51 && binary.LittleEndian.Uint16(pkt[6:8]) == 59 {
				returnPortalGUID = binary.LittleEndian.Uint32(pkt[2:6])
				returnPortalDest = pkt[13]
			}
			off += n
		}
	}
	if returnPortalGUID == 0 || returnPortalDest != 2 {
		t.Fatalf("expected return Blue Portal in Town pointing to Blood Moor (2), got guid=%d dest=%d", returnPortalGUID, returnPortalDest)
	}
	// Click return Blue Portal in Town -> warps back to Blood Moor (level 2)!
	clickReturn := make([]byte, 9)
	clickReturn[0] = 0x13
	binary.LittleEndian.PutUint32(clickReturn[1:5], 2)
	binary.LittleEndian.PutUint32(clickReturn[5:9], returnPortalGUID)
	engineClientCmd(gameID, 1, clickReturn)
	_, backRooms, _ := engineTickAll(gameID)
	var warpedBackToField bool
	for _, lr := range backRooms {
		if lr.LevelID == 2 {
			warpedBackToField = true
		}
	}
	if !warpedBackToField {
		t.Fatalf("expected return Blue Portal click to warp back to level 2, got rooms=%+v", backRooms)
	}
	_, mercAfter, _ := engineQueryState(gameID, 1)
	if mercAfter == nil || !mercAfter.Alive {
		t.Fatalf("expected merc alive after portal warp, got %+v", mercAfter)
	}
}
