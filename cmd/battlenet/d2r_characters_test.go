package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

// decodeTestFields splits a protobuf body into varint and bytes fields.
func decodeTestFields(t *testing.T, body []byte) (varints map[uint64]uint64, datas map[uint64][]byte) {
	t.Helper()
	varints = make(map[uint64]uint64)
	datas = make(map[uint64][]byte)
	for len(body) > 0 {
		num, typ, n := protowire.ConsumeTag(body)
		if n < 0 {
			t.Fatalf("bad tag in %x", body)
		}
		body = body[n:]
		switch typ {
		case protowire.VarintType:
			v, m := protowire.ConsumeVarint(body)
			if m < 0 {
				t.Fatalf("bad varint field %d", num)
			}
			varints[uint64(num)] = v
			body = body[m:]
		case protowire.BytesType:
			v, m := protowire.ConsumeBytes(body)
			if m < 0 {
				t.Fatalf("bad bytes field %d", num)
			}
			cp := append([]byte(nil), v...)
			datas[uint64(num)] = cp
			body = body[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, body)
			if m < 0 {
				t.Fatalf("bad field %d type %v", num, typ)
			}
			body = body[m:]
		}
	}
	return varints, datas
}

// resetCharacters empties every roster the way a fresh process starts.
func resetCharacters() {
	charMu.Lock()
	sharedTabs = map[string]map[string]stashData{}
	charRosters = map[string][]d2rCharacter{}
	charUnowned = nil
	charNext = 1
	charMu.Unlock()
}

// The bytes the live client actually sent: 0a07 "Hansolo" 10 04 18 00.
func TestCreateCharacterRoundTrip(t *testing.T) {
	req := append(pbBytes(1, []byte("Hansolo")), pbVarint(2, 4)...)
	req = append(req, pbVarint(3, 0)...)

	got, valid := parseCreateCharacter(req)
	if !valid || got.Name != "Hansolo" || got.Class != 4 || got.Flags != 0 || got.Field4 != 0 {
		t.Fatalf("parse: %+v", got)
	}

	if body := readCharacterListBody(nil); !bytes.Equal(body, pbVarint(1, 0)) {
		t.Fatalf("empty roster should be field 1 only, got %x", body)
	}

	got.ID = 7
	got.Level = 1

	body := readCharacterListBody([]d2rCharacter{got})
	want := append(pbVarint(1, 0), pbBytes(2, characterSummary(got))...)
	if !bytes.Equal(body, want) {
		t.Fatalf("roster body\n got %x\nwant %x", body, want)
	}
	if !bytes.Contains(body, []byte("Hansolo")) {
		t.Fatalf("name missing from roster body %x", body)
	}
}

func TestCreateResponseCarriesIDOnly(t *testing.T) {
	c := d2rCharacter{Name: "Hansolo", Class: 4, Flags: 0, ID: 42, Level: 1}
	body := createCharacterBody(c)
	varints, datas := decodeTestFields(t, body)
	if len(datas) != 0 {
		t.Fatalf("create response should have no length-delimited fields, got %v", datas)
	}
	id, ok := varints[1]
	if !ok || id != 42 {
		t.Fatalf("create response field 1 = %v (present=%v), want 42", id, ok)
	}
	if _, ok := varints[2]; ok {
		t.Fatalf("create response must not contain field 2, got %x", body)
	}
	if len(varints) != 1 {
		t.Fatalf("create response should contain only field 1, got %v", varints)
	}
}

func TestCharacterSummaryEncoding(t *testing.T) {
	c := d2rCharacter{Name: "Hansolo", Class: 4, Flags: 0, ID: 7, Level: 1}
	body := characterSummary(c)
	varints, datas := decodeTestFields(t, body)

	// Field 1 is the character ID, not the level.
	id, ok := varints[1]
	if !ok || id != 7 {
		t.Fatalf("summary field 1 = %v (present=%v), want ID 7", id, ok)
	}

	// Field 2 is the name bytes.
	if string(datas[2]) != "Hansolo" {
		t.Fatalf("summary field 2 = %q, want %q", datas[2], "Hansolo")
	}

	// Field 3 is the populated fixed-offset statstring used by the working
	// online character-select path.
	raw, ok := datas[3]
	if !ok {
		t.Fatalf("summary field 3 missing in %x", body)
	}
	if len(raw) != 31 || raw[13] != 5 || raw[25] != 1 {
		t.Fatalf("summary statstring length/class/level = %d/%d/%d, want 31/5/1", len(raw), raw[13], raw[25])
	}
}

// The bytes the live client sent for an expansion create:
// 0a07 "Hansolo" 10 04 18 00 20 02 — field 4 = 2.
func TestExpansionCreatePreservesField4(t *testing.T) {
	req := append(append(append(pbBytes(1, []byte("Hansolo")), pbVarint(2, 4)...), pbVarint(3, 0)...), pbVarint(4, 2)...)
	got, valid := parseCreateCharacter(req)
	if !valid || got.Name != "Hansolo" || got.Class != 4 || got.Flags != 0 || got.Field4 != 2 {
		t.Fatalf("expansion parse: %+v", got)
	}

	_, datas := decodeTestFields(t, characterSummary(d2rCharacter{
		Name: "Hansolo", Class: 4, Flags: 0, Field4: 2, ID: 2, Level: 1,
	}))
	raw := datas[3]
	flags := uint64(raw[26]&0x7f) | uint64(raw[27]&0x7f)<<7
	if flags != 0x20 {
		t.Fatalf("expansion field 4 not reflected in statstring charflags: %#x", flags)
	}
}

func TestClassicCreateLeavesCharflagsUnset(t *testing.T) {
	_, datas := decodeTestFields(t, characterSummary(d2rCharacter{
		Name: "Hansolo", Class: 4, Flags: 0, Field4: 0, ID: 1, Level: 1,
	}))
	raw := datas[3]
	flags := uint64(raw[26]&0x7f) | uint64(raw[27]&0x7f)<<7
	if flags != 0 {
		t.Fatalf("classic character must not gain flags: %#x", flags)
	}
}

func TestCharacterSummaryUsesStoredValues(t *testing.T) {
	c := d2rCharacter{Name: "Mage", Class: 1, Flags: 3, ID: 9, Level: 5}
	_, datas := decodeTestFields(t, characterSummary(c))
	raw := datas[3]
	flags := uint64(raw[26]&0x7f) | uint64(raw[27]&0x7f)<<7
	if raw[13] != 2 || raw[25] != 5 || flags != 3 {
		t.Fatalf("stored class/level/flags not reflected: %d/%d/%#x", raw[13], raw[25], flags)
	}
}

func TestCharacterJSONExtraOverride(t *testing.T) {
	c := d2rCharacter{Name: "Hansolo", Class: 4, Flags: 0, Field4: 2, ID: 2, Level: 1}

	base := characterJSONData(c, nil)
	var baseDoc map[string]any
	if err := json.Unmarshal(base, &baseDoc); err != nil {
		t.Fatalf("base doc: %v", err)
	}
	if baseDoc["version"] != float64(0) {
		t.Fatalf("base version should stay 0, got %s", base)
	}
	if baseDoc["charflags"] != float64(0x20) {
		t.Fatalf("base charflags should carry the expansion bit, got %s", base)
	}

	tune := t.TempDir() + "/character.json"
	if err := os.WriteFile(tune, []byte(`{"_format":"json","version":5,"acts":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BATTLENET_CHARACTER_JSON_TUNE", tune)
	merged := characterData(c)
	var mergedDoc map[string]any
	if err := json.Unmarshal(merged, &mergedDoc); err != nil {
		t.Fatalf("merged doc: %v", err)
	}
	if mergedDoc["version"] != float64(5) {
		t.Fatalf("extra should override version, got %s", merged)
	}
	if acts, ok := mergedDoc["acts"].([]any); !ok || len(acts) != 0 {
		t.Fatalf("extra should add acts, got %s", merged)
	}
	if mergedDoc["class"] != float64(4) {
		t.Fatalf("extra must not clobber stored class, got %s", merged)
	}
}

func TestCharacterDataFormatProbe(t *testing.T) {
	c := d2rCharacter{Name: "Hansolo", Class: 4, Flags: 0, Field4: 2, ID: 2, Level: 1}
	tune := t.TempDir() + "/character.json"
	t.Setenv("BATTLENET_CHARACTER_JSON_TUNE", tune)

	if err := os.WriteFile(tune, []byte(`{"_format":"legacy-empty"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := characterData(c); len(got) != 0 {
		t.Fatalf("legacy-empty payload = %x, want empty", got)
	}

	if err := os.WriteFile(tune, []byte(`{"_format":"legacy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got := characterData(c)
	if len(got) != 31 {
		t.Fatalf("legacy payload length = %d, want 31", len(got))
	}
	if got[13] != 5 || got[25] != 1 {
		t.Fatalf("legacy class/level = %d/%d, want 5/1", got[13], got[25])
	}
	if flags := uint64(got[26]&0x7f) | uint64(got[27]&0x7f)<<7; flags != 0x20 {
		t.Fatalf("legacy charflags = %#x, want %#x", flags, uint64(0x20))
	}
}

func TestLevelOneCharactersKeepDistinctIDs(t *testing.T) {
	a := d2rCharacter{Name: "First", Class: 4, Flags: 0, ID: 1, Level: 1}
	b := d2rCharacter{Name: "Second", Class: 1, Flags: 0, ID: 2, Level: 1}
	va, _ := decodeTestFields(t, characterSummary(a))
	vb, _ := decodeTestFields(t, characterSummary(b))
	if va[1] == vb[1] {
		t.Fatalf("distinct characters share summary field 1 = %d", va[1])
	}
	if va[1] != 1 || vb[1] != 2 {
		t.Fatalf("summary IDs = %d/%d, want 1/2", va[1], vb[1])
	}
}

func TestSummaryRoundTripsThroughStore(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BATTLENET_CHARACTER_STORE", dir+"/characters.json")

	resetCharacters()

	before, ok := handleCharacterRPC(&gatewaySession{remote: "test", subject: "100"}, d2rHeader{
		service: characterHash,
		method:  charCreate,
		body:    append(append(pbBytes(1, []byte("Sorceress")), pbVarint(2, 1)...), pbVarint(3, 2)...),
	})
	if !ok {
		t.Fatal("CreateCharacter not handled")
	}
	// Wipe memory the way a restart does, then reload from disk.
	resetCharacters()
	loadCharacters()

	roster := accountCharacters("100")
	if len(roster) != 1 {
		t.Fatalf("roster after restart: %+v", roster)
	}
	got := roster[0]
	if got.Name != "Sorceress" || got.Class != 1 || got.Flags != 2 || got.ID != 1 || got.Level != 1 {
		t.Fatalf("fields lost across save/load: %+v", got)
	}
	if !bytes.Equal(characterSummary(got), characterSummary(d2rCharacter{
		Name: "Sorceress", Class: 1, Flags: 2, ID: 1, Level: 1,
	})) {
		t.Fatal("reloaded fields do not reproduce the same summary")
	}
	_ = before
}

func TestDeleteCharacter(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BATTLENET_CHARACTER_STORE", dir+"/characters.json")

	resetCharacters()

	ses := &gatewaySession{remote: "test", subject: "100"}
	create := append(append(pbBytes(1, []byte("Hansolo")), pbVarint(2, 4)...), pbVarint(3, 0)...)
	if _, ok := handleCharacterRPC(ses, d2rHeader{service: characterHash, method: charCreate, body: create}); !ok {
		t.Fatal("CreateCharacter not handled")
	}
	// Live client bytes for deleting character 1: 08 01 10 00.
	body, ok := handleCharacterRPC(ses, d2rHeader{
		service: characterHash, method: charDelete, body: []byte{0x08, 0x01, 0x10, 0x00},
	})
	if !ok {
		t.Fatal("DeleteCharacter not handled")
	}
	if len(body) != 0 {
		t.Fatalf("delete response should be empty, got %x", body)
	}
	if roster := accountCharacters("100"); len(roster) != 0 {
		t.Fatalf("roster after delete: %+v", roster)
	}
}

// A deploy must not cost the player their character.
func TestRosterSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BATTLENET_CHARACTER_STORE", dir+"/characters.json")

	resetCharacters()

	if _, ok := handleCharacterRPC(&gatewaySession{remote: "test", subject: "100"}, d2rHeader{
		service: characterHash,
		method:  charCreate,
		body:    append(append(pbBytes(1, []byte("Hansolo")), pbVarint(2, 4)...), pbVarint(3, 0)...),
	}); !ok {
		t.Fatal("CreateCharacter not handled")
	}

	// Wipe memory the way a restart does, then reload from disk.
	resetCharacters()
	loadCharacters()

	roster := accountCharacters("100")
	if len(roster) != 1 || roster[0].Name != "Hansolo" || roster[0].Class != 4 || roster[0].Level != 1 {
		t.Fatalf("roster after restart: %+v", roster)
	}
	charMu.Lock()
	defer charMu.Unlock()
	if charNext != 2 {
		t.Fatalf("next id after restart = %d, want 2", charNext)
	}
}

// TestCharactersPostgresRestart: the JSON file is imported once, new characters land in Postgres
// and a fresh process sees them. Needs TEST_DATABASE_URL.
func TestCharactersPostgresRestart(t *testing.T) {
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
	_, _ = st.pool.Exec(ctx, charSchema)
	_, _ = st.pool.Exec(ctx, `TRUNCATE d2r_characters, d2r_char_state, d2r_shared_stash`)
	rewardsDB = st
	defer func() { rewardsDB = nil }()
	file := t.TempDir() + "/characters.json"
	t.Setenv("BATTLENET_CHARACTER_STORE", file)
	os.WriteFile(file, []byte(`{"next_id":3,"accounts":{"100":[{"Name":"Old","Class":1,"ID":2,"Level":5}]}}`), 0o600)

	resetCharacters()
	loadCharacters()
	if r := accountCharacters("100"); len(r) != 1 || r[0].Name != "Old" {
		t.Fatalf("import: %+v", r)
	}
	// Snapshot, creation and deletion on another account must not touch
	// this row, including its MVCC version and update timestamp.
	version := func() string {
		t.Helper()
		var v string
		if err := st.pool.QueryRow(ctx, `SELECT xmin::text FROM d2r_characters WHERE id=2 AND subject='100'`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	first := version()
	// A conflicting durable ID must not replace the original row or
	// publish a phantom character to the new account.
	charNext = 2
	if rejected, n := addCharacter("200", d2rCharacter{Name: "Collision"}); rejected.ID != 0 || n != 0 || charNext != 2 || version() != first {
		t.Fatal("failed creation leaked into roster")
	}
	charNext = 3
	c, _ := addCharacter("200", d2rCharacter{Name: "New"})
	if c.ID != 3 {
		t.Fatalf("id %d", c.ID)
	}
	if !saveCharacterSnapshot("200", c.ID, &charSnapshot{Level: 1, Gold: 41, StashGold: 65000, HasStashGold: true}, 0, nil, nil, 0) {
		t.Fatal("balances")
	}
	// Second start: the file is not imported again, the DB wins.
	os.WriteFile(file, []byte(`{"next_id":1,"accounts":{}}`), 0o600)
	resetCharacters()
	loadCharacters()
	if len(accountCharacters("100")) != 1 || len(accountCharacters("200")) != 1 || charNext != 4 {
		t.Fatalf("after restart: %v %v next=%d", charRosters, charUnowned, charNext)
	}
	if loaded, ok := findCharacter("200", 3); !ok || loaded.Gold != 41 || loaded.StashGold != 65000 {
		t.Fatal("balances lost across restart")
	}
	if ok, _ := removeCharacter("200", 3); !ok {
		t.Fatal("remove")
	}
	resetCharacters()
	loadCharacters()
	if len(accountCharacters("200")) != 0 || charNext != 4 {
		t.Fatalf("after delete: %v next=%d", charRosters, charNext)
	}
	if version() != first {
		t.Fatal("unrelated character was rewritten")
	}
	charMu.Lock()
	stale := saveCharacterLocked("200", c)
	wrong := saveCharacterLocked("200", d2rCharacter{ID: 2, Name: "Wrong"})
	charMu.Unlock()
	if stale || wrong || version() != first {
		t.Fatal("checkpoint recreated or took over a character")
	}
	resetCharacters()
	loadCharacters()
	if len(accountCharacters("200")) != 0 {
		t.Fatal("deleted character returned")
	}

}

func TestDefaultStarterGrant(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/characters.json")
	resetCharacters()
	defer resetCharacters()
	s := &gatewaySession{subject: "starter"}
	var optedOut uint64
	for _, tc := range []struct {
		mode        string
		flags, kind uint64
		kit         bool
	}{
		{"", 0, 2, true}, {"", 0, 0, true}, {"", 0, 1, true}, {"", 0, 3, false}, {"", 4, 2, true}, {"", 64, 2, true}, {"", 68, 2, true}, {"", 32, 2, false},
		{"0", 0, 2, false}, {"trial", 0, 2, false}, {"invalid", 0, 2, false}, {"1", 4, 0, true},
	} {
		t.Setenv("BATTLENET_D2_STARTING_EQUIPMENT", tc.mode)
		body := append(pbBytes(1, []byte("Hero")), pbVarint(2, 4)...)
		body = append(body, pbVarint(3, tc.flags)...)
		if tc.kind != 0 {
			body = append(body, pbVarint(4, tc.kind)...)
		}
		resp, _ := handleCharacterRPC(s, d2rHeader{method: charCreate, body: body})
		fields, _ := decodeTestFields(t, resp)
		if tc.mode == "0" {
			optedOut = fields[1]
		}
		resetCharacters()
		if !loadCharacters() {
			t.Fatal("reload")
		}
		hero, ok := findCharacter(s.subject, fields[1])
		if !ok || hero.StarterReceived != tc.kit || tc.kit && len(hero.Items) != 8 || !tc.kit && len(hero.Items) != 0 {
			t.Fatalf("unexpected grant for %+v", tc)
		}
	}
	// Turning the default back on cannot refill the opted-out inventory.
	t.Setenv("BATTLENET_D2_STARTING_EQUIPMENT", "")
	resetCharacters()
	if !loadCharacters() {
		t.Fatal("reload existing")
	}
	if hero, ok := findCharacter(s.subject, optedOut); !ok || hero.StarterReceived || len(hero.Items) != 0 {
		t.Fatal("existing opted-out character changed")
	}
}

func TestDisabledStarterGrant(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/characters.json")
	t.Setenv("BATTLENET_D2_STARTING_EQUIPMENT", "0")
	resetCharacters()
	defer resetCharacters()
	s := &gatewaySession{subject: "starter"}
	body := append(pbBytes(1, []byte("Hero")), pbVarint(2, 4)...)
	handleCharacterRPC(s, d2rHeader{service: characterHash, method: charCreate, body: append(body, pbVarint(4, 2)...)})
	roster := accountCharacters(s.subject)
	if len(roster) != 1 || roster[0].StarterReceived || len(roster[0].Items) != 0 {
		t.Fatal("disabled kit granted")
	}
	startProgressGame(t, roster[0])
	if !engineLoadState(555, 1, nil, nil) {
		t.Fatal("load")
	}
	engineTickAll(555)
	got, _, ok := engineQueryState(555, 1)
	if !ok || len(got) != 1 || got[0].Code != "tbk" {
		t.Fatal("missing portal tome")
	}
}

func TestInvalidStarterRequest(t *testing.T) {
	t.Setenv("BATTLENET_D2_STARTING_EQUIPMENT", "")
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/characters.json")
	resetCharacters()
	defer resetCharacters()
	session := &gatewaySession{subject: "starter"}
	prefix := pbBytes(1, []byte("Hero"))
	for _, body := range [][]byte{
		nil, pbBytes(1, []byte{0xff}), pbVarint(2, 1),
		append(slices.Clone(prefix), 0x20, 0x80), // truncated kind
		append(slices.Clone(prefix), 0x22, 0),    // wrong wire type
		append(slices.Clone(prefix), 0x80),       // truncated tag
		append(slices.Clone(prefix), pbVarint(2, 7)...),
		append(slices.Clone(prefix), pbVarint(2, ^uint64(0))...),
	} {
		resp, _ := handleCharacterRPC(session, d2rHeader{method: charCreate, body: body})
		if len(resp) != 0 || len(accountCharacters(session.subject)) != 0 || charNext != 1 {
			t.Fatal("invalid request created a hero")
		}
	}
	for _, class := range []uint64{5, 6} {
		if (d2rCharacter{Class: class}).supportsStartingKit() || (d2rCharacter{Class: class, Field4: 1}).supportsStartingKit() {
			t.Fatal("expansion-only class got a Classic kit")
		}
	}
}

func TestStartingItems(t *testing.T) {
	t.Setenv("BATTLENET_D2_STARTING_EQUIPMENT", "")
	t.Setenv("BATTLENET_D2_SEASON", "9")
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/characters.json")
	resetCharacters()
	defer resetCharacters()
	for _, kind := range []uint64{0, 1, 2} {
		for _, flags := range []uint64{0, 4, 64, 68} {
			for class, weapon := range []string{"jav", "sst", "wnd", "ssd", "hax", "clb", "ktr"} {
				if kind != 2 && class >= 5 {
					continue
				}
				t.Run(fmt.Sprintf("kind%d/flags%d/%s", kind, flags, weapon), func(t *testing.T) {
					body := append(pbBytes(1, []byte("Hero")), pbVarint(2, uint64(class))...)
					body = append(body, pbVarint(3, flags)...)
					wantFlags := flags
					if kind != 0 {
						body = append(body, pbVarint(4, kind)...)
						if kind == 2 {
							wantFlags |= 0x20
						}
					}
					s := &gatewaySession{subject: "starter"}
					resp, _ := handleCharacterRPC(s, d2rHeader{method: charCreate, body: body})
					fields, _ := decodeTestFields(t, resp)
					resetCharacters()
					if !loadCharacters() {
						t.Fatal("reload")
					}
					hero, ok := findCharacter(s.subject, fields[1])
					if !ok || !hero.StarterReceived || hero.Class != uint64(class) || hero.runtimeFlags() != wantFlags || flags&64 != 0 && hero.Season != 9 {
						t.Fatal("starter or mode mismatch")
					}
					checkStartingItems(t, hero, class, weapon)
				})
			}
		}
	}
}

func checkStartingItems(t *testing.T, hero d2rCharacter, class int, weapon string) {
	t.Helper()
	startProgressGame(t, hero)
	if !engineLoadState(555, 1, hero.Items, nil) {
		t.Fatal("load kit")
	}
	puts := 0
	for _, b := range collectGamePackets(t) {
		if b[0] == 0x9d && b[1] == 14 {
			owner := binary.LittleEndian.Uint32(b[9:])
			got := translateS2C114dToUPD(b, owner, false)
			if len(got) != len(b)-5 || got[0] != 0x9c || got[1] != 13 || int(got[2]) != len(got) || !bytes.Equal(got[8:], b[13:]) {
				t.Fatal("bad belt put")
			}
			puts++
		}
	}
	if puts != 4 {
		t.Fatalf("belt puts: %d", puts)
	}
	got, _, ok := engineQueryState(555, 1)
	if !ok || len(got) != len(hero.Items) {
		t.Fatalf("saved %d items, created %d", len(got), len(hero.Items))
	}
	want := map[[4]uint8]string{{1, 4, 0, 0}: weapon, {0, 0, 9, 3}: "tsc", {0, 0, 9, 2}: "isc"}
	if class != 1 && class != 2 {
		want[[4]uint8{1, 5, 0, 0}] = "buc"
	}
	for i := range uint8(4) {
		want[[4]uint8{2, 0, i, 0}] = "hp1"
	}
	for _, it := range got {
		key := [4]uint8{it.Container, it.BodyLoc, it.X, it.Y}
		if want[key] != it.Code || (it.Code == "jav" && it.Quantity != 60) {
			t.Errorf("unexpected %s at %v qty %d", it.Code, key, it.Quantity)
		}
		if (it.Code == "sst" && it.StaffMods[0] != 1<<9|36) || (it.Code == "wnd" && it.StaffMods[0] != 1<<9|70) {
			t.Errorf("wrong skill bonus for %s: %v", it.Code, it.StaffMods)
		}
		delete(want, key)
	}
	if len(want) != 0 {
		t.Errorf("missing %v", want)
	}
}

func TestBeltWire(t *testing.T) {
	for action, wire := range map[byte]byte{10: 10, 11: 11, 12: 12, 13: 13, 14: 13, 15: 14, 17: 17} {
		pkt := []byte{0x9d, action, 24, 16, 42, 0, 0, 0, 0, 7, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
		want := []byte{0x9c, wire, 19, 16, 42, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
		following := bytes.Clone(pkt)
		following[1] = 4
		if got := translateS2C114dToUPD(append(pkt, following...), 7, false); !bytes.Equal(got, append(want, following...)) {
			t.Fatalf("action %x: %x", action, got)
		}
		if got := translateS2C114dToUPD(pkt, 8, false); len(got) != 0 {
			t.Fatal("remote owner mapped onto local belt")
		}
		pkt[8] = 1
		if got := translateS2C114dToUPD(pkt, 7, false); len(got) != 0 {
			t.Fatal("mercenary mapped onto local belt")
		}
	}
}

func TestStartingWeaponSkills(t *testing.T) {
	for _, tc := range []struct {
		class  uint64
		weapon string
		skill  uint16
	}{{1, "sst", 36}, {2, "wnd", 70}} {
		t.Run(tc.weapon, func(t *testing.T) {
			hero := d2rCharacter{Name: "Starter", Class: tc.class, Field4: 2, StarterReceived: true, Items: classStartingItems(tc.class)}
			startProgressGame(t, hero.withDefaults())
			if !engineLoadState(555, 1, hero.Items, nil) {
				t.Fatal("load kit")
			}
			var source uint32
			for _, b := range collectGamePackets(t) {
				if b[0] == 0x9d && b[1] == 6 && readBitsLE(b[13:], 45, 4) == 4 {
					source = binary.LittleEndian.Uint32(b[4:])
				}
			}
			if source == 0 {
				t.Fatal("missing weapon")
			}
			checkSelection := func(want bool) {
				t.Helper()
				engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x3c, uint32(tc.skill), 0xffffffff)))
				selected := false
				for _, b := range collectGamePackets(t) {
					if b[0] == 0x23 && binary.LittleEndian.Uint16(b[7:]) == tc.skill {
						selected = true
					}
				}
				if selected != want {
					t.Fatalf("skill %d selectable %t, want %t", tc.skill, selected, want)
				}
			}
			checkSelection(true)
			engineClientCmd(555, 1, translateC2SUPDTo114d(goldRequest(0x58, source, 0, 4, 0, 0)))
			collectGamePackets(t)
			checkSelection(false)
			items, _, ok := engineQueryState(555, 1)
			if !ok {
				t.Fatal("query")
			}
			for _, it := range items {
				if it.Code == tc.weapon && it.Container == 0 && it.StaffMods == [3]uint16{1<<9 | tc.skill} {
					return
				}
			}
			t.Fatal("missing weapon skill on saved backpack item")
		})
	}
}

func TestResourceRejoin(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/characters.json")
	resetCharacters()
	defer resetCharacters()
	hero, _ := addCharacter("spent", d2rCharacter{Name: "Spent", Class: 1})
	if hero.Mana != 35 || hero.Stamina != 74 {
		t.Fatal("missing class defaults")
	}
	snap := &charSnapshot{Level: 1, HP: 40, MaxHP: 40, MaxMana: 35, MaxStamina: 74}
	if !saveCharacterSnapshot("spent", hero.ID, snap, 0, nil, nil, 0) {
		t.Fatal("save")
	}
	resetCharacters()
	loadCharacters()
	saved, ok := findCharacter("spent", hero.ID)
	if !ok {
		t.Fatal("missing character")
	}
	saved = saved.forDifficulty(0)
	if saved.Mana != 0 || saved.Stamina != 0 {
		t.Errorf("roster refilled mana %d stamina %d", saved.Mana, saved.Stamina)
	}
	startProgressGame(t, saved)
	got, ok := engineSnapshot(555, 1, engOpQuerySnap)
	if !ok {
		t.Fatal("snapshot")
	}
	if got.Mana != 0 || got.Stamina != 0 || got.MaxMana != 35 || got.MaxStamina != 74 {
		t.Fatalf("joined with mana %d/%d stamina %d/%d", got.Mana, got.MaxMana, got.Stamina, got.MaxStamina)
	}
}

func TestStartingEquipmentTrial(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("requires PostgreSQL")
	}
	t.Setenv("BATTLENET_D2_STARTING_EQUIPMENT", "trial")
	seedJoinRoster(t)
	defer resetCharacters()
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
	loadCharacters()
	base := d2rCharacter{Name: "Trial", Class: 4, Field4: 2}
	create := func(owner string, c d2rCharacter, kit bool) d2rCharacter {
		t.Helper()
		got, _ := addCharacter(owner, c)
		if got.ID == 0 || got.StarterReceived != kit || (kit && len(got.Items) != 8) || (!kit && len(got.Items) != 0) {
			t.Fatalf("id=%d starter=%t items=%d", got.ID, got.StarterReceived, len(got.Items))
		}
		return got
	}
	anchor := create("trial", base, false)
	grant := func(seconds int) {
		t.Helper()
		tag, err := st.pool.Exec(ctx, `UPDATE d2r_characters SET next_starter_until=now()+make_interval(secs=>$1) WHERE id=$2 AND subject='trial'`, seconds, int64(anchor.ID))
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("grant: %v", err)
		}
	}
	grant(-1)
	create("trial", base, false)
	grant(600)
	create("other", base, false)
	for _, c := range []d2rCharacter{{Class: 1, Field4: 2}, {Class: 4, Field4: 1}, {Class: 4, Field4: 2, Flags: 4}, {Class: 4, Field4: 2, Flags: 64}} {
		create("trial", c, false)
	}
	t.Setenv("BATTLENET_D2_STARTING_EQUIPMENT", "0")
	create("trial", base, false)
	t.Setenv("BATTLENET_D2_STARTING_EQUIPMENT", "trial")
	next := charNext
	charNext = anchor.ID
	if failed, _ := addCharacter("trial", base); failed.ID != 0 {
		t.Fatal("expected conflicting ID")
	}
	charNext = next
	hero := create("trial", base, true)
	create("trial", base, false)
	resetCharacters()
	loadCharacters()
	got, ok := findCharacter("trial", hero.ID)
	if !ok || !got.StarterReceived || len(got.Items) != 8 || got.Items[0].Code != "hax" {
		t.Fatal("starter kit was not persisted")
	}
	if old, ok := findCharacter("trial", anchor.ID); !ok || old.StarterReceived || len(old.Items) != 0 {
		t.Fatal("trial modified existing inventory")
	}
}

func TestRosterPreference(t *testing.T) { checkRosterPreference(t) }

func checkRosterPreference(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/characters.json")
	resetCharacters()
	t.Cleanup(resetCharacters)
	a, b := &gatewaySession{subject: "one"}, &gatewaySession{subject: "two"}
	create := func(s *gatewaySession) uint64 {
		body, _ := handleCharacterRPC(s, d2rHeader{method: charCreate, body: append(pbBytes(1, []byte("Kord")), pbVarint(2, 4)...)})
		fields, _ := decodeTestFields(t, body)
		return fields[1]
	}
	first, second, other := create(a), create(a), create(b)
	check := func(want ...uint64) {
		t.Helper()
		body, _ := handleCharacterRPC(a, d2rHeader{method: charReadList})
		if got := rosterIDs(t, body); !slices.Equal(got, want) {
			t.Fatalf("IDs %v want %v", got, want)
		}
	}
	use := func(s *gatewaySession, id uint64) {
		handleCharacterRPC(s, d2rHeader{method: charUse, body: pbVarint(1, id)})
	}
	check(second, first)
	use(b, first)
	use(a, other)
	check(second, first)
	if accountCharacters(a.subject)[0].ID != first {
		t.Fatal("listing reordered storage")
	}
	use(a, first)
	resetCharacters()
	if !loadCharacters() {
		t.Fatal("reload")
	}
	check(first, second)
	if !preferCharacter(a.subject, second, false) || !updateCharacterProgress(a.subject, second, &charSnapshot{Level: 2, HP: 40}, 0) {
		t.Fatal("game checkpoint")
	}
	resetCharacters()
	if !loadCharacters() {
		t.Fatal("reload game selection")
	}
	check(second, first)
	dead, _ := addCharacter(a.subject, d2rCharacter{Name: "Fallen", Flags: 12})
	use(a, dead.ID)
	check(second, first, dead.ID)
	removeCharacter(a.subject, second)
	check(first, dead.ID)
}

func TestRosterPreferencePostgres(t *testing.T) {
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
	if _, err = st.pool.Exec(ctx, charSchema); err != nil {
		t.Fatal(err)
	}
	if _, err = st.pool.Exec(ctx, "TRUNCATE d2r_characters, d2r_char_state, d2r_shared_stash"); err != nil {
		t.Fatal(err)
	}
	rewardsDB = st
	defer func() { rewardsDB = nil; resetCharacters() }()
	checkRosterPreference(t)
	roster := characterList("one")
	if len(roster) != 2 {
		t.Fatal("missing characters")
	}
	third, _ := addCharacter("one", d2rCharacter{Name: "Newest"})
	if _, err = st.pool.Exec(ctx, "DELETE FROM d2r_characters WHERE id=$1", int64(roster[0].ID)); err != nil {
		t.Fatal(err)
	}
	if preferCharacter("one", roster[0].ID, true) || characterList("one")[0].ID != third.ID {
		t.Fatal("failed selection changed preference")
	}
}

func TestDuplicateHeroLabels(t *testing.T) {
	t.Setenv("BATTLENET_CHARACTER_STORE", t.TempDir()+"/characters.json")
	resetCharacters()
	t.Cleanup(resetCharacters)
	names := []string{"Kord", "Kord", "KORD-2", "kord", "abcdefghijkléro", "abcdefghijkléro", "abcdefghijklmno", "abcdefghijklmno"}
	labels := []string{"Kord", "Kord-3", "KORD-2", "kord-4", "abcdefghijkléro", "abcdefghijkl-2", "abcdefghijklmno", "abcdefghijklm-2"}
	for _, name := range names {
		addCharacter("one", d2rCharacter{Name: name})
	}
	addCharacter("two", d2rCharacter{Name: "Kord"})
	for _, id := range []uint64{2, 4, 1} {
		if !preferCharacter("one", id, true) {
			t.Fatal("select")
		}
		body, _ := handleCharacterRPC(&gatewaySession{subject: "one"}, d2rHeader{method: charReadList})
		rows := repeatedField(t, body, 2)
		if len(rows) != len(names) {
			t.Fatal("missing summaries")
		}
		for i, row := range rows {
			v, b := decodeTestFields(t, row)
			if i == 0 && v[1] != id {
				t.Fatal("wrong selection")
			}
			if got := string(b[2]); got != labels[v[1]-1] {
				t.Fatalf("id %d got %q", v[1], got)
			}
		}
	}
	resetCharacters()
	loadCharacters()
	for i, c := range accountCharacters("one") {
		if c.Name != names[i] {
			t.Fatal("stored name changed")
		}
	}
	if characterList("two")[0].Name != "Kord" {
		t.Fatal("cross-account label")
	}
}

func TestStarterSeasonAndConversion(t *testing.T) {
	seedJoinRoster(t)
	defer resetCharacters()
	t.Setenv("BATTLENET_D2_STARTING_EQUIPMENT", "")
	t.Setenv("BATTLENET_D2_SEASON", "11")
	session := &gatewaySession{subject: "season"}
	body := append(pbBytes(1, []byte("Hero")), pbVarint(2, 4)...)
	body = append(body, pbVarint(3, 0x44)...)
	body = append(body, pbVarint(4, 1)...)
	resp, _ := handleCharacterRPC(session, d2rHeader{method: charCreate, body: body})
	fields, _ := decodeTestFields(t, resp)
	id := fields[1]
	j := newPendingJoin(session.subject, id, 555, 0)
	if j.edition != 1 || j.ladder != 1 || j.char.runtimeFlags() != 0x44 || len(j.char.Items) != 8 || len(rankedLadderEntries("d2r~seasonid-11")) != 1 {
		t.Fatal("missing Classic Hardcore Ladder inventory or season")
	}
	// A player can empty the inventory before leaving the season.
	empty := []d2rSavedItem{}
	if !saveCharacterSnapshot(session.subject, id, nil, 0, &empty, nil, 0) {
		t.Fatal("save empty inventory")
	}
	t.Setenv("BATTLENET_D2_SEASON", "12")
	if !convertCharacterToExpansion(session.subject, id) {
		t.Fatal("convert")
	}
	resetCharacters()
	if !loadCharacters() {
		t.Fatal("reload")
	}
	j = newPendingJoin(session.subject, id, 555, 0)
	if j.edition != 2 || j.ladder != 0 || j.char.runtimeFlags() != 0x24 || !j.char.StarterReceived || len(j.char.Items) != 0 || len(rankedLadderEntries("d2r~seasonid-12")) != 0 {
		t.Fatal("conversion or season rollover changed the grant or active mode")
	}
	startProgressGame(t, j.char)
	if !engineLoadState(555, 1, j.char.Items, nil) {
		t.Fatal("load converted inventory")
	}
	engineTickAll(555)
	if items, _, ok := engineQueryState(555, 1); !ok || len(items) != 0 {
		t.Fatal("starter kit or tome was granted twice")
	}
}
