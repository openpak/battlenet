package main

import (
	"encoding/binary"
	"fmt"
	"testing"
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
