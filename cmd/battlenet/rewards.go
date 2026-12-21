package main

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	emit "github.com/openpak/rewards-emit"
)

// Rewards integration for Diablo II: Resurrected:
//   - game_sessions.diablo-ii-resurrected: counted once per D2R game after 3
//     unbroken minutes seated with at least one other player (emit.Sessions).
//   - d2r_party_sessions: counted once per game when a player joins an active
//     in-game party with another player.
//   - d2r_bosses_slain: distinct Act bosses defeated online (andariel, duriel,
//     mephisto, diablo, baal).
//   - d2r_levels_gained: character level-ups earned online (deduped per char+level).
//   - d2r_acts_cleared: distinct Acts cleared online.
//
// Identities are always the Switch BAAS user id proven by the verified id_token
// at check_token, never the Battle.net subject.

// baasBySubject maps a battlenet subject to the BAAS user id its login proved.
var baasBySubject sync.Map

// rewardsClient is the shared rewards-emit client started in startRewards.
var rewardsClient *emit.Client

func rememberBaas(battlenetSubject, baasUserID string) {
	if battlenetSubject == "" || baasUserID == "" {
		return
	}
	if old, ok := baasBySubject.Load(battlenetSubject); ok && old == baasUserID {
		return
	}
	baasBySubject.Store(battlenetSubject, baasUserID)
	if rewardsDB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rewardsDB.saveMap(ctx, battlenetSubject, baasUserID); err != nil {
			log.Printf("rewards store: save id map: %v", err)
		}
	}
}

func switchIdentityFor(battlenetSubject string) (emit.Identity, bool) {
	if battlenetSubject == "" {
		return emit.Identity{}, false
	}
	v, ok := baasBySubject.Load(battlenetSubject)
	if !ok {
		return emit.Identity{}, false
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return emit.Identity{}, false
	}
	return emit.Identity{Namespace: "switch", Subject: s}, true
}

// rewardsRooms is the Sessions snapshot: every live game with its seated, mapped players. The id
// carries the creation time because game ids restart at 1 with the process.
func rewardsRooms() []emit.Room {
	gameMu.Lock()
	defer gameMu.Unlock()
	rooms := make([]emit.Room, 0, len(gamesByKey))
	for _, rec := range gamesByKey {
		r := emit.Room{ID: fmt.Sprintf("d2r:%d:%d", rec.ID, rec.CreatedAt.UnixNano())}
		for subject := range rec.Seated {
			if id, ok := switchIdentityFor(subject); ok {
				r.Players = append(r.Players, id)
			}
		}
		rooms = append(rooms, r)
	}
	return rooms
}

func emitD2RPartySession(subject string, gameID uint32, sessionTag int64) {
	if rewardsClient == nil {
		return
	}
	id, ok := switchIdentityFor(subject)
	if !ok {
		return
	}
	key := fmt.Sprintf("d2r-party:%d:%d", gameID, sessionTag)
	rewardsClient.Event(emit.Event{
		ID:     fmt.Sprintf("d2r:party:%d:%d:%s", gameID, sessionTag, id.Subject),
		Metric: "d2r_party_sessions",
		Player: &id,
		Keys:   []string{key},
		At:     time.Now().UTC(),
	})
}

func d2rBossKey(classID uint32) string {
	switch classID {
	case 156:
		return "andariel"
	case 211:
		return "duriel"
	case 242:
		return "mephisto"
	case 243:
		return "diablo"
	case 544:
		return "baal"
	default:
		return ""
	}
}

func emitD2RBossSlain(subject string, bossClass uint32) {
	if rewardsClient == nil {
		return
	}
	key := d2rBossKey(bossClass)
	if key == "" {
		return
	}
	id, ok := switchIdentityFor(subject)
	if !ok {
		return
	}
	rewardsClient.Event(emit.Event{
		ID:     fmt.Sprintf("d2r:boss:%s:%s", key, id.Subject),
		Metric: "d2r_bosses_slain",
		Player: &id,
		Keys:   []string{key},
		At:     time.Now().UTC(),
	})
}

func emitD2RLevelUp(subject string, charID uint64, newLevel uint32) {
	if rewardsClient == nil || charID == 0 || newLevel < 2 {
		return
	}
	id, ok := switchIdentityFor(subject)
	if !ok {
		return
	}
	rewardsClient.Event(emit.Event{
		ID:     fmt.Sprintf("d2r:lvl:%s:%d:%d", id.Subject, charID, newLevel),
		Metric: "d2r_levels_gained",
		Player: &id,
		Delta:  1,
		At:     time.Now().UTC(),
	})
}

func emitD2RActClear(subject string, actNum, diff uint32) {
	if rewardsClient == nil || actNum < 1 || actNum > 5 {
		return
	}
	id, ok := switchIdentityFor(subject)
	if !ok {
		return
	}
	key := fmt.Sprintf("act-%d-d%d", actNum, diff)
	rewardsClient.Event(emit.Event{
		ID:     fmt.Sprintf("d2r:act:%s:%s", key, id.Subject),
		Metric: "d2r_acts_cleared",
		Player: &id,
		Keys:   []string{key},
		At:     time.Now().UTC(),
	})
}
