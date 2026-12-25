package main

import (
	"bytes"
	"context"
	"math"
	"os"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestSeasonRollover(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/heroes.json")
	resetCharacters()
	defer resetCharacters()
	resetGameRegistry()
	defer resetGameRegistry()
	t.Setenv("BATTLENET_D2_SEASON", "1")
	old, _ := addCharacter("101", d2rCharacter{Name: "Older", Flags: 0x44, Field4: 2})
	t.Setenv("BATTLENET_D2_SEASON", "2")
	current, _ := addCharacter("102", d2rCharacter{Name: "Current", Flags: 0x44, Field4: 2})
	ordinary, _ := addCharacter("103", d2rCharacter{Name: "Ordinary", Flags: 4, Field4: 2})
	if old.Season != 1 || old.Flags&64 == 0 || characterLegacyData(old)[26]&0x64 != 0x24 || current.runtimeFlags()&0x64 != 0x64 {
		t.Fatal("incorrect season flags")
	}
	rec, ok := createGameRecord("test", "101", "", gameCreateRequest{Key: "season", MaxPlayers: 8})
	if !ok {
		t.Fatal("create")
	}
	seat := func(subject string, c d2rCharacter, ladder byte) bool {
		j := newPendingJoin(subject, c.ID, rec.ID, 0)
		j.record = rec
		if j.ladder != ladder {
			t.Fatalf("join flag %d", j.ladder)
		}
		return canSeatReservation(j, true)
	}
	if !seat("101", old, 0) || seat("102", current, 1) || !seat("103", ordinary, 0) {
		t.Fatal("season admission")
	}
	addCharacter("104", d2rCharacter{Name: "Classic", Flags: 64})
	addCharacter("105", d2rCharacter{Name: "ClassicHC", Flags: 68})
	addCharacter("106", d2rCharacter{Name: "Expansion", Flags: 64, Field4: 2})
	body, _ := handleD2RLeaderboardRPC(&gatewaySession{}, d2rHeader{method: d2rLeaderboardGetIds})
	names := map[uint64]string{}
	for len(body) > 0 {
		num, typ, n := protowire.ConsumeTag(body)
		if n < 0 || num != 1 || typ != protowire.BytesType {
			t.Fatal("board tag")
		}
		b, m := protowire.ConsumeBytes(body[n:])
		if m < 0 {
			t.Fatal("board")
		}
		v, d := decodeTestFields(t, b)
		names[v[1]] = string(d[2])
		body = body[n+m:]
	}
	if len(names) != 28 {
		t.Fatalf("boards %v", names)
	}
	for id, want := range map[uint64]string{1: "Expansion", 9: "Current", 17: "Classic", 23: "ClassicHC"} {
		entries := rankedLadderEntries(names[id])
		if !strings.HasSuffix(names[id], "seasonid-2") || len(entries) != 1 || entries[0].Char.Name != want {
			t.Fatalf("board %s expected %s", names[id], want)
		}
	}
	for _, bad := range []string{"class-bogus", "seasonid-2x", "seasonid-1", "gamemode-unknown"} {
		if len(rankedLadderEntries("d2r~"+bad)) != 0 {
			t.Fatal(bad)
		}
	}
}

func TestRankIdentity(t *testing.T) {
	entries := []d2rLadderChar{
		{Subject: "123456", Char: d2rCharacter{ID: 5, Name: "Twin", CreatedMS: 123, XP: 1777}},
		{Char: d2rCharacter{ID: 6, Name: "Twin"}},
		{Char: d2rCharacter{ID: 7, Name: "5"}},
	}
	idx := rankIndices(entries)
	if idx["Twin"] != -1 || idx["5"] != 0 || idx["6"] != 1 {
		t.Fatal(idx)
	}
	v, d := decodeTestFields(t, encodeLeaderboardRank("d2r", 0, entries[0]))
	p, b := decodeTestFields(t, d[8])
	if v[5] != 123 || string(d[4]) != "OpenPak#3456" || b[5] != nil || p[4] != 1777 {
		t.Fatal("rank metadata")
	}
	if os.Getenv("BATTLENET_D2_DATA_DIR") != "" && ladderXP(d2rCharacter{Level: 4}) != 3750 {
		t.Fatal("level threshold")
	}
}

func TestClubPostgres(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	st, err := openRewardsStore(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old := rewardsDB
	rewardsDB = st
	defer func() { rewardsDB = old }()
	t.Setenv("BATTLENET_D2_CLUBS_URL", "")
	t.Setenv("BATTLENET_D2_CLUBS_FILE", "")
	t.Setenv("BATTLENET_D2_SEASON", "2")
	resetCharacters()
	defer resetCharacters()
	exec := func(sql string) {
		t.Helper()
		if _, err := st.pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(charSchema)
	exec("TRUNCATE d2r_characters,d2r_club_members,d2r_char_state")
	defer exec("TRUNCATE d2r_characters,d2r_club_members,d2r_char_state")
	for subject, name := range map[string]string{"101": "Outside", "102": "Member", "103": "Friend"} {
		c, _ := addCharacter(subject, d2rCharacter{Name: name, Flags: 64, Field4: 2})
		if c.CreatedMS == 0 {
			t.Fatal("creation time")
		}
	}
	exec("INSERT INTO d2r_club_members(club_id,subject) VALUES (18446744073709551615,'102'),(18446744073709551615,'103'),(7,'101'),(7,'103')")
	req := append(pbBytes(1, []byte("d2r")), pbVarint(2, math.MaxUint64)...)
	s := &gatewaySession{subject: "102", out: make(chan gatewayFrame, 2), done: make(chan struct{})}
	s.answerLoggedOn(rpcHeader{serviceHash: bgsLeaderboardHash, methodID: 16, body: req})
	resp := (<-s.out).data
	if !bytes.Contains(resp, []byte("Member")) || !bytes.Contains(resp, []byte("Friend")) || bytes.Contains(resp, []byte("Outside")) {
		t.Fatalf("gateway %x", resp)
	}
	for _, viewer := range []string{"", "101"} {
		if len(handleBGSLeaderboardRPC(viewer, 16, req)) != 0 {
			t.Fatal("outsider")
		}
	}
	if len(handleBGSLeaderboardRPC("102", 16, append(req, 0xff))) != 0 {
		t.Fatal("malformed")
	}
	entries := make([]d2rLadderChar, 102)
	for i := 1; i < len(entries); i++ {
		entries[i].Subject = "102"
		entries[i].Char.ID = uint64(i)
	}
	for offset, want := range map[uint64]uint64{0: 100, 100: 101} {
		v, d := decodeTestFields(t, clubRanks("102", "d2r", math.MaxUint64, offset, entries))
		rank, _ := decodeTestFields(t, d[1])
		if rank[6] != want || v[2] != 100-offset {
			t.Fatal("club pagination", v, rank)
		}
	}
	t.Setenv("BATTLENET_D2_CLUBS_FILE", t.TempDir()+"/absent")
	if len(handleBGSLeaderboardRPC("102", 16, req)) != 0 {
		t.Fatal("failed override")
	}
	t.Setenv("BATTLENET_D2_CLUBS_FILE", "")
	subjectNSAIDs["102"] = "cached"
	if _, err := eraseAccount(ctx, fakeLinks{eraseA: {nil, {"102"}}}, eraseA); err != nil {
		t.Fatal(err)
	}
	members := clubMembers(math.MaxUint64, "103")
	if len(members) != 1 || !members["103"] || lookupSubjectNSAID("102") != "" || len(clubMembers(7, "101")) != 2 {
		t.Fatal("account erasure", members)
	}
}
