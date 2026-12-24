package main

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestRangedPackets(t *testing.T) {
	// Only the unit attack is meaningful to the client. A server missile
	// has no object assignment, so its moves and removal cannot be sent.
	swing := make([]byte, 16)
	swing[0], swing[1], swing[5], swing[7] = 0x6c, 76, 16, 1
	create := make([]byte, 14)
	create[0], create[1], create[2] = 0x51, 3, 7
	move := make([]byte, 11)
	move[0], move[1], move[2], move[10] = 0x15, 3, 7, 1
	stream := bytes.Join([][]byte{swing, create, move, {0x0a, 3, 7, 0, 0, 0}}, nil)
	if got := translateS2C114dToUPD(stream, 1, false); !bytes.Equal(got, swing) {
		t.Fatalf("attack translated to %x", got)
	}
}

func TestRangedWeapons(t *testing.T) {
	for _, tc := range []struct {
		name, weapon, ammo string
		skill              uint16
		valid              bool
		left               int32
	}{
		{"arrow", "sbw", "aqv", 0, true, 1},
		{"bolt", "lxb", "cqv", 0, true, 1},
		{"wrong", "sbw", "cqv", 0, false, 2},
		{"magic", "sbw", "", 6, true, 0},
		{"noAmmo", "sbw", "", 7, false, 0},
		{"fire", "sbw", "aqv", 7, true, 1},
		{"multiple", "sbw", "aqv", 12, true, 1},
		{"guided", "sbw", "aqv", 22, true, 1},
		{"strafe", "sbw", "aqv", 26, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := d2rCharacter{Name: "Archer", Class: 0, Level: 35, HP: 500, MaxHP: 500, Mana: 500, MaxMana: 500, Strength: 90, Dexterity: 90, StarterReceived: true}
			if tc.skill > 0 {
				c.Skills = map[uint16]uint8{tc.skill: 2}
			}
			startProgressGame(t, c)
			items := []d2rSavedItem{{Container: 1, BodyLoc: 4, Code: tc.weapon, Quality: 2}}
			if tc.ammo != "" {
				items = append(items, d2rSavedItem{Container: 1, BodyLoc: 5, Code: tc.ammo, Quality: 2, Quantity: 2})
			}
			if !engineLoadState(555, 1, items, nil) {
				t.Fatal("load")
			}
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
				t.Fatal("no enemy")
			}
			if tc.skill != 0 {
				engineClientCmd(555, 1, []byte{0x3c, byte(tc.skill), 0, 0, 0, 255, 255, 255, 255})
			}
			attack := goldRequest(6, 1, target)
			if tc.skill != 0 {
				attack[0] = 0x0d
			}
			// A duplicate in the same frame must not spend a second round.
			engineClientCmd(555, 1, attack)
			engineClientCmd(555, 1, attack)
			saved, m, ok := engineQueryState(555, 1)
			if !ok || m != nil || len(saved) != len(items) {
				t.Fatal("changed inventory size")
			}
			for _, it := range saved {
				if it.BodyLoc == 5 && it.Quantity != tc.left {
					t.Fatalf("remaining %d want %d", it.Quantity, tc.left)
				}
			}
			s, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || !tc.valid && s.Mana != 500 {
				t.Fatal("invalid mana charge")
			}
			if s.XP != 0 {
				t.Fatal("instant kill before flight")
			}
			if tc.name == "guided" {
				for i := 0; i < 20 && s.XP == 0; i++ {
					engineTickAll(555)
					s, ok = engineSnapshot(555, 1, engOpQuerySnap)
					if !ok {
						t.Fatal("snapshot after flight")
					}
				}
				if s.XP == 0 {
					t.Fatal("no credit on impact")
				}
				t.Logf("guided impact XP %d", s.XP)
			}
			if tc.valid {
				// Checkpoint the quiver, including shots still in flight.
				_, saved, _, ok = d2Engine.checkpoint(555, 1, true)
				if !ok {
					t.Fatal("checkpoint")
				}
				if _, ok = engineAddClient(555, 1, c); !ok || !engineLoadState(555, 1, saved, nil) {
					t.Fatal("restore")
				}
				got, _, ok := engineQueryState(555, 1)
				if !ok || len(got) != len(items) {
					t.Fatal("restore inventory")
				}
				for _, it := range got {
					if it.BodyLoc == 5 && it.Quantity != tc.left {
						t.Fatal("restored wrong quantity")
					}
				}
			}
		})
	}
}
