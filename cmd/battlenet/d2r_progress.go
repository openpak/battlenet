package main

import (
	"log"
	"maps"
)

// Index in the saved waypoint bitmap, in Levels.txt Waypoint order.
var waypointLevels = [...]uint16{
	1, 3, 4, 5, 6, 27, 29, 32, 35,
	40, 48, 42, 57, 43, 44, 52, 74, 46,
	75, 76, 77, 78, 79, 80, 81, 83, 101,
	103, 106, 107,
	109, 111, 112, 113, 115, 123, 117, 118, 129,
}

func waypointBit(level uint16) (int, byte) {
	for i, l := range waypointLevels {
		if l == level {
			return 2 + i/8, 1 << (i % 8)
		}
	}
	return 0, 0
}

func discoverWaypoint(mask *[12]byte, level uint16) bool {
	i, b := waypointBit(level)
	if b == 0 || mask[i]&b != 0 {
		return false
	}
	mask[i] |= b
	return true
}

func markFallen(subject string, id uint64) {
	charMu.Lock()
	defer charMu.Unlock()
	for i := range charRosters[subject] {
		c := &charRosters[subject][i]
		if c.ID == id && c.Flags&4 != 0 {
			c.Flags |= 8
			c.HP = 0
			saveCharacterLocked(subject, *c)
			return
		}
	}
}

func saveWaypoints(subject string, id uint64, mask [12]byte, difficulty byte) {
	if subject == "" || id == 0 {
		return
	}
	charMu.Lock()
	defer charMu.Unlock()
	for i := range charRosters[subject] {
		c := charRosters[subject][i]
		if c.ID == id {
			dst := &c.Waypoints
			if difficulty > 2 {
				return
			}
			if difficulty > 0 {
				dst = &c.HigherWaypoints[difficulty-1]
			}
			for j, v := range mask {
				dst[j] |= v
			}
			commitRosterLocked(subject, i, c, nil)
			return
		}
	}
}

func (p *gsPlayer) takeWaypoint(level uint16) bool {
	worldsMu.Lock()
	defer worldsMu.Unlock()
	i, b := waypointBit(level)
	if level == 129 && p.char.Quests[39*2]&1 == 0 && p.char.Quests[40*2]&1 == 0 {
		return false
	}
	if !p.waypointOpen || p.dead || p.char.Waypoints[i]&b == 0 {
		return false
	}
	p.waypointOpen = false
	return true
}

func (p *gsPlayer) learnSkill(id uint16, engine bool) {
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	if p.retired {
		return
	}
	worldsMu.Lock()
	rank, points := p.char.Skills[id], p.char.SkillPts
	level, class := p.char.Level, p.class
	bookStage := p.char.QuestStages[p.world.difficulty][9]
	worldsMu.Unlock()
	if points == 0 || rank >= 20 || !canTrain(class, id, level, rank) {
		return
	}
	remaining := points - 1
	var skills map[uint16]uint8
	if engine {
		// The high bit distinguishes skill ranks from core attribute IDs.
		snap, ok := engineClientStat(p.world.gameID, p.connID, id|0x8000, uint16(rank)+1)
		if !ok {
			return
		}
		skills, remaining = snap.Skills, snap.SkillPts
		bookStage = snap.Stages[9]
		if skills != nil && skills[id] != rank+1 || skills == nil && remaining != points-1 {
			return
		}
	}
	worldsMu.Lock()
	if skills == nil {
		skills = make(map[uint16]uint8)
		maps.Copy(skills, p.char.Skills)
		skills[id] = rank + 1
	}
	p.char.Skills = skills
	p.char.SkillPts = remaining
	c := p.char
	worldsMu.Unlock()
	if !setCharacterSkills(p.subject, p.charID, c.Skills, c.SkillPts, p.world.difficulty, bookStage) {
		log.Print("skill save failed, retaining ranks for next checkpoint")
	}
	p.send(buildUpdateSkill21(p.id, id, rank+1))
	p.send(buildCharacterStats(c))
}

func canTrain(class byte, id uint16, level uint64, rank uint8) bool {
	starts := [...]uint16{6, 36, 66, 96, 126, 221, 251}
	if int(class) >= len(starts) || id < starts[class] || id >= starts[class]+30 {
		return false
	}
	return level > uint64(rank)
}
