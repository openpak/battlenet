package main

import (
	"bufio"
	"bytes"
	"context"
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
