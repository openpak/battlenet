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
			death, attackerDeath := -1, -1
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
					case 0x69:
						if len(b) == 12 && b[5] == 8 && binary.LittleEndian.Uint32(b[1:]) == attacker {
							if attackerDeath >= 0 {
								t.Fatal("repeated attacker death")
							}
							attackerDeath = tick
						}
					case 0x0a:
						if b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == attacker && death >= 0 {
							t.Fatal("attacker removed before corpse expiry")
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
			if death < 0 || equipped != (attackerDeath >= 0) || equipped && attackerDeath < death {
				t.Fatalf("attacker %d death %d attacker death %d", attacker, death, attackerDeath)
			}
			t.Logf("death frame %d attacker death %d", death, attackerDeath)
		})
	}
}

// Use a single unarmed hit. Boneflesh, Dracul's Grasp and Swordback Hold
// together guarantee bleeding. The control attacks with no equipment.
func TestOpenWounds(t *testing.T) {
	for _, full := range []bool{false, true} {
		startProgressGame(t, d2rCharacter{Name: "Wounds", Level: 30, Class: 4, Strength: 60, Dexterity: 120, HP: 500, MaxHP: 500, StarterReceived: true})
		var gear []d2rSavedItem
		if full {
			gear = []d2rSavedItem{{Code: "spk", Quality: 7, UniqueID: 99, Container: 1, BodyLoc: 5, ItemLevel: 90, ItemSeed: 55}}
			gear = append(gear, d2rSavedItem{Code: "plt", Quality: 7, UniqueID: 89, Container: 1, BodyLoc: 3, ItemLevel: 90, ItemSeed: 55}, d2rSavedItem{Code: "uvg", Quality: 7, UniqueID: 366, Container: 1, BodyLoc: 10, ItemLevel: 90, ItemSeed: 55})
		}
		if !engineLoadState(555, 1, gear, nil) {
			t.Fatal("load")
		}
		engineTickAll(555)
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
		engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{6, 1, 0, 0, 0}, target))
		kill := 0
		for i := 1; i <= 12; i++ {
			engineTickAll(555)
			snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok {
				t.Fatal("snapshot")
			}
			if snap.XP > 0 {
				kill = i
				break
			}
		}
		t.Logf("full=%v kill=%d", full, kill)
		if full && kill < 2 || !full && kill != 0 {
			t.Errorf("unexpected kill frame %d", kill)
		}
	}
}
