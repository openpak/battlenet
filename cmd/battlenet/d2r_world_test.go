package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// joinTestGame dials a game server over a pipe, answers its opening and first
// ping, and reads until the join burst and townsfolk are through.
func joinTestGame(t *testing.T, gameID uint32, name string) net.Conn {
	t.Helper()
	gameMu.Lock()
	rec := &gameRecord{ID: gameID, Key: normalizeGameKey(name), DisplayName: name, CreatedAt: time.Now().UTC(), Seated: map[string]int{}}
	gamesByKey[rec.Key] = rec
	gameMu.Unlock()

	c, _ := addCharacter(name, d2rCharacter{Name: name, Class: 1, Field4: 2})
	j := newPendingJoin(name, c.ID, gameID, 0)
	j.record = rec
	pendingMu.Lock()
	pendingJoins = append(pendingJoins[:0], j)
	pendingMu.Unlock()
	server, client := net.Pipe()
	serveTestPipe(t, server, client)
	readN(t, client, 35)
	ping := make([]byte, 13)
	ping[0] = 0x6D
	if _, err := client.Write(ping); err != nil {
		t.Fatal(err)
	}
	// pong, burst, then one AC per townsperson, then self 5B roster entry.
	for {
		id := readN(t, client, 1)[0]
		if id == 0xAC {
			readN(t, client, 14*len(townNPCs)-1)
			self5B := readN(t, client, 0x61)
			if self5B[0] != 0x5B {
				t.Fatalf("expected self 5B roster, got %#x", self5B[0])
			}
			return client
		}
		readN(t, client, map[byte]int{0x8F: 33, 0x01: 8, 0x00: 1, 0x03: 12, 0x07: 6, 0x59: 71, 0x0B: 6, 0x1E: 7, 0x1F: 9, 0x28: 103, 0x52: 42, 0x5E: 38, 0xA8: 12, 0x04: 1}[id]-1)
	}
}

func readN(t *testing.T, c net.Conn, n int) []byte {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	b := make([]byte, n)
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatalf("read %d: %v", n, err)
	}
	return b
}

// Two players in one game: each is assigned to the other, movement reaches
// the other one only, and leaving removes the unit.
func TestTwoPlayersShareTown(t *testing.T) {
	seedJoinRoster(t)
	a := joinTestGame(t, 4242, "Alpha")
	b := joinTestGame(t, 4242, "Bravo")

	// B learns about A (5B roster + 59 unit + A8 alignment), A learns about B.
	rosterA := readN(t, b, 0x61)
	gotA := readN(t, b, 71)
	readN(t, b, 12) // 0xA8 alignment
	rosterB := readN(t, a, 0x61)
	gotB := readN(t, a, 71)
	readN(t, a, 12) // 0xA8 alignment
	if rosterA[0] != 0x5B || rosterB[0] != 0x5B {
		t.Fatalf("expected 5B roster entries, got %#x / %#x", rosterA[0], rosterB[0])
	}
	if gotA[0] != 0x59 || string(gotA[6:11]) != "Alpha" || binary.LittleEndian.Uint32(gotA[1:5]) != 1 {
		t.Fatalf("B's view of A = %x", gotA[:12])
	}
	if gotB[0] != 0x59 || string(gotB[6:11]) != "Bravo" || binary.LittleEndian.Uint32(gotB[1:5]) != 2 {
		t.Fatalf("A's view of B = %x", gotB[:12])
	}

	// A moves with the stick: B gets 24 for unit 1 at the reported point.
	move := []byte{0x42, 0x80, 0x79, 0x16, 0x16, 0x94, 0x15}
	if _, err := a.Write(move); err != nil {
		t.Fatal(err)
	}
	relay := readN(t, b, 13)
	if relay[0] != 0x24 || binary.LittleEndian.Uint32(relay[2:6]) != 1 || binary.LittleEndian.Uint16(relay[9:11]) != 0x1616 || binary.LittleEndian.Uint16(relay[11:13]) != 0x1594 {
		t.Fatalf("analog relay = %x", relay)
	}

	// B runs to a point: A gets 0F, mode run.
	run := make([]byte, 210)
	run[0] = 0x03
	binary.LittleEndian.PutUint16(run[1:3], 5660)
	binary.LittleEndian.PutUint16(run[3:5], 5530)
	binary.LittleEndian.PutUint16(run[5:7], spawnX)
	binary.LittleEndian.PutUint16(run[7:9], spawnY)
	if _, err := b.Write(run); err != nil {
		t.Fatal(err)
	}
	walk := readN(t, a, 16)
	if walk[0] != 0x0F || binary.LittleEndian.Uint32(walk[2:6]) != 2 || walk[6] != 0x17 || binary.LittleEndian.Uint16(walk[7:9]) != 5660 {
		t.Fatalf("walk relay = %x", walk)
	}

	// A third player sees both where they last were (each gets 5B roster + 59 unit).
	c := joinTestGame(t, 4242, "Charlie")
	for i := 0; i < 2; i++ {
		if r5b := readN(t, c, 0x61); r5b[0] != 0x5B {
			t.Fatalf("expected 5B for C, got %#x", r5b[0])
		}
		got := readN(t, c, 71)
		readN(t, c, 12) // 0xA8 alignment
		switch binary.LittleEndian.Uint32(got[1:5]) {
		case 1:
			if binary.LittleEndian.Uint16(got[67:69]) != 0x1616 {
				t.Fatalf("A's position for C = %x", got[67:71])
			}
		case 2:
			if binary.LittleEndian.Uint16(got[67:69]) != 5660 {
				t.Fatalf("B's position for C = %x", got[67:71])
			}
		default:
			t.Fatalf("C got %x", got[:6])
		}
	}
	readN(t, a, 0x61+71+12)
	readN(t, b, 0x61+71+12)

	// Even when the leave arrives in the same read as the last movement,
	// both peers must receive the movement before unit and roster removal.
	if _, err := b.Write(append(move, 0x69)); err != nil {
		t.Fatal(err)
	}
	for _, peer := range []net.Conn{a, c} {
		last := readN(t, peer, 13)
		if last[0] != 0x24 || binary.LittleEndian.Uint32(last[2:6]) != 2 {
			t.Fatalf("last movement = %x", last)
		}
		gone := readN(t, peer, 6)
		if gone[0] != 0x0A || binary.LittleEndian.Uint32(gone[2:6]) != 2 {
			t.Fatalf("removal = %x", gone)
		}
		left := readN(t, peer, 5)
		if left[0] != 0x5C || binary.LittleEndian.Uint32(left[1:5]) != 2 {
			t.Fatalf("roster leave 5C = %x", left)
		}
	}
	a.Close()
	c.Close()
}

func TestDispatchEngineLevelRoomsSameActWarp(t *testing.T) {
	w := &gsWorld{
		gameID:  9901,
		players: make(map[uint32]*gsPlayer),
		byConn:  make(map[uint32]*gsPlayer),
	}
	oldRoom := engineRoom{TileX: 4512, TileY: 1312, Area: 35, TileW: 12, TileH: 12}
	newRoom := engineRoom{TileX: 4524, TileY: 1624, Area: 36, TileW: 12, TileH: 12}
	p := &gsPlayer{
		id:          43,
		connID:      1,
		world:       w,
		out:         make(chan []byte, 4),
		act:         0,
		levelID:     35,
		x:           22579,
		y:           6583,
		ready:       true,
		char:        d2rCharacter{Name: "Destinova", Class: 1, Level: 30}.withDefaults(),
		knownRooms:  map[engineRoom]bool{oldRoom: true},
		activeRooms: map[engineRoom]bool{oldRoom: true},
	}
	w.players[p.id] = p
	w.byConn[p.connID] = p

	worldsMu.Lock()
	worlds[w.gameID] = w
	worldsMu.Unlock()
	defer func() {
		worldsMu.Lock()
		delete(worlds, w.gameID)
		worldsMu.Unlock()
	}()

	dispatchEngineLevelRooms(engineLevelRooms{
		GameID:  w.gameID,
		ConnID:  p.connID,
		Act:     0,
		LevelID: 36,
		Seed:    0x76290d12,
		X:       22644,
		Y:       8144,
		Rooms:   []engineRoom{newRoom},
	})

	wire := <-p.out
	if len(wire) < 6+11+6 {
		t.Fatalf("same-act warp payload too short: %d bytes (%x)", len(wire), wire)
	}
	// Must NOT emit S2C 0x03 LoadAct; must emit 0x07 AddRoom -> 0x15 ReassignPlayer(flag=1) -> 0x08 RemoveRoom.
	if wire[0] != 0x07 || wire[5] != 36 {
		t.Fatalf("expected leading 0x07 AddRoom(area=36), got %x", wire[:6])
	}
	r15 := wire[6:17]
	if r15[0] != 0x15 || r15[1] != 0x00 ||
		binary.LittleEndian.Uint32(r15[2:6]) != 43 ||
		binary.LittleEndian.Uint16(r15[6:8]) != 22644 ||
		binary.LittleEndian.Uint16(r15[8:10]) != 8144 ||
		r15[10] != 0x01 {
		t.Fatalf("unexpected 0x15 ReassignPlayer: %x", r15)
	}
	r08 := wire[17:23]
	if r08[0] != 0x08 || r08[5] != 35 {
		t.Fatalf("expected 0x08 RemoveRoom(area=35) after 0x15, got %x", r08)
	}
}

func TestRebuiltWorldRejectsLateEvents(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
	resetCharacters()
	defer resetCharacters()
	before := d2Engine
	d2Engine = nil
	defer func() { d2Engine = before }()
	connect := func(subject string) *gsPlayer {
		t.Helper()
		hero, _ := addCharacter(subject, d2rCharacter{Name: subject})
		server, client := net.Pipe()
		t.Cleanup(func() { server.Close(); client.Close() })
		p, _, ok := joinWorld(newPendingJoin(subject, hero.ID, 4422, 0), server)
		if !ok {
			t.Fatal("join failed")
		}
		return p
	}
	previous := connect("Previous")
	previous.leave()
	current := connect("Current")
	defer current.leave()
	dispatchAndWait(engineEvent{GameID: 4422, ConnID: previous.connID, Kind: engEventActClear, Arg1: 1})
	c, ok := findCharacter(current.subject, current.charID)
	if !ok || c.Progression != 0 || c.Quests[12] != 0 || lookupWorldPlayer(4422, previous.connID) != nil {
		t.Fatal("old session event reached a new player")
	}
	dispatchAndWait(engineEvent{GameID: 4422, ConnID: current.connID, Kind: engEventActClear, Arg1: 1})
	if c, ok := findCharacter(current.subject, current.charID); !ok || c.Progression != 1 || c.Quests[12] != 1 {
		t.Fatal("current session event lost")
	}
}

func TestOutdoorPeerTransition(t *testing.T) {
	w := &gsWorld{gameID: 9902, players: map[uint32]*gsPlayer{}, byConn: map[uint32]*gsPlayer{}}
	room := engineRoom{TileX: 100, TileY: 100, Area: 2, TileW: 8, TileH: 8}
	add := func(id uint32, level uint16) *gsPlayer {
		p := &gsPlayer{id: id, connID: id, world: w, out: make(chan []byte, 4), levelID: level, x: 501, y: 502, ready: true, knownRooms: map[engineRoom]bool{room: true}, activeRooms: map[engineRoom]bool{room: true}}
		w.players[id], w.byConn[id] = p, p
		return p
	}
	mover, old, next, loading := add(1, 1), add(2, 1), add(3, 2), add(4, 2)
	loading.ready = false
	worldsMu.Lock()
	worlds[w.gameID] = w
	worldsMu.Unlock()
	defer func() { worldsMu.Lock(); delete(worlds, w.gameID); worldsMu.Unlock() }()
	dest := engineLevelRooms{GameID: w.gameID, ConnID: mover.connID, LevelID: 2, X: 503, Y: 502, Rooms: []engineRoom{room}}
	dispatchEngineLevelRooms(dest)
	if len(old.out) != 1 || len(next.out) != 1 || len(mover.out) != 1 || len(loading.out) != 0 {
		t.Fatal("incorrect peer set")
	}
	if b := <-old.out; len(b) != 6 || b[0] != 10 || binary.LittleEndian.Uint32(b[2:]) != mover.id {
		t.Fatalf("departure %x", b)
	}
	if b := <-next.out; len(b) != 83 || b[0] != 0x59 || b[71] != 0xa8 || binary.LittleEndian.Uint32(b[1:]) != mover.id || binary.LittleEndian.Uint16(b[67:]) != dest.X {
		t.Fatalf("arrival %x", b)
	}
	b := <-mover.out
	if len(b) != 89 {
		t.Fatalf("peer changes %x", b)
	}
	remove, assign := b[:6], b[6:]
	if b[0] == 0x59 {
		assign, remove = b[:83], b[83:]
	}
	if remove[0] != 10 || binary.LittleEndian.Uint32(remove[2:]) != old.id || assign[0] != 0x59 || binary.LittleEndian.Uint32(assign[1:]) != next.id || assign[71] != 0xa8 {
		t.Fatalf("local units %x", b)
	}
	dispatchEngineLevelRooms(dest)
	if len(old.out)+len(next.out)+len(mover.out)+len(loading.out) != 0 {
		t.Fatal("duplicate peer changes")
	}
}

// A complete ping behind a gameplay command must be answered while the
// command waits for world state. The gameplay commands still execute FIFO.
func TestGameplayHeartbeatDuringWorldWait(t *testing.T) {
	testGameEnv(t)
	seedJoinRoster(t)
	client := joinTestGame(t, 743, "Delay")
	ping := make([]byte, 13)
	ping[0] = 0x6d
	binary.LittleEndian.PutUint32(ping[1:], 12345)
	func() {
		worldsMu.Lock()
		defer worldsMu.Unlock()
		batch := append([]byte{0x2f, 1, 1, 0, 0, 0x2f, 2, 1, 0, 0}, ping...)
		if _, err := client.Write(batch); err != nil {
			t.Fatal(err)
		}
		if got := readN(t, client, 33); !bytes.Equal(got, pong(ping)) {
			t.Fatalf("wrong pong %x", got)
		}
	}()
	for _, id := range []byte{1, 2} {
		b := readN(t, client, 143)
		if b[0] != 0x27 || b[2] != id {
			t.Fatalf("dialog order %x", b[:8])
		}
		if id == 1 {
			// The dialog is followed by the character stats.
			worldsMu.Lock()
			stats := buildCharacterStats(worlds[743].players[1].char)
			worldsMu.Unlock()
			readN(t, client, len(stats))
		}
	}
}

type delayedCloseConn struct {
	net.Conn
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (c *delayedCloseConn) Close() error {
	if c.calls.Add(1) == 1 {
		close(c.started)
	}
	<-c.release
	return c.Conn.Close()
}

func TestSlowClientCloseDoesNotBlockWorld(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	conn := &delayedCloseConn{Conn: server, started: make(chan struct{}), release: make(chan struct{})}

	defer close(conn.release)
	p := &gsPlayer{conn: conn, out: make(chan []byte, 1)}
	p.send([]byte{1})
	done := make(chan struct{})
	go func() {
		defer close(done)
		worldsMu.Lock()
		defer worldsMu.Unlock()
		p.send([]byte{2})
		p.send([]byte{3})
	}()
	select {
	case <-conn.started:
	case <-time.After(2 * time.Second):
		t.Fatal("full queue did not disconnect")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("transport close stalled world")
	}

	if conn.calls.Load() != 1 {
		t.Error("duplicate shutdown")
	}
}

func TestFailedDropStopsQueuedCommands(t *testing.T) {
	// A retired session cannot complete another drop. Leave the following
	// quest request unread even if the socket reader has already queued it.
	p := &gsPlayer{retired: true, out: make(chan []byte, 1)}
	commands := make(chan []byte, 2)
	commands <- []byte{0x17, 1, 0, 0, 0}
	commands <- []byte{0x3e}
	close(commands)
	if p.runCommands(commands, true, "test") || len(commands) != 1 || len(p.out) != 0 {
		t.Fatal("continued after failed drop")
	}
}

// Tests that inspect durable state wait for the connection's worker.
func dispatchAndWait(ev engineEvent) {
	dispatchEngineEvent(ev)
	if p := lookupWorldPlayer(ev.GameID, ev.ConnID); p != nil {
		p.waitForTickSaves()
	}
}

func TestSlowProgressKeepsWorldMoving(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	hero, _ := addCharacter("blocked", d2rCharacter{Name: "Slow"})
	w := &gsWorld{gameID: 7722, players: map[uint32]*gsPlayer{}, byConn: map[uint32]*gsPlayer{}}
	p := &gsPlayer{world: w, connID: 1, id: 1, charID: hero.ID, subject: "blocked", char: hero, out: make(chan []byte, 16)}
	o := &gsPlayer{world: w, connID: 2, id: 2, out: make(chan []byte, 16)}
	w.players[1], w.byConn[1], w.players[2], w.byConn[2] = p, p, o, o
	worldsMu.Lock()
	worlds[w.gameID] = w
	worldsMu.Unlock()
	defer func() { worldsMu.Lock(); delete(worlds, w.gameID); worldsMu.Unlock() }()

	// Hold the same lock as a slow roster write. The next frame must
	// still reach another player, including the kill experience delta.
	charMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		dispatchEngineEvent(engineEvent{GameID: w.gameID, ConnID: 1, Kind: engEventActClear, Arg1: 1})
		dispatchEngineEvent(engineEvent{GameID: w.gameID, ConnID: 1, Kind: engEventActClear, Arg1: 2})
		dispatchEngineEvent(engineEvent{GameID: w.gameID, ConnID: 2, Kind: engEventMonsterKill, Arg2: 777})
	}()
	select {
	case <-done:
		if len(o.out) != 1 {
			t.Error("other player lost kill update")
		}
	case <-time.After(time.Second):
		t.Error("roster write blocked frame dispatch")
	}
	charMu.Unlock()
	<-done
	p.leave()
	if c, ok := findCharacter("blocked", hero.ID); !ok || c.Progression != 2 || c.Quests[12] != 1 {
		t.Fatal("leave lost queued progression")
	}
}

func TestSlowStashKeepsEngineTicking(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
	c, _ := addCharacter("owner", d2rCharacter{Name: "Bank", Field4: 2, StarterReceived: true, Gold: 100})
	s := acquireStash("owner", c)
	defer s.release()
	j := startProgressMode(t, c, 0x01403123, 0, 0)
	if s == nil || !engineLoadTabs(555, 1, nil, nil, s) {
		t.Fatal("tabs")
	}
	p := &gsPlayer{subject: "owner", charID: c.ID, world: &gsWorld{gameID: 555}, connID: 1, id: j.PlayerGUID, stash: s, ready: true, out: make(chan []byte, 32)}
	p.world.byConn = map[uint32]*gsPlayer{1: p}
	worldsMu.Lock()
	old := worlds[555]
	worlds[555] = p.world
	worldsMu.Unlock()
	defer func() {
		worldsMu.Lock()
		delete(worlds, 555)
		if old != nil {
			worlds[555] = old
		}
		worldsMu.Unlock()
	}()
	var x, y uint16
	for _, raw := range collectGamePackets(t) {
		if raw[0] == 0x51 && binary.LittleEndian.Uint16(raw[6:]) == 267 {
			x = binary.LittleEndian.Uint16(raw[8:])
			y = binary.LittleEndian.Uint16(raw[10:])
		}
	}
	if x == 0 {
		t.Fatal("stash")
	}
	engineClientPos(555, 1, x+1, y)
	raw := translateC2SUPDTo114d(goldRequest(0x27, s.ids[0], 0, 100, ^uint32(9)))
	charMu.Lock()
	saved := make(chan bool, 1)
	go func() { saved <- p.transferInventory(raw) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
		if ok && snap.Gold == 90 {
			break
		}
		if time.Now().After(deadline) {
			charMu.Unlock()
			<-saved
			t.Fatal("no deposit")
		}
		time.Sleep(time.Millisecond)
	}
	ticked := make(chan struct{})
	go func() {
		defer close(ticked)
		packets, _, _ := engineTickAll(0)
		for _, msg := range packets {
			dispatchEngineS2C(msg)
		}
	}()
	select {
	case <-ticked:
		if len(p.out) != 0 {
			t.Error("premature update")
		}
	case <-time.After(time.Second):
		t.Error("stash write blocked engine tick")
	}
	charMu.Unlock()
	ok := <-saved
	<-ticked
	var updates []byte
	for len(p.out) > 0 {
		updates = append(updates, (<-p.out)...)
	}
	want := binary.LittleEndian.AppendUint32([]byte{0x20, 15, 0, 0, 0}, s.ids[0])
	want = binary.LittleEndian.AppendUint32(want, 10)
	if !ok || bytes.Count(updates, want) != 1 {
		t.Fatalf("expected one deferred balance update %x in %x", want, updates)
	}
	if savedChar, ok := findCharacter("owner", c.ID); !ok || savedChar.Gold != 90 || sharedTabs["owner"][s.mode].Gold[0] != 10 {
		t.Fatal("deposit missing")
	}
}

func TestBusyLifecycleDefersAutoReturn(t *testing.T) {
	w := &gsWorld{gameID: 7723, engineBacked: true}
	p := &gsPlayer{world: w, connID: 1, id: 1, dead: true, diedAt: time.Now().Add(-11 * time.Second)}
	w.players = map[uint32]*gsPlayer{1: p}
	w.byConn = w.players
	worldsMu.Lock()
	worlds[w.gameID] = w
	worldsMu.Unlock()
	defer func() { worldsMu.Lock(); delete(worlds, w.gameID); worldsMu.Unlock() }()
	lock := &gameLifecycle[w.gameID%64]
	lock.Lock()
	done := make(chan struct{})
	go func() { advanceDeaths(time.Now()); close(done) }()
	select {
	case <-done:
		if p.returning {
			t.Error("early warp")
		}
	case <-time.After(time.Second):
		t.Error("lifecycle blocked frame")
	}
	lock.Unlock()
	<-done
	advanceDeaths(time.Now())
	if !p.returning {
		t.Error("return was not retried")
	}
}

func TestResourceUpdate(t *testing.T) {
	w := &gsWorld{gameID: 7724, engineBacked: true}
	p := &gsPlayer{world: w, connID: 1, id: 1, ready: true, out: make(chan []byte, 2)}
	w.byConn = map[uint32]*gsPlayer{1: p}
	worldsMu.Lock()
	worlds[w.gameID] = w
	worldsMu.Unlock()
	defer func() { worldsMu.Lock(); delete(worlds, w.gameID); worldsMu.Unlock() }()
	for _, pools := range [][3]uint32{{995, 616, 308}, {995, 0, 0}, {1200, 980, 500}} {
		raw := make([]byte, 15)
		raw[0] = 0x18
		binary.LittleEndian.PutUint64(raw[1:], uint64(pools[0])|uint64(pools[1])<<15|uint64(pools[2])<<30)
		dispatchEngineS2C(engineS2C{GameID: w.gameID, ConnID: 1, Raw114d: raw})
		if p.dead || p.char.HP != pools[0] || p.char.Mana != pools[1] || p.char.Stamina != pools[2] {
			t.Fatalf("wrong resource pools %d/%d/%d", p.char.HP, p.char.Mana, p.char.Stamina)
		}
		if len(p.out) != 1 || !bytes.Equal(<-p.out, append(raw, 0, 0, 0, 0)) {
			t.Fatal("missing or corrupted resource update")
		}
		// A snapshot requested before this tick can finish saving later.
		p.applySnapshot(&charSnapshot{HP: 1000, MaxHP: 1100, Mana: 900, MaxMana: 930, Stamina: 400, MaxStamina: 440})
		if p.char.HP != pools[0] || p.char.Mana != pools[1] || p.char.Stamina != pools[2] || p.char.MaxHP != 1100 {
			t.Errorf("checkpoint replaced live pools: %d/%d/%d", p.char.HP, p.char.Mana, p.char.Stamina)
		}
		p.sendLiveStats()
		if len(p.out) != 1 {
			t.Fatal("missing resource refresh")
		}
		stats := <-p.out
		checkResourceStat(t, stats, statLife, pools[0])
		checkResourceStat(t, stats, statMana, pools[1])
		checkResourceStat(t, stats, statStamina, pools[2])
	}
}

func TestHeartbeatBehindMovement(t *testing.T) {
	testGameEnv(t)
	seedJoinRoster(t)
	client := joinTestGame(t, 744, "Delayed")
	ping := make([]byte, 13)
	ping[0] = 0x6d
	binary.LittleEndian.PutUint32(ping[1:], 113)
	// Model two heartbeat intervals of queued 25 Hz stick reports.
	batch := bytes.Repeat([]byte{0x42, 0x80, 0x79, 0x16, 0x16, 0x94, 0x15}, 250)
	batch = append(batch, 0x2f, 1, 1, 0, 0)
	batch = append(batch, ping...)
	func() {
		worldsMu.Lock()
		defer worldsMu.Unlock()
		if _, err := client.Write(batch); err != nil {
			t.Fatal(err)
		}
		if got := readN(t, client, 33); !bytes.Equal(got, pong(ping)) {
			t.Fatalf("unexpected heartbeat %x", got)
		}
	}()
	if dialog := readN(t, client, 143); dialog[0] != 0x27 || dialog[2] != 1 {
		t.Fatal("dialog was lost after movement backlog")
	}
	worldsMu.Lock()
	p := worlds[744].players[1]
	x, y := p.x, p.y
	stats := buildCharacterStats(p.char)
	worldsMu.Unlock()
	readN(t, client, len(stats))
	if x != 0x1616 || y != 0x1594 {
		t.Fatalf("lost movement before dialog: %d,%d", x, y)
	}
}

func TestHeartbeatBeforeQueuedUpdates(t *testing.T) {
	testGameEnv(t)
	seedJoinRoster(t)
	client := joinTestGame(t, 745, "Queued")
	worldsMu.Lock()
	p := worlds[745].players[1]
	worldsMu.Unlock()
	// Hold the writer midway through an update, then queue more updates.
	p.send([]byte{1, 2, 3})
	readN(t, client, 1)
	for i := range 100 {
		p.send([]byte{byte(i)})
	}
	ping := make([]byte, 13)
	ping[0] = 0x6d
	binary.LittleEndian.PutUint32(ping[1:], 8123)
	if _, err := client.Write(ping); err != nil {
		t.Fatal(err)
	}
	second := bytes.Clone(ping)
	binary.LittleEndian.PutUint32(second[1:], 8124)
	if _, err := client.Write(second); err != nil {
		t.Fatal(err)
	}
	// The separate pipe write is read only after both pings were handled.
	if _, err := client.Write([]byte{0x6b}); err != nil {
		t.Fatal(err)
	}
	if tail := readN(t, client, 2); !bytes.Equal(tail, []byte{2, 3}) {
		t.Fatal("heartbeat split an update")
	}
	if got := readN(t, client, 33); !bytes.Equal(got, pong(ping)) {
		t.Fatalf("heartbeat stuck behind updates: %x", got)
	}
	if got := readN(t, client, 1)[0]; got != 0 {
		t.Fatalf("heartbeat burst starved the first queued update: %x", got)
	}
	if got := readN(t, client, 33); !bytes.Equal(got, pong(second)) {
		t.Fatalf("second heartbeat out of order: %x", got)
	}
	for i, b := range readN(t, client, 99) {
		if b != byte(i+1) {
			t.Fatalf("update %d arrived out of order", i+1)
		}
	}
}

func TestSlowInventoryKeepsMovement(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	hero, _ := addCharacter("runner", d2rCharacter{Name: "Runner", StarterReceived: true})
	j := startProgressMode(t, hero, 0x01403123, 0, 0)
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "cap", Quality: 2, ItemLevel: 1}}, nil) {
		t.Fatal("load")
	}
	var id uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			id = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if id == 0 {
		t.Fatal("missing cap")
	}
	engineClientCmd(555, 1, selectItemDrop(id))
	engineTickAll(555)
	w := &gsWorld{gameID: 555, engineBacked: true}
	p := &gsPlayer{world: w, connID: 1, id: j.PlayerGUID, subject: "runner", charID: hero.ID, char: hero, levelID: j.LevelID, ready: true, out: make(chan []byte, 16)}
	peer := &gsPlayer{world: w, id: p.id + 1, levelID: j.LevelID, x: j.X, y: j.Y, visiblePeers: map[uint32]bool{p.id: true}, ready: true, out: make(chan []byte, 16)}
	peer.knownRooms, peer.activeRooms = map[engineRoom]bool{}, map[engineRoom]bool{}
	peer.selectInitialRooms(j.Rooms, peer.x, peer.y)
	w.players = map[uint32]*gsPlayer{p.id: p, peer.id: peer}
	commands := make(chan []byte, 6)
	commands <- binary.LittleEndian.AppendUint32([]byte{0x43, 4, 0, 0, 0}, id)
	// Pick up the cap and move it twice before the roster can be written.
	for _, x := range []uint32{2, 4} {
		selectCap := make([]byte, 17)
		selectCap[0] = 0x19
		binary.LittleEndian.PutUint32(selectCap[1:], id)
		commands <- selectCap
		put := bytes.Clone(selectCap)
		put[0] = 0x18
		binary.LittleEndian.PutUint32(put[5:], x)
		commands <- put
	}
	move := binary.LittleEndian.AppendUint16([]byte{0x42, 1, 0}, j.X-1)
	commands <- binary.LittleEndian.AppendUint16(move, j.Y)
	close(commands)
	charMu.Lock()
	done := make(chan bool, 1)
	go func() { done <- p.runCommands(commands, true, "test") }()
	select {
	case b := <-peer.out:
		if len(b) != 13 || b[0] != 0x24 || binary.LittleEndian.Uint32(b[2:]) != p.id || binary.LittleEndian.Uint16(b[9:]) != j.X-1 {
			t.Errorf("movement %x", b)
		}
		p.tickMu.Lock()
		if len(p.tickQueue) > 1 {
			t.Errorf("unmerged inventory jobs: %d", len(p.tickQueue))
		}
		p.tickMu.Unlock()
	case <-time.After(time.Second):
		t.Error("inventory save blocked the following movement")
	}
	charMu.Unlock()
	if !<-done {
		t.Fatal("command worker failed")
	}
	p.waitForTickSaves()
	resetCharacters()
	loadCharacters()
	c, ok := findCharacter("runner", hero.ID)
	if !ok || len(c.Items) != 1 || c.Items[0].Code != "cap" || c.Items[0].X != 4 {
		t.Fatalf("wrong saved inventory: %+v", c.Items)
	}
}

func TestInventoryBeforeSkillSpend(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	hero := d2rCharacter{Name: "Book", Class: 1, Level: 10, StarterReceived: true, Field4: 2}
	hero.Quests[18] = 1
	hero.QuestStages[0][9] = 8
	hero.Items = []d2rSavedItem{{Code: "ass", Quality: 2, ItemLevel: 1}}
	hero, _ = addCharacter("reader", hero)
	j := startProgressMode(t, hero.forDifficulty(0), 0x01403123, 0, 1)
	if !engineLoadState(555, 1, hero.Items, nil) {
		t.Fatal("load book")
	}
	var id uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			id = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if id == 0 {
		t.Fatal("missing book")
	}
	p := &gsPlayer{world: &gsWorld{gameID: 555, engineBacked: true}, connID: 1, id: j.PlayerGUID, subject: "reader", charID: hero.ID, char: hero, class: 1, out: make(chan []byte, 16)}
	commands := make(chan []byte, 2)
	commands <- goldRequest(0x20, id, 0, 0)
	commands <- []byte{0x3b, 36, 0, 0, 0}
	close(commands)
	if !p.runCommands(commands, true, "test") {
		t.Fatal("commands")
	}
	p.waitForTickSaves()
	saved, ok := findCharacter("reader", hero.ID)
	if !ok || len(saved.Items) != 0 || saved.SkillPts != 0 || saved.Skills[36] != 1 {
		t.Fatalf("items=%d points=%d fire bolt=%d", len(saved.Items), saved.SkillPts, saved.Skills[36])
	}
}

func TestTownSpawnConfirmation(t *testing.T) {
	town := engineRoom{TileX: 100, TileY: 100, TileW: 10, TileH: 10, Area: 1}
	field := engineRoom{TileX: 110, TileY: 100, TileW: 10, TileH: 10, Area: 2}
	w := &gsWorld{gameID: 9907, engineBacked: true}
	p := &gsPlayer{world: w, connID: 1, id: 43, ready: true, dead: true, returning: true, levelID: 2, x: 551, y: 525, out: make(chan []byte, 8), knownRooms: map[engineRoom]bool{field: true}, activeRooms: map[engineRoom]bool{field: true}, char: d2rCharacter{MaxHP: 40}}
	w.players = map[uint32]*gsPlayer{43: p}
	w.byConn = map[uint32]*gsPlayer{1: p}
	worldsMu.Lock()
	worlds[w.gameID] = w
	worldsMu.Unlock()
	defer func() { worldsMu.Lock(); delete(worlds, w.gameID); worldsMu.Unlock() }()
	dispatchEngineLevelRooms(engineLevelRooms{GameID: w.gameID, ConnID: 1, LevelID: 1, X: 545, Y: 525, Rooms: []engineRoom{town, field}})
	<-p.out
	if p.acceptMove(551, 525, 552, 525) {
		t.Fatal("old field report six cells from town cancelled recovery")
	}
	if p.spawnRetry.IsZero() || time.Until(p.spawnRetry) > 100*time.Millisecond {
		t.Fatal("missing early town correction")
	}
	first := p.spawnRetry
	advanceDeaths(first.Add(-time.Nanosecond))
	if len(p.out) != 0 {
		t.Fatal("early correction sent before deadline")
	}
	advanceDeaths(first)
	if len(p.out) != 1 || !bytes.Equal(<-p.out, playerReassign(p.id, 545, 525)) {
		t.Fatal("missing early assignment")
	}
	if p.spawnRetry.Sub(first) != 420*time.Millisecond {
		t.Fatal("lost half-second fallback")
	}
	advanceDeaths(p.spawnRetry)
	if len(p.out) != 1 || !bytes.Equal(<-p.out, playerReassign(p.id, 545, 525)) || !p.spawnRetry.IsZero() {
		t.Fatal("missing or unbounded fallback")
	}
	if !p.acceptMove(546, 525, 547, 525) || p.awaitingSpawn {
		t.Fatal("town report rejected")
	}
	p.tabSaving = true
	p.dead, p.returning = true, true
	dispatchEngineLevelRooms(engineLevelRooms{GameID: w.gameID, ConnID: 1, LevelID: 1, X: 545, Y: 525, Rooms: []engineRoom{town}})
	advanceDeaths(p.spawnRetry)
	if len(p.out) != 0 || len(p.pendingEngine) != 2 || !bytes.Equal(p.pendingEngine[1], playerReassign(p.id, 545, 525)) {
		t.Fatal("position retry overtook the queued revival")
	}
}

func TestMonsterPathDelivery(t *testing.T) {
	w := &gsWorld{gameID: 7729, engineBacked: true, byConn: map[uint32]*gsPlayer{}}
	room := engineRoom{TileX: 100, TileY: 100, Area: 2, TileW: 8, TileH: 8}
	for _, id := range []uint32{1, 2} {
		w.byConn[id] = &gsPlayer{world: w, connID: id, id: id, ready: true, levelID: 2, out: make(chan []byte, 2),
			knownRooms: map[engineRoom]bool{room: true}, activeRooms: map[engineRoom]bool{room: true}}
	}
	worldsMu.Lock()
	worlds[w.gameID] = w
	worldsMu.Unlock()
	defer func() { worldsMu.Lock(); delete(worlds, w.gameID); worldsMu.Unlock() }()
	step := func(x, y, nx, ny uint16) []byte {
		b := make([]byte, 22)
		b[0], b[1], b[5] = 0x67, 73, 1
		for i, v := range []uint16{nx, ny, x, y} {
			binary.LittleEndian.PutUint16(b[6+i*2:], v)
		}
		return b
	}
	send := func(id uint32, raw []byte) []byte {
		t.Helper()
		before := bytes.Clone(raw)
		dispatchEngineS2C(engineS2C{GameID: w.gameID, ConnID: id, Raw114d: raw})
		if !bytes.Equal(raw, before) {
			t.Fatal("modified shared engine packet")
		}
		select {
		case b := <-w.byConn[id].out:
			return b
		default:
			return nil
		}
	}
	check := func(id uint32, b []byte, flag byte) {
		t.Helper()
		want := append(bytes.Clone(b), b[6:10]...)
		want[20], want[21] = 1, flag
		if got := send(id, b); !bytes.Equal(got, want) {
			t.Fatalf("viewer %d got %x want %x", id, got, want)
		}
	}
	// A delayed client may still need the first cell to round the corner.
	check(1, step(510, 510, 511, 510), 0)
	turn := step(511, 510, 512, 511)
	check(1, turn, 1)
	check(2, turn, 0)
	check(1, step(512, 511, 511, 510), 0)
	attack := make([]byte, 16)
	attack[0], attack[1], attack[5], attack[7] = 0x6c, 73, 10, 1
	copy(attack[12:], turn[10:14])
	want := append([]byte{0x15, 1, 73, 0, 0, 0, 255, 1, 254, 1, 0}, attack...)
	if got := send(1, attack); !bytes.Equal(got, want) {
		t.Fatalf("first swing got %x want %x", got, want)
	}
	if !bytes.Equal(send(1, attack), attack) {
		t.Fatal("stationary attack changed")
	}
	// Viewer 2 ended at a different cell. A mismatched source, a cast,
	// a monster target or a rejected room must never trigger a correction.
	if got := send(2, attack); !bytes.Equal(got, attack) {
		t.Fatalf("unrelated endpoint %x", got)
	}
	for _, tc := range []struct {
		action, target byte
		denied         bool
	}{{13, 0, false}, {16, 1, false}, {10, 0, true}} {
		check(2, step(510, 510, 511, 510), 0)
		b := bytes.Clone(attack)
		b[5], b[6] = tc.action, tc.target
		got := w.byConn[2].monsterPaths.translate(b, 2, false, time.Now(), func(x, y uint16) ([]byte, bool) { return nil, !tc.denied })
		if tc.denied {
			b = nil
		}
		if !bytes.Equal(got, b) || len(w.byConn[2].monsterPaths) != 0 {
			t.Fatalf("unexpected correction %+v: %x", tc, got)
		}
	}
	// A deferred step followed by knockback supplies the turn explicitly.
	// Only the viewer admitted to both cells should reconcile the swing.
	for _, mode := range []byte{1, 23} {
		route := step(510, 511, 511, 510)
		route[5], route[20] = mode, 2
		route = append(route, 254, 1, 254, 1, 255, 1, 254, 1)
		if got := send(1, route); !bytes.Equal(got, route) {
			t.Fatalf("changed turn %x", got)
		}
		rejected := w.byConn[2].monsterPaths.translate(route, 2, false, time.Now(), func(x, y uint16) ([]byte, bool) {
			return nil, x != 510 || y != 510
		})
		if len(rejected) != 0 || !bytes.Equal(send(2, attack), attack) {
			t.Fatal("reconciled a rejected turn")
		}
		if got := send(1, attack); !bytes.Equal(got, want) {
			t.Fatalf("first swing after turn got %x want %x", got, want)
		}
		if !bytes.Equal(send(1, attack), attack) {
			t.Fatal("repeated turn correction")
		}
		send(1, route)
		check(1, step(511, 510, 512, 510), 0)
	}
	check(1, step(511, 510, 510, 510), 0)
	if got := send(1, step(510, 510, 499, 510)); len(got) != 0 {
		t.Fatal("outside room")
	}
	check(1, step(510, 510, 509, 510), 0)
	// A seamless crossing must not append to an old level's route.
	dispatchEngineLevelRooms(engineLevelRooms{GameID: w.gameID, ConnID: 1, LevelID: 1, X: 509, Y: 510, Rooms: []engineRoom{room}})
	if len(w.byConn[1].monsterPaths) != 0 {
		t.Fatal("retained old level path")
	}

	paths := make(monsterPaths)
	now := time.Unix(100, 0)
	verify := func(b []byte, flag byte, sync bool) {
		t.Helper()
		got := paths.translate(b, 1, false, now, nil)
		if sync {
			if len(got) != 37 || !bytes.Equal(got[:6], []byte{0x15, 1, 73, 0, 0, 0}) || !bytes.Equal(got[6:10], b[10:14]) || got[10] != 0 {
				t.Fatalf("missing source update %x", got)
			}
			got = got[11:]
		}
		if len(got) != 26 || got[21] != flag {
			t.Fatalf("path %x flag want %d", got, flag)
		}
	}
	for i := uint16(0); i < 10; i++ {
		flag := byte(1)
		if i%3 == 0 {
			flag = 0
		}
		verify(step(502+i, 510, 503+i, 510), flag, i > 0 && flag == 0)
		now = now.Add(200 * time.Millisecond)
	}
	// A blocked source must not produce an out-of-room reassignment.
	for i := uint16(0); i < 3; i++ {
		b := step(512+i, 510, 513+i, 510)
		got := paths.translate(b, 1, false, now, func(x, y uint16) ([]byte, bool) { return nil, x >= 513+i })
		if len(got) != 26 || got[0] != 0x67 || (i == 2 && got[21] != 0) {
			t.Fatalf("unavailable source %x", got)
		}
	}
	// A denied check is still due even after the animation window expires.
	now = now.Add(time.Second)
	verify(step(515, 510, 516, 510), 0, true)
	run := step(516, 510, 517, 510)
	run[5] = 23
	verify(run, 0, false)
	run = step(517, 510, 518, 510)
	run[5] = 23
	verify(run, 1, false)
	paths.translate([]byte{0x0a, 1, 73, 0, 0, 0}, 1, false, now, nil)
	if len(paths) != 0 {
		t.Fatal("path retained after removal")
	}
}

// Replay stationary encounters and a bridge crossing. Positions after
// the gate are approximate. Follow room-guarded paths to the first swing.
func TestBloodMoorApproachPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed uint32
		x, y uint16
	}{
		{"turn", 0x2781157c, 5731, 5737},
		{"pack", 0x61170b60, 5800, 4834},
		{"following", 0x61170b60, 5804, 4830},
		{"followingFar", 0x61170b60, 5808, 4826},
		{"followingTurn", 0x2781157c, 5735, 5741},
		{"wall", 0x36b05ff9, 6162, 5272},
		{"trail", 0xa812b937, 5620, 5638},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkApproachPath(t, tc.seed, func(tick int) {
				switch tick {
				case 0:
					engineClientWarp(555, 1, 2)
				case 1:
					standNear(t, 555, 1, 2, tc.x, tc.y, 3)
				}
			})
		})
	}
	t.Run("gate", func(t *testing.T) {
		checkApproachPath(t, 0x2500e874, func(tick int) {
			if tick < 36 {
				engineClientPos(555, 1, 5826-uint16(tick/2), 4800+uint16(tick/12))
			}
		})
	})
	t.Run("bridge", func(t *testing.T) {
		checkApproachPath(t, 0xc57de9a2, func(tick int) {
			if tick < 68 {
				engineClientPos(555, 1, uint16(4600+tick/2), 4642)
			}
		})
	})
}

func checkApproachPath(t *testing.T, seed uint32, position func(int)) {
	join := startProgressMode(t, d2rCharacter{Name: "Ward", Class: 1, Level: 1, HP: 900, MaxHP: 900}, seed, 0, 0)
	engineTickAll(555)
	viewer := gsPlayer{knownRooms: map[engineRoom]bool{}, activeRooms: map[engineRoom]bool{}}
	paths := make(monsterPaths)
	u32, u16 := binary.LittleEndian.Uint32, binary.LittleEndian.Uint16
	last := map[uint32]uint32{}
	joined := map[uint32]bool{}
	struck := map[uint32]bool{}
	var extended, fresh, synced int
	for tick := 0; tick < 200; tick++ {
		position(tick)
		pkts, rooms, _ := engineTickAll(555)
		for _, level := range rooms {
			for _, room := range level.Rooms {
				viewer.knownRooms[room] = true
			}
		}
		// Keep both endpoints so the departure check is independent of packet order.
		type step struct{ id, from, to uint32 }
		var steps []step
		for _, b := range splitGamePackets(t, pkts) {
			walking := false
			if b[0] == 0x6c {
				_, walking = paths[u32(b[1:])]
			}
			wire := paths.translate(b, join.PlayerGUID, false, time.Unix(100, 0).Add(time.Duration(tick)*40*time.Millisecond), viewer.ensureRoomForSubtileLocked)
			for len(wire) >= 6 && wire[0] == 7 {
				wire = wire[6:]
			}
			switch b[0] {
			case 0xac:
				if u16(b[5:]) == 19 && len(wire) > 0 {
					last[u32(b[1:])] = u32(b[7:])
				}
			case 0x0a:
				if b[1] == 1 {
					delete(last, u32(b[2:]))
				}
			case 0x67:
				id := u32(b[1:])
				from, ok := last[id]
				if !ok {
					continue
				}
				if len(wire) == 37 {
					if wire[0] != 0x15 || wire[1] != 1 || u32(wire[2:]) != id || u32(wire[6:]) != from || wire[10] != 0 || wire[32] != 0 {
						t.Fatalf("bad step source %x", wire)
					}
					synced++
					wire = wire[11:]
				}
				if len(wire) != 26 || wire[20] != 1 || u32(wire[10:]) != from || u32(wire[22:]) != u32(b[6:]) {
					t.Fatalf("tick %d broken path %x", tick, wire)
				}
				if rate := u16(wire[17:]); rate != 100 {
					t.Fatalf("tick %d Fallen %d walk rate %d, want 100", tick, id, rate)
				}
				if wire[21] == 1 {
					joined[id] = true
					extended++
				} else {
					fresh++
				}
				to := u32(wire[22:])
				steps = append(steps, step{id, from, to})
				last[id] = to
			case 0x6c:
				id := u32(b[1:])
				if _, ok := last[id]; !ok || b[6] != 0 || u32(b[7:]) != join.PlayerGUID {
					continue
				}
				if walking {
					if len(wire) != 27 || wire[0] != 0x15 || wire[1] != 1 || u32(wire[2:]) != id || u32(wire[6:]) != last[id] || wire[10] != 0 {
						t.Fatalf("tick %d missing approach correction %x", tick, wire)
					}
					wire = wire[11:]
				}
				if !bytes.Equal(wire, b) || u32(b[12:]) != last[id] {
					t.Fatalf("tick %d attack disagrees with last position %x", tick, b)
				}
				if _, ok := paths[id]; ok {
					t.Fatal("attack retained unfinished route")
				}
				if joined[id] {
					struck[id] = true
				}
			}
		}
		for _, walk := range steps {
			x, y := int(uint16(walk.to)), int(walk.to>>16)
			for _, other := range steps {
				dx, dy := x-int(uint16(other.from)), y-int(other.from>>16)
				if walk.id != other.id && dx*dx+dy*dy <= 1 {
					t.Fatalf("tick %d Fallen %d entered %d's departure cell at (%d,%d)", tick, walk.id, other.id, x, y)
				}
			}
		}
	}
	t.Logf("%d fresh paths, %d continuations, %d attackers", fresh, extended, len(struck))
	t.Logf("%d source updates", synced)
	if synced == 0 || fresh == 0 || extended == 0 || len(struck) < 3 {
		t.Fatal("missing approach or attack")
	}
}

func TestPeerAssignmentOrder(t *testing.T) {
	for _, early := range []bool{false, true} {
		w := &gsWorld{gameID: 9903, engineBacked: true, players: map[uint32]*gsPlayer{}, byConn: map[uint32]*gsPlayer{}}
		add := func(id uint32, name string) *gsPlayer {
			p := &gsPlayer{world: w, id: id, connID: id, name: name, levelID: 1, x: 3988, y: 4951, out: make(chan []byte, 16)}
			p.activeRooms = map[engineRoom]bool{{TileX: 792, TileY: 984, Area: 1}: true}
			w.players[id], w.byConn[id] = p, p
			return p
		}
		host, guest := add(1, "Host"), add(2, "Guest")
		worldsMu.Lock()
		worlds[w.gameID] = w
		worldsMu.Unlock()
		t.Cleanup(func() { worldsMu.Lock(); delete(worlds, w.gameID); worldsMu.Unlock() })
		host.enterTown()
		emit := func(viewer, other *gsPlayer) {
			b := make([]byte, 26)
			b[0] = 0x59
			binary.LittleEndian.PutUint32(b[1:], other.id)
			copy(b[6:22], other.name)
			binary.LittleEndian.PutUint16(b[22:], other.x)
			binary.LittleEndian.PutUint16(b[24:], other.y)
			dispatchEngineS2C(engineS2C{GameID: w.gameID, ConnID: viewer.connID, Raw114d: b})
		}
		if !early {
			guest.enterTown()
		}
		emit(host, guest)
		emit(guest, host)
		if early {
			guest.enterTown()
		}
		check := func(viewer, other *gsPlayer) {
			t.Helper()
			n := 0
			for len(viewer.out) > 0 {
				b := <-viewer.out
				if b[0] != 0x59 {
					continue
				}
				n++
				if len(b) != 83 || binary.LittleEndian.Uint32(b[1:]) != other.id || b[71] != 0xa8 {
					t.Fatalf("early=%v viewer=%s assignment %x", early, viewer.name, b)
				}
			}
			if n != 1 {
				t.Fatalf("early=%v viewer=%s got %d assignments", early, viewer.name, n)
			}
		}
		check(host, guest)
		check(guest, host)
		dispatchEngineS2C(engineS2C{GameID: w.gameID, ConnID: host.connID, Raw114d: []byte{0x0a, 0, 2, 0, 0, 0}})
		emit(host, guest)
		check(host, guest)
	}
}

func TestPeerVisibilityWindow(t *testing.T) {
	hero := d2rCharacter{Name: "Mover", Level: 1, HP: 40, MaxHP: 40, StarterReceived: true}
	j := startProgressMode(t, hero, 0xf376e714, 0, 0)
	w := &gsWorld{gameID: 555, engineBacked: true, players: map[uint32]*gsPlayer{}}
	add := func(id uint32, dx, dy uint16) *gsPlayer {
		p := &gsPlayer{world: w, id: id, connID: id, name: "Peer", levelID: j.LevelID, x: j.X + dx, y: j.Y + dy, out: make(chan []byte, 24), knownRooms: map[engineRoom]bool{}, activeRooms: map[engineRoom]bool{}}
		p.selectInitialRooms(j.Rooms, p.x, p.y)
		w.players[id] = p
		p.enterTown()
		return p
	}
	p := add(j.PlayerGUID, 0, 0)
	p.connID = j.ConnID
	edge := add(800, 54, 72) // exactly 90 subtiles
	far := add(801, 55, 72)
	for _, v := range []*gsPlayer{p, edge, far} {
		roster, assigned := 0, 0
		for len(v.out) > 0 {
			b := <-v.out
			switch b[0] {
			case 0x5b:
				roster++
			case 0x59:
				assigned++
			}
		}
		want := 1
		if v == edge {
			want = 2
		}
		if roster != 3 || assigned != want {
			t.Errorf("viewer %d roster=%d assignments=%d want %d", v.id, roster, assigned, want)
		}
	}
	stick := func() {
		b := binary.LittleEndian.AppendUint16([]byte{0x42, 1, 0}, j.X)
		p.analogMove(binary.LittleEndian.AppendUint16(b, j.Y))
	}
	stick()
	if len(far.out) != 0 {
		t.Error("stick reached distant viewer")
		<-far.out
	}
	if len(edge.out) != 1 || (<-edge.out)[0] != 0x24 {
		t.Fatal("missing boundary stick")
	}
	// Visibility removal and later re-entry at the same distance.
	w.byConn = map[uint32]*gsPlayer{edge.connID: edge}
	worldsMu.Lock()
	old := worlds[w.gameID]
	worlds[w.gameID] = w
	worldsMu.Unlock()
	defer func() {
		worldsMu.Lock()
		defer worldsMu.Unlock()
		if old == nil {
			delete(worlds, w.gameID)
		} else {
			worlds[w.gameID] = old
		}
	}()
	emit := func(raw []byte) { dispatchEngineS2C(engineS2C{GameID: w.gameID, ConnID: edge.connID, Raw114d: raw}) }
	emit(binary.LittleEndian.AppendUint32([]byte{10, 0}, p.id))
	if len(edge.out) != 1 || (<-edge.out)[0] != 10 {
		t.Fatal("missing removal")
	}
	stick()
	if len(edge.out) != 0 {
		t.Error("stick reached removed player")
		<-edge.out
	}
	step := make([]byte, 16)
	step[0], step[6] = 0x0f, 1
	binary.LittleEndian.PutUint32(step[2:], p.id)
	for _, off := range []int{7, 12} {
		binary.LittleEndian.PutUint16(step[off:], j.X)
		binary.LittleEndian.PutUint16(step[off+2:], j.Y)
	}
	emit(append(step, playerReassign(p.id, j.X, j.Y)...))
	if len(edge.out) != 0 {
		t.Fatal("movement reached viewer after removal")
	}
	clear(edge.activeRooms)
	b := make([]byte, 26)
	b[0] = 0x59
	binary.LittleEndian.PutUint32(b[1:], p.id)
	binary.LittleEndian.PutUint16(b[22:], j.X)
	binary.LittleEndian.PutUint16(b[24:], j.Y)
	emit(b)
	if len(edge.out) != 1 {
		t.Fatal("missing return")
	}
	if got := <-edge.out; len(got) != 89 || got[0] != 7 || got[6] != 0x59 || got[77] != 0xa8 {
		t.Errorf("expected room before returning peer, got %x", got)
	}
	stick()
	if len(edge.out) != 1 || (<-edge.out)[0] != 0x24 {
		t.Fatal("missing stick after return")
	}

	clear(edge.activeRooms)
	stick()
	if len(edge.out) != 1 {
		t.Fatal("missing room and stick")
	}
	if b := <-edge.out; len(b) != 19 || b[0] != 7 || b[6] != 0x24 {
		t.Fatalf("expected room before stick, got %x", b)
	}
	clear(edge.activeRooms)
	clear(edge.knownRooms)
	stick()
	if len(edge.out) != 0 {
		t.Fatal("stick reached unknown room")
	}
	// Warping to the far end of the same area must remove both views.
	w.byConn[p.connID] = p
	dispatchEngineLevelRooms(engineLevelRooms{GameID: w.gameID, ConnID: p.connID, LevelID: j.LevelID, X: j.X - 100, Y: j.Y, Rooms: j.Rooms})
	if len(edge.out) != 1 || (<-edge.out)[0] != 10 || edge.visiblePeers[p.id] || p.visiblePeers[edge.id] {
		t.Fatal("peer survived distant warp")
	}
	if len(far.out) != 0 {
		t.Fatal("warp announced to an unrelated viewer")
	}
}

func TestCombatRoomDelivery(t *testing.T) {
	w := &gsWorld{gameID: 9904, engineBacked: true, players: map[uint32]*gsPlayer{}}
	w.byConn = w.players
	room := engineRoom{TileX: 100, TileY: 100, Area: 2, TileW: 8, TileH: 8}
	add := func(id uint32) *gsPlayer {
		p := &gsPlayer{world: w, id: id, connID: id, ready: true, levelID: 2, x: 501, y: 501, out: make(chan []byte, 10), knownRooms: map[engineRoom]bool{room: true}, activeRooms: map[engineRoom]bool{}, visiblePeers: map[uint32]bool{}}
		w.players[id] = p
		return p
	}
	hero, near, hidden, far := add(1), add(2), add(3), add(4)
	near.visiblePeers[hero.id] = true
	far.visiblePeers[hero.id] = true
	far.x = 700
	worldsMu.Lock()
	worlds[w.gameID] = w
	worldsMu.Unlock()
	defer func() { worldsMu.Lock(); delete(worlds, w.gameID); worldsMu.Unlock() }()
	send := func(v *gsPlayer, raw []byte) {
		dispatchEngineS2C(engineS2C{GameID: w.gameID, ConnID: v.connID, Raw114d: raw})
	}
	expect := func(v *gsPlayer, want []byte) {
		t.Helper()
		var got []byte
		for len(v.out) > 0 {
			got = append(got, (<-v.out)...)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("viewer %d got %x want %x", v.id, got, want)
		}
	}
	sound := []byte{0x2c, 1, 73, 0, 0, 0, 3, 0}
	withSound := func(b []byte) []byte { return append(bytes.Clone(b), sound...) }
	withRoom := func(b []byte) []byte { return append(buildAddRoom07(100, 100, 2), b...) }
	monster := []byte{0x69, 73, 0, 0, 0, 8, 1, 2, 2, 2, 0, 0}
	near.monsterPaths = monsterPaths{73: {count: 1}}
	send(near, withSound(monster))
	expect(near, withRoom(withSound(monster)))
	if len(near.monsterPaths) != 0 {
		t.Fatal("walk continued after death")
	}
	monster[7] = 3
	send(near, withSound(monster))
	expect(near, sound)
	hit := playerStopMode(hero.id, 513, 514, 6, 40)
	send(hidden, withSound(hit))
	expect(hidden, sound)
	clear(near.activeRooms)
	send(near, withSound(hit))
	expect(near, withRoom(withSound(hit)))
	death := playerStopMode(hero.id, 513, 514, 8, 0)
	life := make([]byte, 15)
	life[0] = 0x18
	send(hero, append(bytes.Clone(death), life...))
	expect(hero, withRoom(append(append(bytes.Clone(death), life...), 0, 0, 0, 0)))
	if !hero.dead {
		t.Fatal("missing death")
	}
	clear(near.activeRooms)
	advanceDeaths(hero.diedAt.Add(time.Second))
	advanceDeaths(hero.diedAt.Add(2 * time.Second))
	final := playerStopMode(hero.id, 513, 514, 9, 0)
	expect(hero, final)
	expect(near, withRoom(final))
	expect(hidden, nil)
	expect(far, nil)

	// A recovered player's separate body is an assigned unit, even though
	// it isn't another connected player. Only link an admitted body.
	body := make([]byte, 26)
	body[0], body[1] = 0x59, 91
	copy(body[6:], "Hero")
	link := []byte{0x74, 0, 3, 0, 0, 0, 91, 0, 0, 0}
	for _, x := range []uint16{800, 513} {
		binary.LittleEndian.PutUint16(body[22:], x)
		binary.LittleEndian.PutUint16(body[24:], 514)
		pose := playerStopMode(91, x, 514, 9, 0)
		send(hidden, withSound(append(append(bytes.Clone(body), pose...), link...)))
		if x == 800 {
			expect(hidden, sound)
			continue
		}
		want := append(assignPlayer(91, 0, "Hero", x, 514), buildPlayerAlignmentA8(91)...)
		expect(hidden, withRoom(withSound(append(append(want, pose...), link...))))
	}
}

func TestPartyInvitations(t *testing.T) {
	newGroup := func() (a, b, c *gsPlayer) {
		w := &gsWorld{nextPartyID: 1, players: make(map[uint32]*gsPlayer)}
		for id := uint32(1); id <= 3; id++ {
			w.players[id] = &gsPlayer{world: w, id: id, connID: id + 10, ready: true, partyID: noPartyID, invitedBy: make(map[uint32]bool), out: make(chan []byte, 32)}
		}
		return w.players[1], w.players[2], w.players[3]
	}
	action := func(from *gsPlayer, op byte, to *gsPlayer) {
		from.handlePartyAction(binary.LittleEndian.AppendUint32([]byte{0x4f, op}, to.id))
	}
	drain := func(p *gsPlayer) (last []byte) {
		for len(p.out) > 0 {
			last = <-p.out
		}
		return last
	}
	t.Run("competing", func(t *testing.T) {
		a, b, c := newGroup()
		action(a, 4, b)
		action(c, 4, b)
		action(b, 6, a)
		if len(b.invitedBy) != 0 || !bytes.Equal(drain(c), buildPartyRelation8B(b.id, 0)) {
			t.Error("unselected invitation remained active")
		}
		drain(a)
		drain(b)
		action(b, 6, c)
		action(c, 4, b)
		action(a, 5, b)
		if a.partyID == noPartyID || b.partyID != a.partyID || c.partyID != noPartyID || len(a.out)+len(b.out)+len(c.out) != 0 {
			t.Fatal("late invite, acceptance or cancellation changed the party")
		}
	})
	t.Run("crossed", func(t *testing.T) {
		a, b, _ := newGroup()
		action(a, 4, b)
		action(b, 4, a)
		action(b, 6, a)
		if len(a.invitedBy)+len(b.invitedBy) != 0 {
			t.Fatal("reciprocal invitation survived acceptance")
		}
		drain(a)
		drain(b)
		action(b, 7, b)
		drain(a)
		drain(b)
		action(a, 6, b)
		if b.partyID != noPartyID || len(a.out)+len(b.out) != 0 {
			t.Fatal("old invitation rejoined former members")
		}
	})
	t.Run("reverse", func(t *testing.T) {
		a, b, _ := newGroup()
		action(a, 4, b)
		action(b, 4, a)
		action(b, 5, a)
		if !bytes.Equal(drain(a), buildPartyRelation8B(b.id, 4)) || !bytes.Equal(drain(b), buildPartyRelation8B(a.id, 2)) {
			t.Fatal("cancel hid the remaining offer")
		}
		action(b, 6, a)
		if a.partyID == noPartyID || b.partyID != a.partyID {
			t.Fatal("remaining offer unusable")
		}
	})
	t.Run("engine", func(t *testing.T) {
		a, b, c := newGroup()
		a.world.engineBacked = true
		a.world.gameID = 42
		buf := &checkpointWriter{}
		prev := d2Engine
		d2Engine = &d2EngineProc{alive: true, stdin: buf}
		defer func() { d2Engine = prev }()
		action(a, 4, b)
		action(a, 4, b)
		action(b, 6, a)
		action(a, 4, c)
		action(a, 7, a)
		action(c, 6, a)
		if c.partyID != noPartyID || len(c.invitedBy) != 0 {
			t.Fatal("former member's invitation outlived departure")
		}
		var want []byte
		for _, change := range []partyChange{{11, 1}, {12, 1}, {11, noPartyID}, {12, noPartyID}} {
			want = append(want, 11, 0, 0, 0, engOpParty, 42, 0, 0, 0)
			want = binary.LittleEndian.AppendUint32(want, change.connID)
			want = binary.LittleEndian.AppendUint16(want, change.party)
		}
		if !bytes.Equal(buf.Bytes(), want) {
			t.Fatalf("party updates got %x want %x", buf.Bytes(), want)
		}
	})
	t.Run("simultaneous", func(t *testing.T) {
		a, b, c := newGroup()
		a.world.engineBacked = true
		buf := &checkpointWriter{}
		prev := d2Engine
		d2Engine = &d2EngineProc{alive: true, stdin: buf}
		defer func() { d2Engine = prev }()
		action(a, 4, b)
		action(a, 4, c)
		start, done := make(chan struct{}), make(chan struct{}, 2)
		for _, guest := range []*gsPlayer{b, c} {
			go func() { <-start; action(guest, 6, a); done <- struct{}{} }()
		}
		close(start)
		<-done
		<-done
		if a.partyID == noPartyID || b.partyID != a.partyID || c.partyID != a.partyID {
			t.Fatal("guests entered different parties")
		}
		seen := map[uint32]bool{}
		for buf.Len() != 0 {
			frame := buf.Next(15)
			if len(frame) != 15 || frame[4] != engOpParty || binary.LittleEndian.Uint16(frame[13:]) != a.partyID {
				t.Fatalf("invalid assignment %x", frame)
			}
			id := binary.LittleEndian.Uint32(frame[9:])
			if seen[id] || len(seen) == 0 && id != a.connID {
				t.Fatalf("duplicate or misordered assignment for %d", id)
			}
			seen[id] = true
		}
		if !seen[b.connID] || !seen[c.connID] {
			t.Fatal("missing guest assignment")
		}
	})
	for _, mode := range []string{"leave", "disconnect"} {
		t.Run(mode, func(t *testing.T) {
			a, b, c := newGroup()
			a.levelID, b.levelID = 1, 2
			action(a, 4, b)
			action(b, 6, a)
			drain(a)
			drain(b)
			drain(c)
			if mode == "disconnect" {
				b.leave()
			} else {
				action(b, 7, b)
			}
			if a.partyID != noPartyID {
				t.Fatal("last member still grouped")
			}
			reset := buildAssignToParty8D(a.id, noPartyID)
			for _, viewer := range []*gsPlayer{a, c} {
				found := false
				for len(viewer.out) > 0 {
					found = bytes.Equal(<-viewer.out, reset) || found
				}
				if !found {
					t.Fatalf("viewer %d missed reset", viewer.id)
				}
			}
			action(c, 4, a)
			action(a, 6, c)
			if a.partyID == noPartyID || a.partyID != c.partyID {
				t.Fatal("last member could not join another party")
			}
		})
		t.Run("larger-"+mode, func(t *testing.T) {
			a, b, c := newGroup()
			action(a, 4, b)
			action(b, 6, a)
			action(b, 4, c)
			action(c, 6, b)
			before := a.partyID
			if mode == "disconnect" {
				b.leave()
			} else {
				action(b, 7, b)
			}
			if before == noPartyID || a.partyID != before || c.partyID != before {
				t.Fatal("split remaining teammates")
			}
		})
	}
	t.Run("loading", func(t *testing.T) {
		a, b, _ := newGroup()
		b.ready = false
		action(a, 4, b)
		action(a, 5, b)
		if len(a.out)+len(b.out) != 0 {
			t.Fatal("party update before join burst")
		}
	})
}

func TestPeerDepartureOrder(t *testing.T) {
	for _, mode := range []string{"stash", "viewer-loading", "peer-loading", "offscreen", "in-flight"} {
		t.Run(mode, func(t *testing.T) {
			w := &gsWorld{gameID: 9905, engineBacked: true, players: map[uint32]*gsPlayer{}}
			w.byConn = w.players
			for id := uint32(1); id <= 2; id++ {
				w.players[id] = &gsPlayer{world: w, id: id, connID: id, partyID: noPartyID, ready: true, levelID: 2, x: 501, y: 502,
					out: make(chan []byte, 16), activeRooms: map[engineRoom]bool{{Area: 2, TileX: 100, TileY: 100, TileW: 8, TileH: 8}: true}}
			}
			viewer, peer := w.players[1], w.players[2]
			viewer.tabSaving = mode == "stash"
			viewer.ready = mode != "viewer-loading"
			peer.ready = mode != "peer-loading"
			worldsMu.Lock()
			worlds[w.gameID] = w
			worldsMu.Unlock()
			defer func() { worldsMu.Lock(); delete(worlds, w.gameID); worldsMu.Unlock() }()
			assign := make([]byte, 26)
			assign[0], assign[1] = 0x59, 2
			copy(assign[6:], "Guest")
			binary.LittleEndian.PutUint16(assign[22:], 501)
			binary.LittleEndian.PutUint16(assign[24:], 502)
			emit := func() { dispatchEngineS2C(engineS2C{GameID: w.gameID, ConnID: 1, Raw114d: assign}) }
			visible := mode != "offscreen" && mode != "in-flight"
			if visible {
				emit()
			}
			peer.leave()
			if mode == "in-flight" {
				if !w.departures[peer.id] {
					t.Fatal("missing departure after checkpoint")
				}
				emit()
				// Neither a late cast nor a duplicate removal belongs on
				// this client's wire. Preserve the trailing update.
				stale := []byte{}
				for _, op := range []byte{0x4c, 0x4d} {
					n := int(s2cFixed114d[op])
					cast := make([]byte, n)
					cast[0], cast[2], cast[6] = op, 2, 38
					binary.LittleEndian.PutUint16(cast[n-6:], 501)
					binary.LittleEndian.PutUint16(cast[n-4:], 502)
					stale = append(stale, cast...)
				}
				stale = append(stale, 0x0a, 0, 2, 0, 0, 0, 2)
				dispatchEngineS2C(engineS2C{GameID: w.gameID, ConnID: 1, Raw114d: stale})
			}
			var got, want []byte
			for len(viewer.out) > 0 {
				got = append(got, (<-viewer.out)...)
			}
			for _, b := range viewer.pendingEngine {
				got = append(got, b...)
			}
			if visible {
				want = append(assignPlayer(2, 0, "Guest", 501, 502), buildPlayerAlignmentA8(2)...)
				want = append(want, 0x0a, 0, 2, 0, 0, 0)
			}
			if viewer.ready && peer.ready {
				want = append(want, buildPlayerLeft5C(2)...)
			}
			if mode == "in-flight" {
				want = append(want, 2)
			}
			if !bytes.Equal(got, want) || viewer.visiblePeers[2] {
				t.Fatalf("departure got %x want %x", got, want)
			}
		})
	}
}

func TestPeerDepartureFrames(t *testing.T) {
	w := &gsWorld{gameID: 9906, engineBacked: true, players: map[uint32]*gsPlayer{}, departures: map[uint32]bool{2: false, 3: true}}
	viewer := &gsPlayer{world: w, id: 1, activeRooms: map[engineRoom]bool{{Area: 2, TileX: 100, TileY: 100, TileW: 8, TileH: 8}: true}}
	w.players[1] = viewer
	worldsMu.Lock()
	worlds[w.gameID] = w
	worldsMu.Unlock()
	defer func() { worldsMu.Lock(); delete(worlds, w.gameID); worldsMu.Unlock() }()
	if !beginEngineFrame() || len(w.departures) != 1 || viewer.assignPeerLocked(2, 0, "Guest", 501, 502) != nil {
		t.Fatal("unfinished departure lost between ticks")
	}
	w.departures[2] = true
	if !beginEngineFrame() || len(w.departures) != 0 || len(viewer.assignPeerLocked(2, 0, "Guest", 501, 502)) == 0 {
		t.Fatal("completed departure retained")
	}
	for _, op := range []byte{0x4c, 0x4d} {
		cast := make([]byte, s2cFixed114d[op])
		cast[0], cast[2], cast[6] = op, 2, 38
		if got := viewer.monsterPaths.translateForViewer(viewer, cast, 1, false, time.Now(), nil); !bytes.Equal(got, cast) {
			t.Fatalf("missing visible cast %x", got)
		}
	}
}

func TestPlayerRateDelivery(t *testing.T) {
	w := &gsWorld{gameID: 9908, engineBacked: true, players: map[uint32]*gsPlayer{}}
	w.byConn = w.players
	room := engineRoom{Area: 2, TileX: 100, TileY: 100, TileW: 8, TileH: 8}
	p := &gsPlayer{world: w, id: 1, connID: 1, levelID: 2, ready: true, x: 501, y: 502, out: make(chan []byte, 12), visiblePeers: map[uint32]bool{2: true}, activeRooms: map[engineRoom]bool{room: true}, knownRooms: map[engineRoom]bool{room: true}}
	w.players[1] = p
	worldsMu.Lock()
	worlds[w.gameID] = w
	worldsMu.Unlock()
	defer func() { worldsMu.Lock(); delete(worlds, w.gameID); worldsMu.Unlock() }()
	send := func(b []byte) { dispatchEngineS2C(engineS2C{GameID: w.gameID, ConnID: p.connID, Raw114d: b}) }
	check := func(want []byte) {
		t.Helper()
		var got []byte
		for len(p.out) > 0 {
			got = append(got, (<-p.out)...)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("rate update got %x want %x", got, want)
		}
	}
	slow := append(buildStatU16(67, 50), buildStatU16(68, 64)...)
	send([]byte{0x1e, 67, 50, 0, 0x1e, 68, 64, 0})
	check(slow)
	send([]byte{0x20, 2, 0, 0, 0, 67, 145, 0, 0, 0, 0x20, 3, 0, 0, 0, 68, 114, 0, 0, 0, 0x20, 4, 0, 0, 0, 15, 37, 0, 0, 0})
	check([]byte{0x20, 67, 0, 0, 0, 2, 0, 0, 0, 145, 0, 0, 0, 0x20, 15, 0, 0, 0, 4, 0, 0, 0, 37, 0, 0, 0})
	p.sendLiveStats()
	if b := <-p.out; !bytes.Contains(b, slow) {
		t.Error("stat refresh lost current movement and attack rates")
	}
	dispatchEngineLevelRooms(engineLevelRooms{GameID: w.gameID, ConnID: p.connID, LevelID: 3, X: 502, Y: 502, Rooms: []engineRoom{room}})
	check(append(buildStatU16(67, 100), buildStatU16(68, 100)...))
	p.sendLiveStats()
	check(buildCharacterStats(p.char))
}
