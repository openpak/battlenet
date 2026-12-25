package main

import (
	"encoding/binary"
	"testing"
)

// Medusa's Gaze casts level 44 Nova on death. The attacker should
// survive when the same shield is only in the backpack.
func TestTriggeredSkills(t *testing.T) {
	for _, equipped := range []bool{false, true} {
		name := "backpack"
		shield := d2rSavedItem{Code: "uow", Quality: 7, UniqueID: 351, ItemLevel: 90, ItemSeed: 55}
		if equipped {
			name = "worn"
			shield.Container = 1
			shield.BodyLoc = 5
		}
		t.Run(name, func(t *testing.T) {
			startProgressGame(t, d2rCharacter{Name: "Gaze", Level: 76, Strength: 220, Class: 1, HP: 1, MaxHP: 40, Mana: 1, MaxMana: 1, StarterReceived: true})
			if !engineLoadState(555, 1, []d2rSavedItem{shield}, nil) {
				t.Fatal("load")
			}
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			var attacker uint32
			death, removed := -1, -1
			for tick := 0; tick < 500; tick++ {
				for _, b := range collectGamePackets(t) {
					switch b[0] {
					case 0xac:
						if attacker == 0 {
							attacker = binary.LittleEndian.Uint32(b[1:])
							engineClientPos(555, 1, uint16(readBitsLE(b, 56, 16))+1, uint16(readBitsLE(b, 72, 16)))
						}
					case 0x0d:
						if b[6] == 8 {
							if death >= 0 {
								t.Fatal("repeated death")
							}
							death = tick
						}
					case 0x0a:
						if b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == attacker && death >= 0 {
							removed = tick
						}
					}
				}
				if death >= 0 && tick > death+24 {
					break
				}
			}
			if snap, ok := engineSnapshot(555, 1, engOpQuerySnap); !ok || snap.HP != 0 {
				t.Fatalf("expected dead character, got hp %d, snapshot available %v", snap.HP, ok)
			}
			if death < 0 || equipped != (removed >= 0) {
				t.Fatalf("attacker %d death %d removal %d", attacker, death, removed)
			}
			t.Logf("death frame %d attacker removed %d", death, removed)
		})
	}
}
