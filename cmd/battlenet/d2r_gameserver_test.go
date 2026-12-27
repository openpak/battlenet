package main

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

func serveGame(c net.Conn) { serveGameAt(c, time.Now()) }
func serveTestPipe(t *testing.T, server, client net.Conn) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); serveGame(server) }()
	t.Cleanup(func() {
		client.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("game connection failed to drain")
		}
	})
}

func rememberPendingJoin(subject string, characterID uint64, gameID uint32, difficulty byte) {
	j := newPendingJoin(subject, characterID, gameID, difficulty)
	j.record = &gameRecord{ID: gameID, Key: "fixture", CreatedAt: time.Now(), Seated: map[string]int{}}
	gameMu.Lock()
	gamesByKey[j.record.Key] = j.record
	gameMu.Unlock()
	pendingMu.Lock()
	pendingJoins = []pendingJoin{j}
	pendingMu.Unlock()
}

// Reservation-only tests model a fully loaded player without a socket.
func takePendingJoinAt(accepted time.Time) pendingJoin {
	j := claimPendingJoin(accepted, "")
	if j.load != nil {
		j.load.progress(true)
		j.load.progress(false)
	}
	return j
}

func takePendingJoin() pendingJoin { return takePendingJoinAt(time.Now()) }

func TestInterruptedHandshakePreservesJoin(t *testing.T) {
	pendingMu.Lock()
	saved := pendingJoins
	pendingJoins = nil
	pendingMu.Unlock()
	defer func() { pendingMu.Lock(); pendingJoins = saved; pendingMu.Unlock() }()
	seedJoinRoster(t, "partial")
	rememberPendingJoin("partial", 1, 7, 0)
	wrong := make([]byte, 98)
	wrong[0], wrong[85] = 0x68, 0x6d
	copy(wrong[24:], "Another")
	empty := append([]byte(nil), wrong...)
	clear(empty[24:85])
	unterminated := append([]byte(nil), wrong...)
	for i := 24; i < 85; i++ {
		unterminated[i] = 'X'
	}
	for _, packet := range [][]byte{wrong, empty, unterminated, nil, []byte("GET / HTTP/1.1"), {0x6d, 1}, append(append([]byte{0x68}, make([]byte, 84)...), 0x6d)} {
		server, client := net.Pipe()
		done := make(chan struct{})
		go func() { defer close(done); serveGame(server) }()
		client.SetDeadline(time.Now().Add(2 * time.Second))
		readN(t, client, 35)
		if len(packet) > 0 {
			if _, err := client.Write(packet); err != nil {
				t.Fatal(err)
			}
		}
		client.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("handshake did not exit")
		}
	}
	if j := takePendingJoin(); j.gameID != 7 {
		t.Fatal("invalid connection consumed a queued join")
	}
}

func TestHandshakeWithoutPendingCharacter(t *testing.T) {
	pendingMu.Lock()
	saved := pendingJoins
	pendingJoins = nil
	pendingMu.Unlock()
	defer func() { pendingMu.Lock(); pendingJoins = saved; pendingMu.Unlock() }()
	server, client := net.Pipe()
	defer client.Close()
	serveTestPipe(t, server, client)
	client.SetDeadline(time.Now().Add(2 * time.Second))
	readN(t, client, 35)
	if _, err := client.Write(append([]byte{0x6d}, make([]byte, 12)...)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("expected close before creating a character, got %v", err)
	}
}

func TestOptionalLogonThenPing(t *testing.T) {
	seedJoinRoster(t, "logon")
	rememberPendingJoin("logon", 1, 7, 0)
	server, client := net.Pipe()
	serveTestPipe(t, server, client)
	client.SetDeadline(time.Now().Add(2 * time.Second))
	readN(t, client, 35)
	wire := make([]byte, 85+13)
	wire[0] = 0x68
	copy(wire[24:], "Player")
	wire[45] = 0x6d // a false header inside the name buffer
	wire[85] = 0x6d
	binary.LittleEndian.PutUint32(wire[86:], 2345)
	for _, part := range [][]byte{wire[:45], wire[45:84], wire[84:90], wire[90:]} {
		if _, err := client.Write(part); err != nil {
			t.Fatal(err)
		}
	}
	if pong := readN(t, client, 33); pong[0] != 0x8f || binary.LittleEndian.Uint32(pong[1:]) != 2345 {
		t.Fatal("misaligned heartbeat")
	}
}

// The normal path begins directly with the ping.
func TestGameServerHandshake(t *testing.T) {
	seedJoinRoster(t, "handshake")
	rememberPendingJoin("handshake", 1, 7, 0)
	server, client := net.Pipe()
	serveTestPipe(t, server, client)

	hello := make([]byte, 2+33)
	if _, err := io.ReadFull(client, hello); err != nil || hello[0] != 0xAF || hello[1] != 0x00 || hello[2] != 0x8F {
		t.Fatalf("hello must be AF 00 then an unrequested pong, got %x %v", hello, err)
	}
	// Nothing else until the client pings: the first pong must precede the load.
	ping := make([]byte, 13)
	ping[0] = 0x6D
	binary.LittleEndian.PutUint32(ping[1:5], 1234)
	if _, err := client.Write(ping); err != nil {
		t.Fatal(err)
	}
	sizes := map[byte]int{0x8F: 33, 0x01: 8, 0x00: 1, 0x03: 12, 0x07: 6, 0x59: 71, 0x0B: 6, 0x1E: 7, 0x1F: 9, 0x28: 103, 0x52: 42, 0x5E: 38, 0xA8: 12, 0x04: 1}
	var ids []byte
	first := true
	for len(ids) == 0 || ids[len(ids)-1] != 0x04 || first {
		head := make([]byte, 1)
		if _, err := io.ReadFull(client, head); err != nil {
			t.Fatal(err)
		}
		n, ok := sizes[head[0]]
		if !ok {
			t.Fatalf("unexpected server packet %#x after %x", head[0], ids)
		}
		body := make([]byte, n-1)
		if _, err := io.ReadFull(client, body); err != nil {
			t.Fatal(err)
		}
		if first {
			if head[0] != 0x8F || binary.LittleEndian.Uint32(body[0:4]) != 1234 {
				t.Fatalf("first packet after the ping must be its pong, got %#x %x", head[0], body)
			}
			first = false
		}
		if head[0] == 0x01 && body[5] != 1 {
			t.Fatalf("edition byte must be 1..3, got %d", body[5])
		}
		if head[0] == 0x59 && string(body[5:11]) != "Player" {
			t.Fatalf("assign player = %x", body)
		}
		ids = append(ids, head[0])
	}
	want := []byte{0x8F, 0x01, 0x00, 0x8F, 0x03, 0x8F, 0x07, 0x07, 0x07, 0x07, 0x07, 0x07, 0x07, 0x07, 0x07, 0x8F, 0x59, 0x8F, 0x0B, 0x8F, 0x1E, 0x1E, 0x1E, 0x1E, 0x1E, 0x1E, 0x1E, 0x1E, 0x1E, 0x1E, 0x1F, 0x1F, 0x1F, 0x1F, 0x1F, 0x1F, 0x1F, 0x1F, 0x1F, 0xA8, 0x8F, 0x52, 0x28, 0x5E, 0x8F, 0x04}
	if string(ids) != string(want) {
		t.Fatalf("sequence = %x, want %x", ids, want)
	}
	trailing := make([]byte, 33)
	if _, err := io.ReadFull(client, trailing); err != nil || trailing[0] != 0x8F {
		t.Fatalf("pong after 04 missing: %x %v", trailing, err)
	}
	npcs := make([]byte, 14*len(townNPCs))
	if _, err := io.ReadFull(client, npcs); err != nil || npcs[0] != 0xAC || npcs[12] != 0x0e || npcs[13] != 0x01 || npcs[14] != 0xAC {
		t.Fatalf("npc assignments = %x %v", npcs, err)
	}
	// enterTown announces self on the Party/Roster screen (5B, 0x61 bytes).
	roster := make([]byte, 0x61)
	if _, err := io.ReadFull(client, roster); err != nil || roster[0] != 0x5B || binary.LittleEndian.Uint16(roster[1:3]) != 0x61 {
		t.Fatalf("self roster 5B = %x %v", roster[:16], err)
	}
	// a long walk packet must be consumed whole, then talking to an NPC opens its dialog
	walk := make([]byte, 210)
	walk[0] = 0x01
	talk := []byte{0x2F, 0x01, 0x01, 0, 0}
	if _, err := client.Write(append(walk, talk...)); err != nil {
		t.Fatal(err)
	}
	dialog := make([]byte, 40+103)
	if _, err := io.ReadFull(client, dialog); err != nil || dialog[0] != 0x27 || dialog[2] != 0x01 || dialog[3] != 0x01 || dialog[40] != 0x28 || dialog[41] != 1 || dialog[42] != 0x01 {
		t.Fatalf("dialog = %x %v", dialog[:8], err)
	}
	client.Close()
}

// A cold world can wait for map generation or a previous game's teardown.
// The opening heartbeat must not wait on that work or count as load progress.
func TestOpeningHeartbeatBeforeWorld(t *testing.T) {
	testGameEnv(t)
	t.Cleanup(resetGameRegistry)
	seedJoinRoster(t, "cold")
	rememberPendingJoin("cold", 1, 7, 0)
	server, client := net.Pipe()
	serveTestPipe(t, server, client)
	client.SetDeadline(time.Now().Add(2 * time.Second))
	readN(t, client, 35)
	func() {
		gameLifecycle[7].Lock()
		defer gameLifecycle[7].Unlock()
		var ping [13]byte
		ping[0] = 0x6d
		binary.LittleEndian.PutUint32(ping[1:], 9876)
		if _, err := client.Write(ping[:]); err != nil {
			t.Fatal(err)
		}
		if reply := readN(t, client, 33); reply[0] != 0x8f || binary.LittleEndian.Uint32(reply[1:]) != 9876 {
			t.Fatal("wrong opening reply")
		}
		pendingMu.Lock()
		defer pendingMu.Unlock()
		if loadingJoin == nil || loadingJoin.active || loadingJoin.written {
			t.Fatal("opening reply bypassed load barrier")
		}
	}()
	if next := readN(t, client, 1); next[0] != 0x01 {
		t.Fatalf("expected load after one reply, got %x", next)
	}
}

func TestOpeningHeartbeatDisconnect(t *testing.T) {
	testGameEnv(t)
	t.Cleanup(resetGameRegistry)
	seedJoinRoster(t, "disconnect")
	rememberPendingJoin("disconnect", 1, 7, 0)
	server, client := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() { defer close(done); serveGame(server) }()
	client.SetDeadline(time.Now().Add(2 * time.Second))
	readN(t, client, 35)
	if _, err := client.Write(append([]byte{0x6d}, make([]byte, 12)...)); err != nil {
		t.Fatal(err)
	}
	// net.Pipe blocks the echo until a reader accepts it or closes.
	client.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked on failed opening echo")
	}
	if loadingJoin != nil || len(pendingJoins) != 0 || gamesByKey["fixture"] != nil {
		t.Fatal("failed echo retained a reservation or seat")
	}
	if !time.Now().Before(joinResume) {
		t.Fatal("failed echo released the dial window early")
	}
}
