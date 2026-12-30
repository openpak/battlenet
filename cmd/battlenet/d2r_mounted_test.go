package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"
)

// Seed 5 boards while the beast takes a step. Seed 10 crosses a
// departing monster's footprint at tick 155 with the rider aboard.
func TestMountedEncounter(t *testing.T) {
	for _, seed := range []uint32{5, 10} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			id, x, y := startMonsterEncounterSeed(t, 111, 442, 442, seed)
			standNear(t, 555, 1, 111, x+7, y, 5)
			read := binary.LittleEndian.Uint32
			var rider uint32
			var steps int
			for tick := range 180 {
				moves := map[uint32][]byte{}
				landings := map[uint32][]byte{}
				boarding := false
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0x6c:
						if b[5] == 13 && b[6] == 1 && read(b[7:]) == id {
							rider = read(b[1:])
							boarding = true
						}
					case 0x15:
						if b[1] == 1 && b[10] == 1 {
							landings[read(b[2:])] = b[6:10]
						}
					case 0x67:
						moves[read(b[1:])] = b
					}
				}
				beast, imp := moves[id], moves[rider]
				if beast != nil {
					x, y = binary.LittleEndian.Uint16(beast[6:]), binary.LittleEndian.Uint16(beast[8:])
				}
				if boarding {
					if seed == 5 && beast == nil {
						t.Fatal("expected boarding in motion")
					}
					if beast != nil && !bytes.Equal(landings[rider], beast[6:10]) {
						t.Fatalf("tick %d boarding missed the beast", tick)
					}
				} else if rider != 0 && (beast != nil || imp != nil) {
					if beast == nil || imp == nil || !bytes.Equal(beast[5:], imp[5:]) {
						t.Fatalf("tick %d beast %x rider %x", tick, beast, imp)
					}
					steps++
				}
				if tick == 59 {
					standNear(t, 555, 1, 111, x-10, y, 11)
				}
				if tick == 119 {
					standNear(t, 555, 1, 111, x, y+10, 11)
				}
			}
			if steps == 0 {
				t.Fatal("no mounted steps")
			}
		})
	}
}
