package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"time"
)

// The endpoint is operator-configured. Never forward a credential across redirects.
var clubClient = &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func loadClubs() map[string][]string {
	var src io.ReadCloser
	if endpoint := os.Getenv("BATTLENET_D2_CLUBS_URL"); endpoint != "" {
		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil || req.URL.Scheme != "https" || req.URL.User != nil {
			return nil
		}
		if token := os.Getenv("BATTLENET_D2_CLUBS_TOKEN"); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := clubClient.Do(req)
		if err != nil {
			return nil
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil
		}
		src = resp.Body
	} else {
		f, err := os.Open(os.Getenv("BATTLENET_D2_CLUBS_FILE"))
		if err != nil {
			return nil
		}
		src = f
	}
	defer src.Close()
	const limit = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(src, limit+1))
	var clubs map[string][]string
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &clubs) != nil {
		return nil
	}
	return clubs
}
