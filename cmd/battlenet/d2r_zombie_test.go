package main

import (
	"encoding/binary"
	"fmt"
	"testing"
	"time"
)

// A moving player can leave a crowded approach where the nearest open
// cell has no melee contact. Both layouts have a reachable alternative.
func TestZombieStop(t *testing.T) {
	for _, seed := range []uint32{46, 48} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			hero := d2rCharacter{Name: "Trace", Class: 2, Level: 3, HP: 44, MaxHP: 49, StarterReceived: true}
			_, ox, oy := startHeroEncounter(t, 2, 5, 5, seed, 0, hero)
			x, y := standNear(t, 555, 1, 2, ox+6, oy, 5)
			// Re-enter to capture every assignment before the first step.
			engineClientWarp(555, 1, 1)
			collectGamePackets(t)
			engineClientWarp(555, 1, 2)
			engineClientPos(555, 1, uint16(x), uint16(y))
			u16, u32 := binary.LittleEndian.Uint16, binary.LittleEndian.Uint32
			type point struct{ x, y int }
			legs := [...]point{{-1, 0}, {0, 1}, {1, 0}, {0, -1}, {0, -1}, {1, 0}}
			zombies := map[uint32]point{}
			life := uint32(44)
			moved, steps, swings := 0, 0, 0
			for tick := range 650 {
				if tick > 0 && tick <= 180 && tick%3 == 0 {
					delta := legs[(tick-1)/30]
					stick := uint16(0xffff)
					if tick == 180 {
						delta, stick = point{}, 0
					}
					ax, ay, ok := engineAnalogPosition(555, 1, 2, uint16(x+delta.x), uint16(y+delta.y), stick)
					if !ok {
						t.Fatalf("lost player position at tick %d", tick)
					}
					if int(ax) != x || int(ay) != y {
						moved++
					}
					x, y = int(ax), int(ay)
				}
				for _, b := range collectGamePackets(t) {
					pos := func(k int) point { return point{int(u16(b[k:])), int(u16(b[k+2:]))} }
					switch b[0] {
					case 0xac:
						if u16(b[5:]) == 5 {
							zombies[u32(b[1:])] = pos(7)
						}
					case 0x67:
						id := u32(b[1:])
						if last, ok := zombies[id]; ok {
							checkBloodMoorWalk(t, b)
							if last != pos(10) {
								t.Fatalf("tick %d Zombie %d jumped from %v to %v", tick, id, last, pos(10))
							}
							zombies[id] = pos(6)
							if tick >= 180 {
								steps++
							}
						}
					case 0x6c:
						if last, ok := zombies[u32(b[1:])]; ok && tick >= 180 && b[6] == 0 && (b[5] == 10 || b[5] == 16) {
							if last != pos(12) {
								t.Fatalf("tick %d attack from %v after %v", tick, pos(12), last)
							}
							swings++
						}
					case 0x15:
						if _, ok := zombies[u32(b[2:])]; b[1] == 1 && ok {
							t.Fatalf("unexpected Zombie relocation at tick %d", tick)
						}
					case 0x18:
						life = readBitsLE(b, 8, 15)
					}
				}
			}
			if moved < 30 || steps == 0 || swings == 0 || life >= 44 {
				t.Fatalf("moves=%d steps=%d swings=%d life=%d", moved, steps, swings, life)
			}
		})
	}
}

// In the Blood Moor a Zombie walks more slowly than the window for
// appending animation points. Position checks still span those steps.
func TestZombieWallApproach(t *testing.T) {
	for _, stride := range []int{2, 3, 4} {
		t.Run(fmt.Sprint(stride), func(t *testing.T) {
			join := startProgressMode(t, d2rCharacter{Name: "Trace", Class: 1, Level: 1, HP: 40, MaxHP: 40, Flags: 32, StarterReceived: true}, 0x53b9e534, 0, 0)
			collectGamePackets(t)
			engineClientWarp(555, 1, 2)
			x, y := standNear(t, 555, 1, 2, 4137, 5235, 0)
			u16, u32 := binary.LittleEndian.Uint16, binary.LittleEndian.Uint32
			var id, last uint32
			paths := make(monsterPaths)
			viewer := gsPlayer{knownRooms: map[engineRoom]bool{}, activeRooms: map[engineRoom]bool{}}
			stop := 48 * stride
			steps, checks := 0, 0
			for tick := -1; tick <= stop+320; tick++ {
				if tick >= 0 && tick <= stop && tick%stride == 0 {
					stick := uint16(0xffff)
					if tick == stop {
						stick = 0
					} else {
						y--
					}
					ax, ay, ok := engineAnalogPosition(555, 1, 2, uint16(x), uint16(y), stick)
					if !ok || int(ax) != x || int(ay) != y {
						t.Fatalf("tick %d failed to reach %d,%d", tick, x, y)
					}
				}
				packets, rooms, _ := engineTickAll(555)
				for _, level := range rooms {
					for _, room := range level.Rooms {
						viewer.knownRooms[room] = true
					}
				}
				for _, b := range splitGamePackets(t, packets) {
					wire := paths.translate(b, join.PlayerGUID, false, time.Unix(100, 0).Add(time.Duration(tick)*40*time.Millisecond), viewer.ensureRoomForSubtileLocked)
					for len(wire) >= 6 && wire[0] == 7 {
						wire = wire[6:]
					}
					if b[0] == 0xac && u16(b[5:]) == 5 && u16(b[7:]) == 4127 && u16(b[9:]) == 5189 {
						id, last = u32(b[1:]), u32(b[7:])
						if len(wire) == 0 {
							t.Fatal("missing Zombie assignment")
						}
						continue
					}
					if id == 0 {
						continue
					}
					if b[0] == 0x15 && b[1] == 1 && u32(b[2:]) == id {
						t.Fatal("unexpected engine relocation")
					}
					if b[0] != 0x67 && b[0] != 0x6c || u32(b[1:]) != id {
						continue
					}
					if b[0] == 0x6c || steps > 0 && steps%3 == 0 {
						if len(wire) < 11 || wire[0] != 0x15 || wire[1] != 1 || u32(wire[2:]) != id || u32(wire[6:]) != last || wire[10] != 0 {
							t.Fatalf("tick %d after %d steps missing position check at %08x: %x", tick, steps, last, wire)
						}
						wire = wire[11:]
						checks++
					}
					if b[0] == 0x6c {
						if tick < stop || steps < 7 || checks < 3 || len(wire) != 16 || wire[0] != 0x6c || u32(wire[7:]) != join.PlayerGUID || u32(wire[12:]) != last {
							t.Fatalf("unexpected swing after %d steps: %x", steps, wire)
						}
						return
					}
					checkBloodMoorWalk(t, b)
					if len(wire) != 26 || wire[0] != 0x67 || u32(wire[10:]) != last || wire[20] != 1 || wire[21] != 0 || u32(wire[22:]) != u32(b[6:]) {
						t.Fatalf("tick %d broken slow walk %x", tick, wire)
					}
					last = u32(b[6:])
					steps++
				}
			}
			t.Fatalf("no contact after %d steps", steps)
		})
	}
}
