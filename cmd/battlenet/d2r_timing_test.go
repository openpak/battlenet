package main

import (
	"encoding/binary"
	"testing"
)

func TestNewSkillTiming(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Caster", Class: 1, Level: 60, Mana: 300, MaxMana: 300, HP: 500, MaxHP: 500, Skills: map[uint16]uint8{59: 1, 62: 1, 64: 1}})
	engineClientWarp(555, 1, 2)
	_, rooms, _ := engineTickAll(555)
	if len(rooms) == 0 {
		t.Fatal("warp")
	}
	spell := binary.LittleEndian.AppendUint16([]byte{0x0c}, rooms[0].X+2)
	spell = binary.LittleEndian.AppendUint16(spell, rooms[0].Y)
	mana := func() uint32 {
		snap, ok := engineSnapshot(555, 1, engOpQuerySnap)
		if !ok {
			t.Fatal("snapshot")
		}
		return snap.Mana
	}
	cast := func(id byte, cost uint32) {
		t.Helper()
		engineClientCmd(555, 1, []byte{0x3c, id, 0, 0, 0, 255, 255, 255, 255})
		before := mana()
		engineClientCmd(555, 1, spell)
		if after := mana(); before-after != cost {
			t.Fatalf("skill %d mana %d -> %d, want cost %d", id, before, after, cost)
		}
	}
	cast(59, 23)
	cast(59, 0)
	cast(64, 25)
	cast(62, 20)
	cast(62, 20)
	for frame := 1; frame <= 45; frame++ {
		engineTickAll(555)
		switch frame {
		case 24:
			cast(64, 0)
		case 25:
			cast(64, 25)
		case 44:
			cast(59, 0)
		case 45:
			cast(59, 23)
			cast(64, 0)
		}
	}
}

func TestArmageddonTraining(t *testing.T) {
	startProgressGame(t, d2rCharacter{Name: "Druid", Class: 5, Level: 35, SkillPts: 2, Skills: map[uint16]uint8{225: 1, 229: 1, 234: 1}})
	for _, step := range []struct {
		id        uint16
		remaining uint32
	}{{249, 2}, {244, 1}, {249, 0}} {
		snap, ok := engineClientStat(555, 1, 0x8000|step.id, 1)
		if !ok || uint32(snap.SkillPts) != step.remaining {
			t.Fatalf("training %d: %+v", step.id, snap)
		}
	}
}
