package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"testing"
)

func TestBloodMoorScatter(t *testing.T) {
	if testing.Short() || os.Getenv("BATTLENET_D2_DATA_DIR") == "" {
		t.Skip("requires engine tables and full run")
	}
	// Each map has a visible pack. Kill one Fallen and leave the player
	// stationary until the survivors have time to retreat and return.
	for _, seed := range []uint32{
		2654435761, 3668339987, 2027808452, 387276917, 3041712678, 1401181143, 4055616904,
		774553834, 3428989595, 1788458060, 147926525, 2802362286, 1161830751, 3816266512,
	} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			join := startProgressMode(t, d2rCharacter{Name: "Ward", Class: 4, Strength: 250, Level: 60, HP: 900, MaxHP: 900}, seed, 0, 0)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			u32, u16 := binary.LittleEndian.Uint32, binary.LittleEndian.Uint16
			var target uint32
			var dead, returned bool
			var px, py int
			distance := func(pos uint32) int {
				dx, dy := int(pos&65535)-px, int(pos>>16)-py
				return dx*dx + dy*dy
			}
			retreated := map[uint32]bool{}
			type step struct {
				from, to  uint32
				reversals int
			}
			steps := map[uint32]step{}
			for tick := 0; tick < 330; tick++ {
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0xac:
						if u16(b[5:]) == 19 {
							id := u32(b[1:])
							steps[id] = step{}
							if target == 0 {
								target = id
								px, py = standNear(t, 555, 1, 2, u16(b[7:])+1, u16(b[9:]), 4)
							}
						}
					case 0x69:
						if u32(b[1:]) == target && b[5] == 8 {
							dead = true
						}
					case 0x6c:
						if retreated[u32(b[1:])] && b[6] == 0 && u32(b[7:]) == join.PlayerGUID {
							returned = true
						}
					case 0x67:
						id := u32(b[1:])
						s, ok := steps[id]
						if !dead || !ok {
							continue
						}
						a, z := u32(b[10:]), u32(b[6:])
						if distance(z) > distance(a) && distance(z) >= 14*14 {
							retreated[id] = true
						}
						n := 0
						if s.from == z && s.to == a {
							n = s.reversals + 1
						}
						if n >= 4 {
							t.Fatalf("tick %d Fallen %d reversals %d (%d,%d) -> (%d,%d)", tick, id, n, a&65535, a>>16, z&65535, z>>16)
						}
						steps[id] = step{a, z, n}
					}
				}
				if !dead && target != 0 {
					engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{6, 1, 0, 0, 0}, target))
				}
			}
			if !dead || !returned {
				t.Fatalf("death=%v return attack=%v retreated=%v", dead, returned, retreated)
			}
		})
	}
}
