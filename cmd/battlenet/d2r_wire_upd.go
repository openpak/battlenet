package main

import (
	"bytes"
	"encoding/binary"
	"log"
	"time"
)

// D2R Switch v1.0.34.0 (update build DB0507F3...) in-game wire adapter.
//
// Translates between the clean-room 1.14d simulation stream produced by d2engine
// and the exact update-build packet layouts documented in docs/d2r-protocol.md
// and verified against the client's s2c dispatcher table (0x2081c28) and c2s
// sender (0x2ceab0).
//
// Key differences handled here:
//   - S2C 0x59 AssignPlayer: 26 bytes (1.14d) -> 71 bytes (UPD, name[61])
//   - S2C 0x1D/0x1E/0x1F Stats: 3/4/6 bytes -> 6/7/9 bytes (u16 stat + u16 param)
//   - S2C 0x95 Life/Mana/Stamina: 13 bytes -> 17 bytes (zero-extended 32-bit tail)
//   - S2C 0x5B PlayerInGame: 0x32 header -> 0x5F header + 2 NUL strings
//   - S2C 0xAC AssignMonster: guarantees totalLen >= 0x0E and mode >= 1 (neutral)
//   - S2C 0x12/0x13/0x14 (invalid in UPD): stripped so the client never aborts
//   - S2C 0x15 ReassignPlayer for local player: suppressed unless explicit warp
//   - C2S 0x01/0x03 (210B), 0x02/0x04 (214B), 0x2F (5B), 0x40 (5B),
//     0x41 (13B) -> translated to 1.14d C2S commands for d2engine.
//   - C2S 0x16 (17B) retains the selected ground position and pickup mode.

// Classic stat IDs (ItemStatCost.txt).
const (
	statStrength        = 0
	statEnergy          = 1
	statDexterity       = 2
	statVitality        = 3
	statStatPts         = 4
	statNewSkills       = 5
	statLife            = 6
	statMaxLife         = 7
	statMana            = 8
	statMaxMana         = 9
	statStamina         = 10
	statMaxStamina      = 11
	statLevel           = 12
	statExperience      = 13
	statGold            = 14
	statGoldBank        = 15
	statVelocityPercent = 67
	statAttackRate      = 68
	statOtherAnimRate   = 69
)

// s2cFixed114d maps 1.14d S2C opcodes emitted by d2engine to their fixed byte
// length; -1 denotes variable length decoded by s2cPacketLen114d.
var s2cFixed114d = [256]int16{
	0x00: 1, 0x01: 8, 0x02: 1, 0x03: 12, 0x04: 1, 0x05: 1, 0x06: 1, 0x07: 6,
	0x08: 6, 0x09: 11, 0x0A: 6, 0x0B: 6, 0x0C: 9, 0x0D: 13, 0x0E: 12, 0x0F: 16,
	0x10: 16, 0x11: 8, 0x12: 26, 0x13: 14, 0x14: 18, 0x15: 11, 0x16: -1, 0x17: -1,
	0x18: 15, 0x19: 2, 0x1A: 2, 0x1B: 3, 0x1C: 5, 0x1D: 3, 0x1E: 4, 0x1F: 6,
	0x20: 10, 0x21: 12, 0x22: 12, 0x23: 13, 0x24: 90, 0x25: 90, 0x26: -1, 0x27: 40,
	0x28: 103, 0x29: 97, 0x2A: 15, 0x2B: 0, 0x2C: 8, 0x2D: 5, 0x2E: -1,
	0x3E: -1, 0x3F: 3, 0x40: 13, 0x42: 6, 0x47: 11, 0x48: 11, 0x4A: 2, 0x4C: 20,
	0x4D: 21, 0x4E: 7, 0x4F: 1, 0x50: 15, 0x51: 14, 0x52: 42, 0x53: 10, 0x54: 3,
	0x57: 14, 0x58: 7, 0x59: 26, 0x5A: 34, 0x5B: -1, 0x5C: 5, 0x5D: 6, 0x5E: 38,
	0x5F: 5, 0x60: 7, 0x61: 2, 0x62: 7, 0x63: 17, 0x64: 4, 0x65: 7, 0x66: 7,
	0x67: -1, 0x68: -1, 0x69: 12, 0x6A: 12, 0x6B: 16, 0x6C: 16, 0x6D: 10, 0x6E: 1,
	0x6F: 1, 0x70: 1, 0x71: -1, 0x72: -1, 0x73: -1, 0x74: 10, 0x75: 13, 0x76: 6,
	0x77: 2, 0x7A: 13, 0x7B: 8, 0x7C: 6, 0x7D: 18, 0x7E: 5, 0x7F: 10, 0x80: 15,
	0x81: 20, 0x82: 29, 0x83: 23, 0x84: 129, 0x85: 10, 0x86: 5, 0x89: 2, 0x8A: 6,
	0x8B: 6, 0x8C: 11, 0x8D: 7, 0x8E: 10, 0x8F: 33, 0x90: 13, 0x91: 26, 0x92: 6,
	0x93: 8, 0x94: -1, 0x95: 13, 0x96: 9, 0x97: 1, 0x98: 7, 0x99: 20, 0x9A: 21,
	0x9B: 7, 0x9C: -1, 0x9D: -1, 0x9E: 7, 0x9F: 8, 0xA0: 10, 0xA1: 7, 0xA2: 8,
	0xA3: 24, 0xA4: 3, 0xA5: 12, 0xA6: -1, 0xA7: 7, 0xA8: -1, 0xA9: 7, 0xAA: -1,
	0xAB: 7, 0xAC: -1, 0xAD: 12, 0xAE: -1, 0xAF: 2, 0xB0: 1, 0xB4: 5,
}

func s2cPacketLen114d(buf []byte) int {
	if len(buf) == 0 {
		return 0
	}
	op := buf[0]
	sz := int(s2cFixed114d[op])
	if sz > 0 {
		if len(buf) < sz {
			return 0
		}
		return sz
	}
	if sz == 0 {
		return 0
	}
	switch op {
	case 0x67:
		if len(buf) < 22 {
			return 0
		}
		return 22 + 4*int(buf[20])
	case 0x16:
		if len(buf) < 4 {
			return 0
		}
		return int(binary.LittleEndian.Uint16(buf[1:3]))
	case 0x26:
		if len(buf) < 12 {
			return 0
		}
		i := 10
		nul := 0
		for i < len(buf) && nul < 2 {
			if buf[i] == 0 {
				nul++
			}
			i++
		}
		if nul < 2 {
			return 0
		}
		return i
	case 0x5B:
		if len(buf) < 3 {
			return 0
		}
		return int(binary.LittleEndian.Uint16(buf[1:3]))
	case 0x94:
		if len(buf) < 2 {
			return 0
		}
		return 3*int(buf[1]) + 6
	case 0x9C, 0x9D:
		if len(buf) < 3 {
			return 0
		}
		return int(buf[2])
	case 0xA6:
		if len(buf) < 4 {
			return 0
		}
		return int(binary.LittleEndian.Uint16(buf[2:4]))
	case 0xA8, 0xAA:
		if len(buf) < 7 {
			return 0
		}
		return int(buf[6])
	case 0xAC:
		if len(buf) < 13 || buf[12] < 13 {
			return 0
		}
		return int(buf[12])
	case 0xAE:
		if len(buf) < 3 {
			return 0
		}
		return int(binary.LittleEndian.Uint16(buf[1:3])) + 3
	}
	return 0
}

// The update client reads the state at +2 and the unit GUID at +4
// for both set (0x2ef100) and clear (0x2ef630).
func appendUnitState(out []byte, op, kind byte, id uint32, state uint16) []byte {
	out = append(out, op, kind)
	out = binary.LittleEndian.AppendUint16(out, state)
	return binary.LittleEndian.AppendUint32(out, id)
}

// translateS2C114dToUPD converts a raw stream of 1.14d S2C packets emitted by
// d2engine into exact D2R Switch v1.0.34.0 (UPD) packets. localUnitID is the
// recipient player's unit id; local 0x15 movement echoes are dropped unless
// allowLocalReassign is true (e.g. level warps/teleports).
func translateS2C114dToUPD(stream []byte, localUnitID uint32, allowLocalReassign bool) []byte {
	return translateS2C114dToUPDGuarded(stream, localUnitID, allowLocalReassign, nil)
}

// translateS2C114dToUPDGuarded is translateS2C114dToUPD with an optional
// room-coverage guard. When ensureRoom is non-nil, every coordinate-bearing
// unit packet checks that its target tile lies in an
// active room on the client, prepending any needed 0x07 AddRoom packet or
// dropping out-of-world coordinates so S2C 0x15 never asserts on pRoom1 == nil.
func translateS2C114dToUPDGuarded(stream []byte, localUnitID uint32, allowLocalReassign bool, ensureRoom func(x, y uint16) ([]byte, bool)) []byte {
	return monsterPaths(nil).translate(stream, localUnitID, allowLocalReassign, time.Time{}, ensureRoom)
}

type monsterPaths map[uint32]monsterPath

const monsterStepsPerCheck = 3

type monsterPath struct {
	at          time.Time
	end         uint32
	dx, dy      int
	mode, count byte
}

// A fresh 0x67 discards unfinished cells on Switch. Append only consecutive
// forward steps. Bound each chain so a stalled client cannot accumulate a
// long trail, and start afresh after a pause or change of movement mode.
func (paths monsterPaths) step(pkt []byte, now time.Time) (continuation byte, syncSource bool) {
	if paths == nil {
		return 0, false
	}
	u16, u32 := binary.LittleEndian.Uint16, binary.LittleEndian.Uint32
	id := u32(pkt[1:])
	next := monsterPath{at: now, end: u32(pkt[6:]), mode: pkt[5], count: 1,
		dx: int(u16(pkt[6:])) - int(u16(pkt[10:])), dy: int(u16(pkt[8:])) - int(u16(pkt[12:]))}
	prev, ok := paths[id]
	if ok && prev.count != 0 && prev.end == u32(pkt[10:]) {
		// Cap drift across turns too. Restart from the last delivered cell,
		// never the next destination, so the new step still animates.
		if prev.count >= monsterStepsPerCheck {
			syncSource = true
		} else {
			next.count = prev.count + 1
			// Slow walks start a fresh animation, but still contribute
			// to drift until the viewer receives a position check.
			if now.Sub(prev.at) <= 400*time.Millisecond && prev.mode == next.mode && prev.dx*next.dx+prev.dy*next.dy > 0 {
				continuation = 1
			}
		}
	}
	paths[id] = next
	return continuation, syncSource
}

func appendMonsterPosition(out, id, pos []byte) []byte {
	out = append(out, 0x15, 1)
	out = append(out, id...)
	out = append(out, pos...)
	return append(out, 0) // ordinary move, no teleport flag
}

func (paths monsterPaths) translate(stream []byte, localUnitID uint32, allowLocalReassign bool, now time.Time, ensureRoom func(x, y uint16) ([]byte, bool)) []byte {
	return paths.translateForViewer(nil, stream, localUnitID, allowLocalReassign, now, ensureRoom)
}

func (paths monsterPaths) translateForViewer(viewer *gsPlayer, stream []byte, localUnitID uint32, allowLocalReassign bool, now time.Time, ensureRoom func(x, y uint16) ([]byte, bool)) []byte {
	var out []byte
	off := 0
	for off < len(stream) {
		n := s2cPacketLen114d(stream[off:])
		if n <= 0 || off+n > len(stream) {
			log.Printf("D2GS: incomplete engine batch opcode=%#x offset=%d remaining=%d", stream[off], off, len(stream)-off)
			break
		}
		pkt := stream[off : off+n]
		off += n
		op := pkt[0]
		syncAttack := false
		if paths != nil {
			switch op {
			case 0x0a, 0x15, 0x4c, 0x4d:
				if pkt[1] == 1 {
					delete(paths, binary.LittleEndian.Uint32(pkt[2:]))
				}
			case 0x6c:
				id := binary.LittleEndian.Uint32(pkt[1:])
				last, walked := paths[id]
				delete(paths, id)
				// Switch tolerates a stale walk position during A1/A2.
				// Reconcile once at the delivered endpoint, after room admission.
				syncAttack = walked && pkt[6] == 0 && (pkt[5] == 10 || pkt[5] == 16) && last.end == binary.LittleEndian.Uint32(pkt[12:])
			case 0x68, 0x69, 0x6a, 0x6b, 0x6d, 0xac:
				delete(paths, binary.LittleEndian.Uint32(pkt[1:]))
			}
		}
		switch op {
		case 0x03, 0x12, 0x13, 0x14, 0x24, 0x25, 0x57, 0x70, 0x80, 0x83, 0xAF, 0xB0, 0xB4:
			// Invalid/incompatible in UPD, or 0x03 LoadAct owned exclusively by
			// Go's join burst / cross-act dispatchEngineLevelRooms (a stray 0x03
			// mid-act without 0x04 LoadDone tears down the client world).
			continue
		case 0x60: // TownPortalState: 1.14d 7B -> UPD 12B (0x2e9c50 -> 0x4a6f70)
			b := make([]byte, 12)
			copy(b[:7], pkt[:7])
			out = append(out, b...)
		case 0x81: // AssignMerc: 1.14d 20B -> UPD 24B (0x2ec100 -> 0x2e2940 -> 0x4a4a50)
			// UPD layout: [81][subtype=7][mercKind:u16][ownerId:u32][mercGuid:u32][hireDescId:u32][seed:u32][nameId:u32]
			b := make([]byte, 24)
			copy(b[:12], pkt[:12])
			mercKind := binary.LittleEndian.Uint16(pkt[2:4])
			var hireDescID uint32
			switch mercKind {
			case 338: // Act II Desert Guard
				hireDescID = 6
			case 359: // Act III Iron Wolf
				hireDescID = 15
			case 561: // Act V Barbarian
				hireDescID = 24
			default: // Act I Rogue Scout (271)
				hireDescID = 0
			}
			// Internal 0x81 carries descriptor + 1 in the high half of the name.
			// Legacy frames leave it zero and use the original class default.
			if encoded := binary.LittleEndian.Uint16(pkt[14:16]); encoded > 0 && encoded <= 30 {
				hireDescID = uint32(encoded - 1)
			}
			binary.LittleEndian.PutUint32(b[12:16], hireDescID)
			copy(b[16:20], pkt[16:20]) // seed
			copy(b[20:22], pkt[12:14]) // name_id (Hireling.txt NameFirst..NameLast)
			out = append(out, b...)
		case 0x82: // PortalOwnership: 1.14d 29B -> UPD 80B (0x2ec150, ownerName[61])
			b := make([]byte, 80)
			b[0] = 0x82
			copy(b[1:5], pkt[1:5])   // ownerUnitId
			copy(b[5:21], pkt[5:21]) // ownerName (NUL-padded in 61-byte field)
			copy(b[0x42:0x46], pkt[21:25])
			copy(b[0x46:0x4A], pkt[25:29])
			out = append(out, b...)
		case 0x09: // AssignLevelWarp: UPD requires unitType == 5 (UNIT_TILE); drop bogus object warps
			if pkt[1] == 5 {
				wx := binary.LittleEndian.Uint16(pkt[7:9])
				wy := binary.LittleEndian.Uint16(pkt[9:11])
				if ensureRoom != nil {
					addPkt, ok := ensureRoom(wx, wy)
					if !ok {
						continue
					}
					out = append(out, addPkt...)
				}
				log.Printf("D2GS: S2C 0x09 warp player=%d guid=%d cid=%d pos=(%d,%d)",
					localUnitID, binary.LittleEndian.Uint32(pkt[2:6]), pkt[6], wx, wy)
				out = append(out, pkt...)
			}
		case 0x0A: // RemoveObject: never remove local player (crashes pLocalPlayer)
			// No matching 0x51 for server-side missiles.
			if pkt[1] == 3 {
				continue
			}
			if pkt[1] == 0 {
				id := binary.LittleEndian.Uint32(pkt[2:6])
				if id == localUnitID {
					continue
				}
				if viewer != nil {
					if !viewer.visiblePeers[id] {
						continue
					}
					delete(viewer.visiblePeers, id)
				}
			}
			out = append(out, pkt...)
		case 0x4C, 0x4D:
			// Switch cast handlers synchronize the caster position before
			// dispatching the animation. Never reposition the local player.
			skill := binary.LittleEndian.Uint32(pkt[6:])
			selfCast := (skill == 158 || skill == 284) && binary.LittleEndian.Uint32(pkt[11:]) == binary.LittleEndian.Uint32(pkt[15:])
			// Spotters announce a falling shell at its fixed landing cell.
			shell := (skill == 287 || skill == 288 || skill >= 303 && skill <= 305) && binary.LittleEndian.Uint32(pkt[11:]) == binary.LittleEndian.Uint32(pkt[15:])
			allowed := selfCast || shell
			switch skill {
			case 44, 47, 55, 72, 87, 132, 143, 151, 170, 188, 193, 194, 195, 197, 198, 199, 259, 260, 266, 269, 274, 275, 281, 285, 292, 294, 306, 307, 309, 310, 311, 312, 313, 314, 324, 325, 326, 349:
				allowed = true
			}
			monsterCast := op == 0x4d && pkt[1] == 1 && allowed && pkt[10] > 0
			caster := binary.LittleEndian.Uint32(pkt[2:])
			if !monsterCast && (pkt[1] != 0 || caster == localUnitID || (viewer != nil && !viewer.visiblePeers[caster])) {
				continue
			}
			if ensureRoom != nil {
				pos := pkt[len(pkt)-6:]
				add, ok := ensureRoom(binary.LittleEndian.Uint16(pos), binary.LittleEndian.Uint16(pos[2:]))
				if !ok {
					continue
				}
				out = append(out, add...)
				if monsterCast && !selfCast && !shell {
					landing, valid := ensureRoom(binary.LittleEndian.Uint16(pkt[11:]), binary.LittleEndian.Uint16(pkt[13:]))
					if !valid {
						continue
					}
					out = append(out, landing...)
				}
			}
			out = append(out, pkt...)
		case 0x51: // CreateObject: UPD handler 0x461430 aborts if unitType != 2 (UNIT_OBJECT) or classId outside Objects.txt (1..572)
			cid := binary.LittleEndian.Uint16(pkt[6:8])
			if pkt[1] == 2 && cid >= 1 && cid <= 572 && !isServerOnlyObject(cid) {
				if ensureRoom != nil {
					ox := binary.LittleEndian.Uint16(pkt[8:10])
					oy := binary.LittleEndian.Uint16(pkt[10:12])
					addPkt, ok := ensureRoom(ox, oy)
					if !ok {
						continue
					}
					out = append(out, addPkt...)
				}
				if pkt[12] == 0 && objectRequiresNonZeroMode(cid) {
					b := append([]byte(nil), pkt...)
					b[12] = 2 // OBJMODE_OPENED (Objects.txt Mode0 == 0; mode 0 aborts client)
					out = append(out, b...)
				} else {
					out = append(out, pkt...)
				}
			}
		case 0x67, 0x6c:
			step := op == 0x67 && needsMonsterStepPath(pkt)
			if op == 0x67 && !step {
				delete(paths, binary.LittleEndian.Uint32(pkt[1:]))
			}
			if ensureRoom != nil {
				off := 6
				if op == 0x6c {
					off = 12
				}
				add, ok := ensureRoom(binary.LittleEndian.Uint16(pkt[off:]), binary.LittleEndian.Uint16(pkt[off+2:]))
				if !ok {
					delete(paths, binary.LittleEndian.Uint32(pkt[1:]))
					continue
				}
				out = append(out, add...)
				if op == 0x67 {
					// A turn can cross a different room from the destination.
					// Keep any adds already recorded in the active room set.
					for point := 22; point < len(pkt); point += 4 {
						if bytes.Equal(pkt[point:point+4], pkt[6:10]) {
							continue
						}
						add, ok = ensureRoom(binary.LittleEndian.Uint16(pkt[point:]), binary.LittleEndian.Uint16(pkt[point+2:]))
						if !ok {
							break
						}
						out = append(out, add...)
					}
					if !ok {
						continue
					}
				}
			}
			if syncAttack {
				out = appendMonsterPosition(out, pkt[1:5], pkt[12:16])
			}
			var continuation byte
			if step {
				var syncSource bool
				continuation, syncSource = paths.step(pkt, now)
				if syncSource {
					source := pkt[10:14]
					ok := true
					if ensureRoom != nil {
						var add []byte
						add, ok = ensureRoom(binary.LittleEndian.Uint16(source), binary.LittleEndian.Uint16(source[2:]))
						out = append(out, add...)
					}
					if ok {
						out = appendMonsterPosition(out, pkt[1:5], source)
					} else {
						// The walk was admitted, but its source was not.
						// Retry from the next delivered endpoint.
						id := binary.LittleEndian.Uint32(pkt[1:])
						path := paths[id]
						path.count = monsterStepsPerCheck
						paths[id] = path
					}
				}
			} else if paths != nil && op == 0x67 && pkt[20] != 0 && (pkt[5] == 1 || pkt[5] == 23) &&
				bytes.Equal(pkt[len(pkt)-4:], pkt[6:10]) {
				// Remember an admitted turn for the first swing. A zero count
				// keeps the next generated step independent of the supplied path.
				u32 := binary.LittleEndian.Uint32
				paths[u32(pkt[1:])] = monsterPath{end: u32(pkt[6:])}
			}
			out = append(out, pkt...)
			if step {
				out[len(out)-2] = 1
				out[len(out)-1] = continuation
				out = append(out, pkt[6:10]...)
			}
		case 0x69, 0x0D:
			// Death and hit recovery can be the first event in a room.
			// A player pose can also belong to a separately assigned body.
			off := 6
			localDeath := false
			if op == 0x0D {
				off = 7
				if viewer != nil && pkt[1] == 0 {
					id := binary.LittleEndian.Uint32(pkt[2:])
					if id != localUnitID && !viewer.visiblePeers[id] {
						continue
					}
					localDeath = id == localUnitID && pkt[6] == 8
				}
			}
			x, y := binary.LittleEndian.Uint16(pkt[off:]), binary.LittleEndian.Uint16(pkt[off+2:])
			if ensureRoom != nil {
				add, ok := ensureRoom(x, y)
				if !ok {
					continue
				}
				out = append(out, add...)
			}
			if localDeath {
				// Finalize at the lethal hit even if no walk echo preceded it.
				viewer.commitMoveLocked(x, y)
			}
			out = append(out, pkt...)
		case 0x74:
			// A rejected body assignment cannot be linked to the living hero.
			if viewer != nil && pkt[1] == 0 && !viewer.visiblePeers[binary.LittleEndian.Uint32(pkt[6:])] {
				continue
			}
			out = append(out, pkt...)
		case 0x0F:
			if pkt[1] == 0 {
				id := binary.LittleEndian.Uint32(pkt[2:])
				if id == localUnitID || (viewer != nil && !viewer.visiblePeers[id]) {
					continue
				}
			}
			// The client applies the starting position before walking
			// to the action coordinates. Both rooms must be loaded.
			admitted := true
			if ensureRoom != nil {
				for _, off := range [...]int{12, 7} {
					add, ok := ensureRoom(binary.LittleEndian.Uint16(pkt[off:]), binary.LittleEndian.Uint16(pkt[off+2:]))
					if !ok {
						admitted = false
						break
					}
					out = append(out, add...)
				}
			}
			if admitted {
				out = append(out, pkt...)
			}
		case 0x15:
			// The generic object handler only accepts type 2.
			// A server missile GUID has no matching client room or unit.
			if pkt[1] == 3 {
				continue
			}
			// ReassignPlayer: suppress local walk echoes (flag==0), pass Teleport/Reposition snaps (flag==1).
			if pkt[1] == 0 {
				id := binary.LittleEndian.Uint32(pkt[2:6])
				if id == localUnitID {
					if !allowLocalReassign && pkt[10] == 0 {
						continue
					}
				} else if viewer != nil && !viewer.visiblePeers[id] {
					continue
				}
			}
			if ensureRoom != nil {
				ux := binary.LittleEndian.Uint16(pkt[6:8])
				uy := binary.LittleEndian.Uint16(pkt[8:10])
				addPkt, ok := ensureRoom(ux, uy)
				if !ok {
					continue
				}
				out = append(out, addPkt...)
			}
			out = append(out, pkt...)
		case 0x18: // Life/Mana/Stamina + regen: 1.14d 15B -> UPD 19B (4 trailing zero bytes)
			b := make([]byte, 19)
			copy(b[:15], pkt)
			out = append(out, b...)
		case 0x1D: // SetByteAttr: 1.14d [1D|stat:u8|val:u8] -> UPD [1D|val:u8|stat:u16|param:u16]
			b := make([]byte, 6)
			b[0] = 0x1D
			b[1] = pkt[2]
			binary.LittleEndian.PutUint16(b[2:4], uint16(pkt[1]))
			out = append(out, b...)
		case 0x1E: // SetWordAttr: 1.14d [1E|stat:u8|val:u16] -> UPD [1E|stat:u16|val:u16|param:u16]
			b := make([]byte, 7)
			b[0] = 0x1E
			binary.LittleEndian.PutUint16(b[1:3], uint16(pkt[1]))
			value := binary.LittleEndian.Uint16(pkt[2:4])
			binary.LittleEndian.PutUint16(b[3:5], value)
			if viewer != nil && pkt[1] >= statVelocityPercent && pkt[1] <= statOtherAnimRate {
				viewer.rates[pkt[1]-statVelocityPercent] = value
			}
			out = append(out, b...)
		case 0x1F: // SetDWordAttr: 1.14d [1F|stat:u8|val:u32] -> UPD [1F|stat:u16|param:u16|val:u32]
			b := make([]byte, 9)
			b[0] = 0x1F
			binary.LittleEndian.PutUint16(b[1:3], uint16(pkt[1]))
			binary.LittleEndian.PutUint32(b[5:9], binary.LittleEndian.Uint32(pkt[2:6]))
			out = append(out, b...)
		case 0x20: // PlayerAttribute: 1.14d 10B [20|uid:u32|stat:u8|val:u32] -> UPD 13B [20|stat:u16|param:u16|uid:u32|val:u32]
			// Only animation rates require a visible player. Shared stash
			// balances also use this opcode with non-player unit IDs.
			if viewer != nil && pkt[5] >= statVelocityPercent && pkt[5] <= statOtherAnimRate && !viewer.visiblePeers[binary.LittleEndian.Uint32(pkt[1:])] {
				continue
			}
			b := make([]byte, 13)
			b[0] = 0x20
			binary.LittleEndian.PutUint16(b[1:3], uint16(pkt[5]))
			copy(b[5:9], pkt[1:5])
			copy(b[9:13], pkt[6:10])
			out = append(out, b...)
		case 0xA7, 0xA9:
			out = appendUnitState(out, op, pkt[1], binary.LittleEndian.Uint32(pkt[2:]), uint16(pkt[6]))
		case 0x9E, 0x9F, 0xA0, 0xA1, 0xA2:
			// Unit attributes widen from u8 to u16.
			b := make([]byte, len(pkt)+1)
			b[0] = op
			if op == 0x9E || op == 0xA1 {
				// Byte updates place the value before the widened stat and GUID.
				b[1] = pkt[6]
				b[2] = pkt[1]
				copy(b[4:8], pkt[2:6])
			} else {
				// [op|stat:u8|unitId:u32|val...] -> [op|stat:u16|unitId:u32|val...]
				binary.LittleEndian.PutUint16(b[1:3], uint16(pkt[1]))
				copy(b[3:], pkt[2:])
			}
			out = append(out, b...)
		case 0x59: // AssignPlayer: 1.14d 26B -> UPD 71B; never re-assign local player (wipes MaxHP/MaxMana & corrupts pLocalPlayer)
			id := binary.LittleEndian.Uint32(pkt[1:5])
			if id == localUnitID {
				continue
			}
			class := pkt[5]
			nameBytes := pkt[6:22]
			nameEnd := 0
			for nameEnd < len(nameBytes) && nameBytes[nameEnd] != 0 {
				nameEnd++
			}
			x := binary.LittleEndian.Uint16(pkt[22:24])
			y := binary.LittleEndian.Uint16(pkt[24:26])
			if viewer != nil {
				out = append(out, viewer.assignPeerLocked(id, class, string(nameBytes[:nameEnd]), x, y)...)
			} else {
				out = append(out, assignPlayer(id, class, string(nameBytes[:nameEnd]), x, y)...)
			}
		case 0x63: // WaypointMenu: 1.14d [63|u32 objId|02 01|10B mask] -> UPD [63|02 01|10B mask|0 0 0 0] (0x40c670 checks u16@1 == 0x0102)
			b := make([]byte, 17)
			b[0] = 0x63
			if pkt[5] == 0x02 && pkt[6] == 0x01 {
				copy(b[1:13], pkt[5:17])
			} else {
				b[1] = 0x02
				b[2] = 0x01
				copy(b[3:13], pkt[7:17])
			}
			out = append(out, b...)
		case 0x95: // Life/Mana/Stamina: 1.14d 13B -> UPD 17B (4 trailing zero bytes)
			b := make([]byte, 17)
			copy(b[:13], pkt)
			out = append(out, b...)
		case 0xAC: // AssignMonster: validate MonStats id (0..733) and ensure neutral mode byte (0x01)
			mcid := int16(binary.LittleEndian.Uint16(pkt[5:7]))
			if mcid < 0 || mcid > 733 {
				continue
			}
			if ensureRoom != nil {
				mx := binary.LittleEndian.Uint16(pkt[7:9])
				my := binary.LittleEndian.Uint16(pkt[9:11])
				addPkt, ok := ensureRoom(mx, my)
				if !ok {
					continue
				}
				out = append(out, addPkt...)
			}
			if len(pkt) == 13 {
				b := make([]byte, 14)
				copy(b[:13], pkt)
				b[12] = 0x0E
				b[13] = 0x01 // mode 1 = neutral (never 0 = death)
				out = append(out, b...)
			} else {
				out = append(out, pkt...)
			}
			// AssignMonster alone carries no base animation rates.
			for _, stat := range animationRates {
				out = append(out, 0x9f)
				out = binary.LittleEndian.AppendUint16(out, stat)
				out = append(out, pkt[1:5]...)
				out = binary.LittleEndian.AppendUint16(out, 100)
			}
		case 0x9C: // ItemAction (ground/world): D2R v3.4 (saveVersion 0x69) wire bitstream
			if len(pkt) < 18 || len(pkt) > 0xFC {
				continue
			}
			dest := readBitsLE(pkt[8:], 42, 3)
			if (dest == 3 || dest == 5) && ensureRoom != nil {
				ix := uint16(readBitsLE(pkt[8:], 45, 16))
				iy := uint16(readBitsLE(pkt[8:], 61, 16))
				addPkt, ok := ensureRoom(ix, iy)
				if !ok {
					continue
				}
				out = append(out, addPkt...)
			}
			// D2R 0x9C action=1 (0x46a090) only accepts dest=4 (cursor). Inventory pickup
			// (dest=0) must use 0x9D action=0x04 (PutInContainer -> 0x46aed0) owned by localUnitID.
			if pkt[1] == 1 && dest == 0 && len(pkt)+5 <= 0xFC {
				b := make([]byte, len(pkt)+5)
				b[0] = 0x9D
				b[1] = 0x04
				b[2] = byte(len(b))
				b[3] = pkt[3]
				copy(b[4:8], pkt[4:8]) // itemGuid
				b[8] = 0               // ownerType = UNIT_PLAYER
				binary.LittleEndian.PutUint32(b[9:13], localUnitID)
				copy(b[13:], pkt[8:])
				out = append(out, b...)
			} else {
				out = append(out, pkt...)
			}
		case 0x9D: // ItemAction (owned): 13-byte header + bitstream (0x2ee94c checks len >= 13)
			if len(pkt) < 13 || len(pkt) > 0xFC {
				continue
			}
			switch pkt[1] {
			case 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x11:
				// Switch dispatches these actions (including belt put and
				// remove) only through 0x9C. With 0x9D it exits the game.
				// The short header targets the local hero implicitly.
				if pkt[8] != 0 || binary.LittleEndian.Uint32(pkt[9:]) != localUnitID || len(pkt) < 23 {
					continue
				}
				action := pkt[1]
				// Engine belt put/remove are 14/15. Switch uses 13/14.
				// Its action 15 swaps two existing belt items.
				if action == 14 || action == 15 {
					action--
				}
				out = append(out, 0x9c, action, byte(len(pkt)-5))
				out = append(out, pkt[3:8]...)
				out = append(out, pkt[13:]...)
			default:
				out = append(out, pkt...)
			}
		default:
			// Pass through verified UPD-identical packets.
			out = append(out, pkt...)
		}
	}
	return out
}

// translateC2SUPDTo114d translates a D2R Switch v1.0.34.0 C2S packet into the
// 1.14d C2S wire command expected by d2engine.GameInstance.handleCommand.
// Returns nil when the packet is handled directly by battlenet (heartbeats,
// social/party/shouts, analog movement) rather than forwarded as a 1.14d C2S.
func translateC2SUPDTo114d(pkt []byte) []byte {
	if len(pkt) == 0 {
		return nil
	}
	switch pkt[0] {
	case 0x4e:
		if len(pkt) < 7 || len(pkt) != 12+5*int(pkt[6]) || pkt[6] >= 100 {
			return nil
		}
		return pkt
	case 0x5d:
		if len(pkt) != 98 || pkt[1] == 0 || pkt[1] > 16 {
			return nil
		}
		return pkt
	case 0x51, 0x5b: // Hireling cursor and quick equipment.
		if len(pkt) != clientPacketSizes[pkt[0]] {
			return nil
		}
		switch binary.LittleEndian.Uint32(pkt[13:17]) {
		case 1, 3, 4, 5:
			return pkt
		}
		return nil
	case 0x50: // Weapon sets, including the current set bit.
		if len(pkt) != 30 || pkt[29] > 1 {
			return nil
		}
		return pkt
	case 0x27, 0x47, 0x2e, 0x37: // Hosted gold, quest service and NPC travel requests.
		if len(pkt) != clientPacketSizes[pkt[0]] {
			return nil
		}
		return pkt
	case 0x01, 0x03: // Walk/Run to point (210B -> 5B)
		if len(pkt) < 5 {
			return nil
		}
		out := make([]byte, 5)
		out[0] = pkt[0]
		copy(out[1:5], pkt[1:5])
		return out
	case 0x02, 0x04: // Walk/Run to entity (214B -> 9B)
		if len(pkt) < 9 {
			return nil
		}
		out := make([]byte, 9)
		out[0] = pkt[0]
		copy(out[1:9], pkt[1:9])
		return out
	case 0x05, 0x0B, 0x0C: // Left/Right skill on location (5B -> 5B)
		if len(pkt) < 5 {
			return nil
		}
		out := make([]byte, 5)
		out[0] = pkt[0]
		if pkt[0] == 0x0B {
			out[0] = 0x0C
		}
		copy(out[1:5], pkt[1:5])
		return out
	case 0x08, 0x0F: // Skill-hold on location (210B -> 5B left/right skill on location)
		if len(pkt) < 5 {
			return nil
		}
		out := make([]byte, 5)
		if pkt[0] == 0x08 {
			out[0] = 0x05
		} else {
			out[0] = 0x0C
		}
		copy(out[1:5], pkt[1:5])
		return out
	case 0x06, 0x07, 0x0D, 0x0E: // Skill on entity (9B -> 9B)
		if len(pkt) < 9 {
			return nil
		}
		out := make([]byte, 9)
		if pkt[0] == 0x06 || pkt[0] == 0x07 {
			out[0] = 0x06
		} else {
			out[0] = 0x0D
		}
		copy(out[1:9], pkt[1:9])
		return out
	case 0x09, 0x0A, 0x10, 0x11: // Skill-hold on entity (214B -> 9B)
		if len(pkt) < 9 {
			return nil
		}
		out := make([]byte, 9)
		if pkt[0] == 0x09 || pkt[0] == 0x0A {
			out[0] = 0x06
		} else {
			out[0] = 0x0D
		}
		copy(out[1:9], pkt[1:9])
		return out
	case 0x16: // Switch ground selection: GUID, X, Y and mode.
		if len(pkt) != 17 {
			return nil
		}
		id := binary.LittleEndian.Uint32(pkt[1:])
		if id == 0 || id == 0xffffffff {
			return nil
		}
		return pkt
	case 0x19:
		if len(pkt) != 17 {
			return nil
		}
		return pkt
	case 0x1b, 0x1e, 0x5a, 0x1d, 0x54, 0x56, 0x57, 0x58, 0x1C, 0x1A:
		// Keep both locations until the host can check current ownership.
		if len(pkt) != clientPacketSizes[pkt[0]] || binary.LittleEndian.Uint32(pkt[1:]) == 0 {
			return nil
		}
		var at int
		switch pkt[0] {
		case 0x1a, 0x1b, 0x1c:
			at = 5
		case 0x1d, 0x58:
			at = 9
		case 0x1e:
			at = 13
		case 0x5a:
			at = 25
		case 0x56:
			at = 17
		case 0x57:
			at = 21
		}
		if at != 0 {
			slot := binary.LittleEndian.Uint32(pkt[at:])
			if slot == 0 || slot > 12 {
				return nil
			}
		}
		return append([]byte(nil), pkt...)
	case 0x5C: // Controller Y drop. Keep the page and cell for the hosted ownership check.
		if len(pkt) != 17 {
			return nil
		}
		guid := binary.LittleEndian.Uint32(pkt[1:])
		if guid == 0 || guid == 0xffffffff {
			return nil
		}
		return append([]byte{0x17}, pkt[1:]...)
	case 0x17: // Drop an inventory item by GUID.
		if len(pkt) != 5 {
			return nil
		}
		return pkt
	case 0x18: // PutItemInBuffer (17B UPD = 17B 1.14d: [18 | u32 itemId | u32 x | u32 y | u32 container])
		if len(pkt) < 17 {
			return nil
		}
		return append([]byte(nil), pkt[:17]...)
	case 0x21, 0x28, 0x29, 0x2a: // Two owned items and destination information.
		if len(pkt) != 21 {
			return nil
		}
		src, dst := binary.LittleEndian.Uint32(pkt[1:]), binary.LittleEndian.Uint32(pkt[5:])
		if src == 0 || src == 0xffffffff || dst == 0 || dst == 0xffffffff || src == dst {
			return nil
		}
		return append([]byte(nil), pkt...)
	case 0x24, 0x5e:
		// Both forms carry the expected changes to the other three rows.
		if len(pkt) != clientPacketSizes[pkt[0]] || pkt[len(pkt)-19] >= 16 {
			return nil
		}
		return pkt
	case 0x45, 0x46, 0x55:
		if len(pkt) != clientPacketSizes[pkt[0]] || binary.LittleEndian.Uint32(pkt[1:]) == 0 || binary.LittleEndian.Uint32(pkt[5:]) == 0 {
			return nil
		}
		return pkt
	case 0x53:
		// Quick placement includes the source owner and cell, not a swap GUID.
		if len(pkt) != 21 || binary.LittleEndian.Uint32(pkt[17:]) >= 16 {
			return nil
		}
		return pkt
	case 0x23, 0x25:
		// Normalize to item, expected occupant and belt index.
		size := clientPacketSizes[pkt[0]]
		if len(pkt) != size {
			return nil
		}
		guid := binary.LittleEndian.Uint32(pkt[1:])
		slot := binary.LittleEndian.Uint32(pkt[size-4:])
		if guid == 0 || guid == 0xffffffff || slot >= 16 {
			return nil
		}
		var old uint32
		if pkt[0] != 0x23 {
			old = binary.LittleEndian.Uint32(pkt[5:])
			if old == 0xffffffff {
				old = 0
			}
		}
		if pkt[0] == 0x25 && old == 0 {
			return nil
		}
		raw := binary.LittleEndian.AppendUint32([]byte{0x26}, guid)
		raw = binary.LittleEndian.AppendUint32(raw, old)
		return binary.LittleEndian.AppendUint32(raw, slot)
	case 0x20: // UseItem and Cube transmutation share a variable-length header.
		// The Cube action includes one GUID and packed grid position per ingredient.
		if len(pkt) < 13 || len(pkt) != 13+5*int(pkt[7]) {
			return nil
		}
		return append([]byte(nil), pkt...)
	case 0x26: // Controller UseItem from inventory (36B UPD, 0x2cecf0: u32 itemId@10 -> 13B 1.14d 0x20)
		if len(pkt) < 14 {
			return nil
		}
		out := make([]byte, 13)
		out[0] = 0x20
		copy(out[1:5], pkt[10:14])
		return out
	case 0x35:
		if len(pkt) != 16 {
			return nil
		}
		raw := make([]byte, 17)
		raw[0] = 0x35
		copy(raw[1:5], pkt[4:8])
		copy(raw[5:9], pkt[12:16])
		return raw
	case 0x32, 0x33:
		if len(pkt) != 24 {
			return nil
		}
		raw := make([]byte, 17)
		raw[0] = pkt[0]
		copy(raw[1:5], pkt[9:13])
		copy(raw[5:9], pkt[5:9])
		return raw
	case 0x38, 0x30:
		if len(pkt) != clientPacketSizes[pkt[0]] {
			return nil
		}
		size := 13
		if pkt[0] == 0x30 {
			size = 9
		}
		raw := make([]byte, size)
		copy(raw, pkt)
		return raw
	case 0x36: // HireMerc (17B UPD: [36 | u32 npcId@1 | u16 mercId@5 | ...] -> 9B 1.14d: [36 | u32 npcId@1 | u32 mercId@5])
		if len(pkt) < 7 {
			return nil
		}
		out := make([]byte, 9)
		out[0] = 0x36
		copy(out[1:5], pkt[1:5])
		binary.LittleEndian.PutUint32(out[5:9], uint32(binary.LittleEndian.Uint16(pkt[5:7])))
		return out
	case 0x62: // ResurrectMerc (5B -> 5B: [62 | u32 npcId@1])
		if len(pkt) < 5 {
			return nil
		}
		return append([]byte(nil), pkt[:5]...)
	case 0x13, 0x43: // Controller target interact / ground pickup (9B UPD: [43 | u32 unitType@1 | u32 unitId@5])
		if len(pkt) < 9 {
			return nil
		}
		unitType := binary.LittleEndian.Uint32(pkt[1:5])
		if unitType == 4 { // UNIT_ITEM -> 1.14d 0x16 PickUpItem to inventory
			out := make([]byte, 13)
			out[0] = 0x16
			binary.LittleEndian.PutUint32(out[1:5], 4)
			copy(out[5:9], pkt[5:9])
			return out
		}
		out := make([]byte, 9)
		out[0] = 0x13
		copy(out[1:9], pkt[1:9])
		return out
	case 0x2F: // Talk to NPC (5B -> 9B InteractWithEntity type=1)
		if len(pkt) < 5 {
			return nil
		}
		out := make([]byte, 9)
		out[0] = 0x13
		binary.LittleEndian.PutUint32(out[1:5], 1) // unit type = monster/NPC
		copy(out[5:9], pkt[1:5])                   // npcId
		return out
	case 0x40: // Take warp tile (5B -> 9B InteractWithEntity type=2)
		if len(pkt) < 5 {
			return nil
		}
		log.Printf("D2GS: C2S 0x40 take warp guid=%d", binary.LittleEndian.Uint32(pkt[1:5]))
		out := make([]byte, 9)
		out[0] = 0x13
		binary.LittleEndian.PutUint32(out[1:5], 2) // warp / object
		copy(out[5:9], pkt[1:5])
		return out
	case 0x41: // Operate object (13B -> 9B InteractWithEntity type=2)
		if len(pkt) < 5 {
			return nil
		}
		out := make([]byte, 9)
		out[0] = 0x13
		binary.LittleEndian.PutUint32(out[1:5], 2) // object
		copy(out[5:9], pkt[1:5])
		return out

	case 0x3C: // SelectSkill (9B -> 9B)
		if len(pkt) < 9 {
			return nil
		}
		return append([]byte(nil), pkt[:9]...)
	}
	return nil
}

// isServerOnlyObject filters Draw=0 placeholders from S2C 0x51.
// Use Objects.txt Id since the Expansion divider is not an object.
func isServerOnlyObject(cid uint16) bool {
	switch cid {
	case 45, 61, 65, 66, 71, 72, 76, 78, 255, 269, 321,
		351, 352, 353, 369, 385, 473, 542, 543, 557, 561, 562, 567:
		return true
	default:
		return false
	}
}

// objectRequiresNonZeroMode reports whether an Objects.txt class ID has
// Mode0=0 (e.g. fires 160..162, portals 59..60) so sending mode 0 via S2C 0x51
// triggers a client assertion; these start in mode 2 (OBJMODE_OPENED).
func objectRequiresNonZeroMode(cid uint16) bool {
	switch cid {
	case 59, 60, 131, 160, 161, 162, 189, 565, 566:
		return true
	default:
		return false
	}
}

// --- D2R Switch v1.0.34.0 (UPD) S2C Packet Builders ---

// buildAddRoom07 encodes S2C 0x07 AddRoom (6 bytes).
func buildAddRoom07(tileX, tileY uint16, area byte) []byte {
	r := make([]byte, 6)
	r[0] = 0x07
	binary.LittleEndian.PutUint16(r[1:3], tileX)
	binary.LittleEndian.PutUint16(r[3:5], tileY)
	r[5] = area
	return r
}

// buildRemoveRoom08 encodes S2C 0x08 RemoveRoom (6 bytes, UPD 0x2e7a70).
func buildRemoveRoom08(tileX, tileY uint16, area byte) []byte {
	r := make([]byte, 6)
	r[0] = 0x08
	binary.LittleEndian.PutUint16(r[1:3], tileX)
	binary.LittleEndian.PutUint16(r[3:5], tileY)
	r[5] = area
	return r
}

// buildPlayerInGame5B encodes UPD S2C 0x5B PlayerInGame:
//
//	5B | u16 len | u64 accountish @3 | u32 unitId @0xb | u8 class @0xf |
//	char name[61] @0x10 | u16 level @0x4d | u16 partyId @0x4f | u16 @0x51 |
//	u16 @0x53 | u16 @0x55 | u64 @0x57 | str1 (NUL) @0x5f | str2 (NUL).
//
// Verified against UPD handler 0x2e9ab0 -> 0x2de890.
func buildPlayerInGame5B(unitID uint32, class byte, name string, level uint16, partyID uint16) []byte {
	const hdrLen = 0x5F
	total := hdrLen + 2 // two empty NUL-terminated strings
	b := make([]byte, total)
	b[0] = 0x5B
	binary.LittleEndian.PutUint16(b[1:3], uint16(total))
	binary.LittleEndian.PutUint64(b[3:11], uint64(unitID))
	binary.LittleEndian.PutUint32(b[11:15], unitID)
	b[15] = class
	copy(b[16:76], name)
	if level == 0 {
		level = 1
	}
	binary.LittleEndian.PutUint16(b[0x4D:0x4F], level)
	binary.LittleEndian.PutUint16(b[0x4F:0x51], partyID)
	return b
}

// buildPlayerLeft5C encodes S2C 0x5C PlayerLeftGame (5 bytes).
func buildPlayerLeft5C(unitID uint32) []byte {
	b := make([]byte, 5)
	b[0] = 0x5C
	binary.LittleEndian.PutUint32(b[1:5], unitID)
	return b
}

// buildPlaySound2C encodes S2C 0x2C PlaySound (8 bytes, UPD 0x2e8560):
//
//	2C | u8 unitType | u32 unitId | u16 soundId | u8 0
func buildPlaySound2C(unitType byte, unitID uint32, soundID uint16) []byte {
	b := make([]byte, 8)
	b[0] = 0x2C
	b[1] = unitType
	binary.LittleEndian.PutUint32(b[2:6], unitID)
	binary.LittleEndian.PutUint16(b[6:8], soundID)
	return b
}

// buildPartyRelation8B encodes S2C 0x8B PartyRelation (6 bytes, UPD 0x2ed830):
//
//	8B | u32 playerId | u8 state (0=none, 1=in party, 2=invited)
func buildPartyRelation8B(playerID uint32, state byte) []byte {
	b := make([]byte, 6)
	b[0] = 0x8B
	binary.LittleEndian.PutUint32(b[1:5], playerID)
	b[5] = state
	return b
}

// buildRelationUpdate8C encodes S2C 0x8C RelationshipUpdate (11 bytes, UPD 0x2ed840):
//
//	8C | u32 player1 | u32 player2 | u16 relationState
func buildRelationUpdate8C(player1, player2 uint32, state uint16) []byte {
	b := make([]byte, 11)
	b[0] = 0x8C
	binary.LittleEndian.PutUint32(b[1:5], player1)
	binary.LittleEndian.PutUint32(b[5:9], player2)
	binary.LittleEndian.PutUint16(b[9:11], state)
	return b
}

// buildAssignToParty8D encodes S2C 0x8D AssignPlayerToParty (7 bytes, UPD 0x2ed860):
//
//	8D | u32 playerId | u16 partyId (0xFFFF = none)
func buildAssignToParty8D(playerID uint32, partyID uint16) []byte {
	b := make([]byte, 7)
	b[0] = 0x8D
	binary.LittleEndian.PutUint32(b[1:5], playerID)
	binary.LittleEndian.PutUint16(b[5:7], partyID)
	return b
}

// buildActiveSkill23 encodes S2C 0x23 SetActiveSkill (13 bytes, UPD 0x2e7c00):
//
//	23 | u8 unitType(0) | u32 unitId | u8 hand(0x80=left,0=right) | u16 skillId | u32 itemId(0xFFFFFFFF)
func buildActiveSkill23(unitID uint32, hand byte, skillID uint16) []byte {
	b := make([]byte, 13)
	b[0] = 0x23
	b[1] = 0
	binary.LittleEndian.PutUint32(b[2:6], unitID)
	b[6] = hand
	binary.LittleEndian.PutUint16(b[7:9], skillID)
	binary.LittleEndian.PutUint32(b[9:13], 0xFFFFFFFF)
	return b
}

// buildWaypointMenu63 encodes UPD S2C 0x63 WaypointMenu (17 bytes, UPD 0x2eada0 -> 0x40c670):
//
//	63 | u16 version(0x0102 = 02 01) | 14-byte waypoint bitmask
func buildWaypointMenu63(objID uint32, mask [12]byte) []byte {
	_ = objID
	b := make([]byte, 17)
	b[0] = 0x63
	if mask[0] == 0x02 && mask[1] == 0x01 {
		copy(b[1:13], mask[:])
	} else {
		b[1] = 0x02
		b[2] = 0x01
		copy(b[3:13], mask[2:])
	}
	return b
}

// buildQuestUpdate28 encodes S2C 0x28 with unitType=6 (quest log refresh, 103 bytes).
func buildQuestUpdate28(quests [96]byte) []byte {
	b := make([]byte, 103)
	b[0] = 0x28
	b[1] = 6
	copy(b[7:103], quests[:])
	return b
}

// readBitsLE reads n bits (1..32) starting at LSB bitOff from buf.
func readBitsLE(buf []byte, bitOff, n int) uint32 {
	var v uint32
	for i := 0; i < n; i++ {
		idx := (bitOff + i) >> 3
		if idx >= len(buf) {
			break
		}
		if (buf[idx]>>uint((bitOff+i)&7))&1 != 0 {
			v |= 1 << uint(i)
		}
	}
	return v
}

// buildUpdateSkill21 encodes S2C 0x21 UpdateSkills (12 bytes, verified at
// UPD 0x2e8bec): [21 | u8 unitType(0) | u8 bonus(0) | u32 unitId | u16 skillId | u8 level | u8 0 | u8 0].
func buildUpdateSkill21(unitID uint32, skillID uint16, level byte) []byte {
	b := make([]byte, 12)
	b[0] = 0x21
	b[1] = 0 // player
	b[2] = 0 // base skill
	binary.LittleEndian.PutUint32(b[3:7], unitID)
	binary.LittleEndian.PutUint16(b[7:9], skillID)
	b[9] = level
	return b
}

// buildQuestList52 encodes S2C 0x52 (42 bytes, UPD 0x2ea430): initializes the
// 41-byte client quest-list state at 0x2d4e77d from the 96-byte quest buffer.
func buildQuestList52(quests [96]byte) []byte {
	b := make([]byte, 42)
	b[0] = 0x52
	for i := 0; i < 41 && i*2 < len(quests); i++ {
		b[1+i] = quests[i*2]
	}
	return b
}

// buildQuestAvailability5E encodes S2C 0x5E (38 bytes, UPD 0x2eaba0):
// initializes the 37-byte game quest availability table at 0x2d4e7e1 and sets
// the required initialized flag at 0x2d4e7e0 = 1. Without this packet in the
// join burst, D2R asserts and calls ExitProcess(-1) 62 frames (~2.5s) after
// leaving town into any wilderness area (0x3669e0 -> 0x4bf2b0 -> 0x307338).
func buildQuestAvailability5E() []byte {
	b := make([]byte, 38)
	b[0] = 0x5E
	return b
}

func buildStatU16(stat, value uint16) []byte {
	b := make([]byte, 7)
	b[0] = 0x1E
	binary.LittleEndian.PutUint16(b[1:3], stat)
	binary.LittleEndian.PutUint16(b[3:5], value)
	return b
}

func buildStatU32(stat uint16, value uint32) []byte {
	b := make([]byte, 9)
	b[0] = 0x1F
	binary.LittleEndian.PutUint16(b[1:3], stat)
	binary.LittleEndian.PutUint32(b[5:9], value)
	return b
}

var animationRates = [...]uint16{statVelocityPercent, statAttackRate, statOtherAnimRate}

type playerRates [len(animationRates)]uint16

// buildCharacterStats encodes the base attribute sheet after 0x0B SetLocalPlayer.
func buildCharacterStats(c d2rCharacter) []byte {
	return encodeCharacterStats(c.withDefaults(), playerRates{})
}

// Login defaults restore regular heroes. During play the engine's last
// resource packet owns the current pools, including zero and gear bonuses.
// Call under worldsMu so the refresh cannot pass a newer combat update.
func (p *gsPlayer) liveStatsLocked() []byte {
	c := p.char.withDefaults()
	if p.livePools {
		c.HP, c.Mana, c.Stamina = p.char.HP, p.char.Mana, p.char.Stamina
	}
	if p.dead {
		c.HP = 0
	}
	return encodeCharacterStats(c, p.rates)
}

func encodeCharacterStats(c d2rCharacter, rates playerRates) []byte {
	var out []byte
	out = append(out, buildStatU16(statStrength, c.Strength)...)
	out = append(out, buildStatU16(statDexterity, c.Dexterity)...)
	out = append(out, buildStatU16(statVitality, c.Vitality)...)
	out = append(out, buildStatU16(statEnergy, c.Energy)...)
	out = append(out, buildStatU16(statLevel, uint16(c.Level))...)
	out = append(out, buildStatU16(statStatPts, c.StatPts)...)
	out = append(out, buildStatU16(statNewSkills, c.SkillPts)...)
	for i, stat := range animationRates {
		rate := rates[i]
		if rate == 0 {
			rate = 100
		}
		out = append(out, buildStatU16(stat, rate)...)
	}
	out = append(out, buildStatU32(statExperience, c.XP)...)
	out = append(out, buildStatU32(statGold, c.Gold)...)
	out = append(out, buildStatU32(statGoldBank, c.StashGold)...)
	out = append(out, buildStatU32(statMaxLife, c.MaxHP<<8)...)
	out = append(out, buildStatU32(statLife, c.HP<<8)...)
	out = append(out, buildStatU32(statMaxMana, c.MaxMana<<8)...)
	out = append(out, buildStatU32(statMana, c.Mana<<8)...)
	out = append(out, buildStatU32(statMaxStamina, c.MaxStamina<<8)...)
	out = append(out, buildStatU32(statStamina, c.Stamina<<8)...)
	return out
}

// buildPlayerAlignmentA8 builds a D2R UPD S2C 0xA8 SetState packet (12B) setting
// STATE_ALIGNMENT (0x69 = 105) with STAT_ALIGNMENT (172 = 0xAC, 2 Send Bits) = 2
// (UNIT_ALIGN_GOOD) on playerID. Without this, D2R's UNITS_AreUnitsAligned
// (0x5bf2c0) treats the local player as alignment 0 (EVIL), matching UNIT_TILE
// (pStatListEx == nil -> 0) and causing TargetCheck (0x465b40 -> 0x4663c0) to
// reject dungeon stairs and suppress their [A] interact prompt.
func buildPlayerAlignmentA8(playerID uint32) []byte {
	b := make([]byte, 12)
	b[0] = 0xA8
	b[1] = 0x00                                   // UNIT_PLAYER
	b[2] = 12                                     // UPD totalLen at byte 2 (0x2f02b8)
	binary.LittleEndian.PutUint16(b[3:5], 0x0069) // STATE_ALIGNMENT = 105
	binary.LittleEndian.PutUint32(b[5:9], playerID)
	// 24-bit LSB-first bitstream: statId=172 (9b) | val=2 (2b) | end=0x1FF (9b) = 0x0FFCAC
	b[9] = 0xAC
	b[10] = 0xFC
	b[11] = 0x0F
	return b
}

// A single adjacent step has an unambiguous path. Leave longer moves to
// client pathfinding and preserve any path already supplied by the engine.
func needsMonsterStepPath(pkt []byte) bool {
	if len(pkt) != 22 || pkt[21] != 0 || (pkt[5] != 1 && pkt[5] != 23) {
		return false
	}
	u16 := binary.LittleEndian.Uint16
	dx := int(u16(pkt[6:])) - int(u16(pkt[10:]))
	dy := int(u16(pkt[8:])) - int(u16(pkt[12:]))
	return (dx != 0 || dy != 0) && dx >= -1 && dx <= 1 && dy >= -1 && dy <= 1
}
