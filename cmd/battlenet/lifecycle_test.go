package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// Exercise the actual entrypoint. A listener running in a goroutine alone
// cannot keep main alive, even if its drain helper passes the unit tests.
func TestProcessLifecycle(t *testing.T) {
	if os.Getenv("BATTLENET_TEST_CHILD") == "1" {
		main()
		return
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	// A cold race-enabled executable on a network mount can take tens of
	// seconds to page in before main starts. Still bound readiness and exit.
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProcessLifecycle$")
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"BATTLENET_TEST_CHILD=1", "BATTLENET_ALLOW_FILE_STORE=1", "BATTLENET_CHARACTER_STORE=characters.json", "BATTLENET_IDENTITY_STUB=test", "BATTLENET_HTTP_ADDR=" + addr, "BATTLENET_ERASE_ADDR=127.0.0.1:0", "BATTLENET_GATEWAY_ADDR=127.0.0.1:0", "BATTLENET_GAME_ADDR=127.0.0.1:0"}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	client := &http.Client{Timeout: time.Second}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		req, err := http.NewRequest("GET", "http://"+addr+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "geo.battle.net"
		res, err := client.Do(req)
		if err != nil {
			if time.Now().After(deadline) {
				t.Fatal(err)
			}
			continue
		}
		var geo map[string]any
		err = json.NewDecoder(res.Body).Decode(&geo)
		res.Body.Close()
		if err != nil || geo["svc"] == nil {
			t.Fatalf("invalid region response: %v", err)
		}
		break
	}
	if _, err := os.Stat(cmd.Dir + "/characters.json"); err != nil {
		t.Fatalf("isolated character store: %v", err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}
