package main

import (
	"context"
	"log"
	"time"
)

// Retain only the checkpoint and its leases, never the socket or game.
// Before logout the next successful full checkpoint supersedes this one.
// After logout the retry worker is the sole writer.
type pendingInventory struct {
	snap       *charSnapshot
	items      []d2rSavedItem
	merc       *d2rMerc
	progress   uint64
	difficulty byte
	quests     *[96]byte
	writes     []stashWrite
	stash      *stashLease
	next       time.Time
	backoff    time.Duration
}

func retryFinalInventories(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			retryInventories(now)
		}
	}
}

func retryInventories(now time.Time) {
	playingCharacters.Range(func(k, v any) bool {
		pending, ok := v.(*pendingInventory)
		if !ok || now.Before(pending.next) {
			return true
		}
		key := k.(characterKey)
		saved := commitCharacterState(key.subject, key.id, pending.snap, pending.progress, &pending.items, pending.merc, pending.difficulty, pending.quests, pending.writes)
		if !saved {
			// Account erasure is final. Checkpoints never recreate deleted rows.
			if _, exists := findCharacter(key.subject, key.id); exists {
				pending.backoff = min(time.Minute, max(2*time.Second, 2*pending.backoff))
				pending.next = now.Add(pending.backoff)
				return true
			}
		}
		pending.stash.release()
		playingCharacters.CompareAndDelete(key, pending)
		log.Printf("D2GS: final inventory retry finished character=%d saved=%t", key.id, saved)
		return true
	})
}
