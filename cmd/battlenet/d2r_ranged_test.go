package main

import (
	"bytes"
	"encoding/binary"
	"os"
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

func TestThrowingWeapons(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		skill                    uint16
		main, off                string
		start, wantMain, wantOff int32
		valid                    bool
	}{
		{"throw", 2, "jav", "", 1, 0, 0, true},
		{"offhand", 4, "tax", "tkf", 2, 2, 1, true},
		{"double", 140, "tkf", "tax", 2, 1, 1, true},
		{"missingOffhand", 140, "tax", "", 2, 2, 0, false},
		{"empty", 20, "jav", "", 0, 0, 0, false},
		{"wrongWeapon", 20, "tax", "", 2, 2, 0, false},
		{"poison", 15, "jav", "", 2, 1, 0, true},
		{"lightning", 20, "jav", "", 2, 1, 0, true},
		{"plague", 25, "jav", "", 2, 1, 0, true},
		{"fury", 35, "am5", "", 2, 1, 0, true},
		{"potion", 2, "opl", "", 1, -1, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := d2rCharacter{Name: "Thrower", Level: 60, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, Strength: 120, Dexterity: 140, StarterReceived: true}
			if tc.off != "" || tc.skill == 140 {
				c.Class = 4
			}
			if tc.skill >= 6 {
				c.Skills = map[uint16]uint8{tc.skill: 2}
			}
			startProgressGame(t, c)
			items := []d2rSavedItem{{Container: 1, BodyLoc: 4, Code: tc.main, Quality: 2, Quantity: tc.start}}
			if tc.off != "" {
				items = append(items, d2rSavedItem{Container: 1, BodyLoc: 5, Code: tc.off, Quality: 2, Quantity: tc.start})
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
				t.Fatal("missing enemy")
			}
			engineClientCmd(555, 1, []byte{0x3c, byte(tc.skill), 0, 0, 0, 255, 255, 255, 255})
			attack := goldRequest(0x0d, 1, target)
			engineClientCmd(555, 1, attack)
			engineClientCmd(555, 1, attack)
			s, ok := engineSnapshot(555, 1, engOpQuerySnap)
			if !ok || s.XP != 0 || (!tc.valid && s.Mana != 500) || (tc.valid && tc.skill >= 6 && s.Mana == 500) {
				t.Fatalf("before flight xp %d mana %d", s.XP, s.Mana)
			}
			check := func(got []d2rSavedItem) {
				t.Helper()
				n := len(items)
				if tc.wantMain < 0 {
					n--
				}
				if len(got) != n {
					t.Fatalf("got %d items want %d", len(got), n)
				}
				for _, it := range got {
					want := tc.wantMain
					if it.BodyLoc == 5 {
						want = tc.wantOff
					}
					if it.Quantity != want {
						t.Fatalf("slot %d quantity %d want %d", it.BodyLoc, it.Quantity, want)
					}
				}
			}
			got, _, ok := engineQueryState(555, 1)
			if !ok {
				t.Fatal("query")
			}
			check(got)
			if tc.name == "lightning" {
				for i := 0; i < 5; i++ {
					engineTickAll(555)
				}
				after, ok := engineSnapshot(555, 1, engOpQuerySnap)
				if !ok || after.XP == 0 {
					t.Fatal("no credit on impact")
				}
			}
			_, saved, _, ok := d2Engine.checkpoint(555, 1, true)
			if !ok {
				t.Fatal("checkpoint")
			}
			if _, ok = engineAddClient(555, 1, c); !ok || !engineLoadState(555, 1, saved, nil) {
				t.Fatal("restore")
			}
			got, _, ok = engineQueryState(555, 1)
			if !ok {
				t.Fatal("restore query")
			}
			check(got)
		})
	}
}

func TestThrowRepair(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Thrower", Level: 35, Gold: 1, StarterReceived: true})
	var smith uint32
	for _, b := range collectGamePackets(t) {
		if b[0] == 0xac && binary.LittleEndian.Uint16(b[5:]) == 154 {
			smith = binary.LittleEndian.Uint32(b[1:])
			engineClientPos(555, 1, binary.LittleEndian.Uint16(b[7:])+1, binary.LittleEndian.Uint16(b[9:]))
		}
	}
	if smith == 0 || !engineLoadState(555, 1, []d2rSavedItem{
		{Code: "jav", Container: 1, BodyLoc: 4, Quality: 2, Quantity: 0},
		{Code: "am5", Container: 1, BodyLoc: 11, Quality: 2, Quantity: 2, Ethereal: true},
	}, nil) {
		t.Fatal("setup")
	}
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x2f, smith)))
	req := make([]byte, 16)
	req[0] = 0x35
	binary.LittleEndian.PutUint32(req[4:], smith)
	binary.LittleEndian.PutUint32(req[12:], 0xffffffff)
	engineClientCmd(555, 1, translateC2SUPDTo114d(req))
	got, _, ok := engineQueryState(555, 1)
	if !ok || len(got) != 2 {
		t.Fatal("query")
	}
	for _, it := range got {
		if it.Code == "jav" && it.Quantity != 60 || it.Code == "am5" && it.Quantity != 2 {
			t.Fatalf("%s quantity %d", it.Code, it.Quantity)
		}
	}
	snapshot, ok := engineSnapshot(555, 1, engOpQuerySnap)
	if !ok || snapshot.Gold != 0 {
		t.Fatalf("repair gold %d", snapshot.Gold)
	}
}

// Both maps have a quill rat with a clear line of fire to the west.
// Compare the paired events before and after the Switch packet translator.
func TestQuillRatRetreat(t *testing.T) {
	// The diagonal retreat from (5049,4687) used to lose sight of
	// the player. The rat retraced that step before every shot.
	startProgressGameSeed(t, d2rCharacter{Name: "Hero", Level: 1, Class: 1, HP: 9999, MaxHP: 9999}, 3415649835)
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	var rat uint32
	var shots, retreats int
	var from uint32
	placed := false
	for tick := 0; tick < 300; tick++ {
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0xac:
				if !placed {
					engineClientPos(555, 1, 5053, 4688)
					placed = true
				}
				if binary.LittleEndian.Uint16(b[5:]) == 63 && binary.LittleEndian.Uint16(b[7:]) == 5052 && binary.LittleEndian.Uint16(b[9:]) == 4672 {
					rat = binary.LittleEndian.Uint32(b[1:])
				}
			case 0x67:
				if rat != 0 && binary.LittleEndian.Uint32(b[1:]) == rat && shots > 0 {
					if binary.LittleEndian.Uint32(b[6:]) == from {
						t.Fatalf("rat retraced its retreat before firing at tick %d", tick)
					}
					from = binary.LittleEndian.Uint32(b[10:])
					retreats++
				}
			case 0x6c:
				if rat != 0 && binary.LittleEndian.Uint32(b[1:]) == rat && b[5] == 16 {
					shots++
					from = 0
				}
			}
		}
	}
	if shots < 2 || retreats == 0 {
		t.Fatalf("rat %d fired %d shots with %d retreat steps", rat, shots, retreats)
	}
}

func TestQuillRatAttackMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed uint32
	}{{"west", 1}, {"pack", 3}} {
		t.Run(tc.name, func(t *testing.T) {
			startProgressGameSeed(t, d2rCharacter{Name: "Ranger", Level: 6, HP: 900, MaxHP: 900}, tc.seed)
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			var rat uint32
			lastShot := -15
			var attacks int
			for frame := 0; frame < 85; frame++ {
				fired := 0
				for _, packet := range collectGamePackets(t) {
					switch packet[0] {
					case 0xac:
						if rat == 0 && binary.LittleEndian.Uint16(packet[5:]) == 63 {
							rat = binary.LittleEndian.Uint32(packet[1:])
							x, y := binary.LittleEndian.Uint16(packet[7:]), binary.LittleEndian.Uint16(packet[9:])
							engineClientPos(555, 1, x-12, y)
						}
						continue
					case 0x6c:
						if rat == 0 || binary.LittleEndian.Uint32(packet[1:]) != rat {
							continue
						}
						if packet[5] != 16 || packet[6] != 0 || binary.LittleEndian.Uint32(packet[7:]) == 0 {
							t.Fatalf("bad secondary attack %x", packet)
						}
						if frame-lastShot < 15 {
							t.Fatalf("quill rat shot at frames %d and %d before Normal aidel elapsed", lastShot, frame)
						}
						lastShot = frame
						fired++
					case 0x2c:
						if packet[1] == 1 && rat != 0 && binary.LittleEndian.Uint32(packet[2:]) == rat {
							t.Fatalf("unexpected monster sound index %x", packet)
						}
						continue
					default:
						continue
					}
					if !bytes.Equal(translateS2C114dToUPD(packet, 1, false), packet) {
						t.Fatalf("gateway changed event %x", packet)
					}
				}
				attacks += fired
			}
			if attacks == 0 {
				t.Fatal("missing ranged attack")
			}
			t.Logf("seed %d secondary attacks %d", tc.seed, attacks)
		})
	}
}

func TestShamanCastMode(t *testing.T) {
	startProgressGameSeed(t, d2rCharacter{Name: "Ward", Level: 60, HP: 900, MaxHP: 900}, 2)
	engineTickAll(555)
	engineClientWarp(555, 1, 3)
	var shaman uint32
	first := -1
	types := map[uint16]int{}
	for frame := 0; frame < 200; frame++ {
		for _, p := range collectGamePackets(t) {
			switch p[0] {
			case 0xac:
				cls := binary.LittleEndian.Uint16(p[5:])
				types[cls]++
				if cls == 58 && shaman == 0 {
					shaman = binary.LittleEndian.Uint32(p[1:])
					engineClientPos(555, 1, binary.LittleEndian.Uint16(p[7:])-8, binary.LittleEndian.Uint16(p[9:]))
				}
			case 0x6c:
				if shaman == 0 || binary.LittleEndian.Uint32(p[1:]) != shaman {
					continue
				}
				if p[5] != 16 || p[6] != 0 || !bytes.Equal(translateS2C114dToUPD(p, 1, false), p) {
					t.Fatalf("shaman action %x", p)
				}
				if first == -1 {
					first = frame
					continue
				}
				if frame-first < 15 {
					t.Fatalf("Normal shaman casts only %d frames apart", frame-first)
				}
				t.Logf("shaman casts on frames %d and %d", first, frame)
				return
			}
		}
	}
	t.Fatalf("expected two shaman casts, first frame %d, seen %v", first, types)
}

func TestMonsterTeleportRoom(t *testing.T) {
	// A short escape is still a position assignment. Make sure a viewer
	// entering the destination room receives it before the new position.
	snap := []byte{0x15, 1, 21, 0, 0, 0, 27, 0, 23, 0, 1}
	room := []byte{0x07, 25, 0, 20, 0, 2}
	for _, visible := range []bool{false, true} {
		calls := 0
		got := translateS2C114dToUPDGuarded(snap, 1, false, func(x, y uint16) ([]byte, bool) {
			calls++
			if x != 27 || y != 23 {
				t.Fatalf("wrong landing cell %d,%d", x, y)
			}
			return room, visible
		})
		if calls != 1 || visible && !bytes.Equal(got, append(room, snap...)) || !visible && len(got) > 0 {
			t.Fatalf("visible=%t checks=%d output=%x", visible, calls, got)
		}
	}
}

func TestRangedPursuit(t *testing.T) {
	// Healthy Catacombs Afflicted have different firing chances on
	// Normal (0%) and Hell (30%).
	t.Run("Normal", func(t *testing.T) {
		checkAfflictedPursuit(t, 0, 10, 20, 0x01403123)
	})
	t.Run("Hell", func(t *testing.T) {
		checkAfflictedPursuit(t, 2, 16, 3, 7)
	})
}

func checkAfflictedPursuit(t *testing.T, difficulty, action byte, minSteps int, seed uint32) {
	t.Helper()
	id, x, y := startMonsterEncounterMode(t, 36, 10, 10, seed, difficulty)
	engineClientPos(555, 1, x, y-24)
	var steps []int
	for frame := 0; frame < 160; frame++ {
		for _, b := range collectGamePackets(t) {
			if (b[0] != 0x67 && b[0] != 0x6c) || binary.LittleEndian.Uint32(b[1:]) != id {
				continue
			}
			if b[0] == 0x67 {
				steps = append(steps, frame)
				continue
			}
			dx := int(binary.LittleEndian.Uint16(b[12:])) - int(x)
			dy := int(binary.LittleEndian.Uint16(b[14:])) - int(y-24)
			d2 := dx*dx + dy*dy
			if action == 16 && (d2 < 64 || d2 > 21*21) {
				t.Fatalf("unexpected attack distance squared %d", d2)
			}
			if len(steps) < minSteps || b[5] != action {
				t.Fatalf("unexpected attack %x after steps %v", b, steps)
			}
			t.Logf("steps %v, action %d on frame %d", steps, action, frame)
			return
		}
	}
	t.Fatalf("no attack after steps %v", steps)
}

func TestPeerProjectileCast(t *testing.T) {
	for _, ground := range []bool{false, true} {
		name := "unit"
		if ground {
			name = "ground"
		}
		t.Run(name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Caster", Class: 1, Level: 45, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{38: 12}}
			join := startProgressMode(t, hero, 3, 0, 0)
			for id := uint32(2); id <= 3; id++ {
				hero.Name = []string{"", "", "Viewer", "Town"}[id]
				if _, ok := engineAddClient(555, id, hero); !ok {
					t.Fatal("join")
				}
			}
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			engineClientWarp(555, 2, 2)
			pkts, _, _ := engineTickAll(555)
			var target uint32
			for _, p := range pkts {
				if p.ConnID != 1 {
					continue
				}
				for _, b := range splitGamePackets(t, []engineS2C{p}) {
					if (encounterTarget{63, 5029, 4717}).matches(b) {
						target = binary.LittleEndian.Uint32(b[1:])
					}
				}
			}
			if target == 0 {
				t.Fatal("missing rat")
			}
			engineClientPos(555, 1, 5017, 4718)
			engineClientPos(555, 2, 5018, 4718)
			engineTickAll(555)
			engineClientCmd(555, 1, []byte{0x3c, 38, 0, 0, 0, 255, 255, 255, 255})
			cmd := goldRequest(0x0d, 1, target)
			if ground {
				cmd = goldRequest(0x0c, 5029|4718<<16, 0)
			}
			engineClientCmd(555, 1, translateC2SUPDTo114d(cmd))
			count := 0
			for i := 0; i < 3; i++ {
				pkts, _, _ = engineTickAll(555)
				for _, p := range pkts {
					for _, b := range splitGamePackets(t, []engineS2C{p}) {
						if b[0] != 0x4c && b[0] != 0x4d {
							continue
						}
						count++
						if p.ConnID != 2 || b[1] != 0 || binary.LittleEndian.Uint32(b[2:]) != join.PlayerGUID || binary.LittleEndian.Uint16(b[6:]) != 38 {
							t.Fatalf("cast to %d: %x", p.ConnID, b)
						}
						if ground {
							if b[0] != 0x4d || b[10] != 12 || binary.LittleEndian.Uint16(b[11:]) != 5029 || binary.LittleEndian.Uint16(b[13:]) != 4718 {
								t.Fatalf("ground %x", b)
							}
						} else if b[0] != 0x4c || b[8] != 12 || b[9] != 1 || binary.LittleEndian.Uint32(b[10:]) != target {
							t.Fatalf("unit %x", b)
						}
						pos := b[len(b)-6:]
						if binary.LittleEndian.Uint16(pos) != 5017 || binary.LittleEndian.Uint16(pos[2:]) != 4718 {
							t.Fatalf("origin %x", b)
						}
						if !bytes.Equal(translateS2C114dToUPD(b, 0, false), b) {
							t.Fatal("cast lost at gateway")
						}
					}
				}
			}
			if count != 1 {
				t.Fatalf("got %d cast events for one volley", count)
			}
		})
	}
}

func TestPeerCastRooms(t *testing.T) {
	for _, op := range []byte{0x4c, 0x4d} {
		n := int(s2cFixed114d[op])
		cast := make([]byte, n)
		cast[0], cast[2], cast[6] = op, 17, 38
		binary.LittleEndian.PutUint16(cast[n-6:], 5017)
		binary.LittleEndian.PutUint16(cast[n-4:], 4718)
		batch := append(cast, 0x02)
		if got := translateS2C114dToUPD(batch, 17, false); !bytes.Equal(got, []byte{2}) {
			t.Fatalf("self echo %x", got)
		}
		for _, valid := range []bool{false, true} {
			add := buildAddRoom07(1000, 940, 2)
			got := translateS2C114dToUPDGuarded(batch, 18, false, func(x, y uint16) ([]byte, bool) {
				if x != 5017 || y != 4718 {
					t.Fatalf("cast origin %d,%d", x, y)
				}
				return add, valid
			})
			want := []byte{2}
			if valid {
				want = append(add, batch...)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("guarded cast %x, want %x", got, want)
			}
		}
	}
}

func TestPeerMelee(t *testing.T) {
	for _, tc := range []struct {
		name        string
		skill, rank byte
	}{{"normal", 0, 1}, {"Zeal", 106, 4}} {
		t.Run(tc.name, func(t *testing.T) {
			hero := d2rCharacter{Name: "Knight", Class: 3, Level: 30, HP: 500, MaxHP: 500, Mana: 100, MaxMana: 100, Strength: 55, Dexterity: 90, StarterReceived: true, Skills: map[uint16]uint8{106: 4}}
			join := startProgressMode(t, hero, 0x01403123, 0, 0)
			for id := uint32(2); id <= 3; id++ {
				hero.Name = []string{"", "", "Viewer", "Town"}[id]
				if _, ok := engineAddClient(555, id, hero); !ok {
					t.Fatal("join")
				}
			}
			engineTickAll(555)
			engineClientWarp(555, 1, 2)
			engineClientWarp(555, 2, 2)
			pkts, _, _ := engineTickAll(555)
			var target uint32
			for _, p := range pkts {
				if p.ConnID != 1 {
					continue
				}
				for _, b := range splitGamePackets(t, []engineS2C{p}) {
					if (encounterTarget{19, 5741, 5739}).matches(b) {
						target = binary.LittleEndian.Uint32(b[1:])
					}
				}
			}
			if target == 0 {
				t.Fatal("missing Fallen")
			}
			engineClientPos(555, 1, 5740, 5739)
			engineClientPos(555, 2, 5739, 5739)
			engineTickAll(555)
			engineClientCmd(555, 1, []byte{0x3c, tc.skill, 0, 0, 0, 255, 255, 255, 255})
			attack := translateC2SUPDTo114d(goldRequest(0x0d, 1, target))
			for i := 0; i < 8; i++ {
				engineClientCmd(555, 1, attack)
			}
			count := 0
			for frame := 0; frame < 7; frame++ {
				pkts, _, _ = engineTickAll(555)
				for _, p := range pkts {
					for _, b := range splitGamePackets(t, []engineS2C{p}) {
						if b[0] != 0x4c && b[0] != 0x4d {
							continue
						}
						count++
						if p.ConnID != 2 || b[0] != 0x4c || b[1] != 0 || binary.LittleEndian.Uint32(b[2:]) != join.PlayerGUID || binary.LittleEndian.Uint16(b[6:]) != uint16(tc.skill) || b[8] != tc.rank || b[9] != 1 || binary.LittleEndian.Uint32(b[10:]) != target {
							t.Fatalf("unexpected action to %d: %x", p.ConnID, b)
						}
					}
				}
			}
			if count != 1 {
				t.Fatalf("got %d actions, want one", count)
			}
		})
	}
}

func TestSandLeaperRooms(t *testing.T) { checkMonsterMoveRooms(t, 132) }

func TestSummitRooms(t *testing.T) {
	checkMonsterMoveRooms(t, 143)
	checkMonsterMoveRooms(t, 151)
}

func checkMonsterMoveRooms(t *testing.T, skill byte) {
	t.Helper()
	cast := []byte{0x4d, 1, 7, 0, 0, 0, skill, 0, 0, 0, 1, 26, 0, 20, 0, 18, 0, 20, 0, 0, 0}
	for _, valid := range []bool{false, true} {
		calls := 0
		got := translateS2C114dToUPDGuarded(append(cast, 2), 1, false, func(x, y uint16) ([]byte, bool) {
			calls++
			if y != 20 || (calls == 1 && x != 18) || (calls == 2 && x != 26) {
				t.Fatalf("invalid room check %d,%d", x, y)
			}
			if calls == 2 && !valid {
				return nil, false
			}
			return buildAddRoom07(x/5, y/5, 41), true
		})
		want := buildAddRoom07(3, 4, 41)
		if valid {
			want = append(want, buildAddRoom07(5, 4, 41)...)
			want = append(want, cast...)
		}
		want = append(want, 2)
		if calls != 2 || !bytes.Equal(want, got) {
			t.Fatalf("valid=%t rooms=%d: %x", valid, calls, got)
		}
	}
	for _, offset := range []int{1, 6, 10} {
		bad := bytes.Clone(cast)
		bad[offset] = 0
		if offset == 1 {
			bad[offset] = 2
		}
		if got := translateS2C114dToUPD(append(bad, 2), 1, false); !bytes.Equal(got, []byte{2}) {
			t.Fatalf("unexpected cast %x", got)
		}
	}
}

func TestPeerTeleport(t *testing.T) {
	hero := d2rCharacter{Name: "Caster", Class: 1, Level: 45, HP: 900, MaxHP: 900, Mana: 500, MaxMana: 500, StarterReceived: true, Skills: map[uint16]uint8{54: 1}}
	join := startProgressMode(t, hero, 3, 0, 0)
	ids := [4]uint32{1: join.PlayerGUID}
	for id, name := range []string{"Viewer", "Town"} {
		hero.Name = name
		peer, ok := engineAddClient(555, uint32(id+2), hero)
		if !ok {
			t.Fatal("join")
		}
		ids[id+2] = peer.PlayerGUID
	}
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	engineClientWarp(555, 2, 2)
	engineTickAll(555)
	engineClientPos(555, 1, 5017, 4718)
	engineClientPos(555, 2, 5018, 4718)
	engineTickAll(555)
	engineClientCmd(555, 1, []byte{0x3c, 54, 0, 0, 0, 255, 255, 255, 255})
	engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x0c, 5022|4718<<16, 0)))
	var seen [4]int
	var landing [4][2]uint16
	for tick := 0; tick < 3; tick++ {
		pkts, _, _ := engineTickAll(555)
		for _, p := range pkts {
			for _, b := range splitGamePackets(t, []engineS2C{p}) {
				if b[0] != 0x15 || b[1] != 0 || binary.LittleEndian.Uint32(b[2:]) != join.PlayerGUID {
					continue
				}
				b = translateS2C114dToUPD(b, ids[p.ConnID], false)
				if len(b) == 0 {
					continue
				}
				if len(b) != 11 || b[10] != 1 {
					t.Fatalf("unexpected correction %x", b)
				}
				if tick != 0 {
					t.Fatalf("late reassignment at tick %d: %x", tick, b)
				}
				seen[p.ConnID]++
				landing[p.ConnID] = [2]uint16{binary.LittleEndian.Uint16(b[6:]), binary.LittleEndian.Uint16(b[8:])}
			}
		}
	}
	if seen != [4]int{0, 1, 1, 0} || landing[1] != landing[2] || landing[1] != [2]uint16{5022, 4718} {
		t.Fatalf("teleport counts %v landings %v", seen, landing)
	}
}

func TestQuillRatDetour(t *testing.T) {
 longRangeEncounter(t)
	// This route leaves both detection range and the client's view.
	// A second monster briefly blocks the narrow passage off screen.
	startProgressGameSeed(t, d2rCharacter{Name: "Hero", Level: 1, Class: 1, HP: 9999, MaxHP: 9999}, 2014468692)
	engineTickAll(555)
	engineClientWarp(555, 1, 2)
	var rat uint32
	var placed, left, returned bool
	for tick := 0; tick < 1800; tick++ {
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0xac:
				if !placed {
					engineClientPos(555, 1, 4712, 5772)
					placed = true
				}
				id := binary.LittleEndian.Uint32(b[1:])
				if binary.LittleEndian.Uint16(b[5:]) == 63 && binary.LittleEndian.Uint16(b[7:]) == 4638 && binary.LittleEndian.Uint16(b[9:]) == 5754 {
					rat = id
				}
				if left && id == rat {
					returned = true
				}
			case 0x0a:
				if rat != 0 && b[1] == 1 && binary.LittleEndian.Uint32(b[2:]) == rat {
					left = true
				}
			case 0x67:
				if rat != 0 && binary.LittleEndian.Uint32(b[1:]) == rat {
					checkBloodMoorWalk(t, b)
				}
			case 0x6c:
				if returned && binary.LittleEndian.Uint32(b[1:]) == rat && b[5] == 16 {
					return
				}
			}
		}
	}
	t.Fatalf("no shot after detour: rat=%d left=%t returned=%t", rat, left, returned)
}

// Let the Cold Plains AI choose the corpse and the caster. No forced raise.
func TestShamanRevivalCombat(t *testing.T) {
	join := startProgressMode(t, d2rCharacter{Name: "Ward", Class: 4, Strength: 250, Level: 60, HP: 900, MaxHP: 900}, 2, 0, 0)
	engineTickAll(555)
	engineClientWarp(555, 1, 3)
	viewer := gsPlayer{knownRooms: map[engineRoom]bool{}, activeRooms: map[engineRoom]bool{}}
	u16, u32 := binary.LittleEndian.Uint16, binary.LittleEndian.Uint32
	shamans := map[uint32]bool{}
	var target, raised uint32
	dead, cast, removed := false, false, false
	revival := -1
	var stood bool
	var spawn uint32
	for frame := 0; frame < 200; frame++ {
		packets, rooms, _ := engineTickAll(555)
		for _, level := range rooms {
			for _, room := range level.Rooms {
				viewer.knownRooms[room] = true
			}
		}
		for _, b := range splitGamePackets(t, packets) {
			switch b[0] {
			case 0xac:
				id, class, x, y := u32(b[1:]), u16(b[5:]), u16(b[7:]), u16(b[9:])
				if class != 19 && class != 58 {
					continue
				}
				wire := translateS2C114dToUPDGuarded(b, join.PlayerGUID, false, viewer.ensureRoomForSubtileLocked)
				if len(wire) >= 6 && wire[0] == 7 {
					wire = wire[6:]
				}
				if len(wire) < 14 || wire[0] != 0xac || u32(wire[1:]) != id || (len(b) == 13 && wire[13] != 1) {
					t.Fatalf("missing neutral assignment %x -> %x", b, wire)
				}
				if class == 58 {
					shamans[id] = true
					continue
				}
				if target == 0 && x == 5251 && y == 5763 {
					target = id
					standNear(t, 555, 1, 3, 5250, 5763, 3)
				} else if dead && x >= 5250 && x <= 5252 && y >= 5762 && y <= 5764 {
					if !removed || id == target || raised != 0 {
						t.Fatalf("unexpected replacement %x", b)
					}
					raised, revival, spawn = id, frame, u32(b[7:])
				}
			case 0x67:
				if raised != 0 && u32(b[1:]) == raised && frame-revival < 15 {
					t.Fatalf("walk interrupted rise at frame %d", frame)
				}
			case 0x69:
				if u32(b[1:]) == target && b[5] == 8 {
					dead = true
				}
			case 0x6c:
				id := u32(b[1:])
				if b[6] == 1 && u32(b[7:]) == target {
					if !dead || !shamans[id] || b[5] != 16 || cast {
						t.Fatalf("unexpected resurrection %x", b)
					}
					cast = true
				} else if id != raised || raised == 0 {
					continue
				}
				wire := translateS2C114dToUPDGuarded(b, join.PlayerGUID, false, viewer.ensureRoomForSubtileLocked)
				if !bytes.HasSuffix(wire, b) {
					t.Fatalf("lost action %x", b)
				}
				if id == raised {
					if b[5] == 13 {
						if stood || frame != revival || b[6] != 1 || u32(b[7:]) != raised || u32(b[12:]) != spawn {
							t.Fatalf("unexpected rise action %x", b)
						}
						stood = true
						continue
					}
					if !stood {
						t.Fatal("raised Fallen attacked without its S1 rise")
					}
					if frame-revival < 15 || b[6] != 0 || u32(b[7:]) != join.PlayerGUID {
						t.Fatalf("raised Fallen acted after %d frames: %x", frame-revival, b)
					}
					return
				}
			case 0x0a:
				if b[1] == 1 && u32(b[2:]) == target {
					if !cast || removed || !bytes.Equal(translateS2C114dToUPD(b, join.PlayerGUID, false), b) {
						t.Fatalf("unexpected removal %x", b)
					}
					removed = true
				}
			}
		}
		if target != 0 && !dead {
			engineClientCmd(555, 1, binary.LittleEndian.AppendUint32([]byte{6, 1, 0, 0, 0}, target))
		}
	}
	t.Fatalf("no attack after revival: target %d dead %t cast %t removed %t raised %d", target, dead, cast, removed, raised)
}

func TestSkeletonRaiseCast(t *testing.T) {
	cast := []byte{0x4d, 1, 10, 0, 0, 0, 158, 0, 0, 0, 1, 23, 0, 20, 0, 23, 0, 20, 0, 0, 0}
	remove := []byte{0x0a, 1, 3, 0, 0, 0}
	for _, tc := range []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"self", nil},
		{"other tile", func(p []byte) []byte { p[11] = 24; return p }},
		{"local player", func(p []byte) []byte { p[1], p[2] = 0, 1; return p }},
		{"object", func(p []byte) []byte { p[1] = 2; return p }},
		{"zero rank", func(p []byte) []byte { p[10] = 0; return p }},
		{"unit target", func(p []byte) []byte { p[0] = 0x4c; return p[:20] }},
		{"outside", func(p []byte) []byte { p[11], p[15] = 99, 99; return p }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := bytes.Clone(cast)
			if tc.mutate != nil {
				p = tc.mutate(p)
			}
			calls := 0
			got := translateS2C114dToUPDGuarded(append(p, remove...), 1, false, func(x, y uint16) ([]byte, bool) {
				calls++
				return []byte{0x07}, x == 23 && y == 20
			})
			want := remove
			if tc.mutate == nil {
				want = bytes.Join([][]byte{{0x07}, cast, remove}, nil)
				if calls != 1 {
					t.Errorf("room checks = %d", calls)
				}
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("got %x, want %x", got, want)
			}
		})
	}
}

func TestShamanSpacing(t *testing.T) {
	if testing.Short() || os.Getenv("BATTLENET_D2_DATA_DIR") == "" {
		t.Skip("requires engine tables and full run")
	}
	startProgressGameSeed(t, d2rCharacter{Name: "Hero", Level: 1, Class: 1, HP: 9999, MaxHP: 9999}, 2563011894)
	engineTickAll(555)
	engineClientWarp(555, 1, 3)
	u16, u32 := binary.LittleEndian.Uint16, binary.LittleEndian.Uint32
	var shaman, prev, pos uint32
	var reversals, steps, casts int
	for tick := 0; tick < 300; tick++ {
		for _, b := range collectGamePackets(t) {
			switch b[0] {
			case 0xac:
				if u16(b[5:]) == 58 && u16(b[7:]) == 5700 && u16(b[9:]) == 5377 {
					shaman, pos = u32(b[1:]), u32(b[7:])
					engineClientPos(555, 1, 5700, 5376)
				}
			case 0x67:
				if shaman == 0 || u32(b[1:]) != shaman {
					continue
				}
				checkBloodMoorWalk(t, b)
				if u32(b[10:]) != pos {
					t.Fatalf("tick %d discontinuous walk %x", tick, b)
				}
				dst := u32(b[6:])
				if dst == prev {
					reversals++
					if reversals >= 3 {
						t.Fatalf("tick %d shaman repeatedly reversed between spells %x", tick, b)
					}
				} else {
					reversals = 0
				}
				prev, pos = pos, dst
				steps++
			case 0x6c:
				if shaman != 0 && u32(b[1:]) == shaman {
					casts++
					prev, reversals = 0, 0
				}
			}
		}
	}
	if steps == 0 || casts == 0 {
		t.Fatalf("shaman %d walks %d actions %d", shaman, steps, casts)
	}
}
