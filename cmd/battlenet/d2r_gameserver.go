package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"openpak/battlenet/redact"
)

// The Diablo II game-server transport. After GameJoin the title dials field 1 on
// TCP 443 with its own OpenSSL (trust = the IPS-patched bundle, i.e. the OpenPak
// CA; see tools/d2r-trust) and expects the game server to speak first. Traefik
// terminates TLS for d2gs.battle.net and splices the clear stream here.
//
// Wire facts (docs/d2r-protocol.md "CORRECTION 2026-09-30"): server `AF 00`;
// client `6D` ping (13 bytes); server `8F` pong (33 bytes) and in-game UPD
// packets: `01` game flags, `00` loading, `03` load act, `07` add rooms, `59`
// assign player (71 bytes), `0B` set local player, `1E/1F` stats, `04` load
// complete, followed by world units/NPCs/monsters, roster (5B), party (4F/8B-8D),
// shouts (3D->2C), skills/combat/warps/loot via d2engine.

const (
	d2gsFlagBase      = 0x4
	d2gsFlagExpansion = 0x100000
)

func gameServer(ctx context.Context, addr string) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("game server on %s: %v", addr, err)
		return
	}
	log.Printf("game server on %s (d2gs.battle.net)", addr)
	context.AfterFunc(ctx, func() { _ = listener.Close() })
	acceptGames(listener)
}

func gameServerTLS(ctx context.Context, addr, certFile, keyFile string) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		log.Printf("game server TLS on %s: %v", addr, err)
		return
	}
	listener, err := tls.Listen("tcp", addr, &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
		MaxVersion:   tls.VersionTLS12,
	})
	if err != nil {
		log.Printf("game server TLS on %s: %v", addr, err)
		return
	}
	log.Printf("game server TLS on %s", addr)
	context.AfterFunc(ctx, func() { _ = listener.Close() })
	acceptGames(listener)
}

func acceptGames(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("D2GS accept: %v", err)
			continue
		}
		go serveGameAt(conn, time.Now())
	}
}

// serveGameAt walks one connection through the handshake, join burst, and live gameplay loop.
func serveGameAt(conn net.Conn, accepted time.Time) {
	defer conn.Close()
	remote := redact.Tag(conn.RemoteAddr().String())
	log.Printf("D2GS %s connected", remote)
	_ = conn.SetDeadline(time.Now().Add(2 * time.Minute))

	// Unrequested pong right after AF 00 clears the update build's initial
	// heartbeat tick before the first 6D arrives.
	if _, err := conn.Write(append([]byte{0xAF, 0x00}, pong(nil)...)); err != nil {
		return
	}

	// Keep probes and incomplete connections out of the pending character queue.
	// Peek the entire opening before claiming the reservation.
	r := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(pendingJoinTTL))
	first, err := r.Peek(1)
	if err != nil {
		return
	}
	offset := 0
	if first[0] == 0x68 {
		offset = clientPacketSizes[0x68]
	}
	header, err := r.Peek(offset + 1)
	if err != nil || header[offset] != 0x6d {
		return
	}
	opening, err := r.Peek(offset + clientPacketSizes[0x6d])
	if err != nil {
		return
	}
	var name string
	if offset != 0 {
		field := opening[24:offset]
		end := bytes.IndexByte(field, 0)
		if end <= 0 {
			return
		}
		name = string(field[:end])
	}
	heartbeatAt := time.Now()
	join := claimPendingJoin(accepted, name)
	if join.at.IsZero() {
		return
	}
	// Capacity was claimed atomically with the reservation.
	defer leaveGame(join.gameID, join.subject)
	// Per-packet idle deadlines can be extended by unrelated traffic.
	// Bound both directions until the load has completed on both sides.
	join.load.timeout = time.AfterFunc(time.Until(join.load.deadline), func() {
		_ = conn.Close()
	})
	defer join.load.timeout.Stop()
	defer join.load.abort()
	// No player writer exists yet. Echo the validated tick before waiting
	// for world setup, without advancing the load barrier.
	_ = conn.SetWriteDeadline(time.Now().Add(pendingJoinTTL))
	if _, err := conn.Write(pong(opening[offset:])); err != nil {
		return
	}
	setupAt := time.Now()
	player, engJoin, ok := joinWorld(join, conn)
	if !ok {
		log.Printf("D2GS %s: game %d is full", remote, join.gameID)
		return
	}
	defer player.leave()
	log.Printf("D2GS %s: join timings accept_to_ping_ms=%d ping_to_reply_ms=%d world_ms=%d",
		remote, heartbeatAt.Sub(accepted).Milliseconds(), setupAt.Sub(heartbeatAt).Milliseconds(), time.Since(setupAt).Milliseconds())

	// Consume exactly the optional logon and the heartbeat already echoed.
	// Keep any following packets buffered for the live reader.
	if _, err := r.Discard(len(opening)); err != nil {
		return
	}
	if engJoin != nil {
		join.load.sendBurst(player, engJoin.initialUPD)
		engJoin.initialUPD = nil
		player.enterTown()
		log.Printf("D2GS %s: engine join burst sent (player %d, class %d, edition %d, game %d, seed %#x, act %d, area %d, rooms %d)",
			remote, player.id, join.class, join.edition, join.gameID, engJoin.Seed, engJoin.Act, engJoin.LevelID, len(engJoin.Rooms))
	} else {
		join.load.sendBurst(player, append(joinBurst(player.id, join.class, player.name, player.char, join.flags()), assignNPCs()...))
		player.enterTown()
		log.Printf("D2GS %s: join burst sent (player %d, class %d, edition %d, game %d, seed %#x, area %d)",
			remote, player.id, join.class, join.edition, join.gameID, townSeed, townArea)
	}

	// The socket reader owns control traffic. Keep game mutations serial,
	// with bounded read-ahead while a save or engine command is waiting.
	// Allow two 5-second heartbeat intervals of 25 Hz movement plus
	// intervening actions. Large unhandled messages bypass this queue.
	commands := make(chan []byte, 512)
	var readerWait time.Duration
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The Switch client can enter a game without calling UseCharacter.
		preferCharacter(join.subject, join.charID, false)
		if !player.runCommands(commands, engJoin != nil, remote) {
			_ = conn.Close()
		}
	}()
	defer func() {
		close(commands)
		<-done // finish accepted commands before the final checkpoint
	}()
	waitingForActivity := true
	beginPacket := gameReadWindow(conn, join.owner, done)

	for {
		// Inbound traffic must not extend a stuck outbound write.
		beginPacket()
		id, err := r.ReadByte()
		if err != nil {
			log.Printf("D2GS %s closed: %s last_ping_ms=%d reader_wait_ms=%d commands=%d updates=%d", remote, redact.Err(err), time.Since(heartbeatAt).Milliseconds(), readerWait.Milliseconds(), len(commands), len(player.out))
			return
		}
		hdr := make([]byte, 0x19)
		hdr[0] = id
		total, need, ok := clientPacketLen(id, hdr)
		if ok && need > 1 {
			if _, err := io.ReadFull(r, hdr[1:need]); err != nil {
				log.Printf("D2GS %s: short header %#x: %s", remote, id, redact.Err(err))
				return
			}
			total, need, ok = clientPacketLen(id, hdr)
		}
		if !ok {
			rest, _ := r.Peek(r.Buffered())
			log.Printf("D2GS %s: unknown packet %#x, %d bytes buffered after it", remote, id, len(rest))
			if traceBodies {
				log.Printf("D2GS %s: unknown packet rest: %x", remote, rest)
			}
			// An unframed command has no safe resynchronization boundary.
			return
		}
		pkt := make([]byte, total)
		copy(pkt, hdr[:need])
		if _, err := io.ReadFull(r, pkt[need:]); err != nil {
			log.Printf("D2GS %s: short packet %#x: %s", remote, id, redact.Err(err))
			return
		}
		if waitingForActivity && (id == 0x6B || id == 0x6D) {
			join.load.progress(false)
			waitingForActivity = false
		}
		switch id {
		case 0x6D:
			now := time.Now()
			select {
			case player.pongs <- heartbeatReply{pong(pkt), now}:
			default:
				log.Printf("D2GS %s: heartbeat queue full, closing", remote)
				return
			}
			log.Printf("D2GS %s: ping tick=%d gap_ms=%d reader_wait_ms=%d commands=%d updates=%d", remote, binary.LittleEndian.Uint32(pkt[1:5]), now.Sub(heartbeatAt).Milliseconds(), readerWait.Milliseconds(), len(commands), len(player.out))
			heartbeatAt, readerWait = now, 0
		case 0x2b, 0x2c:
			// The two 16-bit length frames have no gameplay handler. Avoid
			// retaining up to 64 KiB each while a character save is blocked.
			log.Printf("D2GS %s: client packet %#x (%d bytes)", remote, id, len(pkt)-1)
		case 0x49, 0x4A, 0x4C, 0x4D, 0x6F:
			// Notifications without game mutations or replies need no worker.
		case 0x68:
			log.Printf("D2GS %s: received optional logon", remote)
		case 0x6B:
			log.Printf("D2GS %s: client reports loaded", remote)
		case 0x69:
			log.Printf("D2GS %s: client left the game", remote)
			return
		default:
			start := time.Now()
			select {
			case commands <- pkt:
				readerWait += time.Since(start)
			case <-done:
				return
			}
		}
	}
}

// A client that returns to the roster may leave its game socket open.
// Once its services session is gone, allow six missed five-second pings.
// Keep the full idle window while services are connected. Only a complete
// packet starts another window, including after the services socket closes.
func gameReadWindow(conn net.Conn, owner, done <-chan struct{}) func() {
	var mu sync.Mutex
	start := time.Now()
	idle := 2 * time.Minute
	if owner != nil {
		go func() {
			select {
			case <-done:
				return
			case <-owner:
			}
			// Tighten an already blocked read without restarting its clock
			// or racing a new packet that just renewed the deadline.
			mu.Lock()
			defer mu.Unlock()
			idle = 30 * time.Second
			_ = conn.SetReadDeadline(start.Add(idle))
		}()
	}
	return func() {
		mu.Lock()
		defer mu.Unlock()
		start = time.Now()
		_ = conn.SetReadDeadline(start.Add(idle))
	}
}

// A failed inventory transfer ends the session without executing any
// subsequent commands against a character that could not be saved.
func (player *gsPlayer) runCommands(commands <-chan []byte, engineBacked bool, remote string) bool {
	var reported [256]bool
	for pkt := range commands {
		id := pkt[0]
		worldsMu.Lock()
		dead := player.dead
		hardcore := player.char.Flags&4 != 0
		worldsMu.Unlock()
		if dead && id != 0x3f {
			continue
		}
		if player.stash != nil && !reported[id] {
			reported[id] = true
			if layout := player.stash.transferLayout(pkt); layout != "" {
				log.Printf("D2GS shared controls: %s", layout)
			}
		}
		switch id {
		case 0x2F: // reached an NPC: open its dialog and heal in town
			npc := binary.LittleEndian.Uint32(pkt[1:5])
			log.Printf("D2GS %s: talk to npc %d", remote, npc)
			worldsMu.Lock()
			c := player.char
			worldsMu.Unlock()
			if engineBacked {
				if raw := translateC2SUPDTo114d(pkt); len(raw) > 0 {
					engineClientCmd(player.world.gameID, player.connID, raw)
				}
			} else {
				player.send(npcDialog(npc, c.clientQuests()))
				player.send(buildCharacterStats(c))
			}
		case 0x42:
			player.analogMove(pkt)
		case 0x01, 0x03:
			player.walkTo(pkt)
		case 0x02, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10, 0x11,
			0x1b, 0x1e, 0x5a, 0x4e, 0x50, 0x51, 0x5b, 0x5d, 0x5e, 0x13, 0x43, 0x19, 0x1d, 0x57, 0x16, 0x17, 0x5C, 0x18, 0x1A, 0x1C, 0x20, 0x23, 0x24, 0x25, 0x53, 0x26, 0x27, 0x47, 0x21, 0x28, 0x29, 0x2a, 0x2e, 0x30, 0x32, 0x33, 0x35, 0x36, 0x37, 0x38, 0x40, 0x54, 0x56, 0x58, 0x62:
			if engineBacked {
				if raw := translateC2SUPDTo114d(pkt); len(raw) > 0 {
					if isGroundDrop(raw) || (player.stash != nil && (raw[0] == 0x27 || raw[0] == 0x18 || isStashBeltMove(raw) || isStashEquip(raw))) {
						if !player.transferInventory(raw) {
							return false
						}
						break
					}
					engineClientCmd(player.world.gameID, player.connID, raw)
					switch raw[0] {
					case 0x1b, 0x1e, 0x5a, 0x4e, 0x50, 0x51, 0x5b, 0x5d, 0x5e, 0x53, 0x1d, 0x54, 0x56, 0x57, 0x58, 0x16, 0x18, 0x1a, 0x1c, 0x20, 0x24, 0x26, 0x27, 0x21, 0x28, 0x29, 0x2a, 0x2e, 0x32, 0x33, 0x35, 0x36, 0x62:
						// Keep the socket worker free for movement. Drops
						// and shared transfers above still wait for commit.
						player.queueTickSave(tickSave{inventory: true})
					}
				}
			}
		case 0x45, 0x46, 0x55:
			if engineBacked && player.stash != nil {
				if raw := translateC2SUPDTo114d(pkt); raw != nil && !player.transferInventory(raw) {
					return false
				}
			}
		case 0x4B:
			if engineBacked {
				dest := binary.LittleEndian.Uint32(pkt[1:5])
				if dest <= 136 && player.takeWaypoint(uint16(dest)) {
					engineClientWarp(player.world.gameID, player.connID, uint16(dest))
				}
			}
		case 0x41: // operate object (waypoint, stash, shrine, chest, door)
			objID := binary.LittleEndian.Uint32(pkt[1:5])
			if engineBacked {
				if raw := translateC2SUPDTo114d(pkt); len(raw) > 0 {
					engineClientCmd(player.world.gameID, player.connID, raw)
				}
			} else {
				player.send(buildWaypointMenu63(objID, player.char.Waypoints))
			}
		case 0x3A: // allocate stat point
			player.handleStatAlloc(pkt)
		case 0x3B: // allocate skill point (3B | u16 skillId | u16 pad)
			if len(pkt) >= 3 {
				skillID := binary.LittleEndian.Uint16(pkt[1:3])
				// A preceding Book of Skill can supply this point.
				// learnSkill checks the cached rank and unspent balance.
				player.waitForTickSaves()
				player.learnSkill(skillID, engineBacked)
			}
		case 0x3C: // select active skill
			if len(pkt) >= 9 {
				skillID := binary.LittleEndian.Uint16(pkt[1:3])
				hand := pkt[4]
				// The engine validates both learned ranks and item-owned skills.
				if engineBacked {
					if raw := translateC2SUPDTo114d(pkt); len(raw) > 0 {
						engineClientCmd(player.world.gameID, player.connID, raw)
					}
				} else {
					worldsMu.Lock()
					known := skillID < 6 || player.char.Skills[skillID] != 0
					worldsMu.Unlock()
					if known {
						player.send(buildActiveSkill23(player.id, hand, skillID))
					}
				}
			}
		case 0x3D: // emote wheel shout
			player.handleShout(pkt)
		case 0x3E: // quest log opened
			worldsMu.Lock()
			q := player.char.clientQuests()
			worldsMu.Unlock()
			player.send(buildQuestUpdate28(q))
		case 0x3F: // resurrect
			if dead && !hardcore {
				player.returnAfterDeath()
			}
		case 0x4F: // party action (invite/cancel/accept/leave)
			player.handlePartyAction(pkt)
		default:
			if traceBodies {
				log.Printf("D2GS %s: client packet %#x %x", remote, id, pkt[1:])
			} else {
				log.Printf("D2GS %s: client packet %#x (%d bytes)", remote, id, len(pkt)-1)
			}
		}
	}
	return true
}

// clientPacketSizes: lengths including the id byte, for the UPDATE build
// (docs/d2r-protocol.md / c2s-packets.md).
var clientPacketSizes = map[byte]int{
	0x01: 210, 0x02: 214, 0x03: 210, 0x04: 214, 0x05: 5, 0x06: 9, 0x07: 9, 0x08: 210, 0x09: 214,
	0x0A: 214, 0x0B: 5, 0x0C: 5, 0x0D: 9, 0x0E: 9, 0x0F: 210, 0x10: 214, 0x11: 214, 0x12: 9,
	0x13: 9, 0x16: 17, 0x17: 5, 0x18: 17, 0x19: 17, 0x1A: 9, 0x1B: 13, 0x1C: 9, 0x1D: 13, 0x1E: 21,
	0x21: 21, 0x23: 9, 0x24: 24, 0x25: 13, 0x26: 36, 0x27: 17, 0x28: 21, 0x29: 21, 0x2A: 21, 0x2D: 9,
	0x2E: 21, 0x2F: 5, 0x30: 5, 0x31: 8, 0x32: 24, 0x33: 24, 0x34: 21, 0x35: 16, 0x36: 17,
	0x37: 9, 0x38: 9, 0x39: 5, 0x3A: 5, 0x3B: 5, 0x3C: 9, 0x3D: 3, 0x3E: 1, 0x3F: 1, 0x40: 5,
	0x41: 13, 0x42: 7, 0x43: 9, 0x44: 5, 0x45: 13, 0x46: 13, 0x47: 9, 0x49: 1, 0x4A: 1, 0x4B: 5, 0x4C: 3, 0x4D: 5,
	0x4F: 6, 0x50: 30, 0x51: 17, 0x52: 13, 0x53: 21, 0x54: 21, 0x55: 29, 0x56: 21, 0x57: 29,
	0x58: 21, 0x5A: 37, 0x5B: 25, 0x5C: 17, 0x5D: 98, 0x5E: 33, 0x5F: 25, 0x62: 5, 0x63: 25, 0x65: 13,
	0x68: 85, 0x69: 1, 0x6B: 1, 0x6D: 13, 0x6F: 5,
}

// clientPacketLen returns the total length of a client packet given its id and
// the bytes already read after it (headerNeeded bytes), for the ids whose
// length depends on a count in the header. ok=false means unknown id.
func clientPacketLen(id byte, hdr []byte) (total, headerNeeded int, ok bool) {
	switch id {
	case 0x20:
		return 5*int(hdr[7]) + 13, 8, true
	case 0x22:
		return 7*int(hdr[9]) + 17, 10, true
	case 0x2B, 0x2C:
		return int(binary.LittleEndian.Uint16(hdr[1:3])) + 3, 3, true
	case 0x4E:
		return 5*int(hdr[6]) + 12, 7, true
	case 0x60:
		return 7*int(hdr[0x18]) + 32, 0x19, true
	case 0x61:
		return int(hdr[2]) + 3, 3, true
	}
	if n, ok := clientPacketSizes[id]; ok {
		return n, 1, true
	}
	return 0, 0, false
}

// Act I townsfolk (monstats hcIdx: akara 148, gheed 147, kashya 150, charsi 154,
// warriv 155) used in built-in fallback mode when BATTLENET_D2_DATA_DIR is unset.
type townNPC struct {
	id     uint32
	code   uint16
	dx, dy int
}

var townNPCs = []townNPC{
	{0x101, 148, 30, -20},  // Akara
	{0x102, 150, -30, -20}, // Kashya
	{0x103, 154, 30, 20},   // Charsi
	{0x104, 147, -30, 20},  // Gheed
	{0x105, 155, 0, 40},    // Warriv
}

func assignNPCs() []byte {
	var out []byte
	for _, n := range townNPCs {
		p := make([]byte, 14)
		p[0] = 0xAC
		binary.LittleEndian.PutUint32(p[1:5], n.id)
		binary.LittleEndian.PutUint16(p[5:7], n.code)
		binary.LittleEndian.PutUint16(p[7:9], uint16(spawnX+n.dx))
		binary.LittleEndian.PutUint16(p[9:11], uint16(spawnY+n.dy))
		p[11] = 100
		p[12] = 0x0e
		p[13] = 0x01 // mode 1 = neutral
		out = append(out, p...)
	}
	return out
}

// npcDialog opens the NPC dialog panel (27 message list + 28 quest blob).
func npcDialog(npcID uint32, quests [96]byte) []byte {
	msgs := make([]byte, 40)
	msgs[0] = 0x27
	msgs[1] = 1
	binary.LittleEndian.PutUint32(msgs[2:6], npcID)
	p := make([]byte, 103)
	p[0] = 0x28
	p[1] = 1
	binary.LittleEndian.PutUint32(p[2:6], npcID)
	copy(p[7:103], quests[:])
	return append(msgs, p...)
}

type pendingJoin struct {
	load       *joinLoad
	record     *gameRecord
	owner      <-chan struct{} // services connection that requested the seat
	expiry     *time.Timer
	wake       chan struct{} // only the head can publish a GameJoin response
	name       string
	class      byte
	edition    byte // 1 classic, 2 expansion, 3 RotW
	difficulty byte // 0 Normal, 1 Nightmare, 2 Hell
	ladder     byte // 0 non-ladder, 1 ladder
	gameID     uint32
	charID     uint64
	char       d2rCharacter
	subject    string
	at         time.Time
}

const pendingJoinTTL = 30 * time.Second

var (
	pendingMu    sync.Mutex
	pendingJoins []pendingJoin
	// A withdrawn reply may still reach the client. Never advertise another
	// seat until the write outcome and any unconsumed dial window are known.
	joinWriter  *gameAdmission
	loadingJoin *joinLoad
	joinResume  time.Time
)

// A claimed socket can still fail while loading. Keep the listener
// unadvertised until the complete join burst has been written AND a
// subsequent heartbeat or load report arrives. Both orders are possible.
// Protected by pendingMu. The original dial window bounds a failed load.
type joinLoad struct {
	burst           atomic.Pointer[byte] // exact queued buffer, shared with the writer
	until, deadline time.Time
	timeout         *time.Timer
	written, active bool
}

func (l *joinLoad) sendBurst(player *gsPlayer, b []byte) {
	l.burst.Store(&b[0])
	player.send(b)
}

func (l *joinLoad) progress(written bool) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	if loadingJoin != l {
		return
	}
	if written {
		l.written = true
	} else {
		l.active = true
	}
	if l.written && l.active {
		if l.timeout != nil {
			l.timeout.Stop()
		}
		loadingJoin = nil
		joinResume = time.Time{}
		if len(pendingJoins) > 0 {
			wakeJoinLocked(pendingJoins[0])
		}
	}
}

func (l *joinLoad) abort() {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	if loadingJoin != l {
		return
	}
	loadingJoin = nil
	l.burst.Store(nil)
	joinResume = l.until
	if len(pendingJoins) > 0 {
		wakeJoinLocked(pendingJoins[0])
	}
}

func (join pendingJoin) flags() []byte {
	flags := make([]byte, 8)
	flags[0] = 0x01
	flags[1] = join.difficulty
	gameFlags := uint32(d2gsFlagBase)
	if join.edition >= 2 {
		gameFlags |= d2gsFlagExpansion
	}
	if join.difficulty > 0 {
		gameFlags |= uint32(join.difficulty) << 11
	}
	binary.LittleEndian.PutUint32(flags[2:6], gameFlags)
	flags[6] = join.edition
	flags[7] = join.ladder
	return flags
}

func newPendingJoin(subject string, characterID uint64, gameID uint32, difficulty byte) pendingJoin {
	j := pendingJoin{
		edition:    1,
		difficulty: difficulty,
		gameID:     gameID,
		charID:     characterID,
		subject:    subject,
		at:         time.Now(),
	}
	if c, ok := findCharacter(subject, characterID); ok {
		c = c.withDefaults()
		j.name, j.class, j.char = c.Name, byte(c.Class), c
		if c.Field4 == 2 || c.Flags&0x20 != 0 {
			j.edition = 2
		}
		if c.runtimeFlags()&0x40 != 0 {
			j.ladder = 1
		}
	}
	return j
}

type gameAdmission struct {
	key  chan struct{}
	wait func() bool
}

// The heartbeat has no verified account ID. Advertise only the head of the queue.
// Enqueue synchronously to preserve request order. Only the wait for an
// earlier dial runs off the services reader, which must keep reading cancels.
func enqueueGameJoin(s *gatewaySession, characterID uint64, rec *gameRecord) (bool, *gameAdmission) {
	j := newPendingJoin(s.subject, characterID, rec.ID, byte(rec.Difficulty))
	if j.char.ID == 0 || j.char.fallen() || rec.Difficulty > 2 || (s.gameVersion != "" && rec.Version != "" && s.gameVersion != rec.Version) {
		return false, nil
	}
	j.record = rec
	j.owner = s.done
	j.wake = make(chan struct{}, 1)
	j.at = time.Time{}
	deadline := time.Now().Add(8 * time.Second)
	pendingMu.Lock()
	for i := len(pendingJoins) - 1; i >= 0; i-- {
		old := pendingJoins[i]
		if (j.owner != nil && old.owner == j.owner) || (old.subject == j.subject && old.charID == characterID) {
			removePendingLocked(i)
		}
	}
	pendingJoins = append(pendingJoins, j)
	first := len(pendingJoins) == 1 && joinWriter == nil && !time.Now().Before(joinResume)
	pendingMu.Unlock()
	wait := func() bool { return awaitGameJoin(j, deadline) }
	if first {
		return wait(), &gameAdmission{key: j.wake}
	}
	return true, &gameAdmission{key: j.wake, wait: wait}
}

func cancelSessionJoins(done <-chan struct{}) {
	if done == nil {
		return
	}
	pendingMu.Lock()
	defer pendingMu.Unlock()
	cancelSessionJoinsLocked(done)
}

func cancelSessionJoinsLocked(done <-chan struct{}) {
	for i := len(pendingJoins) - 1; i >= 0; i-- {
		if pendingJoins[i].owner == done {
			removePendingLocked(i)
		}
	}
}

func cancelCharacterJoins(subject string, id uint64, classicOnly bool) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	for i := len(pendingJoins) - 1; i >= 0; i-- {
		j := pendingJoins[i]
		if j.subject == subject && j.charID == id && (!classicOnly || j.edition == 1) {
			removePendingLocked(i)
		}
	}
}

func awaitGameJoin(j pendingJoin, deadline time.Time) bool {
	pendingMu.Lock()
	for {
		now := time.Now()
		if len(pendingJoins) > 0 && !pendingJoins[0].at.IsZero() && !now.Before(pendingJoins[0].at.Add(pendingJoinTTL)) {
			removePendingLocked(0)
		}
		index := -1
		for i, queued := range pendingJoins {
			if queued.wake == j.wake {
				index = i
				break
			}
		}
		if index < 0 {
			pendingMu.Unlock()
			return false
		}
		// Do not make a client wait for a window beyond its RPC deadline.
		// A load can finish early. A withdrawn or failed dial cannot.
		if loadingJoin != nil && !now.Before(joinResume) {
			loadingJoin = nil
		}
		cancelled := !now.Before(deadline) || (loadingJoin == nil && !joinResume.Before(deadline))
		select {
		case <-j.owner:
			cancelled = true
		default:
		}
		if cancelled || (index == 0 && joinWriter == nil && !now.Before(joinResume)) {
			ok := !cancelled && canSeatReservation(j, false)
			if ok {
				armJoinExpiryLocked(8 * time.Second)
			} else {
				removePendingLocked(index)
			}
			pendingMu.Unlock()
			return ok
		}
		until := deadline
		if index == 0 && now.Before(joinResume) && joinResume.Before(until) {
			until = joinResume
		}
		if at := pendingJoins[0].at; !at.IsZero() && at.Add(pendingJoinTTL).Before(until) {
			until = at.Add(pendingJoinTTL)
		}
		pendingMu.Unlock()
		timer := time.NewTimer(time.Until(until))
		select {
		case <-j.wake:
		case <-timer.C:
		case <-j.owner:
		}
		timer.Stop()
		pendingMu.Lock()
	}
}

// A stopped timer may already be waiting for pendingMu. Match both the
// reservation and the timer so delivery gets its full connection window.
func armJoinExpiryLocked(ttl time.Duration) {
	head := &pendingJoins[0]
	key := head.wake
	var timer *time.Timer
	timer = time.AfterFunc(ttl, func() {
		pendingMu.Lock()
		defer pendingMu.Unlock()
		if len(pendingJoins) > 0 && pendingJoins[0].wake == key && pendingJoins[0].expiry == timer {
			removePendingLocked(0)
		}
	})
	head.expiry = timer
}

// Check the exact reservation before writing and again on completion.
// Never hold the queue lock over socket I/O.
func (a *gameAdmission) currentLocked() bool {
	if len(pendingJoins) == 0 || pendingJoins[0].wake != a.key || !pendingJoins[0].at.IsZero() {
		return false
	}
	select {
	case <-pendingJoins[0].owner:
		removePendingLocked(0)
		return false
	default:
	}
	return true
}

func (a *gameAdmission) beginWrite() bool {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	if joinWriter != nil || time.Now().Before(joinResume) || !a.currentLocked() {
		return false
	}
	head := &pendingJoins[0]
	if head.expiry == nil {
		return false
	}
	if !head.expiry.Stop() {
		removePendingLocked(0)
		return false
	}
	joinWriter = a
	head.expiry = nil // the socket write deadline now bounds delivery
	return true
}

func (a *gameAdmission) finishWrite(success bool) bool {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	if joinWriter != a {
		return false
	}
	joinWriter = nil
	if !a.currentLocked() {
		// Cancellation can race with a completed WebSocket write.
		if success {
			joinResume = time.Now().Add(pendingJoinTTL)
		}
		if len(pendingJoins) > 0 {
			wakeJoinLocked(pendingJoins[0])
		}
		return false
	}
	if !success {
		removePendingLocked(0)
		return false
	}
	pendingJoins[0].at = time.Now()
	armJoinExpiryLocked(pendingJoinTTL)
	return true
}

func (a *gameAdmission) admitDirect() bool {
	return (a.wait == nil || a.wait()) && a.beginWrite() && a.finishWrite(true)
}

func wakeJoinLocked(j pendingJoin) {
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

func removePendingLocked(i int) {
	if at := pendingJoins[i].at; !at.IsZero() && at.Add(pendingJoinTTL).After(joinResume) {
		joinResume = at.Add(pendingJoinTTL)
	}
	if timer := pendingJoins[i].expiry; timer != nil {
		timer.Stop()
	}
	wakeJoinLocked(pendingJoins[i])
	copy(pendingJoins[i:], pendingJoins[i+1:])
	pendingJoins[len(pendingJoins)-1] = pendingJoin{}
	pendingJoins = pendingJoins[:len(pendingJoins)-1]
	if i == 0 && len(pendingJoins) > 0 {
		wakeJoinLocked(pendingJoins[0])
	}
}

func claimPendingJoin(accepted time.Time, name string) pendingJoin {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	if len(pendingJoins) == 0 {
		return pendingJoin{}
	}
	j := pendingJoins[0]
	// A socket already open before a reservation was advertised can never
	// consume it, even if its heartbeat finishes after another socket's.
	// An optional logon can disprove a match. It cannot prove ownership.
	if j.at.IsZero() || accepted.Before(j.at) || (name != "" && name != j.name) {
		return pendingJoin{}
	}
	// Preserve the original window even if the seat was withdrawn or
	// became invalid between the response and the first heartbeat.
	removePendingLocked(0)
	select {
	case <-j.owner:
		return pendingJoin{}
	default:
	}
	if !time.Now().Before(j.at.Add(pendingJoinTTL)) || !canSeatReservation(j, true) {
		return pendingJoin{}
	}
	j.load = &joinLoad{until: j.at.Add(pendingJoinTTL), deadline: time.Now().Add(pendingJoinTTL)}
	loadingJoin = j.load
	// A dial just before expiry still needs a full loading interval.
	joinResume = j.load.deadline
	return j
}

// Known (seed, spawn) pair for Act I Rogue Encampment used in fallback mode.
const (
	townSeed  = 0x01403123
	townSeed2 = 0x4D4FF68B
	townArea  = 1
	spawnX    = 5653
	spawnY    = 5523
)

var revealCells = [][2]uint16{
	{0x460, 0x448}, {0x468, 0x448}, {0x470, 0x448},
	{0x460, 0x450}, {0x468, 0x450}, {0x470, 0x450},
	{0x460, 0x458}, {0x468, 0x458}, {0x470, 0x458},
}

// engineJoinBurst builds the UPD join burst from a d2engine ClientJoined result:
// 01 flags, 00 loading, 03 load act (real seed + act + level), 07 add rooms for
// EVERY room generated by DRLG, 59 assign player (71B), 0B set local player,
// full persisted stats, 04 load complete.
func engineJoinBurst(p *gsPlayer, ej *engineJoinResult, flags []byte) []byte {
	idle := pong(nil)
	out := append(append([]byte{}, flags[:8]...), 0x00)
	out = append(out, idle...)
	act := make([]byte, 12)
	act[0] = 0x03
	act[1] = ej.Act
	binary.LittleEndian.PutUint32(act[2:6], ej.Seed)
	binary.LittleEndian.PutUint16(act[6:8], townLevelForAct(ej.Act))
	binary.LittleEndian.PutUint32(act[8:12], townSeed2)
	out = append(out, act...)
	out = append(out, idle...)
	for _, rm := range p.selectInitialRooms(ej.Rooms, ej.X, ej.Y) {
		out = append(out, buildAddRoom07(rm.TileX, rm.TileY, rm.Area)...)
	}
	out = append(out, idle...)
	out = append(out, assignPlayer(p.id, p.class, p.name, ej.X, ej.Y)...)
	out = append(out, idle...)
	local := make([]byte, 6)
	local[0] = 0x0B
	binary.LittleEndian.PutUint32(local[2:6], p.id)
	out = append(out, local...)
	out = append(out, idle...)
	out = append(out, buildCharacterStats(p.char)...)
	out = append(out, buildPlayerAlignmentA8(p.id)...)
	out = append(out, p.stash.registration(p.id, ej.X, ej.Y)...)
	for skillID, lvl := range p.char.Skills {
		if lvl > 0 {
			out = append(out, buildUpdateSkill21(p.id, skillID, lvl)...)
		}
	}
	out = append(out, idle...)
	out = append(out, buildQuestList52(p.char.clientQuests())...)
	out = append(out, buildQuestUpdate28(p.char.clientQuests())...)
	out = append(out, buildQuestAvailability5E()...)
	out = append(out, idle...)
	return append(append(out, 0x04), idle...)
}

// joinBurst is the minimal in-game sequence used in fallback social-town mode.
func joinBurst(playerID uint32, class byte, name string, c d2rCharacter, flags []byte) []byte {
	idle := pong(nil)
	out := append(append([]byte{}, flags[:8]...), 0x00)
	out = append(out, idle...)
	act := make([]byte, 12)
	act[0] = 0x03
	act[1] = 0
	binary.LittleEndian.PutUint32(act[2:6], townSeed)
	binary.LittleEndian.PutUint16(act[6:8], townArea)
	binary.LittleEndian.PutUint32(act[8:12], townSeed2)
	out = append(out, act...)
	out = append(out, idle...)
	for _, cell := range revealCells {
		out = append(out, buildAddRoom07(cell[0], cell[1], townArea)...)
	}
	out = append(out, idle...)
	out = append(out, assignPlayer(playerID, class, name, spawnX, spawnY)...)
	out = append(out, idle...)
	local := make([]byte, 6)
	local[0] = 0x0B
	binary.LittleEndian.PutUint32(local[2:6], playerID)
	out = append(out, local...)
	out = append(out, idle...)
	out = append(out, buildCharacterStats(c)...)
	out = append(out, buildPlayerAlignmentA8(playerID)...)
	for skillID, lvl := range c.Skills {
		if lvl > 0 {
			out = append(out, buildUpdateSkill21(playerID, skillID, lvl)...)
		}
	}
	out = append(out, idle...)
	out = append(out, buildQuestList52(c.clientQuests())...)
	out = append(out, buildQuestUpdate28(c.clientQuests())...)
	out = append(out, buildQuestAvailability5E()...)
	out = append(out, idle...)
	return append(append(out, 0x04), idle...)
}

// startingStats is kept for unit tests and builds a fresh level-1 character sheet.
func startingStats(class byte) []byte {
	return buildCharacterStats(d2rCharacter{Class: uint64(class), Level: 1})
}

// pong answers a 13-byte 6D ping (or stands in for one, unrequested pongs are
// harmless): 8F + eight dwords, the tick echoed, the rest zero.
func pong(ping []byte) []byte {
	p := make([]byte, 33)
	p[0] = 0x8F
	if len(ping) >= 5 {
		copy(p[1:5], ping[1:5])
	}
	return p
}
