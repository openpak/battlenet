package main

import (
	"bytes"
	"encoding/binary"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestWaypointProgress(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
	resetCharacters()
	defer resetCharacters()
	c, _ := addCharacter("test", d2rCharacter{Name: "Hero", Gold: 1700, XP: 12345, StatPts: 4, SkillPts: 2})
	p := gsPlayer{char: c, waypointOpen: true}
	if p.takeWaypoint(3) || p.takeWaypoint(2) {
		t.Fatal("unvisited or non-waypoint destination")
	}
	if !discoverWaypoint(&p.char.Waypoints, 3) || !p.takeWaypoint(3) || p.takeWaypoint(3) {
		t.Fatal("activation must permit exactly one trip")
	}
	saveWaypoints("test", c.ID, p.char.Waypoints, 0)
	updateCharacterProgress("test", c.ID, &charSnapshot{CurrentAct: 1}, 0)
	after, _ := findCharacter("test", c.ID)
	if after.Gold != 1700 || after.XP != 12345 || after.StatPts != 4 || after.SkillPts != 2 || after.Waypoints[2]&2 == 0 {
		t.Fatalf("progress lost: %+v", after)
	}
}

func startProgressGame(t *testing.T, c d2rCharacter) {
	t.Helper()
	startProgressGameSeed(t, c, 0x01403123)
}

func startProgressGameSeed(t *testing.T, c d2rCharacter, seed uint32) {
	t.Helper()
	startProgressMode(t, c, seed, 0, 0)
}
func startProgressMode(t *testing.T, c d2rCharacter, seed uint32, difficulty, act byte) *engineJoinResult {
	t.Helper()
	dir := os.Getenv("BATTLENET_D2_DATA_DIR")
	if dir == "" {
		t.Skip("requires engine tables")
	}
	proc := &d2EngineProc{binPath: resolveEngineBin(), dataDir: dir}
	if err := proc.spawnLocked(); err != nil {
		t.Fatal(err)
	}
	prev := d2Engine
	d2Engine = proc
	t.Cleanup(func() { proc.close(); d2Engine = prev })
	if !engineCreateGame(555, seed, difficulty, act) {
		t.Fatal("create")
	}
	join, ok := engineAddClient(555, 1, c)
	if !ok {
		t.Fatal("add")
	}
	return join
}

func checkMonsterAction(t *testing.T, b []byte) {
	t.Helper()
	want := bytes.Clone(b)
	if b[0] == 0x67 && (b[5] == 1 || b[5] == 23) {
		u16 := binary.LittleEndian.Uint16
		dx := int64(u16(b[6:])) - int64(u16(b[10:]))
		dy := int64(u16(b[8:])) - int64(u16(b[12:]))
		switch dx*dx + dy*dy {
		case 1, 2:
			want[20] = 1
			want = append(want, b[6:10]...)
		}
	}
	if got := translateS2C114dToUPD(b, 1, false); !bytes.Equal(got, want) {
		t.Fatalf("action %x translated to %x, want %x", b, got, want)
	}
}

func checkBloodMoorWalk(t *testing.T, b []byte) {
	t.Helper()
	wire := translateS2C114dToUPD(b[:s2cPacketLen114d(b)], 1, false)
	if len(wire) != 26 || wire[20] != 1 || wire[21] != 0 || !bytes.Equal(wire[22:], b[6:10]) {
		t.Fatalf("missing step path %x", wire)
	}

	if b[5] != 1 {
		t.Fatalf("expected walk mode, got %d", b[5])
	}
	for _, axis := range []int{6, 8} {
		dst := int(binary.LittleEndian.Uint16(b[axis:]))
		src := int(binary.LittleEndian.Uint16(b[axis+4:]))
		if dst-src > 1 || src-dst > 1 {
			t.Fatalf("oversized Blood Moor walk %d to %d", src, dst)
		}
	}
}

// Exercise placement and attacks after the first real collision pass. Move
// beside a visible monster, then keep the player alive throughout the sample.
func TestBloodMoorMovement(t *testing.T) {
	if testing.Short() || os.Getenv("BATTLENET_D2_DATA_DIR") == "" {
		t.Skip("requires engine tables and full run")
	}
	for i := uint32(1); i <= 64; i++ {
		seed := i * 2654435761
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			startProgressGameSeed(t, d2rCharacter{Name: "Hero", Level: 1, Class: 1, HP: 9999, MaxHP: 9999}, seed)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			walks, attacks, spawns := 0, 0, 0
			type point [2]uint16
			positions := make(map[uint32]point)
			// This Fallen used to alternate between (4726,4817) and
			// (4725,4818) instead of getting around the other monsters.
			var pursuer uint32
			reached := false
			readPoint := func(b []byte) point {
				return point{binary.LittleEndian.Uint16(b), binary.LittleEndian.Uint16(b[2:])}
			}
			for tick := 0; tick < 300; tick++ {
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0xac:
						spawns++
						id := binary.LittleEndian.Uint32(b[1:])
						positions[id] = readPoint(b[7:])
						if seed == 2802362286 && positions[id] == (point{4699, 4801}) && binary.LittleEndian.Uint16(b[5:]) == 19 {
							pursuer = id
						}
						if spawns == 1 {
							// Keep the blocked pursuit inside detection. Two other maps have a wall east of the spawn.
							if seed == 2802362286 {
								engineClientPos(555, 1, 4727, 4817)
							} else {
								offset := uint16(4)
								if seed == 1013904226 || seed == 4055616904 {
									offset = 1
								}
								engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+offset, binary.LittleEndian.Uint16(b[9:]))
							}
						}
					case 0x0a:
						if b[1] == 1 {
							delete(positions, binary.LittleEndian.Uint32(b[2:]))
						}
					case 0x15:
						if b[1] == 1 {
							t.Fatalf("monster repositioned at tick %d: %x", tick, b)
						}
					case 0x67:
						walks++
						checkBloodMoorWalk(t, b)
						id := binary.LittleEndian.Uint32(b[1:])
						src, dst := readPoint(b[10:]), readPoint(b[6:])
						last, known := positions[id]
						if !known || src != last || src == dst {
							t.Fatalf("tick %d monster %d last %v known %t walk %v -> %v", tick, id, last, known, src, dst)
						}
						positions[id] = dst
					case 0x6c:
						attacks++
						id := binary.LittleEndian.Uint32(b[1:])
						if last, known := positions[id]; !known || last != readPoint(b[12:]) {
							t.Fatalf("tick %d monster %d last %v known %t attack from %v", tick, id, last, known, readPoint(b[12:]))
						}
						if pursuer != 0 && binary.LittleEndian.Uint32(b[1:]) == pursuer {
							reached = true
						}
					}
				}
			}
			if seed == 2802362286 && !reached {
				t.Fatalf("Fallen %d failed to close and attack", pursuer)
			}
			if walks == 0 || attacks == 0 {
				t.Fatalf("spawns=%d walks=%d attacks=%d", spawns, walks, attacks)
			}
		})
	}
}

func TestBloodMoorCrowdPursuit(t *testing.T) {
	longRangeEncounter(t)
	if testing.Short() || os.Getenv("BATTLENET_D2_DATA_DIR") == "" {
		t.Skip("requires engine tables and full run")
	}
	// Moving packs briefly open and close different paths to a stationary
	// player. Look for repeated crossings of the same edge between attacks.
	for _, tc := range []struct {
		seed uint32
		x, y uint16
	}{
		{4055616904, 4904, 5512},
		{3689921436, 6165, 5385},
		{3894350619, 6128, 5188},
		{2014468692, 4638, 5753},
	} {
		seed := tc.seed
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			startProgressGameSeed(t, d2rCharacter{Name: "Hero", Level: 1, Class: 1, HP: 9999, MaxHP: 9999}, seed)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			type step struct {
				from, to  uint32
				reversals int
			}
			var last step
			var placed bool
			var monster uint32
			var walks, attacks int
			for tick := 0; tick < 1800 && attacks == 0; tick++ {
				if tick == 400 && seed == 3894350619 {
					// Move clear of the pack to give this Fallen an opening.
					engineClientPos(555, 1, 6207, 5217)
				}
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0xac:
						if binary.LittleEndian.Uint16(b[7:]) == tc.x && binary.LittleEndian.Uint16(b[9:]) == tc.y {
							monster = binary.LittleEndian.Uint32(b[1:])
						}
						if !placed {
							engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
							placed = true
						}
					case 0x67:
						checkBloodMoorWalk(t, b)
						if monster == 0 || binary.LittleEndian.Uint32(b[1:]) != monster {
							continue
						}
						walks++

						move := step{from: binary.LittleEndian.Uint32(b[10:]), to: binary.LittleEndian.Uint32(b[6:])}
						if last.from == move.to && last.to == move.from {
							move.reversals = last.reversals + 1
							if move.reversals >= 3 {
								t.Fatalf("monster %d reversed %d times in succession at tick %d", monster, move.reversals, tick)
							}
						}
						last = move
					case 0x6c:
						if monster != 0 && binary.LittleEndian.Uint32(b[1:]) == monster {
							attacks++
							last = step{}
						}
					}
				}
			}
			if walks < 5 || attacks == 0 {
				t.Fatalf("walks=%d attacks=%d", walks, attacks)
			}
		})
	}
}

func TestFallenGateArrival(t *testing.T) {
	for _, hp := range []uint32{1, 40} {
		t.Run(fmt.Sprint(hp), func(t *testing.T) {
			join := startProgressMode(t, d2rCharacter{Name: "Ward", Class: 1, Level: 1, HP: hp, MaxHP: 40}, 0xbdbda936, 0, 0)
			engineTickAll(555)
			engineClientPos(555, 1, 4799, 5667)
			seen := map[uint32]bool{}
			u32 := binary.LittleEndian.Uint32
			life, swings, deaths := hp, 0, 0
			for tick := 0; tick <= 2; tick++ {
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0xac:
						if tick == 0 && binary.LittleEndian.Uint16(b[5:]) == 19 {
							seen[u32(b[1:])] = true
						}
					case 0x6c:
						if b[6] == 0 && u32(b[7:]) == join.PlayerGUID {
							if tick != 2 || !seen[u32(b[1:])] {
								t.Fatalf("tick %d unexpected arrival attack %x", tick, b)
							}
							swings++
						}
					case 0x0d:
						if b[6] == 8 && u32(b[2:]) == join.PlayerGUID {
							if swings == 0 {
								t.Fatal("death before attack")
							}
							deaths++
						}
					case 0x18:
						life = readBitsLE(b, 8, 15)
						if life < hp && swings == 0 {
							t.Fatal("damage before attack")
						}
					}
				}
			}
			if swings != 1 || life != hp-1 || (hp == 1 && deaths != 1) || (hp > 1 && deaths != 0) {
				t.Fatalf("swings=%d life=%d deaths=%d", swings, life, deaths)
			}
		})
	}
}

func TestFallenGateRetreat(t *testing.T) {
	join := startProgressMode(t, d2rCharacter{Name: "Ward", Class: 1, Level: 1, HP: 1, MaxHP: 40}, 0xbdbda936, 0, 0)
	engineTickAll(555)
	engineClientPos(555, 1, 4799, 5667)
	for tick := 0; tick < 10; tick++ {
		if tick == 1 {
			engineClientPos(555, 1, 4800, 5667)
		}
		pkts, rooms, _ := engineTickAll(555)
		if tick <= 1 && (len(rooms) == 0 || rooms[0].LevelID != uint16(2-tick)) {
			t.Fatalf("tick %d missing gate crossing", tick)
		}
		for _, b := range splitGamePackets(t, pkts) {
			if b[0] == 0x6c && b[6] == 0 && binary.LittleEndian.Uint32(b[7:]) == join.PlayerGUID {
				t.Fatalf("tick %d stale attack %x", tick, b)
			}
			if b[0] == 0x18 && readBitsLE(b, 8, 15) == 0 {
				t.Fatalf("tick %d lethal hit after retreat", tick)
			}
		}
	}
}

func TestArrivalCombat(t *testing.T) {
	for _, hp := range []uint32{1, 40} {
		t.Run(fmt.Sprint(hp), func(t *testing.T) {
			join := startProgressMode(t, d2rCharacter{Name: "Camp", Level: 1, Class: 1, HP: hp, MaxHP: 40, StarterReceived: true}, 0x01403123, 0, 0)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			// Reach two zombies before the first visibility update.
			engineClientPos(555, 1, 5675, 5764)
			seen := map[uint32]bool{}
			swings := map[uint32]bool{}
			deaths := 0
			life := hp
			for _, b := range collectGamePackets(t) {
				switch b[0] {
				case 0xac:
					id := binary.LittleEndian.Uint32(b[1:])
					if seen[id] {
						t.Fatalf("duplicate assignment %d", id)
					}
					seen[id] = true
				case 0x6c:
					if binary.LittleEndian.Uint32(b[7:]) != join.PlayerGUID {
						continue
					}
					id := binary.LittleEndian.Uint32(b[1:])
					if !seen[id] || swings[id] || deaths != 0 || !bytes.Equal(translateS2C114dToUPD(b, join.PlayerGUID, false), b) {
						t.Fatalf("attack order %x", b)
					}
					swings[id] = true
				case 0x0d:
					if b[6] == 8 && binary.LittleEndian.Uint32(b[2:]) == join.PlayerGUID {
						if len(swings) == 0 || binary.LittleEndian.Uint16(b[7:]) != 5675 || binary.LittleEndian.Uint16(b[9:]) != 5764 {
							t.Fatalf("death order or position %x", b)
						}
						if !bytes.Equal(translateS2C114dToUPD(b, join.PlayerGUID, false), b) {
							t.Fatal("death lost during translation")
						}
						deaths++
					}
				case 0x18:
					life = readBitsLE(b, 8, 15)
					if len(swings) == 0 || life == 0 && deaths != 1 {
						t.Fatal("life update preceded combat")
					}
				}
			}
			if (hp == 1 && (len(swings) != 1 || deaths != 1 || life != 0)) || (hp == 40 && (len(swings) != 2 || deaths != 0 || life != 39)) {
				t.Fatalf("hp=%d swings=%v deaths=%d", life, swings, deaths)
			}
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x6c || b[0] == 0x0d && b[6] == 8 {
					t.Fatalf("replayed arrival action %x", b)
				}
			}
		})
	}
}

func TestCombatAndDeath(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Hero", Level: 1, Class: 1, HP: 1, MaxHP: 40})
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	counts := map[byte]int{}
	placed := false
	for i := 0; i < 500; i++ {
		pkts, _, _ := engineTickAll(555)
		for _, p := range pkts {
			for b := p.Raw114d; len(b) > 0; {
				n := s2cPacketLen114d(b)
				if n <= 0 || n > len(b) {
					t.Fatalf("cannot parse tick %d %x len %d", i, b[0], len(b))
				}
				counts[b[0]]++
				if b[0] == 0xac && !placed {
					engineClientPos(555, 1, uint16(readBitsLE(b, 56, 16))+1, uint16(readBitsLE(b, 72, 16)))
					placed = true
				}
				if b[0] == 0x67 {
					checkBloodMoorWalk(t, b)
				}
				if b[0] == 0x6c && (b[5] != 10 || b[6] != 0 || binary.LittleEndian.Uint32(b[7:]) == 0) {
					t.Fatalf("unexpected monster attack %x", b[:n])
				}
				if b[0] == 0x0d && (b[1] != 0 || b[6] != 8 || binary.LittleEndian.Uint16(b[7:]) == 0 || binary.LittleEndian.Uint16(b[9:]) == 0 || b[12] != 0) {
					t.Fatalf("unexpected player mode %x", b[:n])
				}
				b = b[n:]
			}
		}
	}
	t.Logf("opcode counts %v", counts)
	if counts[0x67] == 0 || counts[0x6c] == 0 || counts[0x2c] != 0 || counts[0x0d] != 1 {
		t.Error("expected walk, attack and a single death")
	}
	s, ok := engineRemoveClient(555, 1)
	if !ok || s.HP != 0 {
		t.Fatalf("dead player snapshot %+v", s)
	}
}

func checkResourceStat(t *testing.T, stats []byte, id uint16, want uint32) {
	t.Helper()
	found := false
	for len(stats) > 0 {
		n := 7
		switch stats[0] {
		case 0x1e:
		case 0x1f:
			n = 9
		default:
			t.Fatalf("unexpected stat opcode %x", stats[0])
		}
		if len(stats) < n {
			t.Fatal("truncated stat")
		}
		if binary.LittleEndian.Uint16(stats[1:]) == id {
			if found || !bytes.Equal(stats[:n], buildStatU32(id, want<<8)) {
				t.Fatalf("stat %d got %x want %d", id, stats[:n], want)
			}
			found = true
		}
		stats = stats[n:]
	}
	if !found {
		t.Fatalf("missing stat %d", id)
	}
}

func TestDeathReturn(t *testing.T) {
	t.Run("manual", func(t *testing.T) { checkDeathReturn(t, true) })
	t.Run("automatic", func(t *testing.T) { checkDeathReturn(t, false) })
}

func checkDeathReturn(t *testing.T, manual bool) {
	hero := d2rCharacter{Name: "Return", Class: 1, Level: 1, HP: 1, MaxHP: 40}
	startProgressGame(t, hero)
	w := &gsWorld{gameID: 555, engineBacked: true}
	p := &gsPlayer{world: w, connID: 1, ready: true, levelID: 2, char: hero, out: make(chan []byte, 512), knownRooms: map[engineRoom]bool{}, activeRooms: map[engineRoom]bool{}}
	w.players = map[uint32]*gsPlayer{1: p}
	w.byConn = map[uint32]*gsPlayer{1: p}
	worldsMu.Lock()
	old := worlds[555]
	worlds[555] = w
	worldsMu.Unlock()
	defer func() {
		worldsMu.Lock()
		defer worldsMu.Unlock()
		delete(worlds, 555)
		if old != nil {
			worlds[555] = old
		}
	}()
	if !engineLoadState(555, 1, nil, nil) {
		t.Fatal("load starter")
	}
	var tome uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			tome = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if tome == 0 {
		t.Fatal("missing starter tome")
	}
	engineClientWarp(555, 1, 2)
	placed, selected, restored := false, false, false
	var lethal []byte
	for i := 0; i < 500 && !p.dead; i++ {
		packets, rooms, _ := engineTickAll(555)
		for _, r := range rooms {
			p.selectInitialRooms(r.Rooms, r.X, r.Y)
		}
		for _, b := range splitGamePackets(t, packets) {
			if b[0] == 0xac && !placed {
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x19, tome, 0, 0, 0)))
				p.x = binary.LittleEndian.Uint16(b[7:]) + 1
				p.y = binary.LittleEndian.Uint16(b[9:])
				engineClientPos(555, 1, p.x, p.y)
				placed = true
			}
			if b[0] == 0x9d && b[1] == 5 && binary.LittleEndian.Uint32(b[4:]) == tome {
				selected = true
			}
			if selected && b[0] == 0x9d && b[1] == 4 && binary.LittleEndian.Uint32(b[4:]) == tome {
				restored = true
			}
			if b[0] == 0x0d && b[6] == 8 {
				p.id = binary.LittleEndian.Uint32(b[2:])
				lethal = bytes.Clone(b)
				// The last client report may precede the lethal engine position.
				p.x--
				dispatchEngineS2C(engineS2C{GameID: 555, ConnID: 1, Raw114d: b})
			}
			if b[0] == 0x18 {
				dispatchEngineS2C(engineS2C{GameID: 555, ConnID: 1, Raw114d: b})
			}
		}
	}
	if !selected {
		t.Fatal("tome never selected before death")
	}
	if !restored {
		checkDropSequence(t, tome, "place ") // pending item actions flush on the next tick
	}
	if !p.dead || p.id == 0 || p.diedAt.IsZero() {
		t.Fatal("death missing")
	}
	seenDeath := false
	for len(p.out) > 0 {
		if bytes.HasSuffix(<-p.out, lethal) {
			seenDeath = true
		}
	}
	if !seenDeath {
		t.Fatal("missing initial death action")
	}
	seedJoinRoster(t)
	defer resetCharacters()
	stored, _ := addCharacter("return", hero)
	if stored.ID == 0 {
		t.Fatal("create recovery character")
	}
	p.subject, p.charID = "return", stored.ID
	// The engine delivered lethal damage while a level-up was waiting
	// for its checkpoint. The refresh must not refill a dead character.
	p.applyTickSave(tickSave{event: engineEvent{GameID: 555, ConnID: 1, Kind: engEventLevelUp, Arg1: 2}})
	if len(p.out) != 2 {
		t.Fatalf("missing level update: %d packets", len(p.out))
	}
	checkResourceStat(t, <-p.out, statLife, 0)
	if !p.dead || p.char.HP != 0 {
		t.Fatal("level refresh revived the player")
	}
	if roster := <-p.out; roster[0] != 0x5b {
		t.Fatalf("missing roster update %x", roster)
	}
	p.applyTickSave(tickSave{event: engineEvent{GameID: 555, ConnID: 1, Kind: engEventQuest, Arg1: 1, Arg2: 1}})
	if len(p.out) != 3 || (<-p.out)[0] != 0x52 || (<-p.out)[0] != 0x28 {
		t.Fatal("missing quest refresh")
	}
	checkResourceStat(t, <-p.out, statLife, 0)
	if saved, ok := findCharacter(p.subject, p.charID); !ok || saved.Quests[2]&1 == 0 || p.pending != nil {
		t.Fatal("quest save failed during death")
	}
	advanceDeaths(p.diedAt.Add(2 * time.Second))
	advanceDeaths(p.diedAt.Add(3 * time.Second))
	if len(p.out) != 1 {
		t.Fatal("expected one final death mode")
	}
	if b := <-p.out; b[0] != 13 || b[6] != 9 || !bytes.Equal(b[7:11], lethal[7:11]) {
		t.Fatalf("mode %x", b)
	}
	p.char.Flags |= 4
	advanceDeaths(p.diedAt.Add(11 * time.Second))
	p.returnAfterDeath()
	if p.returning {
		t.Fatal("hardcore respawn")
	}
	p.char.Flags &^= 4
	if manual {
		p.returnAfterDeath()
	} else {
		advanceDeaths(p.diedAt.Add(11 * time.Second))
	}
	p.returnAfterDeath() // duplicate requests must not produce another warp
	if !p.returning {
		t.Fatal("no return")
	}
	pkts, rooms, _ := engineTickAll(555)
	if len(rooms) != 1 || rooms[0].LevelID != 1 {
		t.Fatalf("town updates %d", len(rooms))
	}
	dispatchEngineLevelRooms(rooms[0])
	select {
	case warp := <-p.out:
		for len(warp) >= 6 && warp[0] == 7 {
			warp = warp[6:] // AddRoom
		}
		stand := playerStopMode(p.id, rooms[0].X, rooms[0].Y, 7, 128)
		if !bytes.HasPrefix(warp, stand) {
			t.Fatal("local player must be standing before reassignment")
		}
		snap := warp[len(stand):]
		if len(snap) < 11 || snap[0] != 0x15 || snap[1] != 0 || binary.LittleEndian.Uint32(snap[2:]) != p.id ||
			binary.LittleEndian.Uint16(snap[6:]) != rooms[0].X || binary.LittleEndian.Uint16(snap[8:]) != rooms[0].Y || snap[10] != 1 {
			t.Fatal("expected a snap to the town spawn immediately after revival")
		}
		stats := snap[11:]
		for len(stats) >= 6 && stats[0] == 8 {
			stats = stats[6:]
		}
		checkResourceStat(t, stats, statLife, 40)
	default:
		t.Fatal("missing recovery warp")
	}
	// Match the ticker: all engine messages precede the next retry.
	for _, msg := range pkts {
		dispatchEngineS2C(msg)
	}
	for len(p.out) > 0 {
		<-p.out
	}
	if !p.awaitingSpawn || p.spawnRetry.IsZero() {
		t.Fatal("missing spawn confirmation")
	}
	if !manual {
		advanceDeaths(p.spawnRetry)
		if len(p.out) != 1 || !bytes.Equal(<-p.out, playerReassign(p.id, rooms[0].X, rooms[0].Y)) {
			t.Fatal("expected one delayed snap")
		}
		if p.acceptMove(p.x+100, p.y, p.x+100, p.y) || p.x != rooms[0].X || p.spawnRetry.IsZero() {
			t.Fatal("accepted old location")
		}
	}
	if !p.acceptMove(p.x, p.y, p.x+1, p.y) || p.awaitingSpawn || !p.spawnRetry.IsZero() || !p.spawnFallback.IsZero() {
		t.Fatal("town movement did not cancel retry")
	}
	advanceDeaths(time.Now().Add(time.Second))
	if len(p.out) != 0 {
		t.Fatal("snap after movement")
	}
	if p.dead || p.returning || p.levelID != 1 || p.char.HP == 0 {
		t.Fatal("still dead")
	}
	if s, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || s.HP != s.MaxHP || s.HP == 0 {
		t.Fatal("host did not heal")
	}
	checkDropSequence(t, tome, "place ")
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x5c, tome, 0xffffffff, 255, 0)))
	checkDropSequence(t, tome, "")
	engineClientCmd(555, 1, selectItemDrop(tome))
	checkDropSequence(t, tome, "")
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x5c, tome, 0xffffffff, 0, 0)))
	checkDropPackets(t, tome)
}

// Only the owner retires the inventory instance. Reusing the ID on
// the ground must not produce a cursor pickup, even for a held item.
func checkDropPackets(t *testing.T, guid uint32) {
	t.Helper()
	checkDropSequence(t, guid, "remove ground ")
}

func checkDropSequence(t *testing.T, guid uint32, want string) {
	t.Helper()
	var events string
	for _, b := range collectGamePackets(t) {
		switch {
		case b[0] == 0x0a && b[1] == 4 && binary.LittleEndian.Uint32(b[2:]) == guid:
			events += "remove "
		case b[0] == 0x9d && b[1] == 4 && binary.LittleEndian.Uint32(b[4:]) == guid:
			events += "place "
		case (b[0] == 0x9d || b[0] == 0x9c) && binary.LittleEndian.Uint32(b[4:]) == guid:
			if b[0] != 0x9c || b[1] != 0 {
				t.Fatalf("drop sent item action %x/%x", b[0], b[1])
			}
			events += "ground "
		}
	}
	if events != want {
		t.Fatalf("drop order %q", events)
	}
}

func TestSkillSpendAndItemDrop(t *testing.T) {
	c := d2rCharacter{Name: "Hero", Class: 1, SkillPts: 2, Level: 5, Gold: 1700}
	startProgressGame(t, c)
	if !engineLoadState(555, 1, nil, nil) {
		t.Fatal("load")
	}
	pkts, _, _ := engineTickAll(555)
	var guid uint32
	for _, p := range pkts {
		for b := p.Raw114d; len(b) > 0; {
			n := s2cPacketLen114d(b)
			if n <= 0 || n > len(b) {
				t.Fatal("bad frame")
			}
			if b[0] == 0x9d {
				guid = binary.LittleEndian.Uint32(b[4:])
			}
			b = b[n:]
		}
	}
	if guid == 0 {
		t.Fatal("missing starter tome")
	}
	drop := binary.LittleEndian.AppendUint32([]byte{0x5c}, guid)
	drop = append(drop, make([]byte, 12)...)
	if translateC2SUPDTo114d(drop[:16]) != nil {
		t.Fatal("truncated drop")
	}
	drop[13] = 1
	engineClientCmd(555, 1, translateC2SUPDTo114d(drop))
	if a, _, ok := engineQueryState(555, 1); !ok || len(a) != 1 {
		t.Fatal("wrong cell accepted")
	}
	drop[13] = 0
	engineClientCmd(555, 1, translateC2SUPDTo114d(drop))
	engineClientCmd(555, 1, translateC2SUPDTo114d(drop))
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 0 {
		t.Fatalf("drop: %+v", items)
	}
	checkDropPackets(t, guid)
	pick := binary.LittleEndian.AppendUint32([]byte{0x16, 4, 0, 0, 0}, guid)
	engineClientCmd(555, 1, append(pick, 0, 0, 0, 0))
	items, _, ok = engineQueryState(555, 1)
	if !ok || len(items) != 1 || items[0].Quantity != 20 {
		t.Fatalf("pickup: %+v", items)
	}
	engineClientWarp(555, 1, 2)
	p := gsPlayer{world: &gsWorld{gameID: 555}, connID: 1, char: c, class: 1, out: make(chan []byte, 2)}
	p.learnSkill(36, true)
	_, rooms, _ := engineTickAll(555)
	if len(rooms) == 0 {
		t.Fatal("lost warp before stat reply")
	}
	snap, ok := engineRemoveClient(555, 1)
	if !ok || snap.SkillPts != 1 || snap.Gold != 1700 || p.char.Skills[36] != 1 {
		t.Fatalf("exit %+v skills %v", snap, p.char.Skills)
	}
}

func collectGamePackets(t *testing.T) [][]byte {
	t.Helper()
	pkts, _, _ := engineTickAll(555)
	return splitGamePackets(t, pkts)
}

func splitGamePackets(t *testing.T, pkts []engineS2C) [][]byte {
	t.Helper()
	var result [][]byte
	for _, p := range pkts {
		for b := p.Raw114d; len(b) > 0; {
			n := s2cPacketLen114d(b)
			if n <= 0 || n > len(b) {
				t.Fatalf("bad engine packet %#x (%d bytes)", b[0], len(b))
			}
			result = append(result, b[:n])
			b = b[n:]
		}
	}
	return result
}

func TestVendorPurchaseAndSale(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Buyer", Level: 5, Gold: 1700})
	var npc uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 148 {
			npc = binary.LittleEndian.Uint32(b[1:])
			engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
		}
	}
	if npc == 0 {
		t.Fatal("no Akara")
	}
	send := func(raw []byte) {
		t.Helper()
		cmd := translateC2SUPDTo114d(raw)
		if cmd == nil {
			t.Fatalf("untranslated %x", raw)
		}
		engineClientCmd(555, 1, cmd)
	}
	send(binary.LittleEndian.AppendUint32([]byte{0x2f}, npc))
	send(binary.LittleEndian.AppendUint32([]byte{0x38, 1, 0, 0, 0}, npc))
	var offer uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9c && b[1] == 0xb && offer == 0 {
			offer = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if offer == 0 {
		t.Fatal("no supply offer")
	}
	trade := make([]byte, 24)
	trade[0] = 0x32
	binary.LittleEndian.PutUint32(trade[5:], offer)
	binary.LittleEndian.PutUint32(trade[9:], npc)
	send(trade)
	var owned uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			owned = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if owned == 0 {
		t.Fatal("purchase failed")
	}
	trade[0] = 0x33
	binary.LittleEndian.PutUint32(trade[5:], owned)
	send(trade)
	send(trade)
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 0 {
		t.Fatal("item still present after sale")
	}
	s, ok := engineRemoveClient(555, 1)
	if !ok || s.Gold != 1685 {
		t.Fatalf("want 1700-30+15, got %+v", s)
	}
}

func TestLadderSeasonIsolation(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
	resetCharacters()
	defer resetCharacters()
	t.Setenv("BATTLENET_D2_SEASON", "1")
	addCharacter("one", d2rCharacter{Name: "Before", Flags: 0x40})
	t.Setenv("BATTLENET_D2_SEASON", "2")
	addCharacter("two", d2rCharacter{Name: "After", Flags: 0x40})
	if rows := rankedLadderEntries("d2r~seasonid-2"); len(rows) != 1 || rows[0].Char.Name != "After" {
		t.Fatalf("cross-season entries %+v", rows)
	}
	if data := handleBGSLeaderboardRPC("11", 16, pbBytes(1, []byte("d2r~seasonid-2"))); len(data) > 0 {
		t.Fatal("unknown club got global ranks")
	}
}

func TestRepairAndRevival(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Test", Class: 1, Level: 5, Gold: 50})
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "qui", Quality: 2, Container: 1, BodyLoc: 3, ItemLevel: 1, Wear: 4}}, &d2rMerc{Kind: 271, Level: 5, NameID: 3411}) {
		t.Fatal("load")
	}
	var charsi, kashya uint32
	positions := map[uint32][2]uint16{}
	for _, b := range collectGamePackets(t) {
		if b[0] != 0xac {
			continue
		}
		positions[binary.LittleEndian.Uint32(b[1:])] = [2]uint16{binary.LittleEndian.Uint16(b[7:]) + 1, binary.LittleEndian.Uint16(b[9:])}
		switch binary.LittleEndian.Uint16(b[5:]) {
		case 154:
			charsi = binary.LittleEndian.Uint32(b[1:])
		case 150:
			kashya = binary.LittleEndian.Uint32(b[1:])
		}
	}
	if charsi == 0 || kashya == 0 {
		t.Fatal("no smith or captain")
	}
	send := func(raw []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(raw)) }
	talk := func(id uint32) {
		engineClientPos(555, 1, positions[id][0], positions[id][1])
		send(binary.LittleEndian.AppendUint32([]byte{0x2f}, id))
	}
	talk(charsi)
	repair := make([]byte, 16)
	repair[0] = 0x35
	binary.LittleEndian.PutUint32(repair[4:], charsi)
	binary.LittleEndian.PutUint32(repair[12:], 0xffffffff)
	send(repair)
	send(repair)
	talk(kashya)
	send(binary.LittleEndian.AppendUint32([]byte{0x62}, kashya))
	items, merc, ok := engineQueryState(555, 1)
	if !ok || len(items) == 0 || merc == nil || merc.Alive {
		t.Fatalf("free revive or missing state %+v", merc)
	}
	for _, item := range items {
		if item.Wear != 0 {
			t.Fatalf("wear persisted after repair %+v", item)
		}
	}
	s, ok := engineRemoveClient(555, 1)
	if !ok || s.Gold != 47 {
		t.Fatalf("wrong repair charge %+v", s)
	}
}

func TestSkillPrerequisites(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Test", Class: 1, Level: 30, SkillPts: 5})
	if snap, ok := engineClientStat(555, 1, 0x8000|47, 1); !ok || snap.SkillPts != 5 {
		t.Fatalf("learned Fire Ball without Fire Bolt %+v", snap)
	}
	if canTrain(4, 36, 30, 0) || canTrain(1, 36, 1, 1) {
		t.Fatal("invalid class or rank")
	}
}

func TestPeerPlayerSteps(t *testing.T) {
	hero := d2rCharacter{Name: "Runner", Level: 1, HP: 100, MaxHP: 100, StarterReceived: true}
	j := startProgressMode(t, hero, 0x01403123, 0, 0)
	hero.Name = "Watcher"
	peer, ok := engineAddClient(555, 2, hero)
	if !ok {
		t.Fatal("join")
	}
	w := &gsWorld{gameID: 555, engineBacked: true, byConn: map[uint32]*gsPlayer{}, players: map[uint32]*gsPlayer{}}
	for _, join := range []*engineJoinResult{j, peer} {
		p := &gsPlayer{world: w, connID: join.ConnID, id: join.PlayerGUID, ready: true, levelID: j.LevelID, out: make(chan []byte, 8),
			knownRooms: map[engineRoom]bool{}, activeRooms: map[engineRoom]bool{}}
		p.selectInitialRooms(j.Rooms, j.X, j.Y)
		w.byConn[p.connID], w.players[p.id] = p, p
	}
	worldsMu.Lock()
	old := worlds[555]
	worlds[555] = w
	worldsMu.Unlock()
	defer func() {
		worldsMu.Lock()
		defer worldsMu.Unlock()
		if old == nil {
			delete(worlds, 555)
		} else {
			worlds[555] = old
		}
	}()
	engineTickAll(555)
	p, other := w.byConn[1], w.byConn[2]
	other.visiblePeers = map[uint32]bool{p.id: true}
	u16 := binary.LittleEndian.Uint16
	for _, tc := range []struct{ op, action byte }{{1, 1}, {3, 23}} {
		p.x, p.y = j.X-13, j.Y
		engineClientPos(555, 1, p.x, p.y)
		cmd := make([]byte, 210)
		cmd[0] = tc.op
		for i, v := range []uint16{j.X, j.Y, p.x, p.y} {
			binary.LittleEndian.PutUint16(cmd[1+2*i:], v)
		}
		// An already reached goal must never trigger a peer animation.
		still := bytes.Clone(cmd)
		copy(still[1:5], still[5:9])
		p.walkTo(still)
		idle, _, _ := engineTickAll(555)
		for _, b := range splitGamePackets(t, idle) {
			if (b[0] == 0x0f || b[0] == 0x15) && b[1] == 0 && binary.LittleEndian.Uint32(b[2:]) == p.id {
				t.Fatalf("stationary player sent %x", b)
			}
		}
		if len(other.out) != 0 {
			t.Fatal("sent a speculative move for a stationary player")
		}
		p.walkTo(cmd)
		if len(other.out) != 0 || p.x != j.X-13 {
			t.Fatalf("published an uncommitted destination, x=%d peer messages=%d", p.x, len(other.out))
		}
		packets, _, _ := engineTickAll(555)
		for _, msg := range packets {
			for _, b := range splitGamePackets(t, []engineS2C{msg}) {
				if (b[0] == 0x0f || b[0] == 0x15) && b[1] == 0 && binary.LittleEndian.Uint32(b[2:]) == p.id {
					dispatchEngineS2C(engineS2C{GameID: 555, ConnID: msg.ConnID, Raw114d: b})
				}
			}
		}
		if len(p.out) != 0 || p.x != j.X-12 || len(other.out) != 1 {
			t.Fatalf("owner x=%d echoes=%d peer steps=%d", p.x, len(p.out), len(other.out))
		}
		b := <-other.out
		if len(b) != 16 || b[0] != 0x0f || b[6] != tc.action || u16(b[7:]) != p.x || u16(b[9:]) != p.y || u16(b[12:]) != j.X-13 || u16(b[14:]) != j.Y {
			t.Fatalf("op %d step %x", tc.op, b)
		}
	}
}

// Replay the two-client Rogue Encampment route across the x=4000 room edge.
func TestPeerRoomReversal(t *testing.T) {
	hero := d2rCharacter{Name: "Host", Class: 1, Level: 1, HP: 40, MaxHP: 40, StarterReceived: true}
	startProgressMode(t, hero, 0xf376e714, 0, 0)
	hero.Name, hero.Class = "Guest", 4
	peer, ok := engineAddClient(555, 2, hero)
	if !ok {
		t.Fatal("join")
	}
	x, y := uint16(4000), uint16(4939)
	engineClientPos(555, 2, x, y)
	engineTickAll(555)
	// A second command 18 ticks (720 ms) into the walk must replace
	// the remaining path without replaying it or jumping to either end.
	leg := func(op, action byte, dx int, ticks int) int {
		t.Helper()
		cmd := make([]byte, 210)
		cmd[0] = op
		tx, ty := uint16(3992), uint16(4947)
		if dx > 0 {
			tx, ty = 4000, 4939
		}
		for i, v := range []uint16{tx, ty, x, y} {
			binary.LittleEndian.PutUint16(cmd[1+2*i:], v)
		}
		engineClientCmd(555, 2, translateC2SUPDTo114d(cmd))
		count := 0
		for i := 0; i < ticks; i++ {
			packets, _, _ := engineTickAll(555)
			for _, msg := range packets {
				if msg.ConnID != 1 {
					continue
				}
				for _, b := range splitGamePackets(t, []engineS2C{msg}) {
					if (b[0] != 0x0f && b[0] != 0x15) || b[1] != 0 || binary.LittleEndian.Uint32(b[2:]) != peer.PlayerGUID {
						continue
					}
					u16 := binary.LittleEndian.Uint16
					if len(b) != 16 || b[0] != 0x0f || b[6] != action || u16(b[12:]) != x || u16(b[14:]) != y || int(u16(b[7:])) != int(x)+dx || int(u16(b[9:])) != int(y)-dx {
						t.Fatalf("op %d tick %d from (%d,%d), unexpected peer update %x", op, i, x, y, b)
					}
					x, y = u16(b[7:]), u16(b[9:])
					count++
				}
			}
		}
		return count
	}
	if n := leg(3, 23, -1, 40); n != 8 {
		t.Fatalf("run steps = %d", n)
	}
	if n := leg(1, 1, 1, 40); n != 8 {
		t.Fatalf("walk steps = %d", n)
	}
	out := leg(1, 1, -1, 18)
	if out < 1 || out >= 8 {
		t.Fatalf("steps before turn = %d", out)
	}
	if back := leg(3, 23, 1, 45); back != out {
		t.Fatalf("out = %d, back = %d", out, back)
	}
	if n := leg(3, 23, 1, 20); n != 0 {
		t.Fatalf("steps at rest = %d", n)
	}
}

func TestLocalWalkRoomWindow(t *testing.T) {
	w := &gsWorld{gameID: 7730, engineBacked: true}
	current := engineRoom{TileX: 100, TileY: 100, TileW: 5, TileH: 5, Area: 2}
	old := engineRoom{TileX: 60, TileY: 100, TileW: 5, TileH: 5, Area: 2}
	p := &gsPlayer{world: w, id: 8, connID: 1, levelID: 2, ready: true, x: 499, y: 501, out: make(chan []byte, 3),
		knownRooms: map[engineRoom]bool{current: true, old: true}, activeRooms: map[engineRoom]bool{old: true}}
	w.byConn = map[uint32]*gsPlayer{1: p}
	worldsMu.Lock()
	worlds[w.gameID] = w
	worldsMu.Unlock()
	defer func() { worldsMu.Lock(); delete(worlds, w.gameID); worldsMu.Unlock() }()
	echo := playerReassign(p.id, 500, 501)
	echo[10] = 0
	dispatchEngineS2C(engineS2C{GameID: w.gameID, ConnID: 1, Raw114d: echo})
	want := append(buildAddRoom07(100, 100, 2), buildRemoveRoom08(60, 100, 2)...)
	if p.x != 500 || p.y != 501 || !p.activeRooms[current] || p.activeRooms[old] || len(p.out) != 1 || !bytes.Equal(<-p.out, want) {
		t.Fatalf("local step at %d,%d rooms %v", p.x, p.y, p.activeRooms)
	}
	binary.LittleEndian.PutUint16(echo[6:], 900)
	dispatchEngineS2C(engineS2C{GameID: w.gameID, ConnID: 1, Raw114d: echo})
	if p.x != 500 || len(p.out) != 0 {
		t.Fatal("out-of-map step changed the room window")
	}
}

func TestPeerStepRooms(t *testing.T) {
	step := []byte{0x0f, 0, 9, 0, 0, 0, 1, 50, 0, 10, 0, 0, 49, 0, 10, 0}
	sound := []byte{0x2c, 0, 9, 0, 0, 0, 3, 0}
	for _, blocked := range []uint16{0, 49, 50} {
		admit := func(x, y uint16) ([]byte, bool) {
			if x == blocked || y != 10 {
				return nil, false
			}
			return buildAddRoom07(x/5, y/5, 1), true
		}
		got := monsterPaths{}.translate(append(bytes.Clone(step), sound...), 1, false, time.Time{}, admit)
		var want []byte
		if blocked != 49 {
			want = append(want, buildAddRoom07(9, 2, 1)...)
			if blocked != 50 {
				want = append(want, buildAddRoom07(10, 2, 1)...)
				want = append(want, step...)
			}
		}
		if !bytes.Equal(got, append(want, sound...)) {
			t.Fatalf("blocked %d got %x", blocked, got)
		}
	}
}

func TestEntityApproach(t *testing.T) {
	hero := d2rCharacter{Name: "Walker", Level: 1, HP: 100, MaxHP: 100, StarterReceived: true}
	j := startProgressMode(t, hero, 0x01403123, 0, 0)
	hero.Name = "Guide"
	peer, ok := engineAddClient(555, 2, hero)
	if !ok {
		t.Fatal("join")
	}
	engineTickAll(555)
	move := func(id uint32, x, y uint16) {
		t.Helper()
		if ax, ay, ok := engineAnalogPosition(555, id, j.LevelID, x, y, 0); !ok || ax != x || ay != y {
			t.Fatalf("position %d,%d want %d,%d", ax, ay, x, y)
		}
	}
	// The invalid origin is rejected, returning the committed position
	// without replacing or cancelling the pending movement timer.
	position := func() (uint16, uint16) {
		t.Helper()
		x, y, ok := engineAnalogPosition(555, 1, j.LevelID, 0, 0, 0)
		if !ok || x == 0 || y == 0 {
			t.Fatal("missing position")
		}
		return x, y
	}
	for _, op := range []byte{2, 4} {
		move(1, j.X-13, j.Y)
		move(2, j.X, j.Y)
		cmd := make([]byte, 214)
		cmd[0] = op
		binary.LittleEndian.PutUint32(cmd[5:], peer.PlayerGUID)
		engineClientCmd(555, 1, translateC2SUPDTo114d(cmd))
		engineTickAll(555)
		x, y := position()
		if x != j.X-12 {
			t.Fatalf("op %d first step %d,%d from %d,%d", op, x, y, j.X-13, j.Y)
		}
		// The other player comes into contact before the next step.
		move(2, j.X-13, j.Y)
		for range 10 {
			engineTickAll(555)
		}
		if ax, ay := position(); ax != x || ay != y {
			t.Fatalf("op %d pursued old position from %d,%d to %d,%d", op, x, y, ax, ay)
		}
	}
}

func TestMovementBatch(t *testing.T) {
	b := make([]byte, 26)
	b[0], b[5], b[6], b[10], b[20], b[22] = 0x67, 1, 5, 6, 1, 4
	b = append(b, 0x2c, 1, 2, 0, 0, 0, 3, 0)
	if got := translateS2C114dToUPD(b, 1, false); !bytes.Equal(got, b) {
		t.Fatalf("lost trailing sound: %x", got)
	}
	if got := translateS2C114dToUPD(b[:25], 1, false); len(got) != 0 {
		t.Fatalf("forwarded incomplete movement: %x", got)
	}
}

func TestRejectInvalidLoad(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Load", Level: 1})
	if engineLoadState(555, 2, nil, nil) || engineLoadState(555, 1, make([]d2rSavedItem, 513), nil) {
		t.Fatal("missing client or truncated inventory accepted")
	}
	for _, size := range []int{247, engineItemSize - 1, engineItemSize + 1} {
		msg := make([]byte, 11+size)
		binary.LittleEndian.PutUint32(msg, 555)
		msg[4], msg[9] = 1, 1
		d2Engine.mu.Lock()
		err := d2Engine.writeFrameLocked(engOpLoadState, msg)
		if err != nil {
			d2Engine.mu.Unlock()
			t.Fatal(err)
		}
		_, rep, _, err := d2Engine.readReplyLocked()
		d2Engine.mu.Unlock()
		if err != nil || len(rep) != 0 {
			t.Fatalf("invalid record size %d was acknowledged", size)
		}
	}
}

func TestLateSendAfterLeave(t *testing.T) {
	p := &gsPlayer{world: &gsWorld{}, out: make(chan []byte, 1)}
	p.leave()
	p.send([]byte{1})
	if _, ok := <-p.out; ok {
		t.Fatal("late packet")
	}
}

func TestNearbyPartyKillCredit(t *testing.T) {
	checkNearbyPartyKillCredit(t, false)
}

func TestPartyKillCreditAfterDisband(t *testing.T) {
	checkNearbyPartyKillCredit(t, true)
}

func checkNearbyPartyKillCredit(t *testing.T, regroup bool) {
	t.Helper()
	c := d2rCharacter{Name: "Hero", Level: 1, Class: 4, Strength: 150, HP: 500, MaxHP: 500}
	startProgressGame(t, c)
	for id := uint32(2); id <= 3; id++ {
		c.Name = []string{"", "", "Ally", "Other"}[id]
		if _, ok := engineAddClient(555, id, c); !ok {
			t.Fatal("join")
		}
	}
	ally := uint32(2)
	if regroup {
		w := &gsWorld{gameID: 555, nextPartyID: 1, engineBacked: true, players: map[uint32]*gsPlayer{}}
		for id := uint32(1); id <= 3; id++ {
			w.players[id] = &gsPlayer{world: w, id: id, connID: id, ready: true, partyID: noPartyID, invitedBy: map[uint32]bool{}, out: make(chan []byte, 24)}
		}
		action := func(from, op, to byte) { w.players[uint32(from)].handlePartyAction([]byte{0x4f, op, to, 0, 0, 0}) }
		action(1, 4, 2)
		action(3, 4, 2)
		action(2, 6, 1)
		action(2, 6, 3) // obsolete acceptance
		action(2, 7, 2)
		action(3, 4, 1)
		action(1, 6, 3)
		ally = 3
	} else {
		engineParty(555, 1, 1)
		engineParty(555, 2, 1)
	}
	engineTickAll(555)
	for id := uint32(1); id <= 3; id++ {
		engineClientWarp(555, id, 2)
	}
	var target uint32
	var deaths [4]int
	killed := -1
	for i := 0; i < 200; i++ {
		pkts, _, events := engineTickAll(555)
		if killed < 0 && len(events) > 0 {
			s, _ := engineSnapshot(555, 1, engOpQuerySnap)
			if s != nil && s.XP > 0 {
				killed = i
			}
		}
		for _, p := range pkts {
			for b := p.Raw114d; len(b) > 0; {
				n := s2cPacketLen114d(b)
				if n <= 0 || n > len(b) {
					t.Fatal("packet")
				}
				if b[0] == 0x69 && target != 0 && binary.LittleEndian.Uint32(b[1:]) == target {
					if n != 12 || b[5] != 8 || binary.LittleEndian.Uint16(b[6:]) == 0 || binary.LittleEndian.Uint16(b[8:]) == 0 || b[11] != 0 || len(translateS2C114dToUPD(b[:n], 0, false)) != n {
						t.Fatalf("bad death action %x", b[:n])
					}
					deaths[p.ConnID]++
				}
				if b[0] == 0x0a && b[1] == 1 && target != 0 && binary.LittleEndian.Uint32(b[2:]) == target {
					t.Fatal("corpse removed before decay")
				}
				if p.ConnID == 1 && target == 0 && b[0] == 0xac {
					target = binary.LittleEndian.Uint32(b[1:])
					for id := uint32(1); id <= 3; id++ {
						standNear(t, 555, id, 2, uint16(readBitsLE(b, 56, 16))+uint16(id), uint16(readBitsLE(b, 72, 16)), 2)
					}
					break
				}
				b = b[n:]
			}
		}
		if killed >= 0 {
			if i >= killed+5 {
				break
			}
			continue
		}
		if target != 0 {
			engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{6, 1, 0, 0, 0}, target))
		}
	}
	for id := uint32(1); id <= 3; id++ {
		if deaths[id] != 1 {
			t.Errorf("client %d received %d death actions", id, deaths[id])
		}
		s, ok := engineSnapshot(555, id, engOpQuerySnap)
		if !ok || (s.XP > 0) != (id == 1 || id == ally) {
			t.Errorf("client %d target %d snapshot %+v", id, target, s)
		}
	}
}

func TestHardcoreDeathSurvivesReload(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
	resetCharacters()
	defer resetCharacters()
	c, _ := addCharacter("hc", d2rCharacter{Name: "Fallen", Flags: 4})
	markFallen("hc", c.ID)
	updateCharacterProgress("hc", c.ID, &charSnapshot{Level: 2, MaxHP: 45, HP: 42}, 0)
	resetCharacters()
	loadCharacters()
	saved, ok := findCharacter("hc", c.ID)
	if !ok || !saved.fallen() || saved.withDefaults().HP != 0 || saved.runtimeFlags()&12 != 12 {
		t.Fatalf("resurrected %+v", saved)
	}
	if _, _, ok := joinWorld(pendingJoin{subject: "hc", charID: c.ID, char: c}, nil); ok {
		t.Fatal("stale admission")
	}
	soft, _ := addCharacter("sc", d2rCharacter{Name: "Soft"})
	markFallen("sc", soft.ID)
	saved, _ = findCharacter("sc", soft.ID)
	if saved.fallen() || saved.HP == 0 {
		t.Fatal("softcore death became permanent")
	}
}

func TestIndependentDifficultyProgress(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
	resetCharacters()
	defer resetCharacters()
	c, _ := addCharacter("hero", d2rCharacter{Name: "Hero"})
	q := c.Quests
	q[2] = 1
	updateCharacterQuests("hero", c.ID, q, 6, 1)
	wp := c.Waypoints
	discoverWaypoint(&wp, 3)
	saveWaypoints("hero", c.ID, wp, 1)
	saveCharacterSnapshot("hero", c.ID, &charSnapshot{CurrentAct: 1}, 0, nil, nil, 1)
	resetCharacters()
	loadCharacters()
	saved, _ := findCharacter("hero", c.ID)
	for d := byte(0); d < 3; d++ {
		view := saved.forDifficulty(d)
		if (view.Quests[2] != 0) != (d == 1) || (view.Waypoints[2]&2 != 0) != (d == 1) || (view.CurrentAct == 1) != (d == 1) {
			t.Fatalf("difficulty %d leaked or lost data", d)
		}
	}
}

func TestClubMembershipAndContinuation(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
	resetCharacters()
	defer resetCharacters()
	path := t.TempDir() + "/clubs.json"
	t.Setenv("BATTLENET_D2_CLUBS_FILE", path)
	if err := os.WriteFile(path, []byte(`{"42":["11"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"11", "12"} {
		addCharacter(s, d2rCharacter{Flags: 64, Name: "Hero" + s})
	}
	req := append(pbBytes(1, []byte("d2r")), pbVarint(2, 42)...)
	data := handleBGSLeaderboardRPC("11", 16, req)
	if !bytes.Contains(data, []byte("Hero11")) || bytes.Contains(data, []byte("Hero12")) {
		t.Fatal("membership filter")
	}
	if len(handleBGSLeaderboardRPC("11", 16, append(req, pbVarint(3, 1)...))) != 0 {
		t.Fatal("continuation")
	}
	if len(handleBGSLeaderboardRPC("11", 16, pbVarint(2, 43))) != 0 {
		t.Fatal("unknown club")
	}
}

func TestCursorAndControllerPickup(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Cursor", Level: 1})
	if !engineLoadState(555, 1, nil, nil) {
		t.Fatal("load")
	}
	var guid uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d {
			guid = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if guid == 0 {
		t.Fatal("missing starter")
	}
	selectItem := make([]byte, 17)
	selectItem[0] = 0x19
	binary.LittleEndian.PutUint32(selectItem[1:], guid)
	engineClientCmd(555, 1, translateC2SUPDTo114d(selectItem))
	moved := false
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 5 && binary.LittleEndian.Uint32(b[4:]) == guid {
			moved = true
		}
	}
	if !moved {
		t.Fatal("cursor acknowledgement")
	}
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 1 {
		t.Fatal("cursor lost on save")
	}
	engineClientCmd(555, 1, selectItemDrop(guid))
	checkDropSequence(t, guid, "place remove ground ")
	pickup := binary.LittleEndian.AppendUint32([]byte{0x43, 4, 0, 0, 0}, guid)
	engineClientCmd(555, 1, translateC2SUPDTo114d(pickup))
	items, _, ok = engineQueryState(555, 1)
	if !ok || len(items) != 1 || items[0].Quantity != 20 {
		t.Fatal("controller pickup")
	}
}
func selectItemDrop(id uint32) []byte { return binary.LittleEndian.AppendUint32([]byte{0x17}, id) }

func TestControllerSwap(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Swap", Level: 1, Strength: 15, StarterReceived: true})
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "qui", Container: 1, BodyLoc: 3, Quality: 2, ItemLevel: 1}, {Code: "lea", Container: 0, Quality: 2, ItemLevel: 1}}, nil) {
		t.Fatal("load")
	}
	var worn, bag uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d {
			id := binary.LittleEndian.Uint32(b[4:])
			switch b[1] {
			case 6:
				worn = id
			case 4:
				bag = id
			}
		}
	}
	if worn == 0 || bag == 0 {
		t.Fatalf("missing gear %d %d", worn, bag)
	}
	packet := make([]byte, 29)
	packet[0] = 0x57
	binary.LittleEndian.PutUint32(packet[1:], bag)
	binary.LittleEndian.PutUint32(packet[5:], worn)
	binary.LittleEndian.PutUint32(packet[21:], 4)
	engineClientCmd(555, 1, translateC2SUPDTo114d(packet))
	before, _, ok := engineQueryState(555, 1)
	if !ok || len(before) != 2 {
		t.Fatal("missing gear after invalid swap")
	}
	for _, it := range before {
		if it.Code == "lea" && it.Container != 0 {
			t.Fatal("accepted wrong equipment slot")
		}
	}
	binary.LittleEndian.PutUint32(packet[21:], 3)
	engineClientCmd(555, 1, translateC2SUPDTo114d(packet))
	engineClientCmd(555, 1, translateC2SUPDTo114d(packet)) // replay must not reverse the swap
	items, _, ok := engineQueryState(555, 1)
	if !ok || len(items) != 2 {
		t.Fatal("swap lost gear")
	}
	for _, it := range items {
		if (it.Code == "lea") != (it.Container == 1) {
			t.Fatalf("swap failed %+v", items)
		}
	}
}

func TestPotionRecovery(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Healing", Level: 1, HP: 10, MaxHP: 100, StarterReceived: true})
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "hp1", Quality: 2, Quantity: 1, ItemLevel: 1}}, nil) {
		t.Fatal("load")
	}
	var guid uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d {
			guid = binary.LittleEndian.Uint32(b[4:])
		}
	}
	if guid == 0 {
		t.Fatal("potion missing")
	}
	use := make([]byte, 13)
	use[0] = 0x20
	binary.LittleEndian.PutUint32(use[1:], guid)
	engineClientCmd(555, 1, use)
	for i := 0; i <= 192; i++ {
		if i == 0 || i == 96 || i == 192 {
			snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || snap.HP != uint32(10+30*i/192) {
				t.Fatalf("frame %d: %+v", i, snap)
			}
		}
		engineTickAll(555)
	}
}

func TestWornIdentity(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Ward", Level: 60, StarterReceived: true})
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "cap", Quality: 2, ItemLevel: 1}, {Code: "hp1", X: 3, Quality: 2, ItemLevel: 1}, {Code: "ba1", X: 4, Quality: 2, ItemLevel: 1}}, nil) {
		t.Fatal("load")
	}
	var ids []uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 4 {
			ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
		}
	}
	if len(ids) != 3 {
		t.Fatal(ids)
	}
	send := func(op byte, words ...uint32) {
		t.Helper()
		cmd := translateC2SUPDTo114d(goldRequest(op, words...))
		if cmd == nil {
			t.Fatal("packet")
		}
		engineClientCmd(555, 1, cmd)
	}
	check := func(worn bool) {
		t.Helper()
		items, _, ok := engineQueryState(555, 1)
		if !ok || len(items) != 3 {
			t.Fatal("gear lost")
		}
		for _, it := range items {
			if (it.Container == 1) != (worn && it.Code == "cap") || it.Container == 1 && it.BodyLoc != 1 {
				t.Fatalf("unexpected gear %s %d", it.Code, it.BodyLoc)
			}
		}
	}
	for _, op := range []byte{0x1a, 0x1c} {
		if translateC2SUPDTo114d(goldRequest(op, ids[0], 257)) != nil {
			t.Fatal("truncated slot")
		}
	}
	send(0x58, ids[0], 0, 1, 0, 7)
	before, _, ok := engineQueryState(555, 1)
	if !ok || len(before) != 3 || before[0].X != 0 {
		t.Fatal("stale quick unequip moved backpack item")
	}
	send(0x1a, ids[0], 3)
	send(0x1a, ids[1], 1)
	send(0x1a, ids[2], 1)
	check(false)
	send(0x1a, ids[0], 1)
	send(0x1c, ids[1], 1)
	check(true)
	send(0x1c, ids[0], 1)
	check(false)
	send(0x1a, ids[0], 1)
	send(0x1c, ^uint32(0), 1)
	check(false)
}

func TestStorageCursor(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Bag", Level: 12, StarterReceived: true})
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "box", Quality: 2, ItemLevel: 1}, {Code: "rin", Quality: 2, ItemLevel: 1, Container: 3}, {Code: "amu", Quality: 2, ItemLevel: 1, Container: 4}}, nil) {
		t.Fatal("load")
	}
	var ids []uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x51 && binary.LittleEndian.Uint16(b[6:]) == 267 {
			engineClientPos(555, 1, binary.LittleEndian.Uint16(b[8:])+1, binary.LittleEndian.Uint16(b[10:]))
		}
		if b[0] == 0x9d && b[1] == 4 && readBitsLE(b[13:], 57, 3) > 1 {
			ids = append(ids, binary.LittleEndian.Uint32(b[4:]))
		}
	}
	if len(ids) != 2 {
		t.Fatal(ids)
	}
	for i, id := range ids {
		engineClientCmd(555, 1, selectItemDrop(id))
		engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x19, id, 0, 0, uint32(3+i))))
		items, _, ok := engineQueryState(555, 1)
		if !ok || len(items) != 3-i {
			t.Fatal("lost reserved item")
		}
		engineClientCmd(555, 1, selectItemDrop(id))
		engineClientCmd(555, 1, selectItemDrop(id))
		items, _, ok = engineQueryState(555, 1)
		if !ok || len(items) != 2-i {
			t.Fatal("failed storage drop")
		}
	}
}

func TestWeaponCombat(t *testing.T) {
	// Keep the map, first target, stats and attack sequence identical across joins.
	strikes := func(armed bool, wear uint8) int {
		startProgressGame(t, d2rCharacter{Name: "Blade", Level: 5, Class: 4, Strength: 50, Dexterity: 90, HP: 500, MaxHP: 500, StarterReceived: true})
		engineTickAll(555)
		if armed && !engineLoadState(555, 1, []d2rSavedItem{{Code: "gix", Quality: 2, Wear: wear, Container: 1, BodyLoc: 4, ItemLevel: 1}}, nil) {
			t.Fatal("load axe")
		}
		engineClientWarp(555, 1, 2)
		var target uint32
		for i := 0; i < 20 && target == 0; i++ {
			for _, b := range collectGamePackets(t) {
				if b[0] != 0xac {
					continue
				}
				target = binary.LittleEndian.Uint32(b[1:])
				engineClientPos(555, 1, uint16(readBitsLE(b, 56, 16))+1, uint16(readBitsLE(b, 72, 16)))
				break
			}
		}
		if target == 0 {
			t.Fatal("missing target")
		}
		for i := 1; i <= 100; i++ {
			engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{6, 1, 0, 0, 0}, target))
			engineTickAll(555)
			snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok {
				t.Fatal("snapshot")
			}
			if snap.XP > 0 {
				if snap.Strength != 50 || snap.Dexterity != 90 {
					t.Fatalf("base stats changed %+v", snap)
				}
				return i
			}
		}
		t.Fatal("no kill credit")
		return 0
	}
	unarmed, armed := strikes(false, 0), strikes(true, 0)
	if broken := strikes(true, 50); broken != unarmed {
		t.Fatalf("broken axe required %d strikes, unarmed %d", broken, unarmed)
	}
	if armed >= unarmed {
		t.Fatalf("axe required %d strikes, unarmed %d", armed, unarmed)
	}
	t.Logf("axe %d, unarmed %d", armed, unarmed)
}

func TestWeaponSkillTarget(t *testing.T) {
	for _, tc := range []struct {
		name         string
		class, skill byte
	}{{"Berserk", 4, 152}, {"LifeTap", 2, 82}} {
		t.Run(tc.name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Knight", Class: uint64(tc.class), Level: 35, HP: 100, MaxHP: 500, Mana: 100, MaxMana: 100, Strength: 80, Dexterity: 90, StarterReceived: true, Skills: map[uint16]uint8{uint16(tc.skill): 1}})
			if !engineLoadState(555, 1, []d2rSavedItem{{Code: "gix", Quality: 2, Container: 1, BodyLoc: 4, ItemLevel: 1}}, nil) {
				t.Fatal("load axe")
			}
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			var target uint32
			var x, y uint16
			for _, b := range collectGamePackets(t) {
				if b[0] != 0xac {
					continue
				}
				target = binary.LittleEndian.Uint32(b[1:])
				x, y = uint16(readBitsLE(b, 56, 16)), uint16(readBitsLE(b, 72, 16))
				break
			}
			if target == 0 {
				t.Fatal("missing enemy")
			}
			engineClientCmd(555, 1, []byte{0x3c, tc.skill, 0, 0, 0, 255, 255, 255, 255})
			send := func(p []byte) { engineClientCmd(555, 1, translateC2SUPDTo114d(p)) }
			snap := func() *charSnapshot {
				s, ok := engineSnapshot(555, 1, engOpQuerySnap)
				if !ok {
					t.Fatal("snapshot")
				}
				return s
			}
			if tc.skill == 152 {
				engineClientPos(555, 1, x+50, y)
				send(goldRequest(0x0d, 1, target))
				if s := snap(); s.Mana != 100 || s.XP != 0 {
					t.Fatalf("out-of-range strike %+v", s)
				}
			}
			engineClientPos(555, 1, x+1, y)
			if tc.skill == 82 {
				send(goldRequest(0x0d, 1, target))
			}
			for range 4 {
				if tc.skill == 152 {
					send(binary.LittleEndian.AppendUint16(binary.LittleEndian.AppendUint16([]byte{0x0b}, x), y))
				} else {
					send(goldRequest(6, 1, target))
				}
				engineTickAll(555)
				s := snap()
				if s.XP > 0 {
					if s.Mana >= 100 || tc.skill == 82 && s.HP <= 100 {
						t.Fatalf("missing skill effect %+v", s)
					}
					t.Logf("HP %d mana %d XP %d", s.HP, s.Mana, s.XP)
					return
				}
			}
			t.Fatalf("no kill %+v", snap())
		})
	}
}

// Assignments follow map iteration order. Identify the intended encounter
// by class and position so nearby companions cannot replace the target.
type encounterTarget struct{ class, x, y uint16 }

func (e encounterTarget) matches(b []byte) bool {
	return b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == e.class && binary.LittleEndian.Uint16(b[7:]) == e.x && binary.LittleEndian.Uint16(b[9:]) == e.y
}

func TestZealSequence(t *testing.T) {
	// From the open tile west of this Fallen, 55 strength requires a follow-up strike.
	startProgressGame(t, d2rCharacter{Name: "Knight", Class: 3, Level: 30, HP: 500, MaxHP: 500, Mana: 100, MaxMana: 100, Strength: 55, Dexterity: 90, StarterReceived: true, Skills: map[uint16]uint8{106: 4}})
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	var target uint32
	for _, b := range collectGamePackets(t) {
		if !(encounterTarget{19, 5741, 5739}).matches(b) {
			continue
		}
		target = binary.LittleEndian.Uint32(b[1:])
		standNear(t, 555, 1, 2, binary.LittleEndian.Uint16(b[7:])-1, binary.LittleEndian.Uint16(b[9:]), 2)
		break
	}
	if target == 0 {
		t.Fatal("missing enemy")
	}
	engineClientCmd(555, 1, []byte{0x3c, 106, 0, 0, 0, 255, 255, 255, 255})
	attack := translateC2SUPDTo114d(goldRequest(0x0d, 1, target))
	snap := func() *charSnapshot {
		s, ok := engineSnapshot(555, 1, engOpQuerySnap)
		if !ok {
			t.Fatal("snapshot")
		}
		return s
	}
	engineClientCmd(555, 1, attack)
	mana := snap().Mana
	if mana >= 100 {
		t.Fatal("no mana spent")
	}
	engineClientCmd(555, 1, attack)
	if snap().Mana != mana {
		t.Fatal("held input charged twice")
	}
	for frame := 1; frame <= 25; frame++ {
		engineTickAll(555)
		s := snap()
		if s.XP > 0 {
			if frame < 5 || s.Mana < mana {
				t.Fatalf("invalid follow-up at frame %d: %+v", frame, s)
			}
			t.Logf("Zeal kill at frame %d, mana %d XP %d", frame, s.Mana, s.XP)
			return
		}
	}
	t.Fatal("no follow-up kill")
}

func TestChainLightningImpact(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Storm", Class: 1, Level: 45, HP: 500, MaxHP: 500, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{53: 20}})
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	var target uint32
	for _, b := range collectGamePackets(t) {
		if b[0] != 0xac {
			continue
		}
		target = binary.LittleEndian.Uint32(b[1:])
		engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
		break
	}
	if target == 0 {
		t.Fatal("missing enemy")
	}
	engineClientCmd(555, 1, []byte{0x3c, 53, 0, 0, 0, 255, 255, 255, 255})
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 1, target)))
	for frame := 1; frame <= 10; frame++ {
		engineTickAll(555)
		s, ok := engineSnapshot(555, 1, engOpQuerySnap)
		if !ok || s.Mana >= 500 {
			t.Fatal("missing cast")
		}
		if s.XP > 0 {
			t.Logf("Chain Lightning frame %d XP %d mana %d", frame, s.XP, s.Mana)
			return
		}
	}
	t.Fatal("no credited lightning damage")
}

func TestPoisonPartyCredit(t *testing.T) {
	c := d2rCharacter{Name: "Venom", Class: 2, Level: 30, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{73: 20}}
	startProgressGame(t, c)
	for id := uint32(1); id <= 3; id++ {
		if id != 1 {
			c.Name = []string{"", "", "Ally", "Other"}[id]
			c.Skills = map[uint16]uint8{73: 1}
			if _, ok := engineAddClient(555, id, c); !ok {
				t.Fatal("join")
			}
		}
		if !engineLoadState(555, id, []d2rSavedItem{{Container: 1, BodyLoc: 4, Code: "dgr", Quality: 2, Quantity: 1, ItemLevel: 1}}, nil) {
			t.Fatal("gear")
		}
		if id < 3 {
			engineParty(555, id, 1)
		}
	}
	engineTickAll(555)
	for id := uint32(1); id <= 3; id++ {
		// This target survives both physical stabs so the poison decides credit.
		engineClientWarp(555, id, 4)
	}
	var target uint32
	for _, b := range collectGamePackets(t) {
		if b[0] != 0xac {
			continue
		}
		target = binary.LittleEndian.Uint32(b[1:])
		for id := uint32(1); id <= 3; id++ {
			engineClientPos(555, id, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
		}
		break
	}
	if target == 0 {
		t.Fatal("no monster")
	}
	for _, id := range []uint32{1, 3} {
		engineClientCmd(555, id, []byte{0x3c, 73, 0, 0, 0, 255, 255, 255, 255})
		engineClientCmd(555, id, translateC2SUPDTo114d(goldRequest(0x0d, 1, target)))
		snap, ok := engineSnapshot(555, id, engOpQuerySnap)
		if !ok || snap.Mana >= 500 || snap.XP != 0 {
			t.Fatalf("cast %d: %+v", id, snap)
		}
	}
	kills := [4]int{}
	for frame := 1; frame <= 60; frame++ {
		_, _, events := engineTickAll(555)
		for _, ev := range events {
			if ev.Kind == engEventMonsterKill {
				if frame <= 1 {
					t.Fatalf("kill on frame %d before sustained poison", frame)
				}
				t.Logf("poison kill on frame %d", frame)
				kills[ev.ConnID]++
			}
		}
	}
	if kills != [4]int{0, 1, 1, 0} {
		t.Fatalf("kill events %v", kills)
	}
	for id := uint32(1); id <= 3; id++ {
		s, ok := engineSnapshot(555, id, engOpQuerySnap)
		if !ok || (s.XP > 0) != (id < 3) {
			t.Fatalf("poison owner and party: player %d %+v", id, s)
		}
		t.Logf("player %d poison XP %d", id, s.XP)
	}
}

func TestControllerRemedies(t *testing.T) {
	for _, code := range []string{"yps", "wms", "vps"} {
		t.Run(code, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Hero", Level: 1, Stamina: 12, MaxStamina: 99, StarterReceived: true})
			if !engineLoadState(555, 1, []d2rSavedItem{{Code: code, Quality: 2, Quantity: 1, ItemLevel: 1}}, nil) {
				t.Fatal("load")
			}
			var guid uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 {
					guid = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if guid == 0 {
				t.Fatal("missing remedy")
			}
			use := make([]byte, 36)
			use[0] = 0x26
			binary.LittleEndian.PutUint32(use[10:], guid)
			for range 2 {
				engineClientCmd(555, 1, translateC2SUPDTo114d(use))
			}
			snap, items, _, ok := d2Engine.checkpoint(555, 1, false)
			want := uint32(12)
			if code == "vps" {
				want = 99
			}
			if !ok || len(items) != 0 || snap.Stamina != want {
				t.Fatalf("items %d, snapshot %+v", len(items), snap)
			}
		})
	}
}

func TestShadowStateChanges(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Shadow", Class: 6, Level: 35, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{258: 1, 264: 1, 267: 1}})
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac {
			x = binary.LittleEndian.Uint16(b[7:])
			y = binary.LittleEndian.Uint16(b[9:])
			break
		}
	}
	if x == 0 {
		t.Fatal("no hostile")
	}
	engineClientPos(555, 1, x-1, y)
	engineTickAll(555)
	cast := func(skill uint16) {
		engineClientCmd(555, 1, []byte{0x3c, byte(skill), byte(skill >> 8), 0, 0, 255, 255, 255, 255})
		cmd := binary.LittleEndian.AppendUint16([]byte{0x0c}, x)
		engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(cmd, y))
	}
	states := func(want ...uint16) int {
		t.Helper()
		var got []uint16
		targets := 0
		for _, b := range collectGamePackets(t) {
			if b[0] != 0xa7 && b[0] != 0xa9 {
				continue
			}
			up := translateS2C114dToUPD(b, 0, false)
			if len(up) != 8 || up[0] != b[0] || up[1] != b[1] || binary.LittleEndian.Uint32(up[4:]) != binary.LittleEndian.Uint32(b[2:]) || binary.LittleEndian.Uint16(up[2:]) != uint16(b[6]) {
				t.Fatalf("bad state %x -> %x", b, up)
			}
			if b[1] == 1 && b[6] == 156 && b[0] == 0xa7 {
				targets++
			}
			if b[1] == 0 {
				got = append(got, uint16(b[0])<<8|uint16(b[6]))
			}
		}
		if len(got) != len(want) {
			t.Fatalf("got %x want %x", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got %x want %x", got, want)
			}
		}
		return targets
	}
	cast(267)
	states(0xa79f)
	states()
	cast(258)
	states(0xa99f, 0xa79d)
	cast(264)
	n := states(0xa799)
	if n == 0 {
		t.Fatal("no nearby monsters affected by cloak")
	}
	t.Logf("Cloak affected %d monsters", n)
	if states() != 0 {
		t.Fatal("duplicate cloak")
	}
}

func TestRavenBlindness(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Feather", Class: 5, Level: 40, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{221: 1}})
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac {
			x = binary.LittleEndian.Uint16(b[7:])
			y = binary.LittleEndian.Uint16(b[9:])
			break
		}
	}
	if x == 0 {
		t.Fatal("no hostile")
	}
	engineClientPos(555, 1, x-1, y)
	engineTickAll(555)
	engineClientCmd(555, 1, []byte{0x3c, 221, 0, 0, 0, 255, 255, 255, 255})
	cmd := binary.LittleEndian.AppendUint16([]byte{0x0c}, x)
	engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(cmd, y))
	var bird uint32
	var blind, attacks int
	for frame := 1; frame <= 125; frame++ {
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0xac:
				if binary.LittleEndian.Uint16(b[5:]) == 419 {
					bird = binary.LittleEndian.Uint32(b[1:])
				}
			case 0xa7:
				if b[1] == 1 && b[6] == 23 {
					blind++
				}
			case 0x6c:
				if bird != 0 && binary.LittleEndian.Uint32(b[7:]) == bird {
					t.Fatal("raven targeted")
				}
				if bird != 0 && binary.LittleEndian.Uint32(b[1:]) == bird {
					attacks++
				}
			}
		}
		if bird != 0 && blind > 0 && attacks > 0 {
			t.Logf("raven %d, blinds %d, attacks %d by frame %d", bird, blind, attacks, frame)
			return
		}
	}
	t.Fatalf("raven %d, blinds %d, attacks %d", bird, blind, attacks)
}

func TestMonsterControl(t *testing.T) {
	for _, tc := range []struct {
		name  string
		class uint64
		skill uint16
		state byte
	}{
		{"Confuse", 2, 81, 59}, {"Attract", 2, 86, 57}, {"Terror", 2, 77, 56}, {"Taunt", 4, 137, 27}, {"MindBlast", 6, 273, 21}, {"Conversion", 3, 116, 53},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rank := uint8(1)
			if tc.skill == 116 {
				rank = 20
			}
			startProgressGame(t, d2rCharacter{Name: "Control", Class: tc.class, Level: 40, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{tc.skill: rank}})
			engineTickAll(555)
			// Use a target that survives Mind Blast so the state is observable.
			if tc.skill == 273 {
				engineClientWarp(555, 1, 7)
			} else {
				engineClientWarp(555, 1, 4)
			}
			var target uint32
			for _, b := range collectGamePackets(t) {
				if b[0] != 0xac {
					continue
				}
				target = binary.LittleEndian.Uint32(b[1:])
				engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])-1, binary.LittleEndian.Uint16(b[9:]))
				break
			}
			if target == 0 {
				t.Fatal("no enemy")
			}
			engineClientCmd(555, 1, []byte{0x3c, byte(tc.skill), byte(tc.skill >> 8), 0, 0, 255, 255, 255, 255})
			var applied int
			for tick := 0; tick < 100; tick++ {
				if tick == 0 || tc.skill == 116 && tick%10 == 0 {
					engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 1, target)))
				}
				for _, b := range collectGamePackets(t) {
					if b[0] != 0xa7 || b[1] != 1 {
						continue
					}
					id := binary.LittleEndian.Uint32(b[2:])
					if b[6] == 21 && tc.skill != 273 {
						t.Fatalf("unrelated stun on %d", id)
					}
					if b[6] == tc.state || tc.skill == 273 && b[6] == 53 {
						if id == target {
							applied++
						}
						if (tc.skill == 86 || tc.skill == 137 || tc.skill == 116) && id != target {
							t.Fatal("wrong target")
						}
					}
				}
				if applied == 1 {
					t.Logf("target %d changed on frame %d", target, tick+1)
					return
				}
			}
			t.Fatalf("target %d, applications %d", target, applied)
		})
	}
}

func TestTerrorRetreat(t *testing.T) {
	leader := [...]encounterTarget{
		{160, 5304, 5372}, {6, 5261, 5373}, {0, 5357, 5333}, {6, 5228, 5335},
		{15, 5303, 5285}, {53, 5262, 5334}, {15, 5286, 5373}, {0, 5337, 5373},
		{0, 5329, 5372}, {0, 5339, 5332}, {160, 5305, 5359}, {0, 5328, 5358},
		{0, 5277, 5342}, {6, 5260, 5361}, {15, 5357, 5290}, {6, 5330, 5372},
		{53, 5269, 5332}, {0, 5268, 5314}, {0, 5295, 5355}, {53, 5316, 5323},
		{0, 5283, 5302}, {160, 5323, 5324}, {15, 5287, 5351}, {160, 5243, 5373},
	}
	for seed := uint32(1); seed <= 24; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			startProgressGameSeed(t, d2rCharacter{Name: "Control", Class: 2, Level: 40, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{77: 1}}, seed)
			engineTickAll(555)
			engineClientWarp(555, 1, 4)
			var target uint32
			var x, y int
			// Seed 22 has a unique archer and four ordinary followers.
			archers := map[uint32]bool{}
			for _, b := range collectGamePackets(t) {
				if seed == 22 && b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 160 {
					archers[binary.LittleEndian.Uint32(b[1:])] = true
				}
				if !leader[seed-1].matches(b) {
					continue
				}
				target = binary.LittleEndian.Uint32(b[1:])
				x, y = int(binary.LittleEndian.Uint16(b[7:]))+1, int(binary.LittleEndian.Uint16(b[9:]))
				// Use open ground for flying targets. Approach from the west on seed 10 to leave an escape route.
				switch seed {
				case 7:
					x, y = 5289, 5374
				case 10:
					x, y = 5338, 5332
				case 15:
					x, y = 5359, 5291
				}
				x, y = standNear(t, 555, 1, 4, uint16(x), uint16(y), 0)
			}
			delete(archers, target)
			if seed == 22 && len(archers) != 4 {
				t.Fatalf("expected four archer minions, got %d", len(archers))
			}
			if target == 0 {
				t.Fatal("missing enemy")
			}
			engineClientCmd(555, 1, []byte{0x3c, 77, 0, 0, 0, 255, 255, 255, 255})
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 1, target)))
			distance := func(pos []byte) int {
				dx, dy := int(binary.LittleEndian.Uint16(pos))-x, int(binary.LittleEndian.Uint16(pos[2:]))-y
				return dx*dx + dy*dy
			}
			// Three of the selected Stony Field targets are unique.
			// Terror must leave them alone.
			unique := seed == 6 || seed == 13 || seed == 22
			afraid, followerAfraid := false, false
			walks := 0
			for range 100 {
				for _, b := range collectGamePackets(t) {
					if b[0] == 0xa7 && b[1] == 1 && b[6] == 56 {
						id := binary.LittleEndian.Uint32(b[2:])
						if id != target {
							followerAfraid = followerAfraid || archers[id]
							continue
						}
						if unique {
							t.Fatal("unique monster affected by Terror")
						}
						afraid = true
					}
					if !afraid || b[0] != 0x67 || binary.LittleEndian.Uint32(b[1:]) != target {
						continue
					}
					checkBloodMoorWalk(t, b)
					if distance(b[6:]) <= distance(b[10:]) {
						t.Fatalf("fear walk toward caster %x", b)
					}
					walks++
					if walks == 3 {
						return
					}
				}
			}
			if seed == 22 && !followerAfraid {
				t.Fatal("Terror did not affect any archer minion")
			}
			if !unique {
				t.Fatalf("fear applied=%v, walks=%d", afraid, walks)
			}
		})
	}
}

func TestPsychicHammer(t *testing.T) {
	for _, aim := range []string{"unit", "ground"} {
		t.Run(aim, func(t *testing.T) {
			startProgressGameSeed(t, d2rCharacter{Name: "Hammer", Class: 6, Level: 20, HP: 500, MaxHP: 500, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{253: 1}}, 1)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			var target uint32
			var x, y uint16
			for _, b := range collectGamePackets(t) {
				if b[0] != 0xac || binary.LittleEndian.Uint16(b[5:]) != 63 {
					continue
				}
				target = binary.LittleEndian.Uint32(b[1:])
				x, y = binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])
				break
			}
			if target == 0 {
				t.Fatal("missing enemy")
			}
			engineClientPos(555, 1, x-1, y)
			engineClientCmd(555, 1, []byte{0x3c, 253, 0, 0, 0, 255, 255, 255, 255})
			cmd := goldRequest(0x0d, 1, target)
			if aim == "ground" {
				cmd = goldRequest(0x0c, uint32(x)|uint32(y)<<16, 0)
			}
			engineClientCmd(555, 1, translateC2SUPDTo114d(cmd))
			var moved, hurt int
			for tick := 0; tick < 3; tick++ {
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0x67:
						if binary.LittleEndian.Uint32(b[1:]) != target {
							continue
						}
						if b[5] == 1 && binary.LittleEndian.Uint16(b[6:]) == x+1 && binary.LittleEndian.Uint16(b[8:]) == y && binary.LittleEndian.Uint16(b[10:]) == x && binary.LittleEndian.Uint16(b[12:]) == y {
							moved++
						} else {
							t.Fatalf("unexpected movement during knockback at tick %d: %x", tick, b)
						}
					case 0xab:
						if b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == target && b[6] < 128 {
							hurt++
						}
					}
				}
			}
			if moved != 1 || hurt == 0 {
				t.Fatalf("target %d at (%d,%d), moves %d hits %d", target, x, y, moved, hurt)
			}
		})
	}
}

func TestSpellArrival(t *testing.T) {
	for _, tc := range []struct {
		name     string
		class    uint64
		skill    byte
		earliest int
	}{
		{"Nova", 1, 48, 7}, {"FireBall", 1, 47, 8}, {"IceBlast", 1, 45, 13}, {"BoneSpear", 2, 84, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startProgressGameSeed(t, d2rCharacter{Name: "Tempest", Class: tc.class, Level: 45, HP: 500, MaxHP: 500, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{uint16(tc.skill): 20}}, 1)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			var target uint32
			for _, b := range collectGamePackets(t) {
				if b[0] != 0xac || binary.LittleEndian.Uint16(b[5:]) != 63 {
					continue
				}
				target = binary.LittleEndian.Uint32(b[1:])
				engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])-12, binary.LittleEndian.Uint16(b[9:]))
				break
			}
			if target == 0 {
				t.Fatal("missing enemy")
			}
			engineClientCmd(555, 1, []byte{0x3c, tc.skill, 0, 0, 0, 255, 255, 255, 255})
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 1, target)))
			for frame := 1; frame <= 24; frame++ {
				engineTickAll(555)
				s, ok := engineSnapshot(555, 1, engOpQuerySnap)
				if !ok || s.Mana >= 500 {
					t.Fatal("missing spell cast")
				}
				if s.XP > 0 {
					if frame < tc.earliest {
						t.Fatalf("hit too early on frame %d", frame)
					}
					t.Logf("spell arrived on frame %d, XP %d", frame, s.XP)
					return
				}
			}
			t.Fatal("no credited spell damage")
		})
	}
}

// Inspect server-side missiles before translation. Switch renders its
// own spell effects and cannot consume type 3 CreateObject packets.
func TestTimedSpells(t *testing.T) {
	for _, tc := range []struct {
		name          string
		skill         byte
		parent, child uint16
		frames        int
		seed          uint32
	}{
		{"Meteor", 56, 101, 240, 61, 1},
		{"Blizzard", 59, 158, 159, 101, 1},
		{"OrbWall", 64, 260, 262, 31, 1},
		{"OrbOpen", 64, 260, 262, 31, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startProgressGameSeed(t, d2rCharacter{Name: "Tundra", Class: 1, Level: 45, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{uint16(tc.skill): 20}}, tc.seed)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			var target uint32
			var x, y uint16
			rat := encounterTarget{63, 5572, 5929}
			if tc.seed == 3 {
				rat = encounterTarget{63, 5029, 4717}
			}
			for _, b := range collectGamePackets(t) {
				if !rat.matches(b) {
					continue
				}
				target = binary.LittleEndian.Uint32(b[1:])
				x, y = binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])
				distance := uint16(12)
				if tc.seed == 3 {
					distance = 8
				}
				if tc.skill == 64 && tc.seed == 1 {
					distance = 11
				}
				engineClientPos(555, 1, x-distance, y)
				break
			}
			if target == 0 {
				t.Fatal("missing quill rat")
			}
			engineClientCmd(555, 1, []byte{0x3c, tc.skill, 0, 0, 0, 255, 255, 255, 255})
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 1, target)))
			parents, children, first, credit := 0, 0, 0, 0
			for frame := 1; frame <= tc.frames; frame++ {
				for _, b := range collectGamePackets(t) {
					if b[0] != 0x51 || b[1] != 3 {
						continue
					}
					switch binary.LittleEndian.Uint16(b[6:]) {
					case tc.parent:
						parents++
						if tc.skill != 64 && (binary.LittleEndian.Uint16(b[8:]) != x || binary.LittleEndian.Uint16(b[10:]) != y) {
							t.Fatalf("cast at wrong point %x", b)
						}
					case tc.child:
						children++
						if tc.skill == 64 {
							// Seed 1 has a wall three cells behind the quill rat.
							wantX := x + 10
							if tc.seed == 1 {
								wantX = x + 2
							}
							if binary.LittleEndian.Uint16(b[8:]) != wantX || binary.LittleEndian.Uint16(b[10:]) != y {
								t.Fatalf("burst at wrong point %x", b)
							}
						}
						if tc.skill == 59 && (frame-1)%4 != 0 {
							t.Fatalf("shard emitted off cadence at frame %d", frame)
						}
						if first == 0 {
							first = frame
						}
					}
				}
				if credit == 0 {
					s, ok := engineSnapshot(555, 1, engOpQuerySnap)
					if !ok || s.Mana >= 500 {
						t.Fatal("missing cast")
					}
					if s.XP > 0 {
						credit = frame
					}
				}
			}
			t.Logf("parents %d children %d first emission %d first XP %d", parents, children, first, credit)
			if parents != 1 || children == 0 {
				t.Fatal("missing spell effects")
			}
			switch tc.skill {
			case 56:
				if first != 60 || children != 1 || credit != 60 {
					t.Fatal("wrong impact time")
				}
			case 59:
				if children > 25 || first != 1 || credit < 10 {
					t.Fatal("wrong shard timing")
				}
			case 64:
				wantFrame := 30
				if tc.seed == 1 {
					wantFrame = 23
				}
				if children != 16 || first != wantFrame || credit < 2 {
					t.Fatal("wrong orb timing")
				}
			}
		})
	}
}

func TestStickReplacesPath(t *testing.T) {
	j := startProgressMode(t, d2rCharacter{Name: "Stride", Level: 5}, 0x01403123, 0, 0)
	collectGamePackets(t)
	movement := func() bool {
		for _, pkt := range collectGamePackets(t) {
			if pkt[0] == 0x15 && pkt[1] == 0 && binary.LittleEndian.Uint32(pkt[2:]) == j.PlayerGUID {
				return true
			}
		}
		return false
	}
	for _, dx := range []int{8, -8, 4, -4} {
		walk := binary.LittleEndian.AppendUint16([]byte{0x03}, uint16(int(j.X)+dx))
		walk = binary.LittleEndian.AppendUint16(walk, j.Y)
		engineClientCmd(555, 1, walk)
		engineClientPos(555, 1, j.X, j.Y)
		if movement() || movement() {
			t.Fatal("walk continued after stick update")
		}
		engineClientCmd(555, 1, walk)
		if movement() {
			return
		}
	}
	t.Fatal("no walkable control destination")
}

func TestWalkPickupCheckpoint(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/roster.json")
	resetCharacters()
	defer resetCharacters()
	hero, _ := addCharacter("walker", d2rCharacter{Name: "Gather", StarterReceived: true})
	j := startProgressMode(t, hero, 0x01403123, 0, 0)
	w := &gsWorld{gameID: 555, engineBacked: true}
	p := &gsPlayer{world: w, connID: 1, subject: "walker", charID: hero.ID, char: hero}
	w.byConn = map[uint32]*gsPlayer{1: p}
	worldsMu.Lock()
	old := worlds[555]
	worlds[555] = w
	worldsMu.Unlock()
	defer func() {
		worldsMu.Lock()
		defer worldsMu.Unlock()
		delete(worlds, 555)
		if old != nil {
			worlds[555] = old
		}
	}()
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
	pickup := translateC2SUPDTo114d(binary.LittleEndian.AppendUint32([]byte{0x43, 4, 0, 0, 0}, id))
	completions := 0
	// The west approach on this seed has line of sight and begins
	// one cell outside the hosted controller pickup radius.
	engineClientPos(555, 1, j.X-13, j.Y)
	engineClientCmd(555, 1, pickup)
	engineClientPos(555, 1, j.X-13, j.Y)
	if _, _, events := engineTickAll(555); len(events) != 0 {
		t.Fatalf("cancelled pickup events %v", events)
	}
	engineClientCmd(555, 1, pickup)
	p.checkpointInventory()
	if saved, ok := findCharacter("walker", hero.ID); !ok || len(saved.Items) != 0 {
		t.Fatal("premature pickup")
	}
	for i := 0; i < 6; i++ {
		_, _, events := engineTickAll(555)
		for _, ev := range events {
			if ev.Kind == engEventPickup {
				completions++
				dispatchAndWait(ev)
			}
		}
		if i == 3 {
			engineClientCmd(555, 1, pickup)
		}
	}
	if completions != 1 {
		t.Fatalf("pickup completions %d", completions)
	}
	resetCharacters()
	loadCharacters()
	if saved, ok := findCharacter("walker", hero.ID); !ok || len(saved.Items) != 1 || saved.Items[0].Code != "cap" {
		t.Fatal("walk pickup missing from durable save")
	}
	// An event held by the ticker must never overwrite a later disconnect.
	p.retired = true
	engineClientCmd(555, 1, selectItemDrop(id))
	dispatchAndWait(engineEvent{Kind: engEventPickup, GameID: 555, ConnID: 1})
	if saved, _ := findCharacter("walker", hero.ID); len(saved.Items) != 1 {
		t.Fatal("stale pickup overwrote save")
	}
}

// Exercise the controller cast and host tick loop. A selected enemy
// supplies the starting position, but each storm follows its caster.
func TestCasterStorms(t *testing.T) {
	for _, tc := range []struct {
		name  string
		class uint64
		skill byte
		first int
	}{{"Hurricane", 5, 250, 20}, {"ThunderStorm", 1, 57, 41}, {"Armageddon", 5, 249, 31}} {
		t.Run(tc.name, func(t *testing.T) {
			startProgressGameSeed(t, d2rCharacter{Name: "Gale", Class: tc.class, Field4: 2, Level: 60, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{uint16(tc.skill): 20}}, 1)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			var target uint32
			for _, b := range collectGamePackets(t) {
				if b[0] != 0xac || binary.LittleEndian.Uint16(b[5:]) != 63 {
					continue
				}
				target = binary.LittleEndian.Uint32(b[1:])
				engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
				break
			}
			if target == 0 {
				t.Fatal("missing quill rat")
			}
			engineClientCmd(555, 1, []byte{0x3c, tc.skill, 0, 0, 0, 255, 255, 255, 255})
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 1, target)))
			rocks, flames, bolts, credit := 0, 0, 0, 0
			for frame := 1; frame <= 100; frame++ {
				for _, b := range collectGamePackets(t) {
					if b[0] != 0x51 || b[1] != 3 {
						continue
					}
					switch binary.LittleEndian.Uint16(b[6:]) {
					case 577:
						if frame%6 != 0 {
							t.Fatalf("rock at frame %d", frame)
						}
						rocks++
					case 623:
						if frame < 31 || (frame-25)%6 != 0 {
							t.Fatalf("fire at frame %d", frame)
						}
						flames++
					case 166:
						if frame%41 != 0 {
							t.Fatalf("bolt at frame %d", frame)
						}
						bolts++
					}
				}
				if credit == 0 {
					s, ok := engineSnapshot(555, 1, engOpQuerySnap)
					if !ok || s.Mana >= 500 {
						t.Fatal("cast missing")
					}
					if s.XP > 0 {
						credit = frame
					}
				}
			}
			t.Logf("first XP %d rocks %d fires %d bolts %d", credit, rocks, flames, bolts)
			if tc.skill == 249 {
				if rocks == 0 || flames == 0 || credit < tc.first {
					t.Fatal("missing or early rock impact")
				}
			} else if credit != tc.first || (tc.skill == 57 && bolts == 0) {
				t.Fatal("wrong strike time")
			}
		})
	}
}

// A pickup and another drop can both arrive before the next visibility pass.
// The new pile has the old GUID, even if its owner or location has changed.
func TestSameTickRedrop(t *testing.T) {
	host := startProgressMode(t, d2rCharacter{Name: "Host", Level: 5}, 0x01403123, 0, 0)
	if _, ok := engineAddClient(555, 2, d2rCharacter{Name: "Guest", Level: 5, StarterReceived: true}); !ok {
		t.Fatal("guest")
	}
	if !engineLoadState(555, 1, nil, nil) || !engineLoadState(555, 2, nil, nil) {
		t.Fatal("load")
	}
	var guid uint32
	tick := func() (events string) {
		t.Helper()
		pkts, _, _ := engineTickAll(555)
		for _, p := range pkts {
			for b := p.Raw114d; len(b) > 0; {
				n := s2cPacketLen114d(b)
				if n <= 0 || n > len(b) {
					t.Fatalf("bad frame %x", b[0])
				}
				if p.ConnID == 1 && b[0] == 0x9d && b[1] == 4 {
					guid = binary.LittleEndian.Uint32(b[4:])
				}
				if p.ConnID == 2 {
					if b[0] == 0x0a && b[1] == 4 && binary.LittleEndian.Uint32(b[2:]) == guid {
						events += "remove "
					}
					if b[0] == 0x9c && b[1] == 0 && binary.LittleEndian.Uint32(b[4:]) == guid {
						events += "add "
					}
				}
				b = b[n:]
			}
		}
		return
	}
	tick()
	if guid == 0 {
		t.Fatal("no starter item")
	}
	drop := binary.LittleEndian.AppendUint32([]byte{0x17}, guid)
	pick := append(binary.LittleEndian.AppendUint32([]byte{0x16, 4, 0, 0, 0}, guid), 0, 0, 0, 0)
	engineClientCmd(555, 1, drop)
	if got := tick(); got != "add " {
		t.Fatalf("first drop %q", got)
	}
	// The guest starts walking to pick up the first pile. The host
	// wins the race and drops it again within reach of the guest.
	engineClientPos(555, 2, host.X-13, host.Y)
	engineClientCmd(555, 2, pick)
	engineClientCmd(555, 1, pick)
	engineClientPos(555, 1, host.X-2, host.Y)
	engineClientCmd(555, 1, drop)
	got := tick()
	if items, _, ok := engineQueryState(555, 2); !ok || len(items) != 0 {
		t.Fatalf("old pickup walk collected replacement: %+v", items)
	}
	if got != "remove add " {
		t.Fatalf("replacement %q", got)
	}
	if got := tick(); got != "" {
		t.Fatalf("replayed %q", got)
	}
	engineClientCmd(555, 1, pick)
	if got := tick(); got != "remove " {
		t.Fatalf("pickup %q", got)
	}
}

func TestUpdateStateLayout(t *testing.T) {
	raw := []byte{0xa7, 1, 0x78, 0x56, 0x34, 0x12, 156, 0xa9, 0, 0x12, 0x34, 0x56, 0x78, 176}
	want := []byte{0xa7, 1, 156, 0, 0x78, 0x56, 0x34, 0x12, 0xa9, 0, 176, 0, 0x12, 0x34, 0x56, 0x78}
	if got := translateS2C114dToUPD(raw, 0, false); string(got) != string(want) {
		t.Fatalf("set and clear: %x", got)
	}
	for _, effect := range []struct{ unit, state byte }{{0, 11}, {1, 1}} {
		for _, op := range []byte{0xa7, 0xa9} {
			raw := []byte{op, effect.unit, 1, 0, 0, 0, effect.state}
			want := []byte{op, effect.unit, effect.state, 0, 1, 0, 0, 0}
			if got := translateS2C114dToUPD(raw, 0, false); string(got) != string(want) {
				t.Fatalf("cold state %x translated to %x, want %x", raw, got, want)
			}
		}
	}
}

func TestSkillCheckpointRecovery(t *testing.T) {
	for _, mode := range []string{"engine", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			seedJoinRoster(t)
			defer resetCharacters()
			c, _ := addCharacter("owner", d2rCharacter{Name: "Learner", Class: 1, SkillPts: 2, StarterReceived: true})
			eng := mode == "engine"
			if eng {
				startProgressGame(t, c)
				if !engineLoadState(555, 1, nil, nil) {
					t.Fatal("load")
				}
			}
			w := &gsWorld{gameID: 555, engineBacked: eng}
			p := gsPlayer{world: w, subject: "owner", charID: c.ID, connID: 1, char: c, class: 1, out: make(chan []byte, 8)}
			path := charStorePath()
			t.Setenv("BATTLENET_CHARACTER_STORE", path+"/invalid")
			p.learnSkill(36, eng)
			if p.char.Skills[36] != 1 || p.char.SkillPts != 1 {
				t.Fatal("skill was not learned")
			}
			if got, _ := findCharacter("owner", c.ID); got.SkillPts != 2 || got.Skills[36] != 0 {
				t.Fatal("rejected save became visible")
			}
			t.Setenv("BATTLENET_CHARACTER_STORE", path)
			p.leave()
			resetCharacters()
			loadCharacters()
			if got, ok := findCharacter("owner", c.ID); !ok || got.SkillPts != 1 || got.Skills[36] != 1 {
				t.Fatalf("after rejoin rank=%d points=%d", got.Skills[36], got.SkillPts)
			}
		})
	}
}

func TestSkillSnapshotFraming(t *testing.T) {
	for groups := 0; groups <= 2; groups++ {
		end := 121 + 12*groups
		frame := make([]byte, end+512)
		frame[112] = 0x81 | byte(groups<<1)
		frame[end+36] = 2
		frame[end+511] = 1
		s, ok := parseSnapshotFrame(frame)
		if !ok || !s.WeaponSets.Alternate || (s.SharedGold != nil) != (groups > 0) || (s.PastGold != nil) != (groups == 2) || len(s.Skills) != 2 || s.Skills[36] != 2 || s.Skills[511] != 1 {
			t.Fatalf("invalid snapshot with %d groups", groups)
		}
		for _, bad := range [][]byte{frame[:end], frame[:len(frame)-12], frame[:len(frame)-1], append(frame, 0)} {
			if _, ok := parseSnapshotFrame(bad); ok {
				t.Fatalf("accepted size %d with %d groups", len(bad), groups)
			}
		}
		frame[112] = 1
		if legacy, ok := parseSnapshotFrame(frame[:end]); !ok || legacy.Skills != nil {
			t.Fatal("legacy snapshot must preserve learned ranks")
		}
	}
}

// Exercise the same selected-skill command with and without a loaded shield.
// Without the shield, the cast must neither spend mana nor award kill XP.
func TestSmite(t *testing.T) {
	for _, shield := range []bool{false, true} {
		t.Run(fmt.Sprintf("shield=%t", shield), func(t *testing.T) {
			startProgressGameSeed(t, d2rCharacter{Name: "Knight", Class: 3, Level: 80, HP: 500, MaxHP: 500, Mana: 100, MaxMana: 100, Strength: 150, StarterReceived: true, Skills: map[uint16]uint8{97: 20}}, 1)
			if shield && !engineLoadState(555, 1, []d2rSavedItem{{Code: "pae", Quality: 2, Container: 1, BodyLoc: 5, ItemLevel: 82}}, nil) {
				t.Fatal("load Zakarum Shield")
			}
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			for _, b := range collectGamePackets(t) {
				if b[0] != 0xac || binary.LittleEndian.Uint16(b[5:]) != 63 {
					continue
				}
				target := binary.LittleEndian.Uint32(b[1:])
				x, y := binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])
				engineClientPos(555, 1, x-1, y)
				engineClientCmd(555, 1, []byte{0x3c, 97, 0, 0, 0, 255, 255, 255, 255})
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 1, target)))
				engineTickAll(555)
				s, ok := engineSnapshot(555, 1, engOpQuerySnap)
				if !ok {
					t.Fatal("snapshot")
				}
				if shield && (s.Mana != 98 || s.XP == 0) || !shield && (s.Mana != 100 || s.XP != 0) {
					t.Fatalf("mana %d XP %d", s.Mana, s.XP)
				}
				return
			}
			t.Fatal("missing enemy")
		})
	}
}

func TestEnergyShield(t *testing.T) {
	j := startProgressMode(t, d2rCharacter{Name: "Ward", Class: 1, Field4: 2, Level: 60, HP: 900, MaxHP: 900, Mana: 10, MaxMana: 10, StarterReceived: true, Skills: map[uint16]uint8{58: 20, 43: 20}}, 1, 0, 0)
	collectGamePackets(t)
	engineClientCmd(555, 1, []byte{0x3c, 58, 0, 0, 0, 255, 255, 255, 255})
	cmd := binary.LittleEndian.AppendUint16([]byte{0x0c}, j.X)
	for i, op := range []byte{0xa7, 0xa9} {
		engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(cmd, j.Y))
		if s, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || int(s.Mana) != 5-5*i {
			t.Fatalf("cast %d mana %d", i, s.Mana)
		}
		count := 0
		for _, b := range collectGamePackets(t) {
			if (b[0] == 0xa7 || b[0] == 0xa9) && b[1] == 0 && b[6] == 30 {
				up := translateS2C114dToUPD(b, 0, false)
				if len(up) != 8 || up[0] != op || binary.LittleEndian.Uint16(up[2:]) != 30 || binary.LittleEndian.Uint32(up[4:]) != binary.LittleEndian.Uint32(b[2:]) {
					t.Fatalf("bad shield transition %x -> %x", b, up)
				}
				count++
			}
		}
		if count != 1 {
			t.Fatalf("cast %d got %d shield transitions", i, count)
		}
	}
}

func TestMonsterRateUpdates(t *testing.T) {
	startProgressMode(t, d2rCharacter{Name: "Runner", Class: 1, Level: 80, HP: 9000, MaxHP: 9000}, 0x01403123, 2, 0)
	engineTickAll(555)
	for _, area := range []uint16{3, 4, 5, 6, 7, 8, 9, 10, 11, 12} {
		engineClientWarp(555, 1, area)
		assigned := map[uint32]bool{}
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0xac:
				assigned[binary.LittleEndian.Uint32(b[1:])] = true
			case 0x9f:
				if b[1] != statVelocityPercent {
					continue
				}
				id := binary.LittleEndian.Uint32(b[2:])
				speed := binary.LittleEndian.Uint16(b[6:])
				up := translateS2C114dToUPD(b, 0, false)
				if !assigned[id] || len(up) != 9 || up[0] != 0x9f || binary.LittleEndian.Uint16(up[1:]) != statVelocityPercent || binary.LittleEndian.Uint32(up[3:]) != id || binary.LittleEndian.Uint16(up[7:]) != speed {
					t.Fatalf("area %d unassigned or invalid rate %x -> %x", area, b, up)
				}
				t.Logf("area %d monster %d movement %d", area, id, speed)
				if speed == 200 {
					return
				}
			}
		}
	}
	t.Fatal("no double-speed monster rate after assignment")
}

func TestMonsterAuras(t *testing.T) {
	j := startProgressMode(t, d2rCharacter{Name: "Faith", Class: 3, Field4: 2, Level: 90, HP: 9000, MaxHP: 9000, Skills: map[uint16]uint8{102: 10, 118: 10, 122: 10}}, 1, 2, 4)
	collectGamePackets(t)
	states := func(op byte, kind byte, id uint32, state uint16, packets [][]byte) bool {
		t.Helper()
		for _, b := range packets {
			if b[0] != op || b[1] != kind || binary.LittleEndian.Uint32(b[2:]) != id || uint16(b[6]) != state {
				continue
			}
			wire := translateS2C114dToUPD(b, j.PlayerGUID, false)
			if len(wire) != 8 || wire[0] != op || wire[1] != kind || binary.LittleEndian.Uint16(wire[2:]) != state || binary.LittleEndian.Uint32(wire[4:]) != id {
				t.Fatalf("bad aura state %x -> %x", b, wire)
			}
			return true
		}
		return false
	}
	var prev uint16
	for _, pair := range [][2]uint16{{102, 35}, {118, 46}, {122, 49}, {0, 0}} {
		engineClientCmd(555, 1, []byte{0x3c, byte(pair[0]), 0, 0, 0, 255, 255, 255, 255})
		packets := collectGamePackets(t)
		if prev != 0 && !states(0xa9, 0, j.PlayerGUID, prev, packets) {
			t.Fatalf("missing removal %d", prev)
		}
		if pair[1] != 0 && !states(0xa7, 0, j.PlayerGUID, pair[1], packets) {
			t.Fatalf("missing activation %d", pair[1])
		}
		prev = pair[1]
	}
	engineClientWarp(555, 1, 136)
	packets := collectGamePackets(t)
	for _, b := range packets {
		if b[0] != 0xac || binary.LittleEndian.Uint16(b[5:]) != 704 {
			continue
		}
		meph := binary.LittleEndian.Uint32(b[1:])
		if !states(0xa7, 1, meph, 28, packets) {
			t.Fatal("missing Uber Mephisto Conviction")
		}
		engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+2, binary.LittleEndian.Uint16(b[9:]))
		if !states(0xa7, 0, j.PlayerGUID, 28, append(packets, collectGamePackets(t)...)) {
			t.Fatal("missing player Conviction penalty")
		}
		return
	}
	t.Fatal("no Uber Mephisto assignment")
}

func TestMonsterAssignmentDetails(t *testing.T) {
	hero := d2rCharacter{Name: "Guard", Level: 80, HP: 9000, MaxHP: 9000, StarterReceived: true, Flags: 0x20}
	join := startProgressMode(t, hero, 0x01403123, 2, 0)
	if !engineLoadState(555, 1, nil, &d2rMerc{Kind: 338, NameID: 1019, HireID: 1019, Seed: 7, Profile: 7, Level: 45, Alive: true}) {
		t.Fatal("load guard")
	}
	var hire, elite, follower bool
	for _, area := range []uint16{0, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12} {
		if area != 0 {
			engineClientWarp(555, 1, area)
		}
		for _, b := range collectGamePackets(t) {
			if b[0] != 0xac || len(b) == 13 {
				continue
			}
			body := b[13:]
			if readBitsLE(body, 0, 6) != 0x21 || int(b[12]) != len(b) {
				t.Fatalf("assignment header %x", b)
			}
			flags := readBitsLE(body, 6, 7)
			pos := 13
			if flags&4 != 0 {
				pos += 16
			}
			var mods []uint32
			for {
				mod := readBitsLE(body, pos, 8)
				pos += 8
				if mod == 0 {
					break
				}
				mods = append(mods, mod)
			}
			seed := readBitsLE(body, pos, 16)
			pos += 16
			owner := readBitsLE(body, pos, 1)
			pos++
			if owner != 0 {
				if flags != 0 || seed != 7 || readBitsLE(body, pos, 32) != join.PlayerGUID || binary.LittleEndian.Uint16(b[5:]) != 338 {
					t.Fatalf("hireling %x", b)
				}
				pos += 32
				hire = true
			}
			if flags == 2 && len(mods) == 3 {
				elite = true
			}
			follower = follower || flags == 8
			if (pos+3+7)/8 != len(body) || readBitsLE(body, pos, 3) != 0 {
				t.Fatalf("assignment tail %x at bit %d", b, pos)
			}
			wire := translateS2C114dToUPD(b, join.PlayerGUID, false)
			if len(wire) != len(b)+27 || !bytes.Equal(wire[:len(b)], b) || wire[len(b)] != 0x9f {
				t.Fatalf("assignment lost before rate updates %x -> %x", b, wire)
			}
		}
		if hire && elite && follower {
			return
		}
	}
	t.Fatalf("hireling=%t unique=%t minion=%t", hire, elite, follower)
}

func TestShortMonsterAssignment(t *testing.T) {
	for n := byte(1); n < 13; n++ {
		b := make([]byte, 13)
		b[0], b[12] = 0xac, n
		if s2cPacketLen114d(b) != 0 || len(translateS2C114dToUPD(b, 0, false)) != 0 {
			t.Fatalf("accepted %d-byte assignment", n)
		}
	}
}

func TestNamedMonsterAssignments(t *testing.T) {
	hero := d2rCharacter{Name: "Travel", Level: 80, HP: 9000, MaxHP: 9000, StarterReceived: true}
	hero.Quests[18*2] = 1 // Khalim’s Will grants entry to the Durance.
	startProgressGame(t, hero)
	engineTickAll(555)
	for _, tc := range []struct {
		area uint16
		want map[uint32]uint16
	}{
		{3, map[uint32]uint16{0: 58}},
		{25, map[uint32]uint16{6: 45}},
		{83, map[uint32]uint16{26: 345, 27: 346, 29: 345}},
		{102, map[uint32]uint16{28: 347, 30: 346, 31: 347}},
	} {
		engineClientWarp(555, 1, tc.area)
		pkts, rooms, _ := engineTickAll(555)
		if len(rooms) == 0 {
			t.Fatalf("area %d has no rooms", tc.area)
		}
		seen := map[uint32]uint32{}
		scan := func(packets []engineS2C) {
			for _, packet := range packets {
				for b := packet.Raw114d; len(b) > 0; {
					n := s2cPacketLen114d(b)
					if n <= 0 || n > len(b) {
						t.Fatalf("area %d invalid packet %x", tc.area, b[0])
					}
					if b[0] == 0xac && n > 13 && readBitsLE(b[13:n], 8, 1) != 0 {
						id := readBitsLE(b[13:n], 13, 16)
						guid := binary.LittleEndian.Uint32(b[1:])
						class := binary.LittleEndian.Uint16(b[5:])
						if tc.want[id] != class || readBitsLE(b[13:n], 29, 8) == 0 || (seen[id] != 0 && seen[id] != guid) {
							t.Fatalf("area %d named monster %d changed or lost modifiers %x", tc.area, id, b[:n])
						}
						seen[id] = guid
					}
					b = b[n:]
				}
			}
		}
		scan(pkts)
		for _, room := range rooms[0].Rooms {
			if len(seen) == len(tc.want) {
				break
			}
			if uint16(room.Area) == tc.area {
				engineClientPos(555, 1, room.TileX*5+uint16(room.TileW)*2, room.TileY*5+uint16(room.TileH)*2)
				pkts, _, _ = engineTickAll(555)
				scan(pkts)
			}
		}
		if len(seen) != len(tc.want) {
			t.Fatalf("area %d saw %v, want %v", tc.area, seen, tc.want)
		}
	}
}

// The Stony Field density pool has neither Fallen nor shamans. On this seed
// the camps supply seven ordinary Fallen and four shamans. Rakanishu's
// named pack must not count towards either total.
func TestStonyFieldCampAssignments(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Scout", Level: 80, HP: 9000, MaxHP: 9000, StarterReceived: true})
	engineTickAll(555)
	engineClientWarp(555, 1, 4)
	pkts, rooms, _ := engineTickAll(555)
	if len(rooms) == 0 {
		t.Fatal("no Stony Field rooms")
	}
	fallen := map[uint32]bool{}
	shamans := map[uint32]bool{}
	scan := func(packets []engineS2C) {
		for _, packet := range packets {
			for b := packet.Raw114d; len(b) > 0; {
				n := s2cPacketLen114d(b)
				if n <= 0 || n > len(b) {
					t.Fatalf("invalid Stony Field packet %x", b[0])
				}
				if b[0] == 0xac && n == 13 {
					guid := binary.LittleEndian.Uint32(b[1:])
					switch binary.LittleEndian.Uint16(b[5:]) {
					case 19:
						fallen[guid] = true
					case 58:
						shamans[guid] = true
					}
				}
				b = b[n:]
			}
		}
	}
	scan(pkts)
	for _, room := range rooms[0].Rooms {
		if room.Area != 4 {
			continue
		}
		engineClientPos(555, 1, room.TileX*5+uint16(room.TileW)*2, room.TileY*5+uint16(room.TileH)*2)
		pkts, _, _ = engineTickAll(555)
		scan(pkts)
	}
	if len(fallen) != 7 || len(shamans) != 4 {
		t.Fatalf("camp assignments: %d Fallen and %d shamans", len(fallen), len(shamans))
	}
}

// On this seed the eastern point is a solid wall in the Far Oasis. The
// western point is open ground with a clear line of sight to a sand maggot.
func TestAnalogTerrainCorrection(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Camp", Level: 90, HP: 9999, MaxHP: 9999, StarterReceived: true})
	engineTickAll(555)
	engineClientWarp(555, 1, 43)
	if _, _, ok := engineAnalogPosition(555, 1, 1, 4788, 4717, 0); ok {
		t.Fatal("old level accepted after warp")
	}
	_, rooms, _ := engineTickAll(555)
	if len(rooms) != 1 || rooms[0].LevelID != 43 {
		t.Fatal("lost room event before position reply")
	}
	w := &gsWorld{gameID: 555, engineBacked: true, players: map[uint32]*gsPlayer{}}
	p := &gsPlayer{world: w, id: 44, connID: 1, ready: true, levelID: 43, out: make(chan []byte, 16), knownRooms: map[engineRoom]bool{}, activeRooms: map[engineRoom]bool{}}
	peer := &gsPlayer{world: w, id: 45, connID: 2, ready: true, levelID: 43, x: 4788, y: 4717, visiblePeers: map[uint32]bool{p.id: true}, out: make(chan []byte, 16)}
	peer.knownRooms, peer.activeRooms = map[engineRoom]bool{}, map[engineRoom]bool{}
	peer.selectInitialRooms(rooms[0].Rooms, peer.x, peer.y)
	w.players[p.id], w.players[peer.id] = p, peer
	p.selectInitialRooms(rooms[0].Rooms, 4788, 4717)
	move := func(x, y uint16) {
		pkt := binary.LittleEndian.AppendUint16([]byte{0x42}, 7)
		pkt = binary.LittleEndian.AppendUint16(pkt, x)
		p.analogMove(binary.LittleEndian.AppendUint16(pkt, y))
	}
	move(4788, 4717)
	if len(peer.out) != 1 || p.x != 4788 || p.y != 4717 {
		t.Fatalf("open ground rejected: %d,%d", p.x, p.y)
	}
	if b := <-peer.out; len(b) != 13 || b[0] != 0x24 || binary.LittleEndian.Uint16(b[9:]) != 4788 {
		t.Fatalf("peer move %x", b)
	}
	for len(p.out) > 0 {
		<-p.out
	}
	for _, pt := range [][2]uint16{{4806, 4717}, {65535, 65535}, {0, 0}} {
		move(pt[0], pt[1])
		if len(peer.out) != 0 || len(p.out) != 1 || p.x != 4788 || p.y != 4717 {
			t.Fatalf("incorrect position after %v: %d,%d peer=%d local=%d", pt, p.x, p.y, len(peer.out), len(p.out))
		}
		if b := <-p.out; !bytes.Equal(b, playerReassign(p.id, 4788, 4717)) {
			t.Fatalf("bad correction %x", b)
		}
	}
	move(4788, 4717)
	if len(peer.out) != 1 || len(p.out) != 0 {
		t.Fatal("did not resume after correction")
	}
}

// Encounter and NPC anchors may be on scenery. Require an acknowledged
// position on the same level before testing range or direction from it.
func standNear(t *testing.T, game, conn uint32, level, x, y uint16, radius int) (int, int) {
	t.Helper()
	for r := 0; r <= radius; r++ {
		for dy := -r; dy <= r; dy++ {
			for dx := -r; dx <= r; dx++ {
				if dx != -r && dx != r && dy != -r && dy != r {
					continue
				}
				tx, ty := uint16(int(x)+dx), uint16(int(y)+dy)
				ax, ay, ok := engineAnalogPosition(game, conn, level, tx, ty, 0)
				if !ok {
					t.Fatalf("missing position reply for level %d at %d,%d", level, tx, ty)
				}
				if ax == tx && ay == ty {

					return int(ax), int(ay)
				}
			}
		}
	}
	t.Fatalf("no standing position on level %d within %d of %d,%d", level, radius, x, y)
	return 0, 0
}

// Returning from town after the idle window must restore monsters with
// their original IDs. Check both parked terrain and a released act.
func TestIdleEncounterReturn(t *testing.T) {
	for _, area := range []uint16{2, 8, 43} {
		t.Run(fmt.Sprint(area), func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Camp", Level: 90, HP: 9999, MaxHP: 9999, StarterReceived: true})
			engineTickAll(555)
			visit := func() map[uint32]uint16 {
				engineClientWarp(555, 1, area)
				seen := make(map[uint32]uint16)
				for range 5 {
					for _, b := range collectGamePackets(t) {
						if b[0] == 0xac {
							seen[binary.LittleEndian.Uint32(b[1:])] = binary.LittleEndian.Uint16(b[5:])
						}
					}
				}
				if len(seen) == 0 {
					t.Fatal("no monster assignments")
				}
				return seen
			}
			first := visit()
			for round := 1; round <= 2; round++ {
				engineClientWarp(555, 1, 1)
				for range 150 {
					engineTickAll(555)
				}
				back := visit()
				matched := 0
				for id, cls := range first {
					if got, ok := back[id]; ok {
						if got != cls {
							t.Fatalf("monster %d changed class from %d to %d", id, cls, got)
						}
						matched++
					}
				}
				if matched != len(first) {
					t.Fatalf("return %d retained only %d of %d monsters", round, matched, len(first))
				}
				t.Logf("return %d retained %d of %d visible monsters", round, matched, len(first))
			}
		})
	}
}

func startMonsterEncounter(t *testing.T, area, first, last uint16) (uint32, uint16, uint16) {
	t.Helper()
	return startMonsterEncounterSeed(t, area, first, last, 0x01403123)
}

func startMonsterEncounterSeed(t *testing.T, area, first, last uint16, seed uint32) (uint32, uint16, uint16) {
	t.Helper()
	return startMonsterEncounterMode(t, area, first, last, seed, 0)
}

func startMonsterEncounterMode(t *testing.T, area, first, last uint16, seed uint32, difficulty byte) (uint32, uint16, uint16) {
	t.Helper()
	hero := d2rCharacter{Name: "Camp", Level: 90, HP: 9999, MaxHP: 9999, StarterReceived: true}
	if area >= 128 && area <= 132 {
		hero.Quests[39*2] = 1 // Complete the Summit before entering the Keep.
	}
	return startHeroEncounter(t, area, first, last, seed, difficulty, hero)
}

func startHeroEncounter(t *testing.T, area, first, last uint16, seed uint32, difficulty byte, hero d2rCharacter) (uint32, uint16, uint16) {
	t.Helper()
	startProgressMode(t, hero, seed, difficulty, 0)
	engineTickAll(555)
	engineClientWarp(555, 1, area)
	packets, rooms, _ := engineTickAll(555)
	if len(rooms) == 0 {
		t.Fatalf("missing area %d", area)
	}
	var boss uint32
	var x, y uint16
	find := func(packets []engineS2C) {
		for _, b := range splitGamePackets(t, packets) {
			if b[0] != 0xac {
				continue
			}
			cls := binary.LittleEndian.Uint16(b[5:])
			if cls >= first && cls <= last {
				boss = binary.LittleEndian.Uint32(b[1:])
				x, y = binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])
				return
			}
		}
	}
	find(packets)
	for _, r := range rooms[0].Rooms {
		if boss != 0 {
			break
		}
		if uint16(r.Area) != area {
			continue
		}
		engineClientPos(555, 1, r.TileX*5+uint16(r.TileW)*2, r.TileY*5+uint16(r.TileH)*2)
		packets, _, _ = engineTickAll(555)
		find(packets)
	}
	if boss == 0 {
		t.Fatalf("missing monster classes %d-%d in area %d", first, last, area)
	}
	return boss, x, y
}

func TestBloodRavenEncounter(t *testing.T) {
	boss, x, y := startMonsterEncounter(t, 17, 267, 267)
	standNear(t, 555, 1, 17, x+12, y, 8)
	shot, cast, zombie := false, false, false
	for tick := 0; tick < 300; tick++ {
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0x6c:
				if binary.LittleEndian.Uint32(b[1:]) != boss {
					continue
				}
				if b[5] == 10 {
					shot = true
				}
				if b[5] == 13 && binary.LittleEndian.Uint32(b[7:]) == boss {
					cast = true
				}
			case 0xac:
				if cast && binary.LittleEndian.Uint16(b[5:]) == 6 {
					zombie = true
				}
			}
		}
		if shot && cast && zombie {
			return
		}
	}
	t.Fatalf("Blood Raven %d at %d,%d shot=%v cast=%v zombie=%v", boss, x, y, shot, cast, zombie)
}

func TestCouncilHydra(t *testing.T) {
	_, x, y := startMonsterEncounter(t, 83, 345, 347)
	standNear(t, 555, 1, 83, x+10, y, 10)
	heads := map[uint32]bool{}
	for tick := 0; tick < 500; tick++ {
		for _, b := range collectGamePackets(t) {
			if b[0] != 0xac && b[0] != 0x6c {
				continue
			}
			id := binary.LittleEndian.Uint32(b[1:])
			if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 351 {
				heads[id] = true
			}
			if len(heads) >= 3 && b[0] == 0x6c && heads[id] && b[5] == 10 {
				return
			}
		}
	}
	t.Fatalf("no Hydra attack near Council at %d,%d, saw %d heads", x, y, len(heads))
}

func TestWeaponReach(t *testing.T) {
	for _, code := range []string{"dir", "lsd"} {
		t.Run(code, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Knight", Class: 4, Level: 35, HP: 500, MaxHP: 500, Mana: 100, MaxMana: 100, Strength: 100, Dexterity: 90, StarterReceived: true, Skills: map[uint16]uint8{152: 1}})
			if !engineLoadState(555, 1, []d2rSavedItem{{Code: code, Quality: 2, Container: 1, BodyLoc: 4, ItemLevel: 1}}, nil) {
				t.Fatal("load weapon")
			}
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			var target uint32
			for _, b := range collectGamePackets(t) {
				if (encounterTarget{19, 5741, 5739}).matches(b) {
					target = binary.LittleEndian.Uint32(b[1:])
				}
			}
			if target == 0 {
				t.Fatal("missing Fallen")
			}
			standNear(t, 555, 1, 2, 5737, 5739, 0)
			engineClientCmd(555, 1, []byte{0x3c, 152, 0, 0, 0, 255, 255, 255, 255})
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 1, target)))
			s, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || (s.Mana < 100) != (code == "lsd") {
				t.Fatalf("unexpected melee cost for %s at four cells: %+v", code, s)
			}
			if code == "dir" {
				standNear(t, 555, 1, 2, 5738, 5739, 0)
				cmd := binary.LittleEndian.AppendUint16(binary.LittleEndian.AppendUint16([]byte{0x0b}, 5741), 5739)
				engineClientCmd(555, 1, translateC2SUPDTo114d(cmd))
				if s, ok = engineSnapshot(555, 1, engOpQuerySnap); !ok || s.Mana >= 100 {
					t.Fatal("controller strike failed at three cells")
				}
			}
		})
	}
}

func TestMaggotPursuit(t *testing.T) {
	_, x, y := startMonsterEncounter(t, 43, 68, 68)
	engineClientPos(555, 1, x-10, y)
	var larva uint32
	egg := false
	for tick := 0; tick < 900; tick++ {
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0xac:
				switch binary.LittleEndian.Uint16(b[5:]) {
				case 190:
					egg = true
				case 180:
					if larva == 0 && egg {
						larva = binary.LittleEndian.Uint32(b[1:])
						// A hatch can be in melee range. Move away from the first
						// larva so the encounter actually requires pursuit.
						lx, ly := binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])
						standNear(t, 555, 1, 43, lx-10, ly, 3)
					}
				}
			case 0x67:
				if larva != 0 && binary.LittleEndian.Uint32(b[1:]) == larva {
					checkBloodMoorWalk(t, b)
					if binary.LittleEndian.Uint32(b[6:]) == binary.LittleEndian.Uint32(b[10:]) {
						t.Fatal("empty larva walk")
					}
					return
				}
			}
		}
	}
	t.Fatalf("no first larva walk in Far Oasis, egg=%t larva=%d", egg, larva)
}

func TestMovingTargetReach(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Knight", Class: 4, Level: 35, HP: 500, MaxHP: 500, Mana: 100, MaxMana: 100, Strength: 100, Dexterity: 90, StarterReceived: true, Skills: map[uint16]uint8{152: 1}})
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "dir", Quality: 2, Container: 1, BodyLoc: 4, ItemLevel: 1}}, nil) {
		t.Fatal("load dirk")
	}
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	var target uint32
	for _, b := range collectGamePackets(t) {
		if (encounterTarget{19, 5741, 5739}).matches(b) {
			target = binary.LittleEndian.Uint32(b[1:])
		}
	}
	if target == 0 {
		t.Fatal("missing Fallen")
	}
	standNear(t, 555, 1, 2, 5736, 5739, 0)
	engineClientCmd(555, 1, []byte{0x3c, 152, 0, 0, 0, 255, 255, 255, 255})
	for tick := 0; tick < 100; tick++ {
		for _, b := range collectGamePackets(t) {
			if b[0] != 0x67 || binary.LittleEndian.Uint32(b[1:]) != target {
				continue
			}
			checkBloodMoorWalk(t, b)
			if binary.LittleEndian.Uint16(b[6:]) != 5740 || binary.LittleEndian.Uint16(b[8:]) != 5739 {
				t.Fatalf("unexpected Fallen step %x", b)
			}
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 1, target)))
			if s, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || s.Mana >= 100 {
				t.Fatalf("dirk failed against approaching Fallen at four cells: %+v", s)
			}
			return
		}
	}
	t.Fatal("Fallen never approached")
}

func TestBlessedHammer(t *testing.T) {
	for _, aim := range []string{"ground", "enemy"} {
		t.Run(aim, func(t *testing.T) {
			startProgressGameSeed(t, d2rCharacter{Name: "Spiral", Class: 3, Level: 45, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{112: 20}}, 3)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			rat := encounterTarget{63, 5029, 4717}
			var target uint32
			for _, b := range collectGamePackets(t) {
				if rat.matches(b) {
					target = binary.LittleEndian.Uint32(b[1:])
					break
				}
			}
			if target == 0 {
				t.Fatal("missing quill rat")
			}
			engineClientPos(555, 1, 5029, 4716)
			engineClientCmd(555, 1, []byte{0x3c, 112, 0, 0, 0, 255, 255, 255, 255})
			cmd := goldRequest(0x0d, 1, target)
			if aim == "ground" {
				cmd = goldRequest(0x0c, 5034|4716<<16, 0)
			}
			engineClientCmd(555, 1, translateC2SUPDTo114d(cmd))
			count := 0
			for frame := 0; frame < 12; frame++ {
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x51 && b[1] == 3 && binary.LittleEndian.Uint16(b[6:]) == 92 {
						count++
					}
				}
			}
			s, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || count != 1 || s.Mana >= 500 || s.XP == 0 {
				t.Fatalf("cast snapshot %v, hammers %d, mana %d, XP %d", ok, count, s.Mana, s.XP)
			}
		})
	}
}

func TestScarabJab(t *testing.T) {
	id, x, y := startMonsterEncounter(t, 41, 91, 91)
	standNear(t, 555, 1, 41, x+1, y, 3)
	first := -100
	var target uint32
	for tick := 0; tick < 600; tick++ {
		for _, b := range collectGamePackets(t) {
			if b[0] != 0x6c || binary.LittleEndian.Uint32(b[1:]) != id {
				continue
			}
			switch b[5] {
			case 10:
				first = tick
				target = binary.LittleEndian.Uint32(b[7:])
			case 16:
				if tick-first == 6 && target != 0 && binary.LittleEndian.Uint32(b[7:]) == target {
					return
				}
			}
		}
	}
	t.Fatalf("no paired scarab strikes near (%d,%d), last primary at %d", x, y, first)
}

func TestCorpseReentry(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Knight", Class: 4, Level: 80, Strength: 300, Dexterity: 200, HP: 9999, MaxHP: 9999, StarterReceived: true})
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	var id uint32
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 19 {
			id = binary.LittleEndian.Uint32(b[1:])
			x, y = binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])
			break
		}
	}
	if id == 0 {
		t.Fatal("missing Fallen")
	}
	standNear(t, 555, 1, 2, x+1, y, 2)
	dead := false
	for i := 0; i < 200 && !dead; i++ {
		engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{6, 1, 0, 0, 0}, id))
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x69 && b[5] == 8 && binary.LittleEndian.Uint32(b[1:]) == id {
				dead = true
			}
		}
	}
	if !dead {
		t.Fatal("target survived")
	}
	engineClientWarp(555, 1, 1)
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	count := 0
	for range 4 {
		for _, b := range collectGamePackets(t) {
			if len(b) < 6 || binary.LittleEndian.Uint32(b[1:]) != id {
				continue
			}
			if b[0] == 0x69 && b[5] == 8 {
				t.Fatal("replayed death")
			}
			if b[0] != 0xac {
				continue
			}
			wire := translateS2C114dToUPD(b, 0, false)
			if len(wire) < 14 || wire[11] != 0 || wire[13]&15 != 12 {
				t.Fatalf("invalid corpse %x", wire)
			}
			count++
		}
	}
	if count != 1 {
		t.Fatal("corpse assignments", count)
	}
}

func TestMonsterCharge(t *testing.T) {
	for _, tc := range []struct{ area, low, high uint16 }{{58, 73, 77}, {122, 436, 440}, {111, 442, 442}} {
		t.Run(fmt.Sprint(tc.area), func(t *testing.T) {
			id, x, y := startMonsterEncounter(t, tc.area, tc.low, tc.high)
			standNear(t, 555, 1, tc.area, x+7, y, 5)
			active, hit := false, false
			steps := 0
			for tick := 0; tick < 600; tick++ {
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0x9f:
						if b[1] != statVelocityPercent || binary.LittleEndian.Uint32(b[2:]) != id {
							continue
						}
						rate := binary.LittleEndian.Uint16(b[6:])
						up := translateS2C114dToUPD(b, 0, false)
						if len(up) != 9 || binary.LittleEndian.Uint16(up[7:]) != rate {
							t.Fatal("movement rate", rate)
						}
						if rate >= 250 || (tc.area == 111 && rate == 200) {
							active = true
							steps = 0
							hit = false
						} else if active {
							if steps > 0 && hit {
								return
							}
							active = false
						}
					case 0x67:
						if binary.LittleEndian.Uint32(b[1:]) == id {
							checkBloodMoorWalk(t, b)
							x, y = binary.LittleEndian.Uint16(b[6:]), binary.LittleEndian.Uint16(b[8:])
							if active {
								steps++
							}
						}
					case 0x6c:
						if binary.LittleEndian.Uint32(b[1:]) == id && b[5] == 16 && active {
							hit = true
						}
					case 0x15:
						if b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == id {
							t.Fatal("monster snapped")
						}
					}
				}
				if !active && tick%60 == 59 {
					// Seek another approach if terrain or the pack blocks this lane.
					offsets := [...][2]int{{-10, 0}, {0, 10}, {10, 0}, {0, -10}}
					d := offsets[(tick/60)%len(offsets)]
					standNear(t, 555, 1, tc.area, uint16(int(x)+d[0]), uint16(int(y)+d[1]), 11)
				}
			}
			t.Fatalf("no charge at %d,%d active=%t steps=%d hit=%t", x, y, active, steps, hit)
		})
	}
}

func TestMonsterFrenzy(t *testing.T) {
	for _, tc := range []struct{ area, low, high uint16 }{{122, 506, 510}, {76, 127, 130}} {
		t.Run(fmt.Sprint(tc.area), func(t *testing.T) {
			id, x, y := startMonsterEncounter(t, tc.area, tc.low, tc.high)
			standNear(t, 555, 1, tc.area, x+1, y, 3)
			var action, state bool
			rates := map[byte]bool{}
			for tick := 0; tick < 600; tick++ {
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0x6c:
						if binary.LittleEndian.Uint32(b[1:]) == id && b[5] == 16 {
							action = true
						}
					case 0x9f:
						if binary.LittleEndian.Uint32(b[2:]) == id && binary.LittleEndian.Uint16(b[6:]) == 142 {
							up := translateS2C114dToUPD(b, 0, false)
							if len(up) != 9 || binary.LittleEndian.Uint16(up[7:]) != 142 {
								t.Fatal("Frenzy rate", b)
							}
							rates[b[1]] = true
						}
					case 0xa7:
						if binary.LittleEndian.Uint32(b[2:]) == id && b[6] == 103 {
							state = true
						}
					}
				}
				if action && state && rates[statVelocityPercent] && rates[statAttackRate] && rates[statOtherAnimRate] {
					return
				}
			}
			t.Fatalf("monster %d action=%v state=%v rates=%v", id, action, state, rates)
		})
	}
}

func TestSuccubusEncounter(t *testing.T) {
	for _, tc := range []struct{ area, low, high uint16 }{{113, 469, 473}, {128, 474, 478}} {
		t.Run(fmt.Sprint(tc.area), func(t *testing.T) {
			id, x, y := startMonsterEncounter(t, tc.area, tc.low, tc.high)
			standNear(t, 555, 1, tc.area, x+6, y, 5)
			var curse, melee, spells int
			for tick := 0; tick < 600; tick++ {
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0xa7:
						if b[1] == 0 && b[6] == 113 {
							up := translateS2C114dToUPD(b, 1, false)
							if len(up) != 8 || binary.LittleEndian.Uint16(up[2:]) != 113 {
								t.Fatalf("defense curse %x", up)
							}
							curse++
						}
					case 0x6c:
						if binary.LittleEndian.Uint32(b[1:]) != id || b[6] != 0 {
							continue
						}
						switch b[5] {
						case 10:
							melee++
						case 15:
							spells++
						default:
							t.Fatalf("unexpected action %x", b)
						}
					}
				}
				if curse > 0 && ((tc.area == 113 && melee > 0) || (tc.area == 128 && spells >= 2)) {
					return
				}
			}
			t.Fatalf("monster %d curse=%d melee=%d spells=%d", id, curse, melee, spells)
		})
	}
}

func TestPlayerHitRecovery(t *testing.T) {
	join := startProgressMode(t, d2rCharacter{Name: "Impact", Level: 1, Class: 4, HP: 12, MaxHP: 12}, 0x01403123, 0, 0)
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	placed := false
	for i := 0; i < 500; i++ {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0xac && !placed {
				engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
				placed = true
			}
			if b[0] != 0x0d || binary.LittleEndian.Uint32(b[2:]) != join.PlayerGUID {
				continue
			}
			if b[1] != 0 || b[6] != 6 || b[12] == 0 || b[12] >= 128 || !bytes.Equal(translateS2C114dToUPD(b, join.PlayerGUID, false), b) {
				t.Fatalf("unexpected recovery packet %x", b)
			}
			x, y := binary.LittleEndian.Uint16(b[7:]), binary.LittleEndian.Uint16(b[9:])
			if ax, ay, ok := engineAnalogPosition(555, 1, 2, x+1, y, 0); !ok || ax != x || ay != y {
				t.Fatalf("movement during recovery at %d,%d returned %d,%d ok=%v", x, y, ax, ay, ok)
			}
			return
		}
	}
	t.Fatal("no recovery action received")
}

func TestMeleeFamilies(t *testing.T) {
	for _, tc := range []struct{ area, class uint16 }{{2, 5}, {2, 19}, {4, 0}, {8, 28}} {
		t.Run(fmt.Sprintf("%d-%d", tc.area, tc.class), func(t *testing.T) {
			id, x, y := startMonsterEncounter(t, tc.area, tc.class, tc.class)
			standNear(t, 555, 1, tc.area, x+1, y, 3)
			primary, secondary, last := 0, 0, -15
			for tick := 0; tick < 1200; tick++ {
				for _, b := range collectGamePackets(t) {
					if b[0] != 0x6c || binary.LittleEndian.Uint32(b[1:]) != id {
						continue
					}
					if tick-last < 15 || b[6] != 0 || !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
						t.Fatalf("invalid attack at tick %d after %d, packet %x", tick, last, b)
					}
					last = tick
					switch b[5] {
					case 10:
						primary++
					case 16:
						secondary++
					default:
						t.Fatalf("unexpected melee mode %x", b)
					}
				}
				if primary > 0 && secondary > 0 {
					return
				}
			}
			t.Fatalf("class %d primary=%d secondary=%d", tc.class, primary, secondary)
		})
	}
}

func TestRegurgitator(t *testing.T) {
	id, x, y := startMonsterEncounter(t, 106, 308, 308)
	standNear(t, 555, 1, 106, x+8, y, 3)
	walked := false
	for tick := 0; tick < 600; tick++ {
		for _, b := range collectGamePackets(t) {
			if (b[0] != 0x67 && b[0] != 0x6c) || binary.LittleEndian.Uint32(b[1:]) != id {
				continue
			}
			if b[0] == 0x67 {
				walked = true
				continue
			}
			if b[5] != 10 || b[6] != 0 || !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
				t.Fatalf("unexpected attack without a corpse %x", b)
			}
			if walked {
				return
			}
		}
	}
	t.Fatalf("no pursuit followed by melee, walked=%v", walked)
}

func TestSkirmish(t *testing.T) {
	for _, tc := range []struct{ area, class uint16 }{{34, 141}, {56, 136}} {
		t.Run(fmt.Sprint(tc.area), func(t *testing.T) {
			id, x, y := startMonsterEncounter(t, tc.area, tc.class, tc.class)
			standNear(t, 555, 1, tc.area, x+1, y, 3)
			primary, secondary, steps := 0, 0, 0
			for tick := 0; tick < 900; tick++ {
				for _, b := range collectGamePackets(t) {
					if (b[0] != 0x67 && b[0] != 0x6c) || binary.LittleEndian.Uint32(b[1:]) != id {
						continue
					}
					if b[0] == 0x67 {
						checkBloodMoorWalk(t, b)
						if primary == 4 {
							steps++
						}
						continue
					}
					if b[6] != 0 || !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
						t.Fatalf("invalid attack %x", b)
					}
					switch b[5] {
					case 10:
						primary++
					case 16:
						secondary++
					default:
						t.Fatalf("unexpected mode %x", b)
					}
					if tc.class == 136 && primary > 0 && secondary > 0 {
						return
					}
					if tc.class == 141 && primary == 5 && steps > 0 && secondary == 0 {
						return
					}
				}
			}
			t.Fatalf("primary=%d secondary=%d steps after fourth attack=%d", primary, secondary, steps)
		})
	}
}

func TestMonsterSmite(t *testing.T) {
	id, x, y := startMonsterEncounter(t, 51, 186, 186)
	standNear(t, 555, 1, 51, x+1, y, 3)
	last := -100
	var target uint32
	stun, push := false, false
	for tick := 0; tick < 1800; tick++ {
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0x6c:
				if binary.LittleEndian.Uint32(b[1:]) == id && b[6] == 0 {
					if b[5] != 10 {
						t.Fatalf("unexpected Blunderbore attack %x", b)
					}
					target = binary.LittleEndian.Uint32(b[7:])
					last = tick
					stun, push = false, false
				}
			case 0xa7:
				if tick-last == 8 && b[1] == 0 && binary.LittleEndian.Uint32(b[2:]) == target && b[6] == 21 {
					stun = true
				}
			case 0x15:
				if tick-last == 8 && b[1] == 0 && binary.LittleEndian.Uint32(b[2:]) == target {
					push = true
				}
			}
		}
		if stun && push {
			return
		}
	}
	t.Fatalf("missing Smite impact, last attack=%d stun=%v push=%v", last, stun, push)
}

func TestLancerPursuit(t *testing.T) {
	id, x, y := startMonsterEncounter(t, 5, 166, 166)
	standNear(t, 555, 1, 5, x+23, y, 5)
	runs, walks := 0, 0
	for tick := 0; tick < 600; tick++ {
		for _, b := range collectGamePackets(t) {
			if (b[0] != 0x67 && b[0] != 0x6c) || binary.LittleEndian.Uint32(b[1:]) != id {
				continue
			}
			checkMonsterAction(t, b)
			if b[0] == 0x6c {
				if b[5] != 10 || b[6] != 0 {
					t.Fatalf("unexpected melee packet %x", b)
				}
				if runs > 0 && walks > 0 {
					return
				}
				continue
			}
			switch b[5] {
			case 23:
				runs++
			case 1:
				walks++
			default:
				t.Fatalf("unexpected movement %x", b)
			}
			for _, axis := range []int{6, 8} {
				delta := int(binary.LittleEndian.Uint16(b[axis:])) - int(binary.LittleEndian.Uint16(b[axis+4:]))
				if delta < -1 || delta > 1 {
					t.Fatalf("oversized step %x", b)
				}
			}
		}
	}
	t.Fatalf("missing pursuit and attack, runs=%d walks=%d", runs, walks)
}

func TestBoneArmor(t *testing.T) {
	j := startProgressMode(t, d2rCharacter{Name: "Bones", Class: 2, Level: 60, HP: 900, MaxHP: 900, Mana: 100, MaxMana: 100, StarterReceived: true, Skills: map[uint16]uint8{68: 5}}, 1, 0, 0)
	collectGamePackets(t)
	engineClientCmd(555, 1, []byte{0x3c, 68, 0, 0, 0, 255, 255, 255, 255})
	cmd := binary.LittleEndian.AppendUint16([]byte{0x0c}, j.X)
	engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(cmd, j.Y))
	if s, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || s.Mana >= 100 {
		t.Fatal("Bone Armor did not consume mana")
	}
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xa7 && b[1] == 0 && b[6] == 14 && binary.LittleEndian.Uint32(b[2:]) == j.PlayerGUID {
			up := translateS2C114dToUPD(b, j.PlayerGUID, false)
			if len(up) != 8 || binary.LittleEndian.Uint16(up[2:]) != 14 || binary.LittleEndian.Uint32(up[4:]) != j.PlayerGUID {
				t.Fatalf("bad armor state %x", up)
			}
			return
		}
	}
	t.Fatal("missing Bone Armor state")
}

func TestKnightEncounter(t *testing.T) {
	id, x, y := startMonsterEncounterSeed(t, 107, 311, 311, 3)
	// The eastern approach is behind a wall. Move into the clear northern lane.
	standNear(t, 555, 1, 107, x+12, y, 4)
	for range 12 {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x6c && binary.LittleEndian.Uint32(b[1:]) == id && b[5] == 13 {
				t.Fatal("cast through wall")
			}
		}
	}
	standNear(t, 555, 1, 107, x, y-12, 0)
	for tick := 0; tick < 300; tick++ {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x6c && binary.LittleEndian.Uint32(b[1:]) == id && b[5] == 13 && b[6] == 0 {
				if !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
					t.Fatalf("changed Knight cast %x", b)
				}
				return
			}
		}
	}
	t.Fatal("missing Abyss Knight cast")
}

func TestMonsterBreath(t *testing.T) {
	for _, tc := range []struct {
		name        string
		area, class uint16
		action      byte
		windup      int
		seed        uint32
	}{
		{"Horror", 113, 501, 16, 9, 0x01403123},
		{"VenomLord", 108, 362, 13, 10, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, x, y := startMonsterEncounterSeed(t, tc.area, tc.class, tc.class, tc.seed)
			standNear(t, 555, 1, tc.area, x+9, y, 4)
			action, start := -1, -1
			for tick := 0; tick < 300; tick++ {
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x6c && binary.LittleEndian.Uint32(b[1:]) == id && b[5] == tc.action && b[6] == 0 {
						if action >= 0 && start >= 0 {
							t.Fatal("duplicate breath animation")
						}
						action = tick
					}
					if action < 0 || (b[0] != 0xa7 && b[0] != 0xa9) || b[1] != 1 || binary.LittleEndian.Uint32(b[2:]) != id || b[6] != 12 {
						continue
					}
					if b[0] == 0xa7 {
						if tick-action != tc.windup {
							t.Fatalf("windup %d, want %d", tick-action, tc.windup)
						}
						start = tick
					} else if start >= 0 {
						if tick-start != 15 {
							t.Fatalf("duration %d", tick-start)
						}
						t.Logf("action %d, start %d, end %d", action, start, tick)
						return
					}
				}
			}
			t.Fatalf("missing breath sequence action=%d start=%d", action, start)
		})
	}
}

func TestDeathMauler(t *testing.T) {
	id, x, y := startMonsterEncounterSeed(t, 115, 531, 531, 1)
	tx, ty := standNear(t, 555, 1, 115, x+12, y, 5)
	// Three attackers share the same target. The missile assignment has
	// no owner field, so match the number of releases to each start tick.
	var releases [40]int
	seen := map[uint32]bool{}
	for tick := 0; tick < len(releases); tick++ {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x6c && b[5] == 16 && b[6] == 0 && tick+13 < len(releases) {
				if !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
					t.Fatal("missing dig animation")
				}
				seen[binary.LittleEndian.Uint32(b[1:])] = true
				releases[tick+13]++
			}
			if b[0] != 0x51 || b[1] != 3 || binary.LittleEndian.Uint16(b[6:]) != 502 {
				continue
			}
			if int(binary.LittleEndian.Uint16(b[8:])) != tx || int(binary.LittleEndian.Uint16(b[10:])) != ty {
				t.Fatalf("misplaced spike %x", b)
			}
			if len(translateS2C114dToUPD(b, 1, false)) != 0 {
				t.Fatal("server spike sent as a client object")
			}
			releases[tick]--
		}
		if releases[tick] != 0 {
			t.Fatalf("frame %d missing %d spikes", tick, releases[tick])
		}
	}
	if !seen[id] || len(seen) != 3 {
		t.Fatalf("expected three attackers including %d, saw %v", id, seen)
	}
}

func TestWispEncounter(t *testing.T) {
	id, x, y := startMonsterEncounterSeed(t, 90, 118, 118, 2)
	standNear(t, 555, 1, 90, x+16, y, 5)
	hidden, reveal, cast := -1, -1, -1
	for tick := 0; tick < 300; tick++ {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x6c && binary.LittleEndian.Uint32(b[1:]) == id && b[5] == 5 && b[6] == 0 {
				if !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
					t.Fatal("missing lightning cast")
				}
				if hidden >= 0 && reveal != tick {
					t.Fatalf("cast before reveal at %d", tick)
				}
				cast = tick
			}
			if (b[0] != 0xa7 && b[0] != 0xa9) || b[1] != 1 || binary.LittleEndian.Uint32(b[2:]) != id || b[6] != 146 {
				continue
			}
			wire := translateS2C114dToUPD(b, 1, false)
			if len(wire) != 8 || binary.LittleEndian.Uint16(wire[2:]) != 146 || binary.LittleEndian.Uint32(wire[4:]) != id {
				t.Fatal("invalid visibility state")
			}
			if b[0] == 0xa7 {
				hidden = tick
			} else {
				reveal = tick
			}
		}
		if hidden >= 0 && hidden < reveal && reveal == cast {
			t.Logf("hidden frame %d, revealed and cast on frame %d", hidden, cast)
			return
		}
	}
	t.Fatalf("hidden=%d reveal=%d cast=%d", hidden, reveal, cast)
}

func TestSandLeaper(t *testing.T) {
	longRangeEncounter(t)
	checkSandLeaper(t, 1, true)
	checkSandLeaper(t, 2, false)
}

func checkSandLeaper(t *testing.T, seed uint32, blocked bool) {
	id, x, y := startMonsterEncounterSeed(t, 41, 78, 78, seed)
	standNear(t, 555, 1, 41, x+20, y, 5)
	start := -1
	var landing []byte
	for tick := 0; tick < 300; tick++ {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x4d && b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == id {
				if start >= 0 || binary.LittleEndian.Uint32(b[6:]) != 132 || b[10] != 1 || !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
					t.Fatalf("unexpected leap %x", b)
				}
				start = tick
				landing = bytes.Clone(b[11:15])
				if blocked {
					if bytes.Equal(landing, b[15:19]) {
						t.Fatal("empty leap")
					}
					landing = bytes.Clone(b[15:19])
				}
			}
			if start < 0 {
				continue
			}
			if b[0] == 0x67 && binary.LittleEndian.Uint32(b[1:]) == id {
				t.Fatal("walk during jump")
			}
			if b[0] == 0x15 && b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == id {
				if tick-start != 9 || !bytes.Equal(landing, b[6:10]) {
					t.Fatalf("landing %x after %d frames, expected %x", b, tick-start, landing)
				}
				t.Logf("takeoff %d landing %d", start, tick)
				return
			}
		}
	}
	t.Fatalf("no landing, start=%d", start)
}

func TestZealotOrb(t *testing.T) {
	for _, done := range []bool{false, true} {
		t.Run(fmt.Sprintf("done=%t", done), func(t *testing.T) {
			hero := d2rCharacter{Name: "Camp", Level: 90, HP: 9999, MaxHP: 9999, StarterReceived: true}
			if done {
				hero.Quests[18*2] = 1
			}
			id, x, y := startHeroEncounter(t, 79, 235, 235, 1, 0, hero)
			px, py := standNear(t, 555, 1, 79, x+10, y, 4)
			distance := func(b []byte) int {
				dx := int(binary.LittleEndian.Uint16(b)) - px
				dy := int(binary.LittleEndian.Uint16(b[2:])) - py
				return dx*dx + dy*dy
			}
			steps := 0
			for tick := 0; tick < 200; tick++ {
				// Approach from the opposite side to open an escape route in this courtyard.
				if done && tick == 40 {
					px, py = standNear(t, 555, 1, 79, x-10, y, 6)
				}
				for _, b := range collectGamePackets(t) {
					if (b[0] != 0x67 && b[0] != 0x6c) || binary.LittleEndian.Uint32(b[1:]) != id {
						continue
					}
					if b[0] == 0x6c {
						if done {
							t.Fatal("attack after orb")
						}
						if steps > 0 {
							return
						}
						continue
					}
					checkMonsterAction(t, b)
					before, after := distance(b[10:]), distance(b[6:])
					if done && (b[5] != 23 || after <= before) {
						t.Fatalf("bad retreat %x distances %d -> %d", b, before, after)
					}
					if done || after < before {
						steps++
					}
				}
			}
			if !done || steps < 2 {
				t.Fatalf("steps %d", steps)
			}
		})
	}
}

func TestBloodHawk(t *testing.T) {
	// Seeds 3 and 5 previously placed the first hawk beyond the wall.
	// Seed 3 also applies the Extra Fast modifier.
	for _, tc := range []struct {
		seed uint32
		base uint16
	}{{3, 200}, {5, 100}, {6, 100}} {
		t.Run(fmt.Sprint(tc.seed), func(t *testing.T) {
			checkBloodHawk(t, tc.seed, tc.base)
		})
	}
}

func checkBloodHawk(t *testing.T, seed uint32, base uint16) {
	t.Helper()
	id, x, y := startMonsterEncounterSeed(t, 4, 15, 15, seed)
	px, py := standNear(t, 555, 1, 4, x-18, y, 6)
	distance := func(b []byte) int {
		dx := int(binary.LittleEndian.Uint16(b)) - px
		dy := int(binary.LittleEndian.Uint16(b[2:])) - py
		return dx*dx + dy*dy
	}
	rate := uint16(100)
	var slow, fast, attack, escape bool
	for tick := 0; tick < 600; tick++ {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9f && b[1] == 67 && binary.LittleEndian.Uint32(b[2:]) == id {
				rate = binary.LittleEndian.Uint16(b[6:])
				upd := translateS2C114dToUPD(b, 1, false)
				if len(upd) != 9 || binary.LittleEndian.Uint16(upd[1:]) != 67 || binary.LittleEndian.Uint32(upd[3:]) != id || binary.LittleEndian.Uint16(upd[7:]) != rate {
					t.Fatalf("rate %x -> %x", b, upd)
				}
			}
			if (b[0] != 0x67 && b[0] != 0x6c) || binary.LittleEndian.Uint32(b[1:]) != id {
				continue
			}
			if b[0] == 0x6c {
				if b[5] != 10 || rate != base {
					t.Fatalf("attack %x at %d", b, rate)
				}
				attack = true
				continue
			}
			checkMonsterAction(t, b)
			if b[5] != 1 {
				t.Fatalf("flight %x", b)
			}
			for _, axis := range []int{6, 8} {
				delta := int(binary.LittleEndian.Uint16(b[axis:])) - int(binary.LittleEndian.Uint16(b[axis+4:]))
				if delta < -1 || delta > 1 {
					t.Fatalf("jump %x", b)
				}
			}
			slow = slow || rate == base/2
			fast = fast || rate == base && distance(b[6:]) < distance(b[10:])
			escape = escape || attack && rate == base && distance(b[6:]) > distance(b[10:])
			if slow && fast && escape {
				return
			}
		}
	}
	t.Fatalf("slow=%t fast=%t attack=%t escape=%t", slow, fast, attack, escape)
}

func TestVultureLanding(t *testing.T) {
	id, x, y := startMonsterEncounterSeed(t, 41, 110, 110, 1)
	standNear(t, 555, 1, 41, x+15, y, 6)
	up, down := -1, -1
	steps := 0
	for tick := 0; tick < 450; tick++ {
		for _, b := range collectGamePackets(t) {
			if (b[0] != 0x6c && b[0] != 0x67) || binary.LittleEndian.Uint32(b[1:]) != id {
				continue
			}
			checkMonsterAction(t, b)
			if b[0] == 0x67 {
				if up >= 0 && down < 0 {
					steps++
				}
				continue
			}
			switch b[5] {
			case 13, 15:
				if b[6] != 1 || binary.LittleEndian.Uint32(b[7:]) != id {
					t.Fatalf("wrong flight target %x", b)
				}
				if b[5] == 13 {
					if up >= 0 {
						t.Fatal("duplicate takeoff")
					}
					up = tick
					continue
				}
				if up < 0 || down >= 0 || tick <= up {
					t.Fatalf("unexpected landing %d/%d/%d", up, down, tick)
				}
				down = tick
			case 10:
				if down < 0 || tick-down < 8 || b[6] != 0 || steps == 0 {
					t.Fatalf("attack %x up=%d down=%d tick=%d steps=%d", b, up, down, tick, steps)
				}
				t.Logf("takeoff %d landing %d attack %d steps %d", up, down, tick, steps)
				return
			default:
				t.Fatalf("unexpected action %x", b)
			}
		}
	}
	t.Fatalf("no attack up=%d down=%d steps=%d", up, down, steps)
}

func TestDefilerInfection(t *testing.T) {
	hero := d2rCharacter{Name: "Knight", Class: 4, Level: 90, Strength: 500, Dexterity: 300, HP: 9999, MaxHP: 9999, Mana: 999, MaxMana: 999, StarterReceived: true, Skills: map[uint16]uint8{152: 20}}
	id, x, y := startHeroEncounter(t, 123, 546, 546, 1, 0, hero)
	if !engineLoadState(555, 1, []d2rSavedItem{{Code: "gix", Quality: 2, Container: 1, BodyLoc: 4, ItemLevel: 1}}, nil) {
		t.Fatal("load axe")
	}
	standNear(t, 555, 1, 123, x+18, y, 6)
	var host uint32
	for tick := 0; tick < 300; tick++ {
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x6c && binary.LittleEndian.Uint32(b[1:]) == id && b[5] == 13 {
				if b[6] != 1 || !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
					t.Fatalf("cast %x", b)
				}
				host = binary.LittleEndian.Uint32(b[7:])
				if host == 0 || host == id {
					t.Fatalf("host %d", host)
				}
			}
			if host != 0 && b[0] == 0xa7 && b[1] == 1 && b[6] == 110 && binary.LittleEndian.Uint32(b[2:]) == host {
				upd := translateS2C114dToUPD(b, 1, false)
				if len(upd) != 8 || binary.LittleEndian.Uint16(upd[2:]) != 110 || binary.LittleEndian.Uint32(upd[4:]) != host {
					t.Fatalf("marker %x", upd)
				}
				t.Logf("infection tick=%d caster=%d host=%d", tick, id, host)
				checkWormHatch(t, host)
				return
			}
		}
	}
	t.Fatalf("no marker host=%d", host)
}

func checkWormHatch(t *testing.T, host uint32) {
	engineClientCmd(555, 1, []byte{0x3c, 152, 0, 0, 0, 255, 255, 255, 255})
	cleared, dead := false, false
	var worm uint32
	moved := false
	for tick := 0; tick < 450; tick++ {
		if moved && !dead {
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 1, host)))
		}
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0x67:
				if binary.LittleEndian.Uint32(b[1:]) == host {
					standNear(t, 555, 1, 123, binary.LittleEndian.Uint16(b[6:])+1, binary.LittleEndian.Uint16(b[8:]), 3)
					moved = true
				}
			case 0xa9:
				if b[1] == 1 && b[6] == 110 && binary.LittleEndian.Uint32(b[2:]) == host {
					cleared = true
				}
			case 0x69:
				if b[5] == 8 && binary.LittleEndian.Uint32(b[1:]) == host {
					if !cleared {
						t.Fatal("death before clearing infection")
					}
					dead = true
				}
			case 0xac:
				if binary.LittleEndian.Uint16(b[5:]) == 551 {
					if !dead || worm != 0 {
						t.Fatalf("unexpected hatch %x", b)
					}
					worm = binary.LittleEndian.Uint32(b[1:])
					if worm == host {
						t.Fatal("worm reused host id")
					}
				}
			}
		}
		if worm != 0 {
			t.Logf("hatch tick=%d worm=%d", tick, worm)
			return
		}
	}
	t.Fatalf("no hatch moved=%t cleared=%t dead=%t", moved, cleared, dead)
}

func TestActBossCombat(t *testing.T) {
	for _, tc := range []struct{ area, class, missile uint16 }{{37, 156, 32}, {105, 256, 119}, {133, 707, 32}, {135, 706, 119}} {
		t.Run(fmt.Sprint(tc.area), func(t *testing.T) {
			var difficulty byte
			if tc.area >= 133 {
				difficulty = 2
			}
			id, x, y := startMonsterEncounterMode(t, tc.area, tc.class, tc.class, 0x01403123, difficulty)
			standNear(t, 555, 1, tc.area, x-12, y, 16)
			cast, first, count := -1, -1, 0
			for tick := 0; tick < 450; tick++ {
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0x67:
						if binary.LittleEndian.Uint32(b[1:]) == id {
							x, y = binary.LittleEndian.Uint16(b[6:]), binary.LittleEndian.Uint16(b[8:])
						}
					case 0x6c:
						if binary.LittleEndian.Uint32(b[1:]) == id && b[5] == 5 && b[6] == 0 {
							if !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
								t.Fatal("missing cast")
							}
							cast, first, count = tick, -1, 0
						}
					case 0x51:
						if b[1] == 3 && binary.LittleEndian.Uint16(b[6:]) == tc.missile {
							if first < 0 {
								first = tick
							}
							count++
						}
					}
				}
				if cast >= 0 {
					if tc.missile == 32 && first == cast+4 && tick == cast+12 && count == 9 {
						return
					}
					if tc.missile == 119 && first == cast && count == 64 {
						return
					}
				}
				if tick%50 == 49 && (cast < 0 || tick-cast > 18) {
					off := [4][2]int{{-12, 0}, {0, -12}, {12, 0}, {0, 12}}[(tick/50)%4]
					standNear(t, 555, 1, tc.area, uint16(int(x)+off[0]), uint16(int(y)+off[1]), 16)
				}
			}
			t.Fatalf("boss %d cast=%d first=%d missiles=%d", id, cast, first, count)
		})
	}
}

func TestSummonerCombat(t *testing.T) {
	id, x, y := startMonsterEncounter(t, 74, 250, 250)
	standNear(t, 555, 1, 74, x-12, y, 16)
	seen := map[uint32]bool{}
	for tick := 0; tick < 600; tick++ {
		for _, b := range collectGamePackets(t) {
			if b[0] != 0x4d || b[1] != 1 || binary.LittleEndian.Uint32(b[2:]) != id {
				continue
			}
			skill := binary.LittleEndian.Uint32(b[6:])
			rank := map[uint32]byte{44: 5, 47: 5, 55: 6, 72: 4, 170: 7}[skill]
			if rank == 0 || b[10] != rank || !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
				t.Fatalf("invalid Summoner cast %x", b)
			}
			seen[skill] = true
		}
		if seen[55] && seen[170] {
			return
		}
	}
	t.Fatalf("Summoner %d at %d,%d cast %v", id, x, y, seen)
}

func TestDiabloCombat(t *testing.T) {
	id, x, y := startMonsterEncounterMode(t, 136, 705, 705, 0x01403123, 2)
	standNear(t, 555, 1, 136, x-12, y, 16)
	seen := map[uint32]int{}
	lightning, fire := 0, 0
	for tick := 0; tick < 500; tick++ {
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0x4d:
				if b[1] != 1 || binary.LittleEndian.Uint32(b[2:]) != id {
					continue
				}
				skill := binary.LittleEndian.Uint32(b[6:])
				rank := map[uint32]byte{193: 2, 194: 2, 195: 4, 197: 2, 198: 5, 188: 8, 199: 1, 349: 5}[skill]
				if rank == 0 || b[10] != rank || !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
					t.Fatalf("invalid Uber Diablo cast %x", b)
				}
				seen[skill]++
			case 0x51:
				if b[1] == 3 {
					switch binary.LittleEndian.Uint16(b[6:]) {
					case 172:
						lightning++
					case 176:
						fire++
					}
				}
			}
		}
		if seen[193] > 0 && lightning >= 20 && seen[195] > 0 && fire >= 64 && seen[197] > 0 {
			return
		}
	}
	t.Fatalf("Uber Diablo %d at %d,%d casts=%v lightning=%d fire=%d", id, x, y, seen, lightning, fire)
}

func TestSiegeEncounters(t *testing.T) {
	for _, tc := range []struct {
		name        string
		area, class uint16
	}{
		{"Bloody Foothills", 110, 522},
		{"Frigid Highlands", 111, 435},
		{"Arreat Plateau", 112, 435},
		{"Frozen Tundra", 117, 435},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, x, y := startMonsterEncounter(t, tc.area, tc.class, tc.class)
			standNear(t, 555, 1, tc.area, x+5, y, 16)
			for tick := 0; tick < 120; tick++ {
				for _, b := range collectGamePackets(t) {
					if b[0] != 0x67 && b[0] != 0x6c || binary.LittleEndian.Uint32(b[1:]) != id {
						continue
					}
					if tc.class == 435 {
						t.Fatalf("tower moved or attacked independently %x", b)
					}
					if b[0] == 0x6c && (b[6] != 1 || b[5] != 10) {
						t.Fatalf("field barbarian attack %x", b)
					}
				}
			}
		})
	}
}

func TestActGuard(t *testing.T) {
	for _, tc := range []struct {
		name        string
		area, class uint16
	}{
		{"Griswold", 38, 365},
		{"The Smith", 28, 402},
		{"Hephasto", 107, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, x, y := startMonsterEncounter(t, tc.area, tc.class, tc.class)
			standNear(t, 555, 1, tc.area, x+5, y, 12)
			for tick := 0; tick < 300; tick++ {
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x6c && binary.LittleEndian.Uint32(b[1:]) == id {
						if b[5] != 10 || b[6] != 0 || !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
							t.Fatalf("invalid primary attack %x", b)
						}
						return
					}
				}
			}
			t.Fatalf("missing attack from %d at %d,%d", id, x, y)
		})
	}
}

func TestExpansionObjectIDs(t *testing.T) {
	dir := os.Getenv("BATTLENET_D2_DATA_DIR")
	if dir == "" {
		t.Skip("requires object table")
	}
	f, err := os.Open(filepath.Join(dir, "excel", "Objects.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.Comma = '\t'
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	rows, err := r.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[h] = i
	}
	seen := map[int]bool{}
	for _, row := range rows[1:] {
		id, err := strconv.Atoi(row[col["Id"]])
		if err != nil || id < 1 || id > 572 {
			continue
		}
		raw := []byte{0x51, 2, 1, 0, 0, 0, 0, 0, 10, 0, 20, 0, 0, 0}
		binary.LittleEndian.PutUint16(raw[6:], uint16(id))
		got := translateS2C114dToUPD(raw, 1, false)
		if row[col["Draw"]] != "1" {
			if len(got) != 0 {
				t.Errorf("placeholder %d visible", id)
			}
			continue
		}
		mode := byte(0)
		if row[col["Mode0"]] != "1" {
			mode = 2
		}
		if len(got) != 14 || got[12] != mode {
			t.Errorf("object %d expected mode %d, got %x", id, mode, got)
		}
		seen[id] = true
	}
	if !seen[558] || !seen[563] || !seen[569] {
		t.Fatal("missing expansion objects")
	}
}

func TestThroneEncounter(t *testing.T) {
	hero := d2rCharacter{Name: "Throne", Level: 90, HP: 60000, MaxHP: 60000, StarterReceived: true}
	hero.Quests[39*2] = 1
	startProgressMode(t, hero, 0x01403123, 0, 4)
	engineClientWarp(555, 1, 131)
	var actor, caster uint32
	var portal bool
	for frame := 0; frame < 80; frame++ {
		if frame == 0 {
			standNear(t, 555, 1, 131, 15090, 5056, 4)
		}
		if frame == 3 {
			standNear(t, 555, 1, 131, 15090, 5021, 4)
		}
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0xac:
				if binary.LittleEndian.Uint16(b[5:]) == 543 {
					actor = binary.LittleEndian.Uint32(b[1:])
				}
			case 0x51:
				if binary.LittleEndian.Uint16(b[6:]) == 563 {
					up := translateS2C114dToUPD(b, 1, false)
					portal = len(up) == 14 && up[12] == 0
				}
			case 0x4d:
				if binary.LittleEndian.Uint32(b[6:]) == 87 && len(translateS2C114dToUPD(b, 1, false)) > 0 {
					caster = binary.LittleEndian.Uint32(b[2:])
				}
			}
		}
		if actor != 0 && actor == caster && portal {
			return
		}
	}
	t.Fatalf("throne actor %d, caster %d, closed portal %v", actor, caster, portal)
}

func TestCatapultEncounter(t *testing.T) {
	for _, tc := range []struct {
		area, x, y uint16
		diff       byte
	}{
		{110, 4936, 5131, 0}, {111, 3586, 4982, 1}, {112, 3655, 4199, 2}, {117, 10201, 10037, 0},
	} {
		t.Run(fmt.Sprint(tc.area), func(t *testing.T) {
			hero := d2rCharacter{Name: "Siege", Level: 90, HP: 60000, MaxHP: 60000, StarterReceived: true}
			startProgressMode(t, hero, 0x01403123, tc.diff, 4)
			engineTickAll(555)
			engineClientWarp(555, 1, tc.area)
			engineTickAll(555)
			x, y := standNear(t, 555, 1, tc.area, tc.x, tc.y, 16)
			markers := map[uint32]uint32{}
			var seen uint32
			frame := -1
			for i := 0; i < 160; i++ {
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0xac:
						class := binary.LittleEndian.Uint16(b[5:])
						if class >= 516 && class <= 519 {
							markers[binary.LittleEndian.Uint32(b[1:])] = binary.LittleEndian.Uint32(b[7:])
						}
					case 0x4d:
						skill := binary.LittleEndian.Uint32(b[6:])
						if skill != 287 && skill != 288 && (skill < 303 || skill > 305) {
							continue
						}
						id := binary.LittleEndian.Uint32(b[2:])
						pos := uint32(x) | uint32(y)<<16
						if markers[id] != pos || binary.LittleEndian.Uint32(b[11:]) != pos || binary.LittleEndian.Uint32(b[15:]) != pos || b[10] != []byte{1, 4, 8}[tc.diff] || !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
							t.Fatalf("invalid warning %x at %d,%d", b, x, y)
						}
						bad := bytes.Clone(b)
						bad[11] ^= 1
						if len(translateS2C114dToUPD(bad, 1, false)) != 0 {
							t.Fatal("mismatched shell position accepted")
						}
						if seen == id {
							t.Fatal("replayed warning")
						}
						if seen == 0 {
							seen = id
							frame = i
						}
					case 0x0a:
						if seen != 0 && b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == seen {
							if i-frame < 24 || i-frame > 25 {
								t.Fatalf("warning lasted %d frames", i-frame)
							}
							return
						}
					}
				}
			}
			t.Fatalf("no complete warning at %d,%d, marker %d", x, y, seen)
		})
	}
}

func TestAssassinTrapEncounter(t *testing.T) {
	for _, tc := range []struct {
		skill, class, attack uint16
	}{{261, 411, 306}, {262, 410, 281}, {271, 412, 313}, {272, 415, 311}, {276, 416, 324}, {257, 413, 0}} {
		t.Run(fmt.Sprint(tc.skill), func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Shadow", Class: 6, Level: 60, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{tc.skill: 7}})
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			var x, y uint16
			for _, b := range collectGamePackets(t) {
				if b[0] == 0xac {
					x = binary.LittleEndian.Uint16(b[7:])
					y = binary.LittleEndian.Uint16(b[9:])
					break
				}
			}
			if x == 0 {
				t.Fatal("no hostile")
			}
			standNear(t, 555, 1, 2, x-5, y, 6)
			engineTickAll(555)
			engineClientCmd(555, 1, []byte{0x3c, byte(tc.skill), byte(tc.skill >> 8), 0, 0, 255, 255, 255, 255})
			cmd := binary.LittleEndian.AppendUint16([]byte{0x0c}, x-2)
			engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(cmd, y))
			var trap uint32
			placed := -1
			for frame := 0; frame < 200; frame++ {
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0xac:
						if binary.LittleEndian.Uint16(b[5:]) == tc.class {
							trap = binary.LittleEndian.Uint32(b[1:])
							placed = frame
						}
					case 0x6c:
						if trap != 0 && binary.LittleEndian.Uint32(b[7:]) == trap {
							t.Fatal("enemy targeted trap")
						}
					case 0x4d:
						if trap == 0 || binary.LittleEndian.Uint32(b[2:]) != trap {
							continue
						}
						if b[1] != 1 || binary.LittleEndian.Uint32(b[6:]) != uint32(tc.attack) || b[10] != 7 || !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
							t.Fatalf("invalid trap cast %x", b)
						}
						return
					case 0x0a:
						if tc.skill == 257 && trap != 0 && b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == trap {
							if frame-placed != 172 {
								t.Fatalf("blade duration %d", frame-placed)
							}
							return
						}
					}
				}
			}
			t.Fatalf("trap %d placed at frame %d, missing attack or expiry", trap, placed)
		})
	}
}

func TestSummonFamily(t *testing.T) {
	for _, tc := range []struct {
		name   string
		class  byte
		skills [][3]uint16
	}{
		{"spirits", 5, [][3]uint16{{226, 424, 149}, {236, 423, 148}, {246, 422, 147}}},
		{"vines", 5, [][3]uint16{{222, 425, 0}, {231, 426, 0}, {241, 427, 0}}},
		{"shadows", 6, [][3]uint16{{268, 417, 0}, {279, 418, 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Grove", Class: uint64(tc.class), Level: 60, HP: 900, MaxHP: 900, Mana: 900, MaxMana: 900, StarterReceived: true, Skills: map[uint16]uint8{}}
			for _, s := range tc.skills {
				hero.Skills[s[0]] = 5
			}
			j := startProgressMode(t, hero, 0x01403123, 0, 0)
			engineTickAll(555)
			var prior uint32
			var prev uint16
			for _, s := range tc.skills {
				engineClientCmd(555, 1, []byte{0x3c, byte(s[0]), byte(s[0] >> 8), 0, 0, 255, 255, 255, 255})
				cmd := binary.LittleEndian.AppendUint16([]byte{0x0c}, j.X+3)
				engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(cmd, j.Y))
				var pet uint32
				removed, active, cleared := prior == 0, s[2] == 0, prev == 0
				for frame := 0; frame < 6; frame++ {
					for _, b := range collectGamePackets(t) {
						switch b[0] {
						case 0xac:
							if binary.LittleEndian.Uint16(b[5:]) == s[1] {
								pet = binary.LittleEndian.Uint32(b[1:])
							}
						case 0x0a:
							if b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == prior {
								removed = true
							}
						case 0xa7, 0xa9:
							if b[1] != 0 || binary.LittleEndian.Uint32(b[2:]) != j.PlayerGUID {
								continue
							}
							wire := translateS2C114dToUPD(b, j.PlayerGUID, false)
							if len(wire) != 8 || binary.LittleEndian.Uint16(wire[2:]) != uint16(b[6]) {
								t.Fatalf("bad spirit state %x", wire)
							}
							if b[0] == 0xa7 && uint16(b[6]) == s[2] {
								active = true
							}
							if b[0] == 0xa9 && uint16(b[6]) == prev {
								cleared = true
							}
						}
					}
				}
				if pet == 0 || !removed || !active || !cleared {
					t.Fatalf("skill %d pet %d removed %t active %t cleared %t", s[0], pet, removed, active, cleared)
				}
				if snap, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || snap.MaxHP != hero.MaxHP {
					t.Fatal("summon changed saved base health")
				}
				prior, prev = pet, s[2]
			}
		})
	}
}

func TestDruidSupport(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Creeper", Class: 5, Level: 45, HP: 2000, MaxHP: 2000, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{222: 5}})
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	var x, y uint16
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac {
			x = binary.LittleEndian.Uint16(b[7:])
			y = binary.LittleEndian.Uint16(b[9:])
			break
		}
	}
	if x == 0 {
		t.Fatal("no enemy")
	}
	standNear(t, 555, 1, 2, x-6, y, 6)
	engineTickAll(555)
	engineClientCmd(555, 1, []byte{0x3c, 222, 0, 0, 0, 255, 255, 255, 255})
	cmd := binary.LittleEndian.AppendUint16([]byte{0x0c}, x)
	engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(cmd, y))
	var vine uint32
	var cast, slowed bool
	for frame := 0; frame < 80; frame++ {
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0xac:
				if binary.LittleEndian.Uint16(b[5:]) == 425 {
					vine = binary.LittleEndian.Uint32(b[1:])
				}
			case 0x4d:
				if binary.LittleEndian.Uint32(b[6:]) == 294 && vine != 0 && binary.LittleEndian.Uint32(b[2:]) == vine && b[10] == 5 && bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
					cast = true
				}
			case 0xa7:
				if b[1] == 1 && b[6] == 24 {
					slowed = true
				}
			}
		}
		if slowed && cast {
			return
		}
	}
	t.Fatalf("vine %d cast %t slowed %t", vine, cast, slowed)
}

func TestWolfCompanion(t *testing.T) {
	hero := d2rCharacter{Name: "Grove", Class: 5, Level: 60, HP: 900, MaxHP: 900, Mana: 900, MaxMana: 900, StarterReceived: true, Skills: map[uint16]uint8{227: 5, 237: 5, 247: 5}}
	j := startProgressMode(t, hero, 0x01403123, 0, 0)
	engineTickAll(555)
	live := map[uint32]uint16{}
	for _, tc := range []struct {
		skill, class uint16
		limit        int
	}{{227, 420, 5}, {237, 421, 3}, {247, 428, 1}} {
		var first uint32
		for i := 0; i <= tc.limit; i++ {
			engineClientCmd(555, 1, []byte{0x3c, byte(tc.skill), 0, 0, 0, 255, 255, 255, 255})
			cmd := binary.LittleEndian.AppendUint16([]byte{0x0c}, j.X+3)
			engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(cmd, j.Y))
			var added uint32
			for frame := 0; frame < 6; frame++ {
				for _, b := range collectGamePackets(t) {
					if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == tc.class {
						added = binary.LittleEndian.Uint32(b[1:])
						live[added] = tc.class
					} else if b[0] == 0x0a && b[1] == 1 {
						delete(live, binary.LittleEndian.Uint32(b[2:]))
					}
				}
			}
			if added == 0 || live[added] != tc.class {
				t.Fatalf("skill %d cast %d missing assignment", tc.skill, i)
			}
			if i == 0 {
				first = added
			}
		}
		if live[first] != 0 {
			t.Fatalf("oldest %d still present", tc.class)
		}
	}
	counts := map[uint16]int{}
	for _, cls := range live {
		counts[cls]++
	}
	if counts[420] != 5 || counts[421] != 3 || counts[428] != 1 {
		t.Fatalf("summons %v", counts)
	}
	for _, skill := range []uint32{292, 314, 326} {
		cast := make([]byte, 21)
		cast[0], cast[1], cast[10] = 0x4d, 1, 1
		binary.LittleEndian.PutUint32(cast[2:], 100)
		binary.LittleEndian.PutUint32(cast[6:], skill)
		if len(translateS2C114dToUPD(cast, j.PlayerGUID, false)) == 0 {
			t.Fatalf("dropped cast %d", skill)
		}
	}
}

func TestShadowCompanion(t *testing.T) {
	for _, summon := range []uint16{268, 279} {
		t.Run(fmt.Sprint(summon), func(t *testing.T) {
			hero := d2rCharacter{Name: "Night", Class: 6, Level: 60, HP: 2000, MaxHP: 2000, Mana: 900, MaxMana: 900, StarterReceived: true, Skills: map[uint16]uint8{summon: 12}}
			if summon == 268 {
				hero.Skills[266] = 6
			}
			startProgressGame(t, hero)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			var x, y uint16
			for _, b := range collectGamePackets(t) {
				if b[0] == 0xac {
					x = binary.LittleEndian.Uint16(b[7:])
					y = binary.LittleEndian.Uint16(b[9:])
					break
				}
			}
			if x == 0 {
				t.Fatal("no enemy")
			}
			standNear(t, 555, 1, 2, x-6, y, 6)
			engineTickAll(555)
			selectSkill := func(id uint16) {
				engineClientCmd(555, 1, []byte{0x3c, byte(id), byte(id >> 8), 0, 0, 255, 255, 255, 255})
			}
			selectSkill(summon)
			cmd := binary.LittleEndian.AppendUint16([]byte{0x0c}, x-3)
			engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(cmd, y))
			want := uint16(418)
			if summon == 268 {
				want = 417
				selectSkill(266)
			}
			var shadow uint32
			for frame := 0; frame < 100; frame++ {
				for _, b := range collectGamePackets(t) {
					if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == want {
						shadow = binary.LittleEndian.Uint32(b[1:])
					}
					if b[0] != 0x4d || b[1] != 1 || shadow == 0 || binary.LittleEndian.Uint32(b[2:]) != shadow {
						continue
					}
					id := binary.LittleEndian.Uint32(b[6:])
					if summon == 268 && (id != 266 || b[10] != 8) {
						t.Fatalf("warrior used skill %d rank %d", id, b[10])
					}
					if summon == 279 && b[10] != 6 {
						t.Fatalf("master rank %d", b[10])
					}
					switch id {
					case 259, 260, 266, 269, 274, 275:
					default:
						t.Fatalf("unexpected shadow cast %d", id)
					}
					if !bytes.Equal(translateS2C114dToUPD(b, 1, false), b) {
						t.Fatalf("lost shadow cast %d", id)
					}
					if snap, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || snap.MaxHP != hero.MaxHP {
						t.Fatal("shadow changed owner stats")
					}
					return
				}
			}
			t.Fatalf("no attack from shadow %d", shadow)
		})
	}
}

func TestGolemCompanion(t *testing.T) {
	hero := d2rCharacter{Name: "Forge", Class: 2, Level: 50, HP: 900, MaxHP: 900, Mana: 900, MaxMana: 900, StarterReceived: true, Skills: map[uint16]uint8{75: 5, 85: 5, 90: 5, 94: 5}}
	var saved []d2rSavedItem
	if !t.Run("cast", func(t *testing.T) {
		startProgressGame(t, hero)
		axe := d2rSavedItem{Code: "hax", Quality: 2, ItemLevel: 12, ItemSeed: 4567, Quantity: 1}
		if !engineLoadState(555, 1, []d2rSavedItem{axe}, nil) {
			t.Fatal("load axe")
		}
		var id uint32
		for _, b := range collectGamePackets(t) {
			if b[0] == 0x9d && b[1] == 4 {
				id = binary.LittleEndian.Uint32(b[4:])
			}
		}
		if id == 0 {
			t.Fatal("missing axe")
		}
		engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x5c, id, 0, 0, 0)))
		checkDropPackets(t, id)
		engineClientCmd(555, 1, []byte{0x3c, 90, 0, 0, 0, 255, 255, 255, 255})
		engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 4, id)))
		var spawned, consumed bool
		for _, b := range collectGamePackets(t) {
			if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 291 {
				spawned = true
			}
			if b[0] == 0x0a && b[1] == 4 && binary.LittleEndian.Uint32(b[2:]) == id {
				consumed = true
			}
		}
		if !spawned || !consumed {
			t.Fatalf("iron golem %t, consumed %t", spawned, consumed)
		}
		var ok bool
		saved, _, ok = engineQueryState(555, 1)
		if !ok || len(saved) != 1 || saved[0].Container != ironGolemContainer || saved[0].BodyLoc != 5 || saved[0].Code != "hax" || saved[0].ItemSeed != axe.ItemSeed {
			t.Fatalf("iron record %+v", saved)
		}
	}) {
		return
	}
	t.Run("restore", func(t *testing.T) {
		j := startProgressMode(t, hero, 0x01403123, 0, 0)
		hero.Items = saved
		items, ok := (*stashLease)(nil).restore(hero)
		if !ok || len(items) != 1 {
			t.Fatal("private record missing")
		}
		bad := items[0]
		bad.Code = "wnd"
		if engineLoadState(555, 1, []d2rSavedItem{bad}, nil) || engineLoadState(555, 1, []d2rSavedItem{items[0], items[0]}, nil) {
			t.Fatal("invalid core accepted")
		}
		if !engineLoadState(555, 1, items, nil) {
			t.Fatal("restore")
		}
		var prior uint32
		for _, b := range collectGamePackets(t) {
			if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 291 {
				prior = binary.LittleEndian.Uint32(b[1:])
			}
			if b[0] == 0x9d && b[1] == 4 {
				t.Fatal("material duplicated in inventory")
			}
		}
		if prior == 0 {
			t.Fatal("missing restored golem")
		}
		for _, tc := range []struct {
			id    byte
			class uint16
		}{{75, 289}, {85, 290}, {94, 292}} {
			engineClientCmd(555, 1, []byte{0x3c, tc.id, 0, 0, 0, 255, 255, 255, 255})
			cmd := binary.LittleEndian.AppendUint16([]byte{0x0c}, j.X+2)
			engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(cmd, j.Y))
			var next uint32
			var removed bool
			for _, b := range collectGamePackets(t) {
				if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == tc.class {
					next = binary.LittleEndian.Uint32(b[1:])
				}
				if b[0] == 0x0a && b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == prior {
					removed = true
				}
			}
			if !removed || next == 0 {
				t.Fatalf("replacement %d removed %t new %d", tc.id, removed, next)
			}
			prior = next
		}
		if state, _, ok := engineQueryState(555, 1); !ok || len(state) != 0 {
			t.Fatalf("retired golem persisted %+v", state)
		}
	})
}

func TestGolemCompanionPrivateSave(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
	hero, _ := addCharacter("owner", d2rCharacter{Name: "Forge", Class: 2, Field4: 2, StarterReceived: true})
	lease := acquireStash("owner", hero)
	if lease == nil {
		t.Fatal("stash lease")
	}
	defer lease.release()
	p := &gsPlayer{subject: "owner", charID: hero.ID, stash: lease, world: &gsWorld{}}
	core := d2rSavedItem{Code: "hax", Container: ironGolemContainer, BodyLoc: 5, ItemSeed: 4567, Quality: 2}
	rune := d2rSavedItem{Code: "r01", Container: 7, Quality: 2}
	if !p.saveInventory(&charSnapshot{SharedGold: &tabGold{}}, []d2rSavedItem{rune, core}, nil, 0, nil) {
		t.Fatal("save")
	}
	got, ok := findCharacter("owner", hero.ID)
	if !ok || len(got.Items) != 1 || got.Items[0] != core {
		t.Fatal("golem left character save")
	}
	all, ok := lease.restore(got)
	if !ok || len(all) != 2 || all[0] != core || all[1] != rune {
		t.Fatal("shared page contaminated")
	}
}

func TestSummonedCompanionValkyrie(t *testing.T) {
	for _, rank := range []uint8{1, 17} {
		t.Run(fmt.Sprint(rank), func(t *testing.T) {
			hero := d2rCharacter{Name: "Shield", Class: 0, Level: 60, HP: 900, MaxHP: 900, Mana: 900, MaxMana: 900, StarterReceived: true, Skills: map[uint16]uint8{32: rank, 28: 3, 13: 2, 18: 2, 29: 2, 9: 1}}
			j := startProgressMode(t, hero, 0x01403123, 0, 0)
			engineClientCmd(555, 1, []byte{0x3c, 32, 0, 0, 0, 255, 255, 255, 255})
			var prior uint32
			for i := 0; i < 2; i++ {
				cmd := binary.LittleEndian.AppendUint16([]byte{0x0c}, j.X+2)
				engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(cmd, j.Y))
				var next uint32
				removed := false
				for _, b := range collectGamePackets(t) {
					if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 357 {
						next = binary.LittleEndian.Uint32(b[1:])
					}
					if b[0] == 0x0a && b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == prior {
						removed = true
					}
				}
				if next == 0 || next == prior || (i > 0 && !removed) {
					t.Fatalf("Valkyrie %d -> %d, removed %t", prior, next, removed)
				}
				prior = next
				if i == 0 {
					for range 175 {
						engineTickAll(555)
					}
				}
			}
			if saved, _, ok := engineQueryState(555, 1); !ok || len(saved) != 0 {
				t.Fatalf("owner inventory after summon: %v, %d items", ok, len(saved))
			}
		})
	}
}

func TestStationaryBarriers(t *testing.T) {
	for _, tc := range []struct {
		skill byte
		class uint16
		min   int
	}{{28, 356, 1}, {78, 344, 2}, {88, 344, 2}} {
		t.Run(fmt.Sprint(tc.skill), func(t *testing.T) {
			hero := d2rCharacter{Name: "Shield", Class: 2, Level: 60, HP: 900, MaxHP: 900, Mana: 900, MaxMana: 900, StarterReceived: true, Skills: map[uint16]uint8{uint16(tc.skill): 3}}
			if tc.skill == 28 {
				hero.Class = 0
			}
			startProgressGame(t, hero)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			var x, y uint16
			var foe uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0xac {
					foe = binary.LittleEndian.Uint32(b[1:])
					x = binary.LittleEndian.Uint16(b[7:])
					y = binary.LittleEndian.Uint16(b[9:])
					break
				}
			}
			if foe == 0 {
				t.Fatal("no enemy")
			}
			tx, ty := standNear(t, 555, 1, 2, x-4, y, 4)
			standNear(t, 555, 1, 2, x-10, y, 6)
			// Cast before the next tick can move the selected monster.
			engineClientCmd(555, 1, []byte{0x3c, tc.skill, 0, 0, 0, 255, 255, 255, 255})
			if tc.skill == 88 {
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 1, foe)))
			} else {
				cmd := binary.LittleEndian.AppendUint16([]byte{0x0c}, uint16(tx))
				engineClientCmd(555, 1, binary.LittleEndian.AppendUint16(cmd, uint16(ty)))
			}
			seen := map[uint32]bool{}
			center := false
			for _, b := range collectGamePackets(t) {
				if b[0] != 0xac || binary.LittleEndian.Uint16(b[5:]) != tc.class {
					continue
				}
				seen[binary.LittleEndian.Uint32(b[1:])] = true
				px, py := int(binary.LittleEndian.Uint16(b[7:])), int(binary.LittleEndian.Uint16(b[9:]))
				if tc.skill == 88 {
					dx, dy := px-int(x), py-int(y)
					if dx*dx+dy*dy != 4 && dx*dx+dy*dy != 8 {
						t.Fatalf("section outside prison %d,%d", dx, dy)
					}
				} else if px == tx && py == ty {
					center = true
				}
			}
			if len(seen) < tc.min || (tc.skill != 88 && !center) {
				t.Fatalf("target %d,%d sections %d center %t", tx, ty, len(seen), center)
			}
		})
	}
}

func TestUtilityPickup(t *testing.T) {
	for _, code := range []string{"hp1", "isc", "hax"} {
		t.Run(code, func(t *testing.T) {
			j := startProgressMode(t, d2rCharacter{Name: "Gather", Class: 1, Level: 50, HP: 900, MaxHP: 900, Mana: 900, MaxMana: 900, StarterReceived: true, Skills: map[uint16]uint8{43: 5}}, 0x01403123, 0, 0)
			if !engineLoadState(555, 1, []d2rSavedItem{{Code: code, Quality: 2, Quantity: 1, ItemLevel: 1}}, nil) {
				t.Fatal("load")
			}
			var id uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 4 {
					id = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if id == 0 {
				t.Fatal("missing source")
			}
			engineClientCmd(555, 1, selectItemDrop(id))
			checkDropPackets(t, id)
			standNear(t, 555, 1, 1, j.X-13, j.Y, 0)
			engineClientCmd(555, 1, []byte{0x3c, 43, 0, 0, 0, 255, 255, 255, 255})
			for range 2 {
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0d, 4, id)))
			}
			sounds, removed, stored := 0, 0, 0
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9c && b[1] == 1 && binary.LittleEndian.Uint32(b[4:]) == id {
					stored++
				}
				if b[0] == 0x2c && b[1] == 0 && binary.LittleEndian.Uint32(b[2:]) == j.PlayerGUID && binary.LittleEndian.Uint16(b[6:]) == 1 {
					sounds++
				}
				if b[0] == 0x0a && b[1] == 4 && binary.LittleEndian.Uint32(b[2:]) == id {
					removed++
				}
			}
			got, _, ok := engineQueryState(555, 1)
			want := 1
			if code == "hax" {
				want = 0
			}
			// Belt pickup explicitly removes the ground unit. Backpack pickup
			// moves the same GUID with ItemAction and must not remove it again.
			wantStored := 0
			if code == "isc" {
				wantStored = 1
			}
			if !ok || len(got) != want || removed != want-wantStored || stored != wantStored || sounds != want {
				t.Fatalf("items %d, removals %d, backpack %d, sounds %d, expected %d", len(got), removed, stored, sounds, want)
			}
			if want == 1 && got[0].Code != code {
				t.Fatalf("changed item %s", got[0].Code)
			}
		})
	}
}

func TestRunningStamina(t *testing.T) {
	for _, tc := range []struct {
		name          string
		op            byte
		initial, want uint32
	}{
		{"run", 3, 128, 127},
		{"walk", 1, 100, 102},
		{"stick", 0x42, 100, 102},
		{"exhausted", 0x42, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Runner", Level: 90, HP: 9999, MaxHP: 9999, Stamina: tc.initial, MaxStamina: 128, StarterReceived: true})
			engineTickAll(555)
			engineClientWarp(555, 1, 43)
			move := func(x uint16) {
				t.Helper()
				if ax, ay, ok := engineAnalogPosition(555, 1, 43, x, 4717, 0); !ok || ax != x || ay != 4717 {
					t.Fatalf("position %d,%d want %d,4717", ax, ay, x)
				}
			}
			// Alternate between adjacent open cells. Each explicit path
			// ends on its first step, before the resource update runs.
			for i := range 8 {
				x := uint16(4788 + i%2)
				move(x)
				if tc.op != 0x42 {
					pkt := make([]byte, 210)
					pkt[0] = tc.op
					binary.LittleEndian.PutUint16(pkt[1:], x^1)
					binary.LittleEndian.PutUint16(pkt[3:], 4717)
					engineClientCmd(555, 1, translateC2SUPDTo114d(pkt))
				}
				engineTickAll(555)
			}
			got, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok {
				t.Fatal("snapshot")
			}
			if got.Stamina != tc.want {
				t.Fatalf("stamina %d want %d", got.Stamina, tc.want)
			}
			if tc.initial == 0 {
				for range 4 {
					engineTickAll(555)
				}
				if got, ok = engineSnapshot(555, 1, engOpQuerySnap); !ok || got.Stamina < 1 {
					t.Fatal("stopping did not restart recovery")
				}
			}
		})
	}
}
func TestSpacedAnalogRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		class uint64
		want  uint32
	}{{"Sorceress", 1, 123}, {"Assassin", 6, 125}} {
		t.Run(tc.name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Runner", Class: tc.class, Level: 90, HP: 9999, MaxHP: 9999, Stamina: 128, MaxStamina: 128, StarterReceived: true})
			engineTickAll(555)
			engineClientWarp(555, 1, 43)
			engineTickAll(555)
			move := func(x, stick uint16) {
				t.Helper()
				if ax, ay, ok := engineAnalogPosition(555, 1, 43, x, 4717, stick); !ok || ax != x || ay != 4717 {
					t.Fatalf("position %d,%d want %d,4717", ax, ay, x)
				}
			}
			move(4788, 0)
			engineTickAll(555)
			// At base speed a straight step spans two simulation frames.
			for i := range 16 {
				move(4789-uint16(i%2), 0xffff)
				engineTickAll(555)
				engineTickAll(555)
			}
			check := func(want uint32) {
				t.Helper()
				if got, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || got.Stamina != want {
					t.Errorf("snapshot ok=%v stamina=%d want %d", ok, got.Stamina, want)
				}
			}
			check(tc.want)
			for range 12 {
				engineTickAll(555)
			}
			check(128)
		})
	}
}

func TestAnalogRunFlag(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Stick", Stamina: 128, MaxStamina: 128, Level: 90, HP: 9999, MaxHP: 9999, StarterReceived: true})
	engineTickAll(555)
	engineClientWarp(555, 1, 43)
	_, rooms, _ := engineTickAll(555)
	if len(rooms) != 1 || rooms[0].LevelID != 43 {
		t.Fatal("lost room event before position reply")
	}
	w := &gsWorld{gameID: 555, engineBacked: true, players: map[uint32]*gsPlayer{}}
	p := &gsPlayer{world: w, id: 44, connID: 1, ready: true, levelID: 43, out: make(chan []byte, 16), knownRooms: map[engineRoom]bool{}, activeRooms: map[engineRoom]bool{}}
	peer := &gsPlayer{world: w, id: 45, connID: 2, ready: true, levelID: 43, x: 4788, y: 4717, visiblePeers: map[uint32]bool{p.id: true}, out: make(chan []byte, 16)}
	peer.knownRooms, peer.activeRooms = map[engineRoom]bool{}, map[engineRoom]bool{}
	peer.selectInitialRooms(rooms[0].Rooms, peer.x, peer.y)
	w.players[p.id], w.players[peer.id] = p, peer
	p.selectInitialRooms(rooms[0].Rooms, 4788, 4717)
	move := func(stick, x uint16, accepted bool) {
		t.Helper()
		pkt := binary.LittleEndian.AppendUint16([]byte{0x42}, stick)
		pkt = binary.LittleEndian.AppendUint16(pkt, x)
		p.analogMove(binary.LittleEndian.AppendUint16(pkt, 4717))
		for len(p.out) > 0 {
			<-p.out
		}
		if !accepted {
			if len(peer.out) != 0 {
				t.Fatal("blocked report reached peer")
			}
			return
		}
		if len(peer.out) != 1 || p.x != x {
			t.Fatalf("missing step %d for %#x", x, stick)
		}
		if b := <-peer.out; len(b) != 13 || b[0] != 0x24 || binary.LittleEndian.Uint16(b[6:]) != stick {
			t.Fatalf("peer stick %x", b)
		}
	}
	check := func(want uint32) {
		t.Helper()
		if got, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || got.Stamina != want {
			t.Fatalf("snapshot ok=%v stamina=%d want %d", ok, got.Stamina, want)
		}
	}
	move(0, 4788, true)
	engineTickAll(555)
	for _, stick := range []uint16{0x7fff, 0x83ff} {
		for range 8 {
			move(stick, p.x^1, true)
			engineTickAll(555)
		}
		check(128)
	}
	for range 8 {
		move(0xffff, p.x, true)
		move(0xffff, 4806, false)
		engineTickAll(555)
	}
	check(128)
	for i := range 8 {
		stick := []uint16{0x8400, 0xffff}[i%2]
		move(stick, p.x^1, true)
		move(stick, p.x^1, true)
		engineTickAll(555)
	}
	check(127)
}

func TestMonsterStepPath(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		action, continuation byte
		x, y, fromX, fromY   uint16
		expand               bool
	}{
		{"walk", 1, 0, 5853, 4531, 5854, 4532, true},
		{"run", 23, 0, 5855, 4532, 5854, 4532, true},
		{"stationary", 1, 0, 5, 5, 5, 5, false},
		{"long", 1, 0, 5, 5, 5, 7, false},
		{"wrapped", 1, 0, 65535, 5, 0, 5, false},
		{"continuation", 1, 1, 6, 5, 5, 5, false},
		{"other", 2, 0, 6, 5, 5, 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := make([]byte, 22+16)
			b[0], b[1], b[5], b[21], b[22], b[27] = 0x67, 170, tc.action, tc.continuation, 0x6c, 10
			for i, v := range []uint16{tc.x, tc.y, tc.fromX, tc.fromY} {
				binary.LittleEndian.PutUint16(b[6+2*i:], v)
			}
			copy(b[34:], b[6:10])
			before := bytes.Clone(b)
			room := []byte{7, 1, 2, 3, 4, 5}
			calls := 0
			got := translateS2C114dToUPDGuarded(b, 1, false, func(x, y uint16) ([]byte, bool) {
				if x != tc.x || y != tc.y {
					t.Fatalf("guard at %d,%d", x, y)
				}
				calls++
				if calls == 1 {
					return room, true
				}
				return nil, true
			})
			want := append(bytes.Clone(room), before[:22]...)
			if tc.expand {
				want[len(room)+20] = 1
				want = append(want, before[6:10]...)
			}
			want = append(want, before[22:]...)
			if calls != 2 || !bytes.Equal(got, want) || !bytes.Equal(before, b) {
				t.Fatalf("got %x want %x, calls %d", got, want, calls)
			}
			if out := translateS2C114dToUPDGuarded(b, 1, false, func(uint16, uint16) ([]byte, bool) { return nil, false }); len(out) != 0 {
				t.Fatalf("outside room %x", out)
			}
		})
	}
}

// Replay five recorded entry points. Movement after each crossing is approximate.
func TestBloodMoorCrossings(t *testing.T) {
	if testing.Short() || os.Getenv("BATTLENET_D2_DATA_DIR") == "" {
		t.Skip("requires engine tables and full run")
	}
	startProgressMode(t, d2rCharacter{Name: "Trace", Class: 1, Level: 1, HP: 40, MaxHP: 40}, 0x1d996eb8, 0, 0)
	engineTickAll(555)
	for pass, route := range []struct {
		x     uint16
		ticks int
	}{{5828, 70}, {5826, 75}, {5832, 105}, {5831, 125}, {5830, 65}} {
		engineClientPos(555, 1, route.x, 4520)
		fallen := map[uint32]uint32{}
		steps, swings, deaths := 0, 0, 0
		// A smaller pack can take longer to land lethal damage.
		for tick := 0; tick < 900; tick++ {
			if tick < route.ticks {
				engineClientPos(555, 1, route.x, 4520+uint16(tick*7/25))
			}
			packets, _, _ := engineTickAll(555)
			for _, b := range splitGamePackets(t, packets) {
				u32 := binary.LittleEndian.Uint32
				switch b[0] {
				case 0xac:
					if binary.LittleEndian.Uint16(b[5:]) == 19 {
						fallen[u32(b[1:])] = u32(b[7:])
					}
				case 0x67:
					id := u32(b[1:])
					if pos, ok := fallen[id]; ok {
						if pos != u32(b[10:]) {
							t.Fatalf("pass %d tick %d discontinuous walk %x", pass, tick, b)
						}
						checkBloodMoorWalk(t, b)
						fallen[id] = u32(b[6:])
						steps++
					}
				case 0x6c:
					if _, ok := fallen[u32(b[1:])]; ok {
						swings++
					}
				case 0x15:
					if _, ok := fallen[u32(b[2:])]; b[1] == 1 && ok {
						t.Fatalf("pass %d tick %d snap %x", pass, tick, b)
					}
				case 0x0d:
					if b[6] == 8 {
						deaths++
					}
				}
			}
		}
		if steps == 0 || swings == 0 || deaths != 1 {
			t.Fatalf("pass %d steps %d swings %d deaths %d", pass, steps, swings, deaths)
		}
		engineReturnTown(555, 1)
		for range 100 {
			engineTickAll(555)
		}
	}
}

func TestMonsterTurnRooms(t *testing.T) {
	walk := []byte{0x67, 2, 0, 0, 0, 1, 21, 0, 20, 0, 19, 0, 19, 0, 0, 0, 0, 0, 0, 0, 2, 0, 20, 0, 19, 0, 21, 0, 20, 0}
	sound := []byte{0x2c, 1, 2, 0, 0, 0, 3, 0}
	batch := append(bytes.Clone(walk), sound...)
	room := buildAddRoom07(4, 3, 2)
	for _, valid := range []bool{false, true} {
		got := translateS2C114dToUPDGuarded(batch, 1, false, func(x, y uint16) ([]byte, bool) {
			switch {
			case x == 21 && y == 20:
				return nil, true
			case x == 20 && y == 19:
				return room, valid
			default:
				t.Fatalf("unexpected point %d,%d", x, y)
				return nil, false
			}
		})
		want := sound
		if valid {
			want = append(bytes.Clone(room), batch...)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("turn valid=%v: got %x want %x", valid, got, want)
		}
	}
}

func TestPartyAnimationRates(t *testing.T) {
	hero := d2rCharacter{Name: "Knight", Class: 3, Level: 40, HP: 500, MaxHP: 500, Skills: map[uint16]uint8{122: 1}, StarterReceived: true}
	host := startProgressMode(t, hero, 0x01403123, 0, 0)
	hero.Name = "Guest"
	guest, ok := engineAddClient(555, 2, hero)
	if !ok {
		t.Fatal("guest join")
	}
	engineParty(555, 1, 1)
	engineParty(555, 2, 1)
	engineTickAll(555)
	for _, tc := range []struct {
		skill byte
		rate  uint16
	}{{122, 114}, {0, 100}} {
		engineClientCmd(555, 1, []byte{0x3c, tc.skill, 0, 0, 0, 255, 255, 255, 255})
		var local, remote int
		for range 2 {
			packets, _, _ := engineTickAll(555)
			for _, packet := range packets {
				for _, b := range splitGamePackets(t, []engineS2C{packet}) {
					if packet.ConnID == 1 && b[0] == 0x1e && b[1] == statAttackRate {
						local++
						if !bytes.Equal(translateS2C114dToUPD(b, host.PlayerGUID, false), buildStatU16(statAttackRate, tc.rate)) {
							t.Fatalf("owner rate %x", b)
						}
					}
					if packet.ConnID == 2 && b[0] == 0x20 && b[5] == statAttackRate && binary.LittleEndian.Uint32(b[1:]) == host.PlayerGUID {
						remote++
						wire := translateS2C114dToUPD(b, guest.PlayerGUID, false)
						if len(wire) != 13 || wire[1] != statAttackRate || binary.LittleEndian.Uint32(wire[5:]) != host.PlayerGUID || binary.LittleEndian.Uint32(wire[9:]) != uint32(tc.rate) {
							t.Fatalf("peer rate %x", wire)
						}
					}
				}
			}
		}
		if local != 1 || remote != 1 {
			t.Fatalf("skill %d rate updates owner=%d peer=%d", tc.skill, local, remote)
		}
	}
}
