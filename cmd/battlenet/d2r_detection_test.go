package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// These crowded routes start beyond normal detection. Give their monsters
// an explicit aidist so the long detour and blocked landing remain covered.
func longRangeEncounter(t *testing.T) {
	t.Helper()
	root := os.Getenv("BATTLENET_D2_DATA_DIR")
	if root == "" {
		t.Skip("requires engine tables")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "excel"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"", "excel"} {
		entries, err := os.ReadDir(filepath.Join(root, sub))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			path := filepath.Join(sub, entry.Name())
			if path == "excel" || path == filepath.Join("excel", "MonStats.txt") {
				continue
			}
			if err := os.Symlink(filepath.Join(root, path), filepath.Join(dir, path)); err != nil {
				t.Fatal(err)
			}
		}
	}
	path := filepath.Join("excel", "MonStats.txt")
	data, err := os.ReadFile(filepath.Join(root, path))
	if err != nil {
		t.Fatal(err)
	}
	rows := bytes.Split(data, []byte("\n"))
	col := -1
	for i, name := range bytes.Split(rows[0], []byte("\t")) {
		if string(name) == "aidist" {
			col = i
			break
		}
	}
	if col < 0 {
		t.Fatal("missing MonStats.aidist")
	}
	for i := 1; i < len(rows); i++ {
		fields := bytes.Split(rows[i], []byte("\t"))
		if len(fields) <= col {
			continue
		}
		fields[col] = []byte("80")
		rows[i] = bytes.Join(fields, []byte("\t"))
	}
	if err := os.WriteFile(filepath.Join(dir, path), bytes.Join(rows, []byte("\n")), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BATTLENET_D2_DATA_DIR", dir)
}

// Walk from the camp to the Blood Moor boundary and stay at the crossing.
// The nearest three Zombies should close while the distant packs stay put.
func TestBloodMoorDetection(t *testing.T) {
	startProgressMode(t, d2rCharacter{Name: "Trace", Class: 1, Level: 1, HP: 40, MaxHP: 40}, 0x0981eddf, 0, 0)
	engineTickAll(555)
	x, y := 4858, 5656
	moved := map[uint32]bool{}
	zombies := map[uint32]bool{}
	crossed, attacked, dead := false, false, false
	for _, leg := range []struct{ dx, dy, count, frames int }{
		{0, 0, 1, 3}, {-1, 0, 10, 2}, {-1, 1, 2, 3}, {-1, 0, 39, 2}, {-1, 1, 7, 3}, {-1, -1, 1, 2400},
	} {
		for range leg.count {
			x += leg.dx
			y += leg.dy
			ax, ay, ok := engineAnalogPosition(555, 1, 1, uint16(x), uint16(y), 0x7fff)
			// The area transition confirms the final step in its room packet.
			if (!ok && x != 4799) || (ok && (int(ax) != x || int(ay) != y)) {
				t.Fatalf("step %d,%d confirmed %d,%d", x, y, ax, ay)
			}
			for frame := 0; frame < leg.frames && !dead; frame++ {
				packets, rooms, _ := engineTickAll(555)
				for _, room := range rooms {
					if room.LevelID != 2 || room.X != 4799 || room.Y != 5664 {
						t.Fatalf("unexpected crossing %d at %d,%d", room.LevelID, room.X, room.Y)
					}
					crossed = true
				}
				if !crossed {
					continue
				}
				for _, b := range splitGamePackets(t, packets) {
					switch b[0] {
					case 0xac:
						zombies[binary.LittleEndian.Uint32(b[1:])] = binary.LittleEndian.Uint16(b[5:]) == 5
					case 0x67:
						id := binary.LittleEndian.Uint32(b[1:])
						if moved[id] {
							continue
						}
						dx, dy := int(binary.LittleEndian.Uint16(b[10:]))-x, int(binary.LittleEndian.Uint16(b[12:]))-y
						if dx*dx+dy*dy > 35*35 || !zombies[id] {
							t.Fatalf("unexpected pursuit by %d from offset %d,%d", id, dx, dy)
						}
						moved[id] = true
					case 0x6c:
						if moved[binary.LittleEndian.Uint32(b[1:])] {
							attacked = true
						}
					case 0x0d:
						if b[6] == 8 {
							dead = true
						}
					}
				}
			}
		}
	}
	if !crossed || len(moved) != 3 || !attacked || !dead {
		t.Fatalf("crossed=%t movers=%v attack=%t death=%t", crossed, moved, attacked, dead)
	}
}
