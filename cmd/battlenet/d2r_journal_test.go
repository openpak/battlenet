package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestFinalInventoryRestart(t *testing.T) {
	if os.Getenv("D2R_TEST_LOAD_FINAL") == "1" {
		loadCharacters()
		restoreFinalInventories()
		return
	}
	for _, scenario := range []string{"recover", "newer", "erased", "changed-owner", "changed-tab", "corrupt", "altered"} {
		t.Run(scenario, func(t *testing.T) {
			seedJoinRoster(t)
			defer resetCharacters()
			hero, _ := addCharacter("owner", d2rCharacter{Name: "Gather", Field4: 2, StarterReceived: true, Gold: 7})
			key := characterKey{"owner", hero.ID}
			playingCharacters.Store(key, struct{}{})
			defer playingCharacters.Delete(key)
			t.Setenv("BATTLENET_D2_SHARED_STASH", "1")
			s := acquireStash("owner", hero)
			if s == nil {
				t.Fatal("lease")
			}
			defer s.release()
			path := charStorePath()
			if err := os.Mkdir(path+".tmp", 0700); err != nil {
				t.Fatal(err)
			}
			p := &gsPlayer{subject: key.subject, charID: key.id, world: &gsWorld{engineBacked: true}, stash: s}
			if p.saveInventory(&charSnapshot{Level: 2, Gold: 83, SharedGold: &tabGold{4, 5, 6}, Skills: map[uint16]uint8{36: 2}}, []d2rSavedItem{{Code: "cap"}, {Code: "hp1", Container: 6}}, nil, 0, nil) {
				t.Fatal("expected write failure")
			}
			if !holdFinalInventory(key, p.pending) {
				t.Fatal("hold")
			}
			file := inventoryFile(key.id)
			info, err := os.Stat(file)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("private journal missing", err)
			}
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Remove(path + ".tmp"); err != nil {
				t.Fatal(err)
			}
			s.release()
			playingCharacters.Delete(key)
			switch scenario {
			case "newer":
				charRosters["owner"][0].Gold = 99
			case "changed-tab":
				sharedTabs["owner"] = map[string]stashData{s.mode: {Version: 3, Gold: tabGold{1, 2, 3}}}
			case "changed-owner":
				charRosters["other"] = charRosters["owner"]
				delete(charRosters, "owner")
			case "erased":
				delete(charRosters, "owner")
			case "altered":
				changed := bytes.Replace(data, []byte(`"Gold":83`), []byte(`"Gold":84`), 1)
				if bytes.Equal(data, changed) {
					t.Fatal("gold field missing")
				}
				if err = os.WriteFile(file, changed, 0600); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				if err = os.WriteFile(file, data[:len(data)/2], 0600); err != nil {
					t.Fatal(err)
				}
			}
			if !saveCharactersLocked() {
				t.Fatal("baseline")
			}
			t.Setenv("BATTLENET_D2_SHARED_STASH", "0")
			t.Setenv("D2R_TEST_LOAD_FINAL", "1")
			for i := range 2 {
				if i == 1 && scenario == "recover" {
					// Simulate process loss between DB commit and file removal.
					if err = os.WriteFile(file, data, 0600); err != nil {
						t.Fatal(err)
					}
				}
				cmd := exec.Command(os.Args[0], "-test.run=^TestFinalInventoryRestart$")
				if gateway := os.Getenv("CHECK_GATEWAY"); gateway != "" {
					runRecoveryGateway(t, gateway, path)
				} else if out, e := cmd.CombinedOutput(); e != nil {
					t.Fatalf("restart %v: %s", e, out)
				}
				resetCharacters()
				loadCharacters()
				c, ok := findCharacter("owner", key.id)
				tab := sharedTabs["owner"][s.mode]
				if scenario == "recover" {
					if !ok || c.Gold != 83 || c.Skills[36] != 2 || len(c.Items) != 1 || c.Items[0].Code != "cap" || tab.Version != 1 || tab.Gold != (tabGold{4, 5, 6}) || len(tab.Items) != 1 || tab.Items[0].Code != "hp1" {
						t.Fatal("recovery mismatch", i, c.Gold, tab.Version)
					}
				} else {
					if scenario == "changed-owner" {
						if ok {
							t.Fatal("recreated previous owner")
						}
						c, ok = findCharacter("other", key.id)
					}
					want := uint32(7)
					if scenario == "newer" {
						want = 99
					}
					if ok != (scenario != "erased") || ok && (c.Gold != want || len(c.Items) != 0) || len(tab.Items) != 0 {
						t.Fatal("stale recovery", i)
					}
					if scenario == "changed-tab" && tab.Version != 3 {
						t.Fatal("replaced newer tab")
					}
				}
				if _, e := os.Stat(file); scenario != "corrupt" && scenario != "altered" && !os.IsNotExist(e) {
					t.Fatal("journal survived", e)
				}
			}
		})
	}
}

func TestFinalInventoryMissingRoster(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	if err := os.Mkdir(inventoryDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inventoryFile(1), []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	if loadCharacters() {
		t.Fatal("created empty roster over pending inventory")
	}
	if err := os.WriteFile(charStorePath(), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if loadCharacters() {
		t.Fatal("accepted unreadable roster")
	}
	if _, err := os.Stat(inventoryFile(1)); err != nil {
		t.Fatal(err)
	}
}

// Release checks can exercise the same cases against the packaged gateway.
// Give the child only the disposable local store and ephemeral loopback ports.
func runRecoveryGateway(t *testing.T, gateway, path string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, gateway)
	cmd.Env = []string{"BATTLENET_ALLOW_FILE_STORE=1", "BATTLENET_CHARACTER_STORE=" + path, "BATTLENET_IDENTITY_STUB=test", "BATTLENET_HTTP_ADDR=127.0.0.1:0", "BATTLENET_ERASE_ADDR=127.0.0.1:0", "BATTLENET_GATEWAY_ADDR=127.0.0.1:0", "BATTLENET_GAME_ADDR=127.0.0.1:0"}
	logs, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := false
	scan := bufio.NewScanner(logs)
	for scan.Scan() {
		if strings.Contains(scan.Text(), "battlenet web tier on ") {
			ready = true
			cancel()
			break
		}
	}
	err = cmd.Wait()
	if !ready {
		t.Fatalf("gateway failed before roster recovery completed: %v", err)
	}
}

// Stop between the real engine stage, durable debit and first observable
// frame. The replacement process sees only the roster and journal.
func TestMultiplayerDropRestart(t *testing.T) {
	for _, step := range []string{"debit", "appended", "released", "sync-error", "retract", "unwritable", "superseded"} {
		t.Run(step, func(t *testing.T) {
			seedJoinRoster(t)
			defer resetCharacters()
			hero, _ := addCharacter("owner", d2rCharacter{Name: "Gather", Gold: 125, StarterReceived: true})
			startProgressMode(t, hero, 0x01403123, 0, 0)
			if !engineLoadState(555, 1, nil, nil) {
				t.Fatal("load")
			}
			p := &gsPlayer{subject: "owner", charID: hero.ID, world: &gsWorld{gameID: 555}, connID: 1}
			before, changed, ok := p.stageDrop(goldRequest(0x47, 125, 75))
			if !ok || !changed || before.Snap.Gold != 125 {
				t.Fatal("stage")
			}
			snap, items, merc, ok := d2Engine.checkpoint(555, 1, false)
			if !ok || snap.Gold != 50 {
				t.Fatal("debit")
			}
			if step == "unwritable" {
				if err := os.WriteFile(inventoryDir(), []byte("file"), 0600); err != nil {
					t.Fatal(err)
				}
				if p.saveWithDrop(snap, items, merc, 0, nil, before) {
					t.Fatal("unprotected drop")
				}
				if err := os.Remove(inventoryDir()); err != nil {
					t.Fatal(err)
				}
			} else if !p.saveWithDrop(snap, items, merc, 0, nil, before) {
				t.Fatal("save")
			}
			want := uint32(125)
			switch step {
			case "appended":
				if _, ok := d2Engine.dropCommand(engOpPublishDrop, 555, 1, nil); !ok {
					t.Fatal("append")
				}
			case "sync-error":
				calls := 0
				if !d2Engine.releaseDrop(555, 1, hero.ID, func() error { calls++; return os.ErrPermission }) || calls != 2 {
					t.Fatal("sync failure undid a released drop")
				}
				want = 50
			case "released":
				if !d2Engine.publishSavedDrop(555, 1, hero.ID) {
					t.Fatal("release")
				}
				if _, ok := d2Engine.dropCommand(engOpRetractDrop, 555, 2, nil); ok {
					t.Fatal("unrelated connection retracted drop")
				}
				if _, ok := d2Engine.dropCommand(engOpRetractDrop, 555, 1, nil); ok {
					t.Fatal("late retraction")
				}
				want = 50
			case "retract":
				path := inventoryFile(hero.ID)
				if err := os.Rename(path, path+".saved"); err != nil {
					t.Fatal(err)
				}
				if d2Engine.publishSavedDrop(555, 1, hero.ID) {
					t.Fatal("missing undo file accepted")
				}
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x9c && b[1] == 0 {
						t.Fatal("failed release leaked a pile")
					}
				}
				if err := os.Rename(path+".saved", path); err != nil {
					t.Fatal(err)
				}
			case "superseded":
				snap.Gold = 41
				if !p.saveInventory(snap, items, merc, 0, nil) {
					t.Fatal("newer save")
				}
				want = 41
			}
			d2Engine.close()
			for range 2 {
				resetCharacters()
				if gateway := os.Getenv("CHECK_GATEWAY"); gateway != "" {
					runRecoveryGateway(t, gateway, charStorePath())
				} else {
					loadCharacters()
					restoreFinalInventories()
				}
				resetCharacters()
				loadCharacters()
				saved, ok := findCharacter("owner", hero.ID)
				if !ok || saved.Gold != want {
					t.Fatalf("gold=%d want %d", saved.Gold, want)
				}
				if _, err := os.Stat(inventoryFile(hero.ID)); !os.IsNotExist(err) {
					t.Fatal("unsettled drop")
				}
			}
		})
	}
}

func TestMultiplayerDropPastRecovery(t *testing.T) {
	for _, db := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "postgres"}[db], func(t *testing.T) {
			c := seedPast(t)
			if db {
				url := os.Getenv("TEST_DATABASE_URL")
				if url == "" {
					t.Skip("requires PostgreSQL")
				}
				ctx := context.Background()
				st, err := openRewardsStore(ctx, url)
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				if _, err = st.pool.Exec(ctx, charSchema+"TRUNCATE d2r_shared_stash,d2r_characters,d2r_char_state"); err != nil {
					t.Fatal(err)
				}
				rewardsDB = st
				defer func() { rewardsDB = nil }()
				resetCharacters()
				loadCharacters()
			}
			s := acquireStash("owner", c)
			defer s.release()
			if s == nil || s.past == nil {
				t.Fatal("missing tabs")
			}
			p := &gsPlayer{subject: "owner", charID: c.ID, world: &gsWorld{}, stash: s}
			snap := &charSnapshot{Level: 1, Gold: 500, SharedGold: &tabGold{}, PastGold: &tabGold{100, 0, 500}}
			items, ok := s.restore(c)
			if !ok || len(items) != 1 || items[0].Container != 9 {
				t.Fatal("past item")
			}
			before := p.inventoryCheckpoint(snap, items, nil, 0, nil)
			if !p.saveWithDrop(snap, nil, nil, 0, nil, before) {
				t.Fatal("debit")
			}
			if len(sharedTabs["owner"][s.past.mode].Items) != 0 {
				t.Fatal("debit not saved")
			}
			s.release()
			for range 2 {
				resetCharacters()
				loadCharacters()
				restoreFinalInventories()
				tab := sharedTabs["owner"][s.past.mode]
				if len(tab.Items) != 1 || tab.Items[0].Code != "r01" || tab.Gold != (tabGold{100, 0, 500}) || tab.Version != s.past.version+1 {
					t.Fatalf("past items=%d version=%d", len(tab.Items), tab.Version)
				}
			}
		})
	}
}

func TestMultiplayerDropSlowSync(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	hero, _ := addCharacter("owner", d2rCharacter{Name: "Giver", Gold: 125, StarterReceived: true})
	join := startProgressMode(t, hero, 0x01403123, 0, 0)
	if !engineLoadState(555, 1, nil, nil) {
		t.Fatal("load")
	}
	picker, _ := addCharacter("picker", d2rCharacter{Name: "Picker", StarterReceived: true})
	if _, ok := engineAddClient(555, 2, picker); !ok || !engineLoadState(555, 2, nil, nil) {
		t.Fatal("picker join")
	}
	engineClientPos(555, 2, join.X, join.Y)
	p := &gsPlayer{subject: "owner", charID: hero.ID, world: &gsWorld{gameID: 555}, connID: 1}
	before, changed, ok := p.stageDrop(goldRequest(0x47, 125, 75))
	if !ok || !changed {
		t.Fatal("stage")
	}
	snap, items, merc, ok := d2Engine.checkpoint(555, 1, false)
	if !ok || !p.saveWithDrop(snap, items, merc, 0, nil, before) {
		t.Fatal("save")
	}

	if !engineCreateGame(556, 2654435761, 0, 0) {
		t.Fatal("second game")
	}
	if _, ok := engineAddClient(556, 1, d2rCharacter{Name: "Fighter", Level: 1, Class: 1, HP: 9999, MaxHP: 9999}); !ok {
		t.Fatal("second join")
	}
	engineTickAll(0)
	engineClientWarp(556, 1, 2)
	started, unblock, done := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
	go func() {
		done <- d2Engine.releaseDrop(555, 1, hero.ID, func() error {
			close(started)
			<-unblock
			return nil
		})
	}()
	select {
	case <-started:
	case <-done:
		t.Fatal("never reached directory sync")
	}
	// Bound a lock regression without abandoning a blocked engine call.
	watchdog := time.AfterFunc(3*time.Second, func() { close(unblock) })
	defer func() {
		if watchdog.Stop() {
			close(unblock)
		} else {
			t.Error("directory sync stopped simulation")
		}
		if !<-done {
			t.Error("release failed")
		}
	}()
	if charMu.TryLock() {
		charMu.Unlock()
		t.Fatal("pickup could be persisted before sync")
	}
	var placed, walk, attack bool
	var pile uint32
	for range 100 {
		pkts, _, _ := engineTickAll(0)
		for _, msg := range pkts {
			for _, b := range splitGamePackets(t, []engineS2C{msg}) {
				if msg.GameID == 555 {
					if msg.ConnID == 2 && b[0] == 0x9c && b[1] == 0 {
						pile = binary.LittleEndian.Uint32(b[4:])
					}
					continue
				}
				switch b[0] {
				case 0xac:
					if !placed {
						engineClientPos(556, 1, binary.LittleEndian.Uint16(b[7:])+4, binary.LittleEndian.Uint16(b[9:]))
						placed = true
					}
				case 0x67:
					checkBloodMoorWalk(t, b)
					walk = true
				case 0x6c:
					attack = true
				}
			}
		}
		if pile != 0 && walk && attack {
			// The pile can already be claimed. Neither another pickup
			// nor a retry of the original journal may duplicate it.
			for range 2 {
				engineClientCmd(555, 2, goldRequest(0x16, 4, pile, 0))
			}
			got, ok := engineSnapshot(555, 2, engOpQuerySnap)
			if !ok || got.Gold != 75 {
				t.Fatalf("pickup during sync: %+v", got)
			}
			if _, err := os.Stat(inventoryFile(hero.ID)); !os.IsNotExist(err) {
				t.Fatal("undo record still present")
			}
			return
		}
	}
	t.Fatalf("while sync blocked pile=%d walk=%t attack=%t", pile, walk, attack)
}
