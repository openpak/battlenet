package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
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

// Explicit feeds are authoritative, including when a fetch fails. Without
// a feed, read just this club from the service's own store on each request.
func clubMembers(id uint64, viewer string) map[string]bool {
	if id == 0 || viewer == "" {
		return nil
	}
	key := strconv.FormatUint(id, 10)
	members := make(map[string]bool)
	if os.Getenv("BATTLENET_D2_CLUBS_URL") != "" || os.Getenv("BATTLENET_D2_CLUBS_FILE") != "" {
		for _, subject := range loadClubs()[key] {
			if subject != "" {
				members[subject] = true
			}
		}
	} else if rewardsDB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		rows, err := rewardsDB.pool.Query(ctx, `SELECT subject FROM d2r_club_members
            WHERE club_id=$1::text::numeric AND EXISTS (
                SELECT 1 FROM d2r_club_members WHERE club_id=$1::text::numeric AND subject=$2
            )`, key, viewer)
		if err != nil {
			return nil
		}
		defer rows.Close()
		for rows.Next() {
			var subject string
			if rows.Scan(&subject) != nil {
				return nil
			}
			members[subject] = true
		}
		if rows.Err() != nil {
			return nil
		}
	}
	if !members[viewer] {
		return nil
	}
	return members
}
