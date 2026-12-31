package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestTranslateS2C114dToUPD(t *testing.T) {
	// 1.14d 0x59 AssignPlayer (26B) for remote player -> UPD 71B
	p59 := make([]byte, 26)
	p59[0] = 0x59
	binary.LittleEndian.PutUint32(p59[1:5], 8)
	p59[5] = 4 // Barbarian
	copy(p59[6:22], "Kord")
	binary.LittleEndian.PutUint16(p59[22:24], 5653)
	binary.LittleEndian.PutUint16(p59[24:26], 5523)

	// 1.14d 0x1E SetWordAttr (4B) -> UPD 7B
	p1e := []byte{0x1E, statLevel, 15, 0}

	// 1.14d 0x1F SetDWordAttr (6B) -> UPD 9B
	p1f := make([]byte, 6)
	p1f[0] = 0x1F
	p1f[1] = statGold
	binary.LittleEndian.PutUint32(p1f[2:6], 12345)

	// 1.14d 0x95 Life/Mana/Stamina (13B) -> UPD 17B
	p95 := make([]byte, 13)
	p95[0] = 0x95
	p95[1] = 0x55

	// 1.14d 0xAC AssignMonster with 13B (empty stream) -> UPD 14B with mode=1
	pac := make([]byte, 13)
	pac[0] = 0xAC
	binary.LittleEndian.PutUint32(pac[1:5], 0x200)
	binary.LittleEndian.PutUint16(pac[5:7], 148)
	pac[11] = 100
	pac[12] = 0x0D

	// 1.14d invalid-in-UPD 0x12 (26B) must be stripped
	p12 := make([]byte, 26)
	p12[0] = 0x12

	// 1.14d local 0x15 ReassignPlayer (11B) must be suppressed when allowLocalReassign=false
	p15Local := make([]byte, 11)
	p15Local[0] = 0x15
	p15Local[1] = 0
	binary.LittleEndian.PutUint32(p15Local[2:6], 7)

	var in []byte
	in = append(in, p59...)
	in = append(in, p1e...)
	in = append(in, p1f...)
	in = append(in, p95...)
	in = append(in, pac...)
	in = append(in, p12...)
	in = append(in, p15Local...)

	out := translateS2C114dToUPD(in, 7, false)
	wantLen := 71 + 7 + 9 + 17 + 14 + 3*9
	if len(out) != wantLen {
		t.Fatalf("translated len = %d, want %d", len(out), wantLen)
	}
	if out[0] != 0x59 || string(out[6:10]) != "Kord" || binary.LittleEndian.Uint16(out[67:69]) != 5653 {
		t.Fatalf("translated 0x59 bad: %x", out[:16])
	}
	off := 71
	if out[off] != 0x1E || binary.LittleEndian.Uint16(out[off+1:off+3]) != statLevel || binary.LittleEndian.Uint16(out[off+3:off+5]) != 15 {
		t.Fatalf("translated 0x1E bad: %x", out[off:off+7])
	}
	off += 7
	if out[off] != 0x1F || binary.LittleEndian.Uint16(out[off+1:off+3]) != statGold || binary.LittleEndian.Uint32(out[off+5:off+9]) != 12345 {
		t.Fatalf("translated 0x1F bad: %x", out[off:off+9])
	}
	off += 9
	if out[off] != 0x95 || out[off+1] != 0x55 {
		t.Fatalf("translated 0x95 bad: %x", out[off:off+17])
	}
	off += 17
	if out[off] != 0xAC || out[off+12] != 0x0E || out[off+13] != 0x01 {
		t.Fatalf("translated 0xAC bad: %x", out[off:off+14])
	}
	rates := out[off+14:]
	stats := buildCharacterStats(d2rCharacter{Level: 1})
	for i, stat := range []byte{67, 68, 69} {
		if !bytes.Equal(rates[i*9:][:9], []byte{0x9f, stat, 0, 0, 2, 0, 0, 100, 0}) || !bytes.Contains(stats, []byte{0x1e, stat, 0, 100, 0, 0, 0}) {
			t.Fatalf("missing rate %d: %x", stat, rates)
		}
	}
	for _, op := range []byte{0x9e, 0xa1} {
		if b := translateS2C114dToUPD([]byte{op, 68, 1, 2, 3, 4, 99}, 7, false); !bytes.Equal(b, []byte{op, 99, 68, 0, 1, 2, 3, 4}) {
			t.Fatalf("byte stat %x", b)
		}
	}
}

func TestTranslateC2SUPDTo114d(t *testing.T) {
	walk := make([]byte, 210)
	walk[0] = 0x03
	binary.LittleEndian.PutUint16(walk[1:3], 5600)
	binary.LittleEndian.PutUint16(walk[3:5], 5500)
	got := translateC2SUPDTo114d(walk)
	if len(got) != 5 || got[0] != 0x03 || binary.LittleEndian.Uint16(got[1:3]) != 5600 {
		t.Fatalf("run translate = %x", got)
	}

	talk := []byte{0x2F, 0x01, 0x02, 0x00, 0x00}
	got = translateC2SUPDTo114d(talk)
	if len(got) != 9 || got[0] != 0x13 || binary.LittleEndian.Uint32(got[1:5]) != 1 || binary.LittleEndian.Uint32(got[5:9]) != 0x201 {
		t.Fatalf("talk translate = %x", got)
	}

	// The first word is the ID even when it equals UNIT_ITEM.
	for _, id := range []uint32{4, 99} {
		pickup := goldRequest(0x16, id, 3988, 4951, 1)
		if got := translateC2SUPDTo114d(bytes.Clone(pickup)); !bytes.Equal(got, pickup) {
			t.Fatalf("pickup translate = %x", got)
		}
	}
	for _, bad := range [][]byte{goldRequest(0x16, 0, 1, 1, 0), goldRequest(0x16, 0xffffffff, 1, 1, 0), goldRequest(0x16, 4, 99, 0)} {
		if translateC2SUPDTo114d(bad) != nil {
			t.Fatalf("invalid pickup accepted %x", bad)
		}
	}
}

func TestPartyShoutAndLiveGameDetail(t *testing.T) {
	resetGameRegistry()
	seedJoinRoster(t)
	a := joinTestGame(t, 5151, "HostHero")
	b := joinTestGame(t, 5151, "JoinHero")
	defer a.Close()
	defer b.Close()

	// Drain initial cross-assignments (5B + 59 + A8 each way).
	readN(t, b, 0x61+71+12)
	readN(t, a, 0x61+71+12)

	// HostHero (id=1) invites JoinHero (id=2) via D2R UPD C2S 4F action=4.
	inv := []byte{0x4F, 0x04, 2, 0, 0, 0}
	if _, err := a.Write(inv); err != nil {
		t.Fatal(err)
	}
	bInv := readN(t, b, 6)
	aInv := readN(t, a, 6)
	if bInv[0] != 0x8B || bInv[5] != 2 || aInv[0] != 0x8B || aInv[5] != 4 {
		t.Fatalf("party invite = %x / %x (want state 2 / 4)", bInv, aInv)
	}

	// JoinHero accepts invite from HostHero (D2R UPD action=6).
	acc := []byte{0x4F, 0x06, 1, 0, 0, 0}
	if _, err := b.Write(acc); err != nil {
		t.Fatal(err)
	}
	// Each player receives two 8D party assignments + one 8B state=1.
	aParty := readN(t, a, 7+7+6)
	bParty := readN(t, b, 7+7+6)
	if aParty[0] != 0x8D || bParty[0] != 0x8D {
		t.Fatalf("party accept = %x / %x", aParty[:7], bParty[:7])
	}

	// JoinHero leaves party (D2R UPD action=7 with own id=2).
	if _, err := b.Write([]byte{0x4F, 0x07, 2, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	aLeave := readN(t, a, 7+6+7)
	bLeave := readN(t, b, 7+6+7)
	if aLeave[0] != 0x8D || binary.LittleEndian.Uint16(aLeave[5:7]) != noPartyID || bLeave[0] != 0x8D {
		t.Fatalf("party leave = %x / %x", aLeave, bLeave)
	}

	for _, wire := range [][]byte{aLeave, bLeave} {
		if !bytes.Equal(wire[13:], buildAssignToParty8D(1, noPartyID)) {
			t.Fatalf("missing final party reset %x", wire)
		}
	}

	// HostHero sends emote shout 3D (sound 0x1A): both players get 2C PlaySound.
	if _, err := a.Write([]byte{0x3D, 0x1A, 0x00}); err != nil {
		t.Fatal(err)
	}
	aSnd := readN(t, a, 8)
	bSnd := readN(t, b, 8)
	if aSnd[0] != 0x2C || binary.LittleEndian.Uint16(aSnd[6:8]) != 0x1A || bSnd[0] != 0x2C {
		t.Fatalf("shout 2C = %x / %x", aSnd, bSnd)
	}

	// Live GameDetail reports elapsed time and 2 live players.
	body, tune := gameDetailBody("HostHero")
	if tune.Players != 2 || len(body) == 0 {
		t.Fatalf("live GameDetail players=%d len=%d", tune.Players, len(body))
	}

	// Form the party again, then lose the guest connection without a
	// leave action. The surviving client must see its own reset too.
	if _, err := a.Write(inv); err != nil {
		t.Fatal(err)
	}
	readN(t, a, 6)
	readN(t, b, 6)
	if _, err := b.Write(acc); err != nil {
		t.Fatal(err)
	}
	readN(t, a, 20)
	readN(t, b, 20)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	want := append([]byte{0x0a, 0, 2, 0, 0, 0}, buildPlayerLeft5C(2)...)
	want = append(want, buildAssignToParty8D(1, noPartyID)...)
	if got := readN(t, a, len(want)); !bytes.Equal(got, want) {
		t.Fatalf("guest disconnect got %x want %x", got, want)
	}
}

func TestConvertCharacterAndSitePings(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", filepath.Join(t.TempDir(), "chars.json"))
	resetCharacters()
	c, _ := addCharacter("subj-1", d2rCharacter{Name: "ClassicHero", Class: 3})
	if c.runtimeFlags()&0x20 != 0 {
		t.Fatalf("fresh classic char should not have expansion flag")
	}
	s := &gatewaySession{remote: "test", subject: "subj-1"}
	_, ok := handleCharacterRPC(s, d2rHeader{method: charConvert, body: pbVarint(1, c.ID)})
	if !ok {
		t.Fatalf("ConvertCharacter not handled")
	}
	updated, found := findCharacter("subj-1", c.ID)
	if !found || updated.runtimeFlags()&0x20 == 0 {
		t.Fatalf("ConvertCharacter did not set expansion flag: %+v", updated)
	}

	resp, ok := handleGameRPC(s, d2rHeader{method: gameGetSitePings})
	if !ok || len(resp) == 0 {
		t.Fatalf("GameGetSitePingList returned empty: ok=%v len=%d", ok, len(resp))
	}
	num, typ, _ := protowire.ConsumeTag(resp)
	if num != 1 || typ != protowire.BytesType {
		t.Fatalf("unexpected site ping tag: %d/%d", num, typ)
	}
}

// TestD2EngineLiveIntegration runs against the real compiled clean-room d2engine
// binary and runtime data pack when BATTLENET_D2_DATA_DIR is provided in the
// environment (skipped automatically in clean-room CI without Blizzard tables).
func TestD2EngineLiveIntegration(t *testing.T) {
	dataDir := os.Getenv("BATTLENET_D2_DATA_DIR")
	if dataDir == "" {
		t.Skip("BATTLENET_D2_DATA_DIR unset; skipping live 5-act engine integration test")
	}
	bin := resolveEngineBin()
	if bin == "" {
		t.Fatalf("BATTLENET_D2_DATA_DIR set but d2engine binary not found")
	}
	proc := &d2EngineProc{binPath: bin, dataDir: dataDir}
	if err := proc.spawnLocked(); err != nil {
		t.Fatalf("spawn d2engine: %v", err)
	}
	defer proc.close()

	prev := d2Engine
	d2Engine = proc
	defer func() { d2Engine = prev }()

	// 1. Create games across Acts I through V and verify full DRLG room generation.
	for act := byte(0); act < 5; act++ {
		gid := uint32(100 + act)
		if !engineCreateGame(gid, 0x01403123+uint32(act), 0, act) {
			t.Fatalf("engineCreateGame act %d failed", act+1)
		}
		jr, ok := engineAddClient(gid, 1, d2rCharacter{Name: "Hero", Class: 1, Level: 1})
		if !ok {
			t.Fatalf("engineAddClient act %d failed", act+1)
		}
		if len(jr.Rooms) == 0 {
			t.Fatalf("act %d generated 0 rooms", act+1)
		}
		t.Logf("Act %d (level %d): spawn=(%d,%d) rooms=%d burst=%dB", act+1, jr.LevelID, jr.X, jr.Y, len(jr.Rooms), len(jr.Burst114d))

		// Verify a tick produces valid translated UPD S2C packets (NPCs/objects/warps).
		pkts, _, _ := engineTickAll(gid)
		if len(pkts) == 0 {
			t.Fatalf("act %d tick emitted 0 S2C packets", act+1)
		}
		upd := translateS2C114dToUPD(pkts[0].Raw114d, jr.PlayerGUID, false)
		if len(upd) == 0 {
			t.Fatalf("act %d translated UPD stream empty", act+1)
		}

		// Warp to Blood Moor (level 2) in Act I and verify wilderness rooms + monsters stream.
		if act == 0 {
			engineClientWarp(gid, 1, 2)
			wPkts, wRooms, _ := engineTickAll(gid)
			if len(wRooms) == 0 || len(wRooms[0].Rooms) == 0 {
				t.Fatalf("Blood Moor warp did not stream rooms: %+v", wRooms)
			}
			t.Logf("Blood Moor warp: rooms=%d pkts=%d", len(wRooms[0].Rooms), len(wPkts))
		}

		snap, ok := engineRemoveClient(gid, 1)
		if !ok || snap.Level < 1 {
			t.Fatalf("act %d remove client snapshot failed: %+v", act+1, snap)
		}
		engineDestroyGame(gid)
	}

	// Verify missing game/client RPCs always reply without deadlocking.
	if snap, ok := engineRemoveClient(99999, 1); ok || snap != nil {
		t.Fatalf("expected missing remove to return false, got ok=%v snap=%+v", ok, snap)
	}
	if snap, ok := engineClientStat(99999, 1, 0, 1); ok || snap != nil {
		t.Fatalf("expected missing stat to return false, got ok=%v snap=%+v", ok, snap)
	}

	// 2. Full TCP serveGame round-trip backed by d2engine!
	resetGameRegistry()
	t.Setenv("BATTLENET_CHARACTER_STORE", filepath.Join(t.TempDir(), "chars.json"))
	resetCharacters()
	ch, _ := addCharacter("eng-subj", d2rCharacter{Name: "EngineHero", Class: 4, Field4: 2})
	rememberPendingJoin("eng-subj", ch.ID, 777, 0)
	server, client := net.Pipe()
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		serveGame(server)
	}()
	readN(t, client, 35) // AF 00 + unrequested 8F
	ping := make([]byte, 13)
	ping[0] = 0x6D
	binary.LittleEndian.PutUint32(ping[1:5], 42)
	if _, err := client.Write(ping); err != nil {
		t.Fatal(err)
	}
	// Read until 0x04 LoadComplete, verifying real engine room count > 9!
	roomCount := 0
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		id := readN(t, client, 1)[0]
		if id == 0x07 {
			roomCount++
		}
		if id == 0x04 {
			break
		}
		if id == 0xA8 {
			hdr := readN(t, client, 2) // [unitType, totalLen]
			if hdr[1] < 3 {
				t.Fatalf("invalid 0xA8 length %d", hdr[1])
			}
			readN(t, client, int(hdr[1])-3)
			continue
		}
		n, ok := map[byte]int{
			0x8F: 33, 0x01: 8, 0x00: 1, 0x03: 12, 0x07: 6, 0x59: 71, 0x0B: 6,
			0x1E: 7, 0x1F: 9, 0x21: 12, 0x28: 103, 0x52: 42, 0x5E: 38,
		}[id]
		if !ok {
			t.Fatalf("unexpected opcode %#x in engine join burst", id)
		}
		readN(t, client, n-1)
	}
	if roomCount < 10 {
		t.Fatalf("expected full DRLG Act I town rooms (>10), got %d", roomCount)
	}
	t.Logf("Engine TCP serveGame join burst succeeded with %d DRLG town rooms!", roomCount)
	client.Close()
	<-serveDone
}

func TestEquipUnequipWaypointAndActMapping(t *testing.T) {
	// 0x1A EquipItem passthrough (9 bytes)
	eq := make([]byte, 9)
	eq[0] = 0x1A
	binary.LittleEndian.PutUint32(eq[1:5], 0x1234)
	eq[5] = 4 // RightArm
	gotEq := translateC2SUPDTo114d(eq)
	if len(gotEq) != 9 || gotEq[0] != 0x1A || gotEq[5] != 4 {
		t.Fatalf("0x1A translate got %x", gotEq)
	}

	// 0x1C UnequipItem (9B UPD: [1C | u32 itemId@1 | u32 bodyLoc@5], preserved until the slot check)
	ue := make([]byte, 9)
	ue[0] = 0x1C
	binary.LittleEndian.PutUint32(ue[1:5], 0x1234)
	binary.LittleEndian.PutUint32(ue[5:9], 4)
	gotUe := translateC2SUPDTo114d(ue)
	if !bytes.Equal(gotUe, ue) {
		t.Fatalf("0x1C translate got %x", gotUe)
	}

	// 0x56 Controller Quick-Equip (21B hosted) & 0x58 Controller Quick-Unequip (21B hosted)
	c56 := make([]byte, 21)
	c56[0] = 0x56
	binary.LittleEndian.PutUint32(c56[1:5], 0x2d1)
	binary.LittleEndian.PutUint32(c56[17:21], 4) // RightArm
	got56 := translateC2SUPDTo114d(c56)
	if !bytes.Equal(got56, c56) {
		t.Fatalf("0x56 quick-equip translate got %x", got56)
	}
	c58 := make([]byte, 21)
	c58[0] = 0x58
	binary.LittleEndian.PutUint32(c58[1:5], 0x2d1)
	binary.LittleEndian.PutUint32(c58[9:13], 4) // RightArm
	c58[17], c58[19] = 7, 2
	for _, slot := range []uint32{0, 13, 257} {
		if translateC2SUPDTo114d(goldRequest(0x58, 0x2d1, 0xffffffff, slot, 4, 0)) != nil {
			t.Fatalf("invalid unequip slot %d", slot)
		}
	}
	got58 := translateC2SUPDTo114d(c58)
	if !bytes.Equal(got58, c58) {
		t.Fatalf("0x58 quick-unequip translate got %x", got58)
	}

	// 0x43 Controller target pickup (unitType=4 -> 13B 1.14d 0x16) and interact (unitType=2 -> 9B 0x13)
	c43Item := make([]byte, 9)
	c43Item[0] = 0x43
	binary.LittleEndian.PutUint32(c43Item[1:5], 4)
	binary.LittleEndian.PutUint32(c43Item[5:9], 0x4567)
	got43Item := translateC2SUPDTo114d(c43Item)
	if len(got43Item) != 13 || got43Item[0] != 0x16 || binary.LittleEndian.Uint32(got43Item[1:5]) != 4 || binary.LittleEndian.Uint32(got43Item[5:9]) != 0x4567 {
		t.Fatalf("0x43 item pickup translate got %x", got43Item)
	}
	c43Obj := make([]byte, 9)
	c43Obj[0] = 0x43
	binary.LittleEndian.PutUint32(c43Obj[1:5], 2)
	binary.LittleEndian.PutUint32(c43Obj[5:9], 0x89)
	got43Obj := translateC2SUPDTo114d(c43Obj)
	if len(got43Obj) != 9 || got43Obj[0] != 0x13 || binary.LittleEndian.Uint32(got43Obj[1:5]) != 2 || binary.LittleEndian.Uint32(got43Obj[5:9]) != 0x89 {
		t.Fatalf("0x43 object interact translate got %x", got43Obj)
	}

	// 0x9C action=1 dest=0 (inventory pickup) rewrites into 0x9D action=4 owned by localUnitID
	p9c := make([]byte, 20)
	p9c[0] = 0x9C
	p9c[1] = 0x01
	p9c[2] = 20
	binary.LittleEndian.PutUint32(p9c[4:8], 0x2222)
	got9d := translateS2C114dToUPD(p9c, 77, false)
	if len(got9d) != 25 || got9d[0] != 0x9D || got9d[1] != 0x04 || got9d[2] != 25 ||
		binary.LittleEndian.Uint32(got9d[4:8]) != 0x2222 || got9d[8] != 0 || binary.LittleEndian.Uint32(got9d[9:13]) != 77 {
		t.Fatalf("0x9C->0x9D pickup rewrite got %x", got9d)
	}

	// 0x63 WaypointMenu UPD layout (17B: 63 | 02 01 | bitmask)
	wp := buildWaypointMenu63(0x55, (d2rCharacter{}).withDefaults().Waypoints)
	if len(wp) != 17 || wp[1] != 0x02 || wp[2] != 0x01 || wp[3]&0x01 == 0 {
		t.Fatalf("waypoint menu unexpected: %x", wp)
	}
	wp114 := make([]byte, 17)
	wp114[0] = 0x63
	binary.LittleEndian.PutUint32(wp114[1:5], 0x55)
	wp114[5] = 0x02
	wp114[6] = 0x01
	wp114[7] = 0xFF
	gotWP := translateS2C114dToUPD(wp114, 1, false)
	if len(gotWP) != 17 || gotWP[0] != 0x63 || gotWP[1] != 0x02 || gotWP[2] != 0x01 || gotWP[3] != 0xFF {
		t.Fatalf("0x63 translate failed: %x", gotWP)
	}

	// Act mapping & town level helpers across all 5 Acts
	cases := [][2]uint16{{1, 0}, {39, 0}, {40, 1}, {74, 1}, {75, 2}, {102, 2}, {103, 3}, {108, 3}, {109, 4}, {132, 4}}
	for _, tc := range cases {
		if got := actForLevel(tc[0]); got != byte(tc[1]) {
			t.Fatalf("actForLevel(%d) = %d, want %d", tc[0], got, tc[1])
		}
	}
	for act, wantTown := range []uint16{1, 40, 75, 103, 109} {
		if got := townLevelForAct(byte(act)); got != wantTown {
			t.Fatalf("townLevelForAct(%d) = %d, want %d", act, got, wantTown)
		}
	}
	if !isOutdoorLevel(1) || !isOutdoorLevel(3) || isOutdoorLevel(29) || isOutdoorLevel(35) || isOutdoorLevel(37) {
		t.Fatalf("isOutdoorLevel mismatch")
	}

	// 0x18 Life/Mana/Stamina + regen: 15B (1.14d) -> 19B (UPD)
	l18 := make([]byte, 15)
	l18[0] = 0x18
	l18[1] = 0x32
	got18 := translateS2C114dToUPD(l18, 1, false)
	if len(got18) != 19 || got18[0] != 0x18 || got18[1] != 0x32 {
		t.Fatalf("0x18 translate got %d bytes: %x", len(got18), got18)
	}

	// 0x03 LoadAct / 0xAF / 0xB0 / 0xB4 invalid or mid-act destabilizing in UPD must be stripped
	bad := []byte{
		0x03, 0x00, 1, 2, 3, 4, 2, 0, 0xff, 0xff, 0xff, 0xff,
		0xAF, 0x01, 0xB0, 0xB4, 0x01, 0x02, 0x03, 0x04,
	}
	if got := translateS2C114dToUPD(bad, 1, false); len(got) != 0 {
		t.Fatalf("expected invalid 0x03/0xAF/0xB0/0xB4 stripped, got %x", got)
	}

	// 0x51 CreateObject out-of-bounds classId (e.g. DS1 preset 580 > Objects.txt 572) must be stripped
	badObj := make([]byte, 14)
	badObj[0] = 0x51
	badObj[1] = 2
	binary.LittleEndian.PutUint16(badObj[6:8], 580)
	if got := translateS2C114dToUPD(badObj, 1, false); len(got) != 0 {
		t.Fatalf("expected out-of-bounds 0x51 cls=580 stripped, got %x", got)
	}
	goodObj := append([]byte(nil), badObj...)
	binary.LittleEndian.PutUint16(goodObj[6:8], 267)
	if got := translateS2C114dToUPD(goodObj, 1, false); len(got) != 14 {
		t.Fatalf("expected valid 0x51 cls=267 preserved, got %x", got)
	}

	// 0x0A RemoveObject on the local player must be stripped so death never deletes pLocalPlayer.
	remSelf := []byte{0x0A, 0x00, 7, 0, 0, 0}
	if got := translateS2C114dToUPD(remSelf, 7, false); len(got) != 0 {
		t.Fatalf("expected 0x0A RemoveObject on local player stripped, got %x", got)
	}
	remMon := []byte{0x0A, 0x01, 7, 0, 0, 0}
	if got := translateS2C114dToUPD(remMon, 7, false); len(got) != 6 {
		t.Fatalf("expected 0x0A RemoveObject on monster preserved, got %x", got)
	}

	// 0x59 AssignPlayer for the local player must be stripped so level transitions never wipe local stats.
	self59 := make([]byte, 26)
	self59[0] = 0x59
	binary.LittleEndian.PutUint32(self59[1:5], 7)
	copy(self59[6:], "Kord")
	if got := translateS2C114dToUPD(self59, 7, false); len(got) != 0 {
		t.Fatalf("expected 0x59 AssignPlayer on local player stripped, got %d bytes", len(got))
	}
	if got := translateS2C114dToUPD(self59, 8, false); len(got) != 71 {
		t.Fatalf("expected 0x59 AssignPlayer for remote player translated to 71B, got %d", len(got))
	}

	// Sliding room window keeps client active room pool bounded (<30) and emits 0x08/0x07 diffs.
	p := &gsPlayer{knownRooms: map[engineRoom]bool{}, activeRooms: map[engineRoom]bool{}}
	var all []engineRoom
	for tx := uint16(1000); tx <= 1120; tx += 8 {
		for ty := uint16(1000); ty <= 1120; ty += 8 {
			area := byte(1)
			if ty >= 1056 {
				area = 2
			}
			all = append(all, engineRoom{TileX: tx, TileY: ty, Area: area})
		}
	}
	initPicked := p.selectInitialRooms(all, 1024*5, 1024*5)
	if len(initPicked) == 0 || len(initPicked) > 49 {
		t.Fatalf("selectInitialRooms picked %d of %d rooms, want 1..49", len(initPicked), len(all))
	}
	// Walk south across into area 2: should emit 0x08 removes and 0x07 adds, keeping active bounded.
	diff := p.syncRoomWindowLocked(1024*5, 1088*5)
	hasRem, hasAdd := false, false
	for i := 0; i+6 <= len(diff); i += 6 {
		if diff[i] == 0x08 {
			hasRem = true
		}
		if diff[i] == 0x07 {
			hasAdd = true
		}
	}
	if !hasRem || !hasAdd || len(p.activeRooms) > 49 {
		t.Fatalf("room window walk diff: hasRem=%v hasAdd=%v active=%d", hasRem, hasAdd, len(p.activeRooms))
	}

	// Room-coverage guard on S2C 0x15 / 0xAC: auto-prepends 0x07 for known-but-inactive rooms
	// and drops coordinates outside all known rooms so D2R never hits pRoom1 == NULL.
	mon15 := make([]byte, 11)
	mon15[0] = 0x15
	mon15[1] = 1
	binary.LittleEndian.PutUint32(mon15[2:6], 68)
	binary.LittleEndian.PutUint16(mon15[6:8], 1002*5) // in known room (1000,1000), not currently active
	binary.LittleEndian.PutUint16(mon15[8:10], 1002*5)
	mon15[10] = 1
	guarded := translateS2C114dToUPDGuarded(mon15, 7, false, p.ensureRoomForSubtileLocked)
	if len(guarded) != 17 || guarded[0] != 0x07 || guarded[6] != 0x15 {
		t.Fatalf("expected prepended 0x07 + 0x15 (17B), got %d bytes: %x", len(guarded), guarded)
	}
	oob15 := append([]byte(nil), mon15...)
	binary.LittleEndian.PutUint16(oob15[6:8], 200*5) // outside all known rooms
	binary.LittleEndian.PutUint16(oob15[8:10], 200*5)
	if got := translateS2C114dToUPDGuarded(oob15, 7, false, p.ensureRoomForSubtileLocked); len(got) != 0 {
		t.Fatalf("expected out-of-world 0x15 dropped, got %d bytes", len(got))
	}
	// Local Teleport/Reposition 0x15 (flag==1) passes through with room guard,
	// while local walk echo 0x15 (flag==0) stays suppressed.
	tp15 := make([]byte, 11)
	tp15[0] = 0x15
	tp15[1] = 0
	binary.LittleEndian.PutUint32(tp15[2:6], 7)
	binary.LittleEndian.PutUint16(tp15[6:8], 1002*5)
	binary.LittleEndian.PutUint16(tp15[8:10], 1002*5)
	tp15[10] = 1
	walk15 := append([]byte(nil), tp15...)
	walk15[10] = 0
	if got := translateS2C114dToUPDGuarded(append(walk15, tp15...), 7, false, p.ensureRoomForSubtileLocked); len(got) != 11 || got[0] != 0x15 || got[10] != 1 {
		t.Fatalf("expected walk 0x15 suppressed and teleport 0x15 passed (11B), got %d bytes: %x", len(got), got)
	}

	// Quest init packets 0x52 (42B) and 0x5E (38B) must match UPD sizes and carry cleared act bits.
	var q [96]byte
	markActClearedQuests(&q, 2)
	q52 := buildQuestList52(q)
	q5e := buildQuestAvailability5E()
	if len(q52) != 42 || q52[0] != 0x52 || q52[1+6]&1 == 0 || q52[1+7]&1 == 0 || q52[1+15]&1 == 0 || len(q5e) != 38 || q5e[0] != 0x5E {
		t.Fatalf("quest init builders invalid: 52=%dB 5E=%dB", len(q52), len(q5e))
	}

	// UpdateSkills (0x21, 12B) must match UPD 0x2e8bec offsets (unitID@3, skillID@7, level@9).
	sk21 := buildUpdateSkill21(42, 8, 3)
	if len(sk21) != 12 || sk21[0] != 0x21 || binary.LittleEndian.Uint32(sk21[3:7]) != 42 || binary.LittleEndian.Uint16(sk21[7:9]) != 8 || sk21[9] != 3 {
		t.Fatalf("buildUpdateSkill21 mismatch: %x", sk21)
	}

	// SetState 0xA8 player alignment (STATE_ALIGNMENT=0x69, STAT_ALIGNMENT=172, val=2 GOOD).
	al := buildPlayerAlignmentA8(44)
	if len(al) != 12 || al[0] != 0xA8 || al[1] != 0 || al[2] != 12 ||
		binary.LittleEndian.Uint16(al[3:5]) != 0x0069 || binary.LittleEndian.Uint32(al[5:9]) != 44 ||
		al[9] != 0xAC || al[10] != 0xFC || al[11] != 0x0F {
		t.Fatalf("buildPlayerAlignmentA8 mismatch: %x", al)
	}

	// Non-8x8 dungeon room (e.g. 24x24 Catacombs room) must cover interior tiles beyond +8.
	catRoom := engineRoom{TileX: 4540, TileY: 1300, Area: 35, TileW: 24, TileH: 24}
	if !roomContainsTile(catRoom, 4555, 1315) || roomRectDistTiles(catRoom, 4555*5, 1315*5) != 0 {
		t.Fatalf("24x24 dungeon room did not contain interior tile")
	}

	// Ground 0x9C stub (<18B) is dropped while a full bitstream (len>=18B) passes with room guard.
	short9c := []byte{0x9C, 0x00, 0x10, 0x10, 0x01, 0x00, 0x00, 0x00, 0x01, 0x02, 0x03, 0x04, 'g', 'l', 'd', ' '}
	mon0a := []byte{0x0A, 0x01, 0x09, 0x00, 0x00, 0x00}
	stream := append(append([]byte(nil), short9c...), mon0a...)
	gotDeath := translateS2C114dToUPDGuarded(stream, 7, false, nil)
	if len(gotDeath) != len(mon0a) || gotDeath[0] != 0x0A || gotDeath[1] != 0x01 {
		t.Fatalf("expected short stub 0x9C dropped and monster 0x0A preserved, got %x", gotDeath)
	}
}

func TestD2EngineCatacombsWarpOffsets(t *testing.T) {
	dataDir := os.Getenv("BATTLENET_D2_DATA_DIR")
	if dataDir == "" {
		t.Skip("BATTLENET_D2_DATA_DIR not set")
	}
	bin := resolveEngineBin()
	if _, err := os.Stat(bin); err != nil {
		t.Skipf("d2engine binary missing at %s: %v", bin, err)
	}
	proc := &d2EngineProc{binPath: bin, dataDir: dataDir}
	if err := proc.spawnLocked(); err != nil {
		t.Fatalf("spawn d2engine: %v", err)
	}
	defer proc.close()

	prev := d2Engine
	d2Engine = proc
	defer func() { d2Engine = prev }()

	const gid = uint32(777)
	if !engineCreateGame(gid, 0x1fec7dbd, 0, 0) {
		t.Fatalf("engineCreateGame failed")
	}
	defer engineDestroyGame(gid)
	if _, ok := engineAddClient(gid, 1, d2rCharacter{Name: "WarpTest", Class: 1, Level: 30}); !ok {
		t.Fatalf("engineAddClient failed")
	}
	engineClientWarp(gid, 1, 35)
	engineTickAll(gid)

	warps := map[byte][2]uint16{}
	for _, pos := range [][2]uint16{{22655, 6715}, {22835, 6650}} {
		standNear(t, gid, 1, 35, pos[0], pos[1], 12)
		pkts, _, _ := engineTickAll(gid)
		for _, p := range pkts {
			raw := p.Raw114d
			for off := 0; off < len(raw); {
				n := s2cPacketLen114d(raw[off:])
				if n <= 0 || off+n > len(raw) {
					break
				}
				pkt := raw[off : off+n]
				off += n
				if pkt[0] == 0x09 && pkt[1] == 5 {
					warps[pkt[6]] = [2]uint16{
						binary.LittleEndian.Uint16(pkt[7:9]),
						binary.LittleEndian.Uint16(pkt[9:11]),
					}
				}
			}
		}
	}
	up, okUp := warps[17]
	dn, okDn := warps[18]
	if !okUp || !okDn {
		t.Fatalf("expected both Catacombs 2 warps (cid 17 & 18), got %+v", warps)
	}
	// Verify LvlWarp.txt OffsetX/OffsetY (+5,+1 for cid 17; -1,+3 for cid 18) moved warps off tile-aligned walls.
	if up != [2]uint16{22660, 6716} {
		t.Fatalf("Catacombs 2 stairs UP pos = %v, want [22660 6716]", up)
	}
	if dn != [2]uint16{22834, 6653} {
		t.Fatalf("Catacombs 2 stairs DOWN pos = %v, want [22834 6653]", dn)
	}
}

func TestCreateObject51SanitizesModeAndPlaceholders(t *testing.T) {
	make51 := func(uid uint32, cid uint16, mode byte) []byte {
		b := make([]byte, 14)
		b[0] = 0x51
		b[1] = 2
		binary.LittleEndian.PutUint32(b[2:6], uid)
		binary.LittleEndian.PutUint16(b[6:8], cid)
		binary.LittleEndian.PutUint16(b[8:10], 22540)
		binary.LittleEndian.PutUint16(b[10:12], 9566)
		b[12] = mode
		return b
	}
	var raw []byte
	raw = append(raw, make51(214, 160, 0)...) // fire small (Mode0==0 -> mode 2)
	raw = append(raw, make51(289, 269, 0)...) // gold placeholder (Draw==0 -> dropped)
	raw = append(raw, make51(300, 6, 0)...)   // chest (Mode0==1 -> preserved mode 0)

	got := translateS2C114dToUPD(raw, 45, false)
	if len(got) != 28 {
		t.Fatalf("expected 2 packets (28 bytes), got %d bytes (%x)", len(got), got)
	}
	if binary.LittleEndian.Uint16(got[6:8]) != 160 || got[12] != 2 {
		t.Fatalf("fire small not promoted to mode 2: %x", got[:14])
	}
	if binary.LittleEndian.Uint16(got[20:22]) != 6 || got[26] != 0 {
		t.Fatalf("chest packet mangled: %x", got[14:28])
	}
}

func TestEngineCrashAndCharacterRecovery(t *testing.T) {
	dir := os.Getenv("BATTLENET_D2_DATA_DIR")
	if dir == "" {
		t.Skip("requires engine tables")
	}
	t.Setenv("BATTLENET_CHARACTER_STORE", filepath.Join(t.TempDir(), "chars.json"))
	resetCharacters()
	defer resetCharacters()
	char, _ := addCharacter("recovery", d2rCharacter{Name: "Recover", Level: 12, StarterReceived: true, Items: []d2rSavedItem{{Code: "cap", Quality: 2, ItemLevel: 4}}})
	proc := &d2EngineProc{binPath: resolveEngineBin(), dataDir: dir}
	prev := d2Engine
	d2Engine = proc
	defer func() { proc.close(); d2Engine = prev }()
	join := newPendingJoin("recovery", char.ID, 771, 0)
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	p, res, ok := joinWorld(join, server)
	if !ok || res == nil {
		t.Fatal("engine join")
	}
	other := join
	other.gameID++
	if _, _, ok := joinWorld(other, nil); ok {
		t.Fatal("simultaneous character use")
	}
	if removed, _ := removeCharacter(join.subject, char.ID); removed || convertCharacterToExpansion(join.subject, char.ID) {
		t.Fatal("modified an active character")
	}
	if err := proc.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	engineTickAll(0)
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("session survived process loss: %v", err)
	}
	p.leave()
	next, peer := net.Pipe()
	defer next.Close()
	defer peer.Close()
	fresh, rejoined, ok := joinWorld(other, next)
	if !ok || rejoined == nil {
		t.Fatal("fresh game did not restart engine")
	}
	defer fresh.leave()
	if items, _, ok := engineQueryState(other.gameID, fresh.connID); !ok || len(items) != 1 || items[0].Code != "cap" {
		t.Fatalf("last saved equipment lost: %+v", items)
	}
	engineClientWarp(other.gameID, fresh.connID, 2)
	if _, rooms, _ := engineTickAll(other.gameID); len(rooms) == 0 || rooms[0].LevelID != 2 {
		t.Fatal("simulation did not resume")
	}
}

func TestUnavailableEngineRefusesGame(t *testing.T) {
	prev := d2Engine
	d2Engine = &d2EngineProc{binPath: filepath.Join(t.TempDir(), "absent")}
	defer func() { d2Engine.close(); d2Engine = prev }()
	seedJoinRoster(t, "failed")
	j := newPendingJoin("failed", 1, 88888, 0)
	if _, _, ok := joinWorld(j, nil); ok {
		t.Fatal("silently started social world")
	}
	worldsMu.Lock()
	_, exists := worlds[j.gameID]
	worldsMu.Unlock()
	if _, held := playingCharacters.Load(characterKey{j.subject, j.charID}); held || exists {
		t.Fatal("failed join leaked character or world")
	}
}

func TestEngineStalledHandshake(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux service process")
	}
	path := filepath.Join(t.TempDir(), "stall")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 40\n"), 0700); err != nil {
		t.Fatal(err)
	}
	p := &d2EngineProc{binPath: path}
	defer p.close()
	start := time.Now()
	if err := p.spawnLocked(); err == nil || p.alive || p.cmd != nil {
		t.Fatal("stalled process was retained")
	}
	if elapsed := time.Since(start); elapsed < 14*time.Second || elapsed > 25*time.Second {
		t.Fatalf("unexpected timeout: %s", elapsed)
	}
}

// A fire-and-forget warp can leave a room event in the pipe while a
// different character restores equipment. Preserve wire order across both
// synchronous replies and deliver each transition on just one tick.
func TestJoinRoomOrdering(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Host", Level: 10, StarterReceived: true})
	if _, ok := engineAddClient(555, 2, d2rCharacter{Name: "Guest", Level: 10, StarterReceived: true}); !ok {
		t.Fatal("guest")
	}
	engineClientWarp(555, 1, 2)
	if _, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok {
		t.Fatal("host snapshot")
	}
	engineClientWarp(555, 1, 1)
	if !engineLoadState(555, 2, nil, nil) {
		t.Fatal("guest state")
	}
	_, rooms, _ := engineTickAll(0)
	if len(rooms) != 2 || rooms[0].ConnID != 1 || rooms[1].ConnID != 1 || rooms[0].LevelID != 2 || rooms[1].LevelID != 1 {
		for _, r := range rooms {
			t.Logf("conn=%d level=%d", r.ConnID, r.LevelID)
		}
		t.Fatalf("got %d transitions, want host levels 2 then 1", len(rooms))
	}
	if _, extra, _ := engineTickAll(0); len(extra) != 0 {
		t.Fatal("replayed transition")
	}
}

func TestJoinEnvelope(t *testing.T) {
	rep := make([]byte, 38)
	rep[0], rep[4], rep[8], rep[23], rep[32] = 11, 12, 13, 1, 2
	if r, ok := parseEngineJoin(11, 12, rep, nil); !ok || r.PlayerGUID != 13 || len(r.Rooms) != 1 || len(r.Burst114d) != 2 {
		t.Fatal("valid join")
	}
	for _, offset := range []int{0, 4, 8, 23, 32} {
		bad := bytes.Clone(rep)
		if offset == 8 {
			bad[offset] = 0
		} else {
			bad[offset]++
		}
		if _, ok := parseEngineJoin(11, 12, bad, nil); ok {
			t.Errorf("accepted corrupt field %d", offset)
		}
	}
	for i := range rep {
		if _, ok := parseEngineJoin(11, 12, rep[:i], nil); ok {
			t.Fatalf("accepted %d bytes", i)
		}
	}
	if _, ok := parseEngineJoin(11, 12, append(rep, 0), nil); ok {
		t.Fatal("trailing bytes")
	}
}

func TestJoinInitialVisibility(t *testing.T) {
	dir := os.Getenv("BATTLENET_D2_DATA_DIR")
	if dir == "" {
		t.Skip("requires engine tables")
	}
	t.Setenv("BATTLENET_CHARACTER_STORE", filepath.Join(t.TempDir(), "chars.json"))
	resetCharacters()
	defer resetCharacters()
	proc := &d2EngineProc{binPath: resolveEngineBin(), dataDir: dir}
	prev := d2Engine
	d2Engine = proc
	defer func() { proc.close(); d2Engine = prev }()
	const game = 4423
	connect := func(name string) (*gsPlayer, *engineJoinResult, bool) {
		hero, _ := addCharacter(name, d2rCharacter{Name: name, Level: 12, StarterReceived: true, Items: []d2rSavedItem{{Code: "cap", Quality: 2, ItemLevel: 4}}})
		server, client := net.Pipe()
		t.Cleanup(func() { server.Close(); client.Close() })
		return joinWorld(newPendingJoin(name, hero.ID, game, 0), server)
	}
	host, _, ok := connect("Host")
	if !ok {
		t.Fatal("host")
	}
	defer host.leave()
	// Keep ticking the existing world while a second player loads. The
	// first inventory update is a delta that the engine won't repeat.
	stop, done := make(chan struct{}), make(chan struct{})
	started := make(chan struct{})
	missing := false
	items := map[uint32]int{}
	tick := func() {
		packets, _, _ := engineTickAll(game)
		for _, pkt := range packets {
			if lookupWorldPlayer(game, pkt.ConnID) == nil {
				missing = true
				continue
			}
			for raw := pkt.Raw114d; len(raw) > 0; {
				size := s2cPacketLen114d(raw)
				if size <= 0 || size > len(raw) {
					break
				}
				if raw[0] == 0x9d {
					items[pkt.ConnID]++
				}
				raw = raw[size:]
			}
			dispatchEngineS2C(pkt)
		}
	}
	go func() {
		defer close(done)
		tick()
		close(started)
		for range 100 {
			select {
			case <-stop:
				return
			default:
				tick()
			}
		}
	}()
	<-started
	guest, res, ok := connect("Guest")
	close(stop)
	<-done
	if !ok {
		t.Fatal("guest")
	}
	defer guest.leave()
	tick()
	if missing || len(res.initialUPD) == 0 || len(guest.activeRooms) == 0 || len(guest.pendingEngine) == 0 || items[guest.connID] == 0 {
		t.Fatalf("unregistered=%t burst=%d rooms=%d pending=%d items=%d", missing, len(res.initialUPD), len(guest.activeRooms), len(guest.pendingEngine), items[guest.connID])
	}

	// Disconnect before either roster is sent. The host already has the
	// guest assignment buffered alongside the first inventory update.
	if !host.visiblePeers[guest.id] {
		t.Fatal("no early assignment")
	}
	guest.leave()
	if host.visiblePeers[guest.id] || !host.world.departures[guest.id] {
		t.Fatal("left visible")
	}
	got := host.pendingEngine[len(host.pendingEngine)-1]
	want := binary.LittleEndian.AppendUint32([]byte{0x0a, 0}, guest.id)
	if !bytes.Equal(got, want) {
		t.Fatalf("departure after buffered appearance: %x", got)
	}
	if !beginEngineFrame() {
		t.Fatal("missing host")
	}
	tick()
	if host.visiblePeers[guest.id] || len(host.world.departures) > 0 {
		t.Fatal("guest reappeared")
	}

}
