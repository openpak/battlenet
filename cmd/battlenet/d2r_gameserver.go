package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"sync"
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
		go serveGame(conn)
	}
}

// serveGame walks one connection through the handshake, join burst, and live gameplay loop.
func serveGame(conn net.Conn) {
	defer conn.Close()
	remote := redact.Tag(conn.RemoteAddr().String())
	log.Printf("D2GS %s connected", remote)
	_ = conn.SetDeadline(time.Now().Add(2 * time.Minute))

	// Unrequested pong right after AF 00 clears the update build's initial
	// heartbeat tick before the first 6D arrives.
	if _, err := conn.Write(append([]byte{0xAF, 0x00}, pong(nil)...)); err != nil {
		return
	}

	join := takePendingJoin()
	player, engJoin, ok := joinWorld(join, conn)
	if !ok {
		log.Printf("D2GS %s: game %d is full", remote, join.gameID)
		return
	}
	defer player.leave()
	if join.gameID != 0 {
		seatGame(join.gameID, join.subject)
		defer leaveGame(join.gameID, join.subject)
	}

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
	burstSent := false

	r := bufio.NewReader(conn)
	for {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Minute))
		id, err := r.ReadByte()
		if err != nil {
			log.Printf("D2GS %s closed: %v", remote, err)
			return
		}
		hdr := make([]byte, 0x19)
		hdr[0] = id
		total, need, ok := clientPacketLen(id, hdr)
		if ok && need > 1 {
			if _, err := io.ReadFull(r, hdr[1:need]); err != nil {
				log.Printf("D2GS %s: short header %#x: %v", remote, id, err)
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
			r.Discard(len(rest))
			continue
		}
		pkt := make([]byte, total)
		copy(pkt, hdr[:need])
		if _, err := io.ReadFull(r, pkt[need:]); err != nil {
			log.Printf("D2GS %s: short packet %#x: %v", remote, id, err)
			return
		}
		switch id {
		case 0x6D:
			log.Printf("D2GS %s: ping tick=%d", remote, binary.LittleEndian.Uint32(pkt[1:5]))
			player.send(pong(pkt))
			if !burstSent {
				burstSent = true
				if engJoin != nil {
					player.send(engineJoinBurst(player, engJoin, flags))
					player.enterTown()
					log.Printf("D2GS %s: engine join burst sent (player %d, class %d, edition %d, game %d, seed %#x, act %d, area %d, rooms %d)",
						remote, player.id, join.class, join.edition, join.gameID, engJoin.Seed, engJoin.Act, engJoin.LevelID, len(engJoin.Rooms))
				} else {
					player.send(append(joinBurst(player.id, join.class, player.name, player.char, flags), assignNPCs()...))
					player.enterTown()
					log.Printf("D2GS %s: join burst sent (player %d, class %d, edition %d, game %d, seed %#x, area %d)",
						remote, player.id, join.class, join.edition, join.gameID, townSeed, townArea)
				}
			}
		case 0x68:
			log.Printf("D2GS %s: logon packet (unexpected on this build): class=%d", remote, pkt[7])
		case 0x6B:
			log.Printf("D2GS %s: client reports loaded", remote)
		case 0x69:
			log.Printf("D2GS %s: client left the game", remote)
			return
		case 0x2F: // reached an NPC: open its dialog and heal in town
			npc := binary.LittleEndian.Uint32(pkt[1:5])
			log.Printf("D2GS %s: talk to npc %d", remote, npc)
			if burstSent {
				worldsMu.Lock()
				player.char.HP = player.char.MaxHP
				player.char.Mana = player.char.MaxMana
				player.char.Stamina = player.char.MaxStamina
				c := player.char
				worldsMu.Unlock()
				if engJoin != nil {
					engineClientHeal(player.world.gameID, player.connID)
					if raw := translateC2SUPDTo114d(pkt); len(raw) > 0 {
						engineClientCmd(player.world.gameID, player.connID, raw)
					}
				} else {
					player.send(npcDialog(npc, player.char.Quests))
				}
				player.send(buildCharacterStats(c))
			}
		case 0x30:
			log.Printf("D2GS %s: closed dialog with npc %d", remote, binary.LittleEndian.Uint32(pkt[1:5]))
		case 0x42:
			if burstSent {
				player.analogMove(pkt)
			}
		case 0x01, 0x03:
			if burstSent {
				player.walkTo(pkt)
			}
		case 0x02, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10, 0x11,
			0x16, 0x18, 0x1A, 0x1C, 0x20, 0x26, 0x36, 0x40, 0x43, 0x54, 0x56, 0x58, 0x62:
			if burstSent && engJoin != nil {
				if raw := translateC2SUPDTo114d(pkt); len(raw) > 0 {
					if id >= 0x05 && id <= 0x11 {
						log.Printf("D2GS %s: combat cmd %#x -> 1.14d %#x", remote, id, raw[0])
					} else if id == 0x16 || id == 0x18 || id == 0x1A || id == 0x1C || id == 0x20 || id == 0x26 || id == 0x36 || id == 0x40 || id == 0x43 || id == 0x54 || id == 0x56 || id == 0x58 || id == 0x62 {
						log.Printf("D2GS %s: item/merc/interact cmd %#x -> 1.14d %#x (%x)", remote, id, raw[0], raw)
					}
					engineClientCmd(player.world.gameID, player.connID, raw)
					if id == 0x16 || id == 0x18 || id == 0x1A || id == 0x1C || id == 0x20 || id == 0x26 || id == 0x36 || id == 0x43 || id == 0x54 || id == 0x56 || id == 0x58 || id == 0x62 {
						if items, merc, ok := engineQueryState(player.world.gameID, player.connID); ok {
							worldsMu.Lock()
							player.char.Items = items
							player.char.Merc = merc
							worldsMu.Unlock()
							updateCharacterState(player.subject, player.charID, items, merc)
						}
					}
				}
			}
		case 0x38: // NPC menu action (trade, heal, gamble, repair, resurrect merc)
			if burstSent {
				worldsMu.Lock()
				player.char.HP = player.char.MaxHP
				player.char.Mana = player.char.MaxMana
				player.char.Stamina = player.char.MaxStamina
				c := player.char
				worldsMu.Unlock()
				if engJoin != nil {
					engineClientHeal(player.world.gameID, player.connID)
					if len(pkt) >= 9 {
						npcID := binary.LittleEndian.Uint32(pkt[5:9])
						// Resurrect dead merc if the player triggered a merc-captain menu action.
						revive := []byte{0x62, byte(npcID), byte(npcID >> 8), byte(npcID >> 16), byte(npcID >> 24)}
						engineClientCmd(player.world.gameID, player.connID, revive)
						if items, merc, ok := engineQueryState(player.world.gameID, player.connID); ok {
							worldsMu.Lock()
							player.char.Items = items
							player.char.Merc = merc
							worldsMu.Unlock()
							updateCharacterState(player.subject, player.charID, items, merc)
						}
					}
				}
				player.send(buildCharacterStats(c))
			}
		case 0x4B: // Waypoint travel (4B | u32 destLevel)
			if burstSent && len(pkt) >= 5 {
				destLevel := binary.LittleEndian.Uint32(pkt[1:5])
				if destLevel >= 1 && destLevel <= 136 {
					log.Printf("D2GS %s: waypoint warp to level %d", remote, destLevel)
					worldsMu.Lock()
					player.char.CurrentAct = actForLevel(uint16(destLevel))
					player.char.HP = player.char.MaxHP
					player.char.Mana = player.char.MaxMana
					player.char.Stamina = player.char.MaxStamina
					c := player.char
					worldsMu.Unlock()
					if engJoin != nil {
						engineClientWarp(player.world.gameID, player.connID, uint16(destLevel))
					} else {
						player.send(buildCharacterStats(c))
					}
					updateCharacterProgress(player.subject, player.charID, &charSnapshot{CurrentAct: c.CurrentAct}, 0)
				}
			}
		case 0x41: // operate object (waypoint, stash, shrine, chest, door)
			if burstSent {
				objID := binary.LittleEndian.Uint32(pkt[1:5])
				if engJoin != nil {
					if raw := translateC2SUPDTo114d(pkt); len(raw) > 0 {
						engineClientCmd(player.world.gameID, player.connID, raw)
					}
				} else {
					player.send(buildWaypointMenu63(objID, player.char.Waypoints))
				}
			}
		case 0x3A: // allocate stat point
			if burstSent {
				player.handleStatAlloc(pkt)
			}
		case 0x3B: // allocate skill point (3B | u16 skillId | u16 pad)
			if burstSent && len(pkt) >= 3 {
				skillID := binary.LittleEndian.Uint16(pkt[1:3])
				var newLvl byte
				var updated bool
				worldsMu.Lock()
				if player.char.SkillPts > 0 {
					player.char.SkillPts--
					if player.char.Skills == nil {
						player.char.Skills = map[uint16]uint8{}
					}
					player.char.Skills[skillID]++
					newLvl = player.char.Skills[skillID]
					updated = true
				}
				c := player.char
				worldsMu.Unlock()
				if updated {
					setCharacterSkill(player.subject, player.charID, skillID, newLvl, c.SkillPts)
					player.send(buildUpdateSkill21(player.id, skillID, newLvl))
					log.Printf("D2GS %s: learned skill %d -> lvl %d (%d pts left)", remote, skillID, newLvl, c.SkillPts)
				}
				player.send(buildCharacterStats(c))
			}
		case 0x3C: // select active skill
			if burstSent && len(pkt) >= 9 {
				skillID := binary.LittleEndian.Uint16(pkt[1:3])
				hand := pkt[4]
				if engJoin != nil {
					if raw := translateC2SUPDTo114d(pkt); len(raw) > 0 {
						engineClientCmd(player.world.gameID, player.connID, raw)
					}
				}
				player.send(buildActiveSkill23(player.id, hand, skillID))
			}
		case 0x3D: // emote wheel shout
			if burstSent {
				player.handleShout(pkt)
			}
		case 0x3E: // quest log opened
			if burstSent {
				player.send(buildQuestUpdate28(player.char.Quests))
			}
		case 0x3F: // resurrect
			if burstSent {
				worldsMu.Lock()
				player.char.HP = player.char.MaxHP
				player.char.Mana = player.char.MaxMana
				c := player.char
				worldsMu.Unlock()
				player.send(buildCharacterStats(c))
				if engJoin != nil {
					engineClientHeal(player.world.gameID, player.connID)
					engineClientWarp(player.world.gameID, player.connID, townArea)
				}
			}
		case 0x4F: // party action (invite/cancel/accept/leave)
			if burstSent {
				player.handlePartyAction(pkt)
			}
		case 0x49, 0x4A, 0x4C, 0x4D, 0x6F:
			// Run toggle, unit release, quest log view, NPC target, frame marker: no reply required.
		default:
			if traceBodies {
				log.Printf("D2GS %s: client packet %#x %x", remote, id, pkt[1:])
			} else {
				log.Printf("D2GS %s: client packet %#x (%d bytes)", remote, id, len(pkt)-1)
			}
		}
	}
}

// clientPacketSizes: lengths including the id byte, for the UPDATE build
// (docs/d2r-protocol.md / c2s-packets.md).
var clientPacketSizes = map[byte]int{
	0x01: 210, 0x02: 214, 0x03: 210, 0x04: 214, 0x05: 5, 0x06: 9, 0x07: 9, 0x08: 210, 0x09: 214,
	0x0A: 214, 0x0B: 5, 0x0C: 5, 0x0D: 9, 0x0E: 9, 0x0F: 210, 0x10: 214, 0x11: 214, 0x12: 9,
	0x13: 9, 0x16: 17, 0x17: 5, 0x18: 17, 0x19: 17, 0x1A: 9, 0x1B: 13, 0x1C: 9, 0x1D: 13, 0x1E: 21,
	0x21: 21, 0x24: 24, 0x25: 13, 0x26: 36, 0x27: 17, 0x28: 21, 0x29: 21, 0x2A: 21, 0x2D: 9,
	0x2E: 21, 0x2F: 5, 0x30: 5, 0x31: 8, 0x32: 24, 0x33: 24, 0x34: 21, 0x35: 16, 0x36: 17,
	0x37: 9, 0x38: 9, 0x39: 5, 0x3A: 5, 0x3B: 5, 0x3C: 9, 0x3D: 3, 0x3E: 1, 0x3F: 1, 0x40: 5,
	0x41: 13, 0x42: 7, 0x43: 9, 0x44: 5, 0x47: 9, 0x49: 1, 0x4A: 1, 0x4B: 5, 0x4C: 3, 0x4D: 5,
	0x4F: 6, 0x50: 30, 0x51: 17, 0x52: 13, 0x53: 21, 0x54: 21, 0x55: 29, 0x56: 21, 0x57: 29,
	0x58: 21, 0x5A: 37, 0x5B: 25, 0x5C: 17, 0x5D: 98, 0x5E: 33, 0x5F: 25, 0x62: 5, 0x63: 25, 0x65: 13,
	0x68: 45, 0x69: 1, 0x6B: 1, 0x6D: 13, 0x6F: 5,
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
)

func rememberPendingJoin(subject string, characterID uint64, gameID uint32, difficulty byte) {
	j := pendingJoin{
		name:       "Player",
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
		if c.Flags&0x40 != 0 {
			j.ladder = 1
		}
	}
	pendingMu.Lock()
	pendingJoins = append(pendingJoins, j)
	pendingMu.Unlock()
}

func takePendingJoin() pendingJoin {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	cutoff := time.Now().Add(-pendingJoinTTL)
	for len(pendingJoins) > 0 {
		j := pendingJoins[0]
		pendingJoins = pendingJoins[1:]
		if j.at.After(cutoff) {
			return j
		}
	}
	return pendingJoin{name: "Player", edition: 1}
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
	for skillID, lvl := range p.char.Skills {
		if lvl > 0 {
			out = append(out, buildUpdateSkill21(p.id, skillID, lvl)...)
		}
	}
	out = append(out, idle...)
	out = append(out, buildQuestList52(p.char.Quests)...)
	out = append(out, buildQuestUpdate28(p.char.Quests)...)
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
	out = append(out, buildQuestList52(c.Quests)...)
	out = append(out, buildQuestUpdate28(c.Quests)...)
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
