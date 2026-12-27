package main

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestFinalInventoryPostgres(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	seedJoinRoster(t)
	defer resetCharacters()
	t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
	hero, _ := addCharacter("owner", d2rCharacter{Name: "Gather", Field4: 2, StarterReceived: true, Gold: 7})
	other, _ := addCharacter("owner", d2rCharacter{Name: "Other", Field4: 2})
	ctx := context.Background()
	st, err := openRewardsStore(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	exec := func(sql string) {
		t.Helper()
		if _, err := st.pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(charSchema + "TRUNCATE d2r_shared_stash,d2r_characters,d2r_char_state")
	rewardsDB = st
	defer func() { rewardsDB = nil }()
	resetCharacters()
	loadCharacters()
	s := acquireStash("owner", hero)
	if s == nil {
		t.Fatal("lease")
	}
	defer s.release()
	key := characterKey{"owner", hero.ID}
	playingCharacters.Store(key, struct{}{})
	defer playingCharacters.Delete(key)
	startProgressMode(t, hero, 0x01403123, 0, 0)
	if !engineLoadTabs(555, 1, []d2rSavedItem{{Code: "cap", Quality: 2, Quantity: 1, ItemLevel: 1}, {Code: "hp1", Container: 6, Quality: 2, Quantity: 1}}, nil, s) {
		t.Fatal("load")
	}
	p := &gsPlayer{world: &gsWorld{gameID: 555, engineBacked: true}, subject: key.subject, charID: key.id, connID: 1, char: hero, stash: s, out: make(chan []byte, 8)}
	// Reject the second half of the transaction, after the character UPDATE.
	const clear = "ALTER TABLE d2r_shared_stash DROP CONSTRAINT IF EXISTS reject_test_tab"
	exec(clear)
	exec("ALTER TABLE d2r_shared_stash ADD CONSTRAINT reject_test_tab CHECK (version<1)")
	defer exec(clear)
	p.checkpointInventory()
	p.leave()
	now := time.Now()
	retryInventories(now)
	if _, ok := playingCharacters.Load(key); !ok {
		t.Fatal("character released")
	}
	if next := acquireStash("owner", other); next != nil {
		next.release()
		t.Fatal("stash released")
	}
	if remove, _ := removeCharacter("owner", hero.ID); remove || convertCharacterToExpansion("owner", hero.ID) {
		t.Fatal("pending character changed")
	}
	resetCharacters()
	loadCharacters()
	if tmp, ok := findCharacter("owner", hero.ID); !ok || len(tmp.Items) != 0 || s.version != 0 {
		t.Fatal("partial transaction")
	}
	// Lose all volatile ownership and retry state, leaving only the
	// rolled-back database and the recovery directory.
	s.release()
	playingCharacters.Delete(key)
	restoreFinalInventories()
	v, ok := playingCharacters.Load(key)
	if !ok {
		t.Fatal("failed to restore blocked checkpoint")
	}
	restored := v.(*pendingInventory)
	defer restored.stash.release()
	if next := acquireStash("owner", other); next != nil {
		next.release()
		t.Fatal("unlocked after restart")
	}
	now = restored.next.Add(-2 * time.Second)
	exec(clear)
	retryInventories(now.Add(time.Second))
	if _, ok := playingCharacters.Load(key); !ok {
		t.Fatal("ignored backoff")
	}
	retryInventories(now.Add(2 * time.Second))
	retryInventories(now.Add(time.Minute))
	if _, ok := playingCharacters.Load(key); ok {
		t.Fatal("save still pending")
	}
	resetCharacters()
	loadCharacters()
	c, ok := findCharacter("owner", hero.ID)
	tab := sharedTabs["owner"][s.mode]
	if !ok || len(c.Items) != 1 || c.Items[0].Code != "cap" || c.Gold != 7 || tab.Version != 1 || len(tab.Items) != 1 || tab.Items[0].Code != "hp1" {
		t.Fatalf("reloaded character items=%d gold=%d tab version=%d items=%d", len(c.Items), c.Gold, tab.Version, len(tab.Items))
	}
	next := acquireStash("owner", other)
	if next == nil {
		t.Fatal("stash still held")
	}
	next.release()
}

func TestFinalInventoryErasure(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
	hero, _ := addCharacter("owner", d2rCharacter{Name: "Gather", Field4: 2})
	s := acquireStash("owner", hero)
	if s == nil {
		t.Fatal("lease")
	}
	defer s.release()
	key := characterKey{"owner", hero.ID}
	playingCharacters.Store(key, struct{}{})
	if !holdFinalInventory(key, &pendingInventory{Snap: &charSnapshot{Level: 2, Gold: 80}, stash: s}) {
		t.Fatal("hold")
	}
	if _, err := os.Stat(inventoryFile(key.id)); err != nil {
		t.Fatal(err)
	}
	defer playingCharacters.Delete(key)
	if _, err := eraseAccount(context.Background(), fakeLinks{eraseA: {nil, {"owner"}}}, eraseA); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(inventoryFile(key.id)); !os.IsNotExist(err) {
		t.Fatal("journal survived account erasure")
	}
	retryInventories(time.Now())
	if _, ok := playingCharacters.Load(key); ok {
		t.Fatal("erased character held")
	}
	if _, ok := playingStashes.Load(s.stashKey); ok {
		t.Fatal("erased stash held")
	}
	resetCharacters()
	loadCharacters()
	if len(accountCharacters("owner")) != 0 {
		t.Fatal("resurrected erased character")
	}
}
