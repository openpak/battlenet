package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

// Exercise the actual WebSocket reader. A synchronous reservation wait
// prevents it from observing a close, cancel or replacement request.
func TestJoinSocketLifecycle(t *testing.T) {
	for _, mode := range []string{"creator-close", "creator-switch", "creator-refresh", "queued-close", "cancel", "retry", "reauth", "published-close", "promote", "delete", "convert", "expire"} {
		t.Run(mode, func(t *testing.T) {
			testGameEnv(t)
			seedJoinRoster(t, "100", "200", "300")
			rec := mustCreateGame(t, "proxy", gameCreateRequest{Key: "room", MaxPlayers: 3})
			a := newGatewaySession("proxy")
			a.subject = "100"
			if !reserveGameJoin(a, 1, rec) {
				t.Fatal("host")
			}
			defer resetGameRegistry()
			server, client := net.Pipe()
			stopped := make(chan struct{})
			go func() { defer close(stopped); serveGateway(server) }()
			shutdown := func() {
				client.Close()
				select {
				case <-stopped:
				case <-time.After(2 * time.Second):
					t.Fatal("reader stuck behind join")
				}
			}
			defer shutdown()
			client.SetDeadline(time.Now().Add(4 * time.Second))
			send := func(b []byte) {
				t.Helper()
				if _, err := client.Write(b); err != nil {
					t.Fatal(err)
				}
			}
			r := bufio.NewReader(client)
			read := func() d2rHeader {
				t.Helper()
				var header [2]byte
				if _, err := io.ReadFull(r, header[:]); err != nil {
					t.Fatal(err)
				}
				n := int(header[1])
				if n == 126 {
					if _, err := io.ReadFull(r, header[:]); err != nil {
						t.Fatal(err)
					}
					n = int(binary.BigEndian.Uint16(header[:]))
				}
				b := make([]byte, n)
				if _, err := io.ReadFull(r, b); err != nil {
					t.Fatal(err)
				}
				h, ok := parseD2RHeader(b)
				if !ok {
					t.Fatal("bad RPC")
				}
				return h
			}
			auth := func(subject string) []byte {
				return encodeWSFrame(2, d2rRequest(d2rServicesHash, d2rAuthSession, 10, pbBytes(1, []byte(d2rSessionToken(subject)))))
			}
			send(append([]byte("GET /OSI/v2/rpc/client HTTP/1.1\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"), auth("200")...))
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				if line == "\r\n" {
					break
				}
			}
			for range 5 {
				read()
			}
			if mode == "creator-close" || mode == "creator-switch" || mode == "creator-refresh" {
				create := func(name string) *gameRecord {
					t.Helper()
					send(encodeWSFrame(2, d2rRequest(gameManagementHash, gameCreate, 11, encodeGameCreate(name, ""))))
					if h := read(); h.token != 11 || len(h.body) == 0 {
						t.Fatal("create", name)
					}
					g, ok := lookupGame(name)
					if !ok {
						t.Fatal("not listed", name)
					}
					return g
				}
				occupied := create("occupied")
				seatGame(occupied.ID, "100")
				create("replacement")
				other := newGatewaySession("proxy")
				other.subject = "200"
				current := createGameAs(t, other, "replacement", "", 8)
				create("first")
				last := create("last")
				guest := newGatewaySession("guest")
				guest.subject = "300"
				ok, admission := enqueueGameJoin(guest, 3, last)
				if !ok || admission.wait == nil {
					t.Fatal("guest did not queue")
				}
				switch mode {
				case "creator-close":
					shutdown()
				case "creator-switch":
					send(auth("100"))
					for range 5 {
						read()
					}
				case "creator-refresh":
					send(auth("200"))
					for range 5 {
						read()
					}
					if g, _ := lookupGame("last"); g != last {
						t.Fatal("same-account refresh lost lobby")
					}
					waitForReservations(t, 2)
					shutdown()
				}
				for _, key := range []string{"first", "last"} {
					if _, ok := lookupGame(key); ok {
						t.Errorf("%s still listed after creator left", key)
					}
				}
				if g, _ := lookupGame("occupied"); g != occupied {
					t.Error("lost occupied game")
				}
				if g, ok := lookupGame("replacement"); !ok || g.ID != current {
					t.Error("lost replacement")
				}
				waitForReservations(t, 1)
				if admission.wait() {
					t.Fatal("guest admitted into abandoned game")
				}
				return
			}
			join := func(token uint32) {
				send(encodeWSFrame(2, d2rRequest(gameManagementHash, gameJoin, token, append(pbVarint(1, 2), pbBytes(2, []byte("room"))...))))
			}
			join(11)
			waitForReservations(t, 2)
			switch mode {
			case "delete", "convert":
				method := charDelete
				if mode == "convert" {
					method = charConvert
				}
				send(encodeWSFrame(2, d2rRequest(characterHash, method, 12, pbVarint(1, 2))))
				for range 2 {
					if h := read(); len(h.body) > 0 {
						t.Fatal("obsolete character admitted")
					}
				}
			case "expire":
				gameMu.Lock()
				rec.CreatedAt = time.Now().Add(-staleGameAfter)
				gameMu.Unlock()
				listedGames("")
				if h := read(); h.token != 11 || len(h.body) > 0 {
					t.Fatal("expired game admitted")
				}
				waitForReservations(t, 0)
				return
			case "queued-close":
				shutdown()
			case "cancel":
				send(encodeWSFrame(2, d2rRequest(gameManagementHash, gameCreateCan, 12, nil)))
				seen := map[uint32]bool{}
				for range 2 {
					h := read()
					seen[h.token] = true
					if len(h.body) != 0 {
						t.Fatal("advertised cancelled seat")
					}
				}
				if !seen[11] || !seen[12] {
					t.Fatal("missing response")
				}
			case "reauth":
				send(auth("100"))
				found := false
				for range 6 {
					h := read()
					if h.method == gameJoin && h.token == 11 && len(h.body) == 0 {
						found = true
					}
				}
				if !found {
					t.Fatal("stale identity")
				}
			case "retry", "promote", "published-close":
				token := uint32(11)
				if mode == "retry" {
					token++
					join(token)
					if h := read(); h.token != 11 || len(h.body) != 0 {
						t.Fatal("superseded join")
					}
				}
				if takePendingJoin().subject != "100" {
					t.Fatal("host displaced")
				}
				if mode == "promote" {
					var first [1]byte
					if _, err := io.ReadFull(client, first[:]); err != nil {
						t.Fatal(err)
					}
					if !takePendingJoin().at.IsZero() {
						t.Fatal("claimed before complete join reply")
					}
					r = bufio.NewReader(io.MultiReader(bytes.NewReader(first[:]), r))
				}
				if h := read(); h.token != token || len(h.body) == 0 {
					t.Fatal("missing promotion")
				}
				deadline := time.Now().Add(time.Second)
				for {
					pendingMu.Lock()
					published := len(pendingJoins) > 0 && !pendingJoins[0].at.IsZero()
					pendingMu.Unlock()
					if published {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("reply never published")
					}
					time.Sleep(time.Millisecond)
				}
				if mode == "published-close" {
					shutdown()
					if !takePendingJoin().at.IsZero() {
						t.Fatal("claimed disconnected player")
					}
				} else if takePendingJoin().subject != "200" {
					t.Fatal("guest displaced")
				}
				waitForReservations(t, 0)
				return
			}
			waitForReservations(t, 1)
			if takePendingJoin().subject != "100" {
				t.Fatal("wrong session cancelled")
			}
		})
	}
}

func TestLastSeatReleasesQueue(t *testing.T) {
	testGameEnv(t)
	seedJoinRoster(t, "100", "200", "300")
	defer resetGameRegistry()
	old := mustCreateGame(t, "proxy", gameCreateRequest{Key: "old", MaxPlayers: 3})
	next := mustCreateGame(t, "proxy", gameCreateRequest{Key: "next", MaxPlayers: 3})
	seatGame(old.ID, "100")
	b, c := newGatewaySession("proxy"), newGatewaySession("proxy")
	b.subject, c.subject = "200", "300"
	if ok, _ := enqueueGameJoin(b, 2, old); !ok {
		t.Fatal("guest")
	}
	result := make(chan bool, 1)
	go func() { result <- reserveGameJoin(c, 3, next) }()
	waitForReservations(t, 2)
	leaveGame(old.ID, "100")
	select {
	case ok := <-result:
		if !ok || takePendingJoin().record != next {
			t.Fatal("wrong game")
		}
	case <-time.After(time.Second):
		t.Fatal("closed game blocked unrelated join")
	}
}

func reserveGameJoin(s *gatewaySession, characterID uint64, rec *gameRecord) bool {
	ok, admission := enqueueGameJoin(s, characterID, rec)
	return ok && admission.admitDirect()
}

func TestJoinReplyReplacement(t *testing.T) {
	testGameEnv(t)
	seedJoinRoster(t, "100")
	defer resetGameRegistry()
	rec := mustCreateGame(t, "proxy", gameCreateRequest{Key: "room", MaxPlayers: 3})
	s := newGatewaySession("proxy")
	s.subject = "100"
	join := func(token uint32) {
		t.Helper()
		if !handleD2RServices(s, d2rRequest(gameManagementHash, gameJoin, token, append(pbVarint(1, 1), pbBytes(2, []byte("room"))...))) {
			t.Fatal("request")
		}
	}
	join(11)
	join(12)
	frames := drain(s)
	if len(frames) != 2 {
		t.Fatal("missing response")
	}
	for i, b := range frames {
		h, ok := parseD2RHeader(b)
		if !ok || h.token != uint32(11+i) || (len(h.body) == 0) != (i == 0) {
			t.Fatal("wrong reply for superseded join")
		}
	}
	if takePendingJoin().record != rec {
		t.Fatal("retry lost")
	}
	join(13)
	a := (<-s.out).admission
	if !a.beginWrite() {
		t.Fatal("write")
	}
	join(14)
	if a.finishWrite(true) || !takePendingJoin().at.IsZero() {
		t.Fatal("obsolete completion published replacement")
	}
	select {
	case f := <-s.out:
		h, ok := parseD2RHeader(f.data)
		if !ok || h.token != 14 || len(h.body) > 0 || f.admission != nil {
			t.Fatal("retry admitted while obsolete reply still dialable")
		}
	case <-time.After(time.Second):
		t.Fatal("retry never resolved")
	}
	waitForReservations(t, 0)
}

func TestDelayedDialAfterPublishedCancel(t *testing.T) {
	testGameEnv(t)
	seedJoinRoster(t, "100", "200")
	synctest.Test(t, func(t *testing.T) {
		defer resetGameRegistry()
		rec := mustCreateGame(t, "proxy", gameCreateRequest{Key: "room", MaxPlayers: 2})
		a, b := newGatewaySession("proxy"), newGatewaySession("proxy")
		a.subject, b.subject = "100", "200"
		if !reserveGameJoin(a, 1, rec) {
			t.Fatal("host")
		}
		start := time.Now()
		time.Sleep(pendingJoinTTL - 3*time.Second)
		cancelSessionJoins(a.done)
		result := make(chan bool, 1)
		go func() { result <- reserveGameJoin(b, 2, rec) }()
		synctest.Wait()
		server, client := net.Pipe()
		defer client.Close()
		go serveGame(server)
		readN(t, client, 35)
		if _, err := client.Write(append([]byte{0x6d}, make([]byte, 12)...)); err != nil {
			t.Fatal(err)
		}
		client.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := client.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("delayed dial reached guest: %v", err)
		}
		if !<-result || time.Since(start) != pendingJoinTTL || takePendingJoin().subject != "200" {
			t.Fatal("wrong guest or promotion time")
		}
	})
}

func TestCancelledWriteFailureReleasesNextJoin(t *testing.T) {
	testGameEnv(t)
	seedJoinRoster(t, "100", "200")
	defer resetGameRegistry()
	rec := mustCreateGame(t, "proxy", gameCreateRequest{Key: "room", MaxPlayers: 2})
	a, b := newGatewaySession("proxy"), newGatewaySession("proxy")
	a.subject, b.subject = "100", "200"
	ok, first := enqueueGameJoin(a, 1, rec)
	if !ok || !first.beginWrite() {
		t.Fatal("begin")
	}
	cancelSessionJoins(a.done)
	ok, second := enqueueGameJoin(b, 2, rec)
	if !ok || second.wait == nil || second.beginWrite() {
		t.Fatal("promoted during unresolved write")
	}
	if first.finishWrite(false) || !second.admitDirect() || takePendingJoin().subject != "200" {
		t.Fatal("failed write blocked guest")
	}
}

func TestJoinLoadBarrier(t *testing.T) {
	for _, mode := range []string{"write-first", "ping-first", "abort", "stalled"} {
		t.Run(mode, func(t *testing.T) {
			testGameEnv(t)
			seedJoinRoster(t, "100", "200")
			synctest.Test(t, func(t *testing.T) {
				defer resetGameRegistry()
				rec := mustCreateGame(t, "proxy", gameCreateRequest{Key: "load", MaxPlayers: 2})
				a, b := newGatewaySession("proxy"), newGatewaySession("proxy")
				a.subject, b.subject = "100", "200"
				if !reserveGameJoin(a, 1, rec) {
					t.Fatal("host")
				}
				start := time.Now()
				host := claimPendingJoin(start, "")
				if host.subject != "100" {
					t.Fatal("missing host")
				}
				result := make(chan bool, 1)
				go func() { result <- reserveGameJoin(b, 2, rec) }()
				synctest.Wait()
				checkHeld := func() {
					t.Helper()
					select {
					case <-result:
						t.Fatal("guest released during load")
					default:
					}
					if !claimPendingJoin(time.Now(), "").at.IsZero() {
						t.Fatal("duplicate stole guest")
					}
				}
				checkHeld()
				switch mode {
				case "abort", "stalled":
					if mode == "abort" {
						host.load.abort()
					}
					if <-result {
						t.Fatal("guest admitted during incomplete load")
					}
					time.Sleep(pendingJoinTTL - 3*time.Second - time.Since(start))
					if !reserveGameJoin(b, 2, rec) || time.Since(start) != pendingJoinTTL {
						t.Fatal("wrong recovery window")
					}
					host.load.progress(true)
					host.load.progress(false)
					host.load.abort()
				default:
					host.load.progress(mode == "write-first")
					synctest.Wait()
					checkHeld()
					host.load.progress(mode != "write-first")
					if !<-result {
						t.Fatal("guest rejected after load")
					}
				}
				if takePendingJoin().subject != "200" {
					t.Fatal("guest lost")
				}
			})
		})
	}
}

// Run both ends of the game connection. An extra ping sent while the
// client is still draining the server's load burst must not unlock a seat.
func TestDuplicateDialDuringLoad(t *testing.T) {
	testGameEnv(t)
	seedJoinRoster(t, "100", "200")
	defer resetGameRegistry()
	rec := mustCreateGame(t, "proxy", gameCreateRequest{Key: "loading", MaxPlayers: 2})
	a, b := newGatewaySession("proxy"), newGatewaySession("proxy")
	a.subject, b.subject = "100", "200"
	if !reserveGameJoin(a, 1, rec) {
		t.Fatal("host")
	}
	server, client := net.Pipe()
	done := make(chan struct{})
	go func() { defer close(done); serveGame(server) }()
	defer func() { client.Close(); <-done }()
	client.SetDeadline(time.Now().Add(5 * time.Second))
	readN(t, client, 35)
	ping := append([]byte{0x6d}, make([]byte, 12)...)
	if _, err := client.Write(ping); err != nil {
		t.Fatal(err)
	}
	readN(t, client, 33)
	if _, err := client.Write(ping); err != nil {
		t.Fatal(err)
	}
	ok, next := enqueueGameJoin(b, 2, rec)
	if !ok || next.wait == nil {
		t.Fatal("released before load write")
	}
	extra, duplicate := net.Pipe()
	defer duplicate.Close()
	go serveGame(extra)
	duplicate.SetDeadline(time.Now().Add(2 * time.Second))
	readN(t, duplicate, 35)
	if _, err := duplicate.Write(ping); err != nil {
		t.Fatal(err)
	}
	if _, err := duplicate.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("duplicate reached guest: %v", err)
	}
	drained := make(chan struct{})
	go func() { defer close(drained); io.Copy(io.Discard, client) }()
	if !next.admitDirect() || takePendingJoin().subject != "200" {
		t.Fatal("guest lost")
	}
	client.Close()
	<-drained
}

func TestJoinLoadDeadline(t *testing.T) {
	for _, mode := range []string{"partial-heartbeat", "blocked-write", "complete"} {
		t.Run(mode, func(t *testing.T) {
			testGameEnv(t)
			seedJoinRoster(t, "100")
			synctest.Test(t, func(t *testing.T) {
				defer resetGameRegistry()
				rec := mustCreateGame(t, "proxy", gameCreateRequest{Key: "load", MaxPlayers: 2})
				a := newGatewaySession("proxy")
				a.subject = "100"
				if !reserveGameJoin(a, 1, rec) {
					t.Fatal("host")
				}
				time.Sleep(pendingJoinTTL - time.Second)
				server, client := net.Pipe()
				done := make(chan struct{})
				go func() { defer close(done); serveGame(server) }()
				defer func() { client.Close(); <-done }()
				readN(t, client, 35)
				ping := append([]byte{0x6d}, make([]byte, 12)...)
				if _, err := client.Write(ping); err != nil {
					t.Fatal(err)
				}
				readN(t, client, 33)
				if mode != "blocked-write" {
					go io.Copy(io.Discard, client)
				}
				synctest.Wait()
				time.Sleep(pendingJoinTTL - time.Second)
				if mode == "partial-heartbeat" {
					ping = ping[:5]
				}
				if _, err := client.Write(ping); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				key := characterKey{"100", 1}
				if _, busy := playingCharacters.Load(key); !busy {
					t.Fatal("lost seat before load deadline")
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				select {
				case <-done:
					if mode == "complete" {
						t.Fatal("closed healthy connection")
					}
				default:
					if mode != "complete" {
						t.Fatal("incomplete load still connected")
					}
					return
				}
				if _, busy := playingCharacters.Load(key); busy {
					t.Fatal("character still busy")
				}
				retry := mustCreateGame(t, "proxy", gameCreateRequest{Key: "retry", MaxPlayers: 2})
				if !reserveGameJoin(a, 1, retry) {
					t.Fatal("retry refused")
				}
			})
		})
	}
}

// A title can return to character selection without closing the game
// socket. The services session may close before or after the last ping.
func TestAbandonedGame(t *testing.T) {
	for _, mode := range []string{"silent", "partial", "active", "late-close", "gateway-live"} {
		t.Run(mode, func(t *testing.T) {
			testGameEnv(t)
			seedJoinRoster(t, "100")
			synctest.Test(t, func(t *testing.T) {
				defer resetGameRegistry()
				rec := mustCreateGame(t, "proxy", gameCreateRequest{Key: "playing", MaxPlayers: 2})
				owner := newGatewaySession("proxy")
				owner.subject = "100"
				if !reserveGameJoin(owner, 1, rec) {
					t.Fatal("join refused")
				}
				server, client := net.Pipe()
				done := make(chan struct{})
				go func() { defer close(done); serveGame(server) }()
				defer func() { client.Close(); <-done }()
				readN(t, client, 35)
				ping := append([]byte{0x6d}, make([]byte, 12)...)
				send := func(b []byte) {
					t.Helper()
					if _, err := client.Write(b); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
				}
				client.SetReadDeadline(time.Time{})
				go io.Copy(io.Discard, client)
				send(ping)
				send(ping)
				key := characterKey{"100", 1}
				check := func(busy bool) {
					t.Helper()
					synctest.Wait()
					if _, held := playingCharacters.Load(key); held != busy {
						t.Fatalf("character busy=%t, want %t", held, busy)
					}
				}
				if mode == "late-close" {
					time.Sleep(49 * time.Second)
					check(true)
					close(owner.done)
				} else {
					limit := 30 * time.Second
					if mode == "gateway-live" {
						limit = 2 * time.Minute
					} else {
						time.Sleep(5 * time.Second)
						close(owner.done)
						synctest.Wait()
						limit -= 5 * time.Second
					}
					if mode == "active" {
						for range 9 {
							time.Sleep(15 * time.Second)
							send(ping)
							check(true)
						}
						limit = 30 * time.Second
					}
					time.Sleep(limit - time.Second)
					if mode == "partial" {
						send(ping[:5])
					}
					check(true)
					time.Sleep(time.Second)
				}
				check(false)
				select {
				case <-done:
				default:
					t.Fatal("abandoned connection still open")
				}
				// The title can reconnect and go directly to GameJoin without
				// refreshing the roster or sending UseCharacter.
				next := newGatewaySession("proxy")
				d2rCall(t, next, d2rServicesHash, d2rAuthSession, pbBytes(1, []byte(d2rSessionToken("100"))))
				retry := createGameAs(t, next, "playing", "", 2)
				if _, ok := handleGameRPC(next, d2rHeader{method: gameJoin, body: encodeGameJoin("playing", "")}); !ok {
					t.Fatal("character could not rejoin")
				}
				if j := takePendingJoin(); j.subject != "100" || j.char.ID != 1 || j.gameID != retry {
					t.Fatal("rejoin lost the selected character")
				}
			})
		})
	}
}

func TestCreatorGoneBeforeSeat(t *testing.T) {
	testGameEnv(t)
	seedJoinRoster(t, "100", "200")
	defer resetGameRegistry()
	owner, guest := newGatewaySession("proxy"), newGatewaySession("proxy")
	owner.subject, guest.subject = "100", "200"
	createGameAs(t, owner, "abandoned", "", 2)
	if !reserveGameJoin(guest, 2, owner.createdGame) {
		t.Fatal("guest")
	}
	// The reader has marked the connection closed but its deferred
	// cleanup has not acquired pendingMu yet.
	close(owner.done)
	if j := takePendingJoin(); j.record != nil {
		t.Fatal("admitted into an abandoned game")
	}
	owner.releaseLobby()
}
