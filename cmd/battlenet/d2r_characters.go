package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
)

// Character service (init 0x16c31d4). The client creates a character and then
// asks for its list; until both are answered with real bodies the character
// screen stays empty.
const (
	characterHash      = uint32(0x607fd196)
	charCreate         = uint32(0x043afeb5)
	charDelete         = uint32(0xa1d52098)
	charReadList       = uint32(0x47821811)
	charUse            = uint32(0x6a706ac6)
	charConvert        = uint32(0xb0a7dad2)
	gameManagementHash = uint32(0x110f2741)
	gameGetSitePings   = uint32(0xbb6dcaa4)
)

// A character as the title sends it: CreateCharacterRequest is
// {1 string name, 2 varint class, 3 varint flags, 4 varint kind} — read off
// the wire. A classic create sent 0a07 "Hansolo" 10 04 18 00 (no field 4);
// an expansion create sent 0a07 "Hansolo" 10 04 18 00 20 02 (field 4 = 2).
// Switch 1.0.35.0 also sends explicit Classic (field 4 = 1).
//
// Gameplay progression fields (Strength..Waypoints) are persisted in Postgres
// d2r_characters JSONB alongside the roster metadata; zero values default to
// classic class starting stats via withDefaults() so existing rows remain
// backwards-compatible.
type d2rCharacter struct {
	RosterRank uint64      `json:"roster_rank,omitempty"`
	CreatedMS  uint64      `json:"created_ms,omitempty"`
	WeaponSets *weaponSets `json:"weapon_sets,omitempty"`
	Season     uint64      `json:"season,omitempty"`
	Name       string
	Class      uint64
	Flags      uint64
	Field4     uint64
	ID         uint64
	Level      uint64

	Strength         uint16      `json:"strength,omitempty"`
	Dexterity        uint16      `json:"dexterity,omitempty"`
	Vitality         uint16      `json:"vitality,omitempty"`
	Energy           uint16      `json:"energy,omitempty"`
	HP               uint32      `json:"hp,omitempty"`
	MaxHP            uint32      `json:"max_hp,omitempty"`
	Mana             uint32      `json:"mana,omitempty"`
	MaxMana          uint32      `json:"max_mana,omitempty"`
	Stamina          uint32      `json:"stamina,omitempty"`
	MaxStamina       uint32      `json:"max_stamina,omitempty"`
	Gold             uint32      `json:"gold,omitempty"`
	StashGold        uint32      `json:"stash_gold,omitempty"`
	XP               uint32      `json:"xp,omitempty"`
	StatPts          uint16      `json:"stat_pts,omitempty"`
	SkillPts         uint16      `json:"skill_pts,omitempty"`
	CurrentAct       byte        `json:"current_act,omitempty"`
	Progression      uint64      `json:"progression,omitempty"` // 5-bit act/difficulty progression (charflags >> 8)
	QuestStages      [3][48]byte `json:"questStages,omitempty"`
	anyaRewards      byte
	activeDifficulty byte
	HigherActs       [2]byte          `json:"higherActs,omitempty"`
	HigherQuests     [2][96]byte      `json:"higherQuests,omitempty"`
	HigherWaypoints  [2][12]byte      `json:"higherWaypoints,omitempty"`
	Quests           [96]byte         `json:"quests,omitempty"`
	Waypoints        [12]byte         `json:"waypoints,omitempty"`
	Skills           map[uint16]uint8 `json:"skills,omitempty"`
	StarterReceived  bool             `json:"starter_received,omitempty"`
	Items            []d2rSavedItem   `json:"items,omitempty"`
	Merc             *d2rMerc         `json:"merc,omitempty"`
	NSAID            string           `json:"nsa_id,omitempty"`
}

// Items are always stored in active and reserve slots. Keep the UI label
// and skill selections in the same checkpoint as those slots.
type weaponSets struct {
	Alternate                 bool
	ActiveLeft, ActiveRight   uint16
	ReserveLeft, ReserveRight uint16
}

// Socket contents are ordered. Jewels retain their affix rolls and level requirements.
type socketFiller struct {
	Code                   string `json:"code,omitempty"`
	Quality                uint8  `json:"quality,omitempty"`
	ItemLevel              uint8  `json:"ilvl,omitempty"`
	ItemSeed               uint32 `json:"seed,omitempty"`
	Prefix, Suffix, Unique uint16
	Modifiers              [8]uint16
}

// d2rSavedItem persists one owned item in Inventory (Container=0), Equipped
// (1, BodyLoc=1..12), Belt (2), Cube (3), Personal Stash (4), or hireling
// equipment (5). Account tabs use 6..8. Previous tabs use 9..11 only in the engine.
type d2rSavedItem struct {
	Container    uint8    `json:"container"`
	BodyLoc      uint8    `json:"body_loc,omitempty"`
	X            uint8    `json:"x"`
	Y            uint8    `json:"y"`
	Code         string   `json:"code"`
	Quantity     int32    `json:"quantity,omitempty"`
	Quality      uint8    `json:"quality,omitempty"`
	ItemLevel    uint8    `json:"ilvl,omitempty"`
	PrefixID     uint16   `json:"prefix_id,omitempty"`
	SuffixID     uint16   `json:"suffix_id,omitempty"`
	UniqueID     uint16   `json:"unique_id,omitempty"`
	SetID        uint16   `json:"set_id,omitempty"`
	CraftRecipe  uint16   `json:"craftRecipe,omitempty"`
	LevelPenalty uint8    `json:"levelPenalty,omitempty"`
	ChargeUses   [8]uint8 `json:"charge_uses,omitzero"`
	Recharged    bool     `json:"recharged,omitempty"`
	// Packed skill IDs and ranks on eligible equipment.
	StaffMods [3]uint16 `json:"staff_mods,omitzero"`
	// Three rare prefixes, three suffixes, both name IDs, automagic, superior and low-quality IDs.
	Modifiers    [11]uint16      `json:"modifiers,omitempty"`
	Runeword     uint16          `json:"runeword,omitempty"`
	Personalized string          `json:"personalized,omitempty"`
	Fillers      [6]socketFiller `json:"fillers,omitzero"`
	Sockets      uint8           `json:"sockets,omitempty"`
	Ethereal     bool            `json:"ethereal,omitempty"`
	Wear         uint8           `json:"wear,omitempty"`
	ItemSeed     uint32          `json:"item_seed,omitempty"`
}

// d2rMerc persists a character's hired mercenary across sessions.
type d2rMerc struct {
	Profile uint8  `json:"profile,omitempty"` // 1..30 Expansion, 31..60 Classic, 0 legacy
	Kind    uint16 `json:"kind"`
	HireID  uint16 `json:"hire_id"`
	NameID  uint16 `json:"name_id"`
	Seed    uint32 `json:"seed"`
	Level   uint8  `json:"level"`
	XP      uint32 `json:"xp,omitempty"`
	Alive   bool   `json:"alive"`
}

type d2rLadderChar struct {
	Subject string
	Char    d2rCharacter
}

// classStartingTable holds classic starting stats: str, dex, vit, energy, life,
// mana, stamina per class (Amazon, Sorceress, Necromancer, Paladin, Barbarian,
// Druid, Assassin).
var classStartingTable = [7][7]uint16{
	{20, 25, 20, 15, 50, 15, 84},
	{10, 25, 10, 35, 40, 35, 74},
	{15, 25, 15, 25, 45, 25, 79},
	{25, 20, 25, 15, 55, 15, 89},
	{30, 20, 25, 10, 55, 10, 92},
	{15, 20, 25, 20, 55, 20, 84},
	{20, 20, 20, 25, 50, 25, 95},
}

// Keep the one-use PostgreSQL trial restricted to its original mode.
func (c d2rCharacter) standardExpansionStart() bool {
	return c.Flags == 0 && c.Field4 == 2
}

// Use creation flags, before any season rollover or Classic conversion.
// Hardcore and Ladder change game rules but use the same starting gear.
func (c d2rCharacter) supportsStartingKit() bool {
	if c.Flags&^0x44 != 0 {
		return false
	}
	switch c.Field4 {
	case 0, 1:
		return c.Class < 5 // Classic excludes Druid and Assassin.
	case 2:
		return c.Class < uint64(len(classStartingTable))
	default:
		return false
	}
}

// Use CharStats item rows in class order, skipping the Expansion separator.
// Create the full kit in the same write as the hero. An empty inventory on a
// returning hero must never trigger another grant.
func classStartingItems(class uint64) []d2rSavedItem {
	weapons := [...]string{"jav", "sst", "wnd", "ssd", "hax", "clb", "ktr"}
	if class >= uint64(len(weapons)) {
		return nil
	}
	items := make([]d2rSavedItem, 0, 8)
	add := func(code string, container, loc, x, y uint8) {
		items = append(items, d2rSavedItem{Code: code, Container: container, BodyLoc: loc, X: x, Y: y, Quantity: 1, Quality: 2, ItemLevel: 1})
	}
	add(weapons[class], 1, 4, 0, 0)
	// CharStats StartSkill belongs to the weapon, not the hero's learned skills.
	switch class {
	case 0:
		items[0].Quantity = 60 // Weapons.txt spawnstack
	case 1:
		items[0].StaffMods[0] = 1<<9 | 36 // Fire Bolt
	case 2:
		items[0].StaffMods[0] = 1<<9 | 70 // Raise Skeleton
	}
	if class != 1 && class != 2 {
		add("buc", 1, 5, 0, 0)
	}
	for x := range uint8(4) {
		add("hp1", 2, 0, x, 0)
	}
	add("tsc", 0, 0, 9, 3)
	add("isc", 0, 0, 9, 2)
	return items
}

// withDefaults returns a copy of c with any uninitialized RPG stats populated
// from the class starting table and town waypoint unlocked.
func (c d2rCharacter) withDefaults() d2rCharacter {
	row := classStartingTable[4]
	if c.Class < uint64(len(classStartingTable)) {
		row = classStartingTable[c.Class]
	}
	if c.Level == 0 {
		c.Level = 1
	}
	if c.Strength == 0 {
		c.Strength = row[0]
	}
	if c.Dexterity == 0 {
		c.Dexterity = row[1]
	}
	if c.Vitality == 0 {
		c.Vitality = row[2]
	}
	if c.Energy == 0 {
		c.Energy = row[3]
	}
	if c.MaxHP == 0 {
		c.MaxHP = uint32(row[4])
	}
	if c.fallen() {
		c.HP = 0
	} else if c.HP == 0 || c.HP > c.MaxHP {
		c.HP = c.MaxHP
	}
	// A saved maximum distinguishes an empty pool from an uninitialized one.
	if c.MaxMana == 0 {
		c.MaxMana = uint32(row[5])
		if c.Mana == 0 {
			c.Mana = c.MaxMana
		}
	}
	if c.Mana > c.MaxMana {
		c.Mana = c.MaxMana
	}
	if c.MaxStamina == 0 {
		c.MaxStamina = uint32(row[6])
		if c.Stamina == 0 {
			c.Stamina = c.MaxStamina
		}
	}
	if c.Stamina > c.MaxStamina {
		c.Stamina = c.MaxStamina
	}
	if c.Waypoints[0] == 0 && c.Waypoints[1] == 0 {
		// Classic D2 waypoint menu header (0x02, 0x01) + Rogue Encampment bit.
		c.Waypoints[0] = 0x02
		c.Waypoints[1] = 0x01
		c.Waypoints[2] |= 0x01
	}
	discoverWaypoint(&c.Waypoints, townLevelForAct(c.CurrentAct))
	for act, slot := range []int{7, 15, 23, 28} {
		if c.Quests[slot*2]&1 != 0 {
			discoverWaypoint(&c.Waypoints, townLevelForAct(byte(act+1)))
		}
	}
	return c
}

// actForLevel returns the 0-based Diablo II Act index (0..4) for a Levels.txt ID.
func actForLevel(levelID uint16) byte {
	switch {
	case levelID >= 109:
		return 4
	case levelID >= 103:
		return 3
	case levelID >= 75:
		return 2
	case levelID >= 40:
		return 1
	default:
		return 0
	}
}

// One roster per account, mirrored to disk. It began as process memory with a
// note to persist it "when a second account exists"; what actually forced the
// persistence was deploys -- every service restart wiped the character and the
// player had to make a new one before they could test anything.
//
// Rosters are keyed by the battlenet subject the D2R-services session proved in
// AuthSession (d2rTokenSubject: the signed LoginResponse field 2 handed back),
// never by address. Every console reaches us through Traefik, so two players
// on one LAN, or two emulator instances on one PC, arrive from the same
// address; until v0.2.0 there was a single roster for the whole box and a
// second account saw (and could play or delete) the first one's characters.
// Character IDs stay unique across the box (one counter) because GameJoin
// names a character by ID alone.
//
// PostgreSQL updates are scoped to one owner and character. The local
// file store replaces one JSON document containing all rosters.
var (
	charMu      sync.Mutex
	charRosters        = map[string][]d2rCharacter{} // battlenet subject -> roster
	charNext    uint64 = 1
	// charUnowned holds a v0.2.0 store's single roster until an owner is
	// named (BATTLENET_CHARACTER_LEGACY_OWNER). It is kept on disk and served
	// to nobody: guessing the owner is how the leak happened in the first place.
	charUnowned []d2rCharacter
)

func charStorePath() string {
	return env("BATTLENET_CHARACTER_STORE", "/var/lib/battlenet/characters.json")
}

type charStore struct {
	Shared map[string]map[string]stashData `json:"shared,omitempty"`
	Next   uint64                          `json:"next_id"`
	// Characters is the v0.2.0 box-wide roster. Read for migration; written
	// back only while it still has no owner.
	Characters []d2rCharacter            `json:"characters,omitempty"`
	Accounts   map[string][]d2rCharacter `json:"accounts"`
}

// loadCharacters restores the rosters at startup. A missing file is the normal
// first run, not an error.
func loadCharacters() bool {
	path := charStorePath()
	if rewardsDB != nil {
		charMu.Lock()
		defer charMu.Unlock()
		if err := loadCharactersDB(path); err != nil {
			log.Fatalf("CHARACTERS: Postgres store: %v", err)
		}
		charRosterLegacyOwnerLocked()
		log.Printf("CHARACTERS: restored %d account roster(s), %d character(s) from Postgres", len(charRosters), countCharactersLocked())
		return true
	}
	blob, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("CHARACTERS: reading %s: %v", path, err)
			return false
		}
		// First run. Write the empty store now rather than at the first
		// character creation: the volume was once mounted unwritable by the
		// container user and the only sign was one line in the log at create
		// time, by which point the player had already lost the character.
		if entries, e := os.ReadDir(inventoryDir()); len(entries) > 0 || (e != nil && !os.IsNotExist(e)) {
			log.Printf("CHARACTERS: missing roster with pending inventory directory %s", inventoryDir())
			return false
		}
		charMu.Lock()
		defer charMu.Unlock()
		return saveCharactersLocked()
	}
	var st charStore
	if err := json.Unmarshal(blob, &st); err != nil {
		log.Printf("CHARACTERS: parsing %s: %v", path, err)
		return false
	}

	charMu.Lock()
	defer charMu.Unlock()
	sharedTabs = st.Shared
	if sharedTabs == nil {
		sharedTabs = map[string]map[string]stashData{}
	}
	charRosters = st.Accounts
	if charRosters == nil {
		charRosters = map[string][]d2rCharacter{}
	}
	charUnowned = st.Characters
	charNext = st.Next
	if charNext == 0 {
		charNext = 1
	}
	charRosterLegacyOwnerLocked()
	log.Printf("CHARACTERS: restored %d account roster(s), %d character(s) from %s", len(charRosters), countCharactersLocked(), path)
	return true
}

// charRosterLegacyOwnerLocked hands unowned legacy characters to BATTLENET_CHARACTER_LEGACY_OWNER.
func charRosterLegacyOwnerLocked() {
	if len(charUnowned) == 0 {
		return
	}
	if owner := strings.TrimSpace(os.Getenv("BATTLENET_CHARACTER_LEGACY_OWNER")); owner != "" {
		if rewardsDB != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := rewardsDB.pool.Exec(ctx, `UPDATE d2r_characters SET subject=$1, updated_at=now() WHERE subject=''`, owner); err != nil {
				log.Printf("CHARACTERS: assigning legacy characters: %v", err)
				return
			}
		}
		charRosters[owner] = append(charRosters[owner], charUnowned...)
		log.Printf("CHARACTERS: assigned %d legacy character(s) to BATTLENET_CHARACTER_LEGACY_OWNER", len(charUnowned))
		charUnowned = nil
		if rewardsDB == nil {
			saveCharactersLocked()
		}
	} else {
		log.Printf("CHARACTERS: %d legacy character(s) from the shared roster have no owner and are served to nobody; set BATTLENET_CHARACTER_LEGACY_OWNER to the owner's battlenet subject to restore them", len(charUnowned))
	}
}

// countCharactersLocked counts every owned character. Call with charMu held.
func countCharactersLocked() int {
	n := 0
	for _, r := range charRosters {
		n += len(r)
	}
	return n
}

// saveCharactersLocked writes the rosters. Call with charMu held. Writes to a
// temporary file and renames, so a crash mid-write cannot leave a half-written
// store in place of a good one.
func saveCharactersLocked() bool {
	path := charStorePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Printf("CHARACTERS: creating %s: %v", filepath.Dir(path), err)
		return false
	}
	blob, err := json.Marshal(charStore{Next: charNext, Characters: charUnowned, Accounts: charRosters, Shared: sharedTabs})
	if err != nil {
		log.Printf("CHARACTERS: encoding rosters: %v", err)
		return false
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, blob, 0o600); err != nil {
		log.Printf("CHARACTERS: writing %s: %v", tmp, err)
		return false
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Printf("CHARACTERS: renaming onto %s: %v", path, err)
		return false
	}
	log.Printf("CHARACTERS: saved %d character(s) in %d account roster(s) to %s", countCharactersLocked(), len(charRosters), path)
	return true
}

// accountCharacters returns a copy of one account's roster.
func accountCharacters(subject string) []d2rCharacter {
	charMu.Lock()
	defer charMu.Unlock()
	return append([]d2rCharacter(nil), charRosters[subject]...)
}

// The Switch menu groups heroes by name even when their IDs differ.
// Label only the response copy, in creation order before sorting by rank.
// Reserve every real name first, including names with a numeric suffix.
func labelDuplicateHeroes(roster []d2rCharacter) {
	if len(roster) < 2 {
		return
	}
	used := make(map[string]bool, len(roster))
	for _, c := range roster {
		used[strings.ToLower(c.Name)] = true
	}
	next := make(map[string]int, len(roster))
	for i, c := range roster {
		key := strings.ToLower(c.Name)
		if next[key] == 0 {
			next[key] = 2
			continue
		}
		for {
			suffix := "-" + strconv.Itoa(next[key])
			next[key]++
			base := c.Name
			for len(base)+len(suffix) > 15 && len(base) > 0 {
				_, n := utf8.DecodeLastRuneInString(base)
				base = base[:len(base)-n]
			}
			label := base + suffix
			folded := strings.ToLower(label)
			if !used[folded] {
				used[folded] = true
				roster[i].Name = label
				break
			}
		}
	}
}

// Keep storage order stable for imports and checkpoints. Only order the
// detached response. Legacy saves tie at zero until selected.
func characterList(subject string) []d2rCharacter {
	roster := accountCharacters(subject)
	labelDuplicateHeroes(roster)
	slices.SortStableFunc(roster, func(a, b d2rCharacter) int {
		if a.fallen() != b.fallen() {
			if a.fallen() {
				return 1
			}
			return -1
		}
		return cmp.Compare(b.RosterRank, a.RosterRank)
	})
	return roster
}

// Sequence numbers are local to the account, even for simultaneous creates.
func highestRosterRank(roster []d2rCharacter) uint64 {
	var rank uint64
	for _, c := range roster {
		rank = max(rank, c.RosterRank)
	}
	return rank
}

// Game admission records the preference in memory for the next checkpoint.
// Explicit UseCharacter requests may have no game to checkpoint it.
func preferCharacter(subject string, id uint64, persist bool) bool {
	if subject == "" || id == 0 {
		return false
	}
	charMu.Lock()
	defer charMu.Unlock()
	roster := charRosters[subject]
	for i, c := range roster {
		if c.ID != id || c.fallen() {
			continue
		}
		rank := highestRosterRank(roster)
		if c.RosterRank == 0 || c.RosterRank != rank {
			c.RosterRank = rank + 1
		}
		if persist {
			return commitRosterLocked(subject, i, c, nil)
		}
		roster[i].RosterRank = c.RosterRank
		return true
	}
	return false
}

// addCharacter stores a new character on its owner's roster, handing out the
// box-wide ID. It returns the stored character and that roster's size.
func addCharacter(subject string, c d2rCharacter) (d2rCharacter, int) {
	charMu.Lock()
	defer charMu.Unlock()
	c.ID = charNext
	c.RosterRank = highestRosterRank(charRosters[subject]) + 1
	c.CreatedMS = uint64(now().UnixMilli())
	if c.Flags&0x40 != 0 {
		c.Season = currentLadderSeason()
	}
	c.Level = 1 // a fresh character; the title never tells us a level
	if c.NSAID == "" {
		c.NSAID = subjectNSAIDs[subject]
	}
	c = c.withDefaults()
	if rewardsDB != nil {
		if err := insertCharacterDB(subject, &c); err != nil {
			log.Printf("CHARACTERS: create id=%d failed: %v", c.ID, err)
			return d2rCharacter{}, len(charRosters[subject])
		}
	}
	charNext++
	old := charRosters[subject]
	charRosters[subject] = append(old, c)
	if rewardsDB == nil && !saveCharactersLocked() {
		charNext--
		charRosters[subject] = old
		return d2rCharacter{}, len(old)
	}
	return c, len(charRosters[subject])
}

var subjectNSAIDs = map[string]string{} // battlenet subject -> 64-bit hex Nintendo BAAS/NSA id

// recordSubjectNSAID extracts the Switch BAAS hex subject ("sub") from a
// verified id_token, caches it for the battlenet subject, and backfills any
// existing characters on that roster so the Ladder UI resolves the real
// platform display name.
func recordSubjectNSAID(subject, idToken string) {
	if subject == "" || idToken == "" {
		return
	}
	nsaID, err := switchSubjectFromToken(idToken)
	if err != nil || nsaID == "" {
		return
	}
	charMu.Lock()
	defer charMu.Unlock()
	subjectNSAIDs[subject] = nsaID
	roster := charRosters[subject]
	changed := false
	original := append([]d2rCharacter(nil), roster...)
	for i := range roster {
		if roster[i].NSAID != nsaID {
			old := roster[i].NSAID
			roster[i].NSAID = nsaID
			if rewardsDB != nil && !saveCharacterLocked(subject, roster[i]) {
				roster[i].NSAID = old
				continue
			}
			changed = true
		}
	}
	if changed && rewardsDB == nil && !saveCharactersLocked() {
		copy(roster, original)
	}
}

func lookupSubjectNSAID(subject string) string {
	charMu.Lock()
	defer charMu.Unlock()
	return subjectNSAIDs[subject]
}

func (c d2rCharacter) fallen() bool { return c.Flags&0x0c == 0x0c }

// Keep objective completion durable. While the item service is unclaimed,
// expose RewardPending instead of RewardGranted to the client.
func (c *d2rCharacter) clientQuests() [96]byte {
	q := c.Quests
	for _, slot := range [...]int{3, 35, 38} {
		if q[slot*2]&1 != 0 && c.QuestStages[c.activeDifficulty][slot]&128 == 0 {
			q[slot*2] = q[slot*2]&^1 | 2
		}
	}
	return q
}

// Keep Normal in the original fields for existing rosters.
func (c d2rCharacter) forDifficulty(d byte) d2rCharacter {
	c.activeDifficulty = d
	c.anyaRewards = 0
	for diff, q := range [3][96]byte{c.Quests, c.HigherQuests[0], c.HigherQuests[1]} {
		// Earlier saves received the resistance bonus at rescue. New
		// rescues mark the scroll pending (8) until consumed (16).
		if c.QuestStages[diff][37]&(8|16) != 8 {
			c.anyaRewards += q[37*2] & 1
		}
	}
	if d == 1 || d == 2 {
		c.Quests = c.HigherQuests[d-1]
		c.Waypoints = c.HigherWaypoints[d-1]
		c.CurrentAct = c.HigherActs[d-1]
	}
	return c.withDefaults()
}

// runtimeFlags are the character flags as the client holds them at runtime:
// the create request's field 3, plus expansion (0x20) when field 4 is 2, plus
// the 5-bit progression counter in bits 8..12. The Game List request carries
// these (field 4), so lobby filters compare them.
func (c d2rCharacter) runtimeFlags() uint64 {
	flags := c.Flags
	// Preserve the saved season and flags. Only active-season heroes
	// advertise Ladder mode, join Ladder games or unlock its recipes.
	if flags&0x40 != 0 && max(c.Season, 1) != currentLadderSeason() {
		flags &^= 0x40
	}
	if c.Field4 == 2 {
		flags |= 0x20
	}
	if c.Progression > 0 {
		p := c.Progression
		if p > 0x1f {
			p = 0x1f
		}
		flags |= p << 8
	}
	return flags
}

// updateCharacterProgress merges a live engine snapshot (and optional act
// progression floor) into the account's persisted character row.
func updateCharacterProgress(subject string, id uint64, snap *charSnapshot, minProgression uint64) bool {
	return saveCharacterSnapshot(subject, id, snap, minProgression, nil, nil, 0)
}

// A nil items pointer means a progress-only update. An empty inventory is authoritative.
func saveCharacterSnapshot(subject string, id uint64, snap *charSnapshot, minProgression uint64, items *[]d2rSavedItem, merc *d2rMerc, difficulty byte) bool {
	return commitCharacterState(subject, id, snap, minProgression, items, merc, difficulty, nil, nil)
}

func commitCharacterState(subject string, id uint64, snap *charSnapshot, minProgression uint64, items *[]d2rSavedItem, merc *d2rMerc, difficulty byte, quests *[96]byte, writes []stashWrite) bool {
	return commitWithDrop(subject, id, snap, minProgression, items, merc, difficulty, quests, writes, nil)
}

func commitWithDrop(subject string, id uint64, snap *charSnapshot, minProgression uint64, items *[]d2rSavedItem, merc *d2rMerc, difficulty byte, quests *[96]byte, writes []stashWrite, before *pendingInventory) bool {
	if subject == "" || id == 0 {
		return false
	}
	charMu.Lock()
	defer charMu.Unlock()
	roster := charRosters[subject]
	for i := range roster {
		if roster[i].ID != id {
			continue
		}
		c := roster[i].withDefaults()
		// Points from the tome may already be spent on attributes. Defer
		// partial writes until the inventory and reward commit together.
		if items == nil && snap != nil && difficulty <= 2 && snap.Stages[17]&4 != 0 && c.QuestStages[difficulty][17]&4 == 0 {
			if c.Flags&4 != 0 && snap.Level > 0 && snap.HP == 0 {
				c.HP = 0
				c.Flags |= 8
				return commitRosterLocked(subject, i, c, nil)
			}
			return false
		}
		if snap != nil {
			if snap.Level > 0 {
				c.Level = snap.Level
			}
			if snap.Strength > 0 {
				c.Strength = snap.Strength
			}
			if snap.Dexterity > 0 {
				c.Dexterity = snap.Dexterity
			}
			if snap.Vitality > 0 {
				c.Vitality = snap.Vitality
			}
			if snap.Energy > 0 {
				c.Energy = snap.Energy
			}
			if snap.MaxHP > 0 {
				// Keep the Potion of Life bonus paired with its removal. A
				// progress-only save can still record level and vitality gains.
				c.MaxHP, c.HP = snap.MaxHP, snap.HP
				if items == nil && difficulty <= 2 && snap.Stages[20]&16 != 0 && c.QuestStages[difficulty][20]&16 == 0 {
					c.MaxHP = max(21, c.MaxHP) - 20
					if c.HP > 0 {
						c.HP = min(c.MaxHP, max(21, c.HP)-20)
					}
				}
				if c.Flags&4 != 0 && snap.HP == 0 && snap.Level > 0 {
					c.Flags |= 8
				}
				if c.fallen() {
					c.HP = 0
				}
			}
			if snap.MaxMana > 0 {
				c.MaxMana = snap.MaxMana
				c.Mana = snap.Mana
			}
			if snap.MaxStamina > 0 {
				c.MaxStamina = snap.MaxStamina
				c.Stamina = snap.Stamina
			}
			if snap.Level != 0 {
				// A progress-only save cannot commit one half of a shared transfer.
				if snap.SharedGold == nil || len(writes) > 0 {
					c.Gold = snap.Gold
					if snap.HasStashGold {
						c.StashGold = snap.StashGold
					}
				}
				c.XP = snap.XP
				c.StatPts = snap.StatPts
				// A failed inventory save can leave the book on disk. Keep
				// the point and any ranks bought with it in the same commit.
				if items != nil || c.canSaveBookSkills(difficulty, snap.Stages[9]) {
					c.SkillPts = snap.SkillPts
					if snap.Skills != nil {
						c.Skills = maps.Clone(snap.Skills)
					}
				}
			}
			if snap.CurrentAct <= 4 {
				if difficulty == 0 {
					c.CurrentAct = snap.CurrentAct
				} else if difficulty <= 2 {
					c.HigherActs[difficulty-1] = snap.CurrentAct
				}
			}
		}
		if quests != nil {
			if difficulty > 2 {
				return false
			}
			dest := &c.Quests
			if difficulty != 0 {
				dest = &c.HigherQuests[difficulty-1]
			}
			for i, flags := range quests {
				dest[i] |= flags
			}
		}
		if items != nil {
			if snap != nil && snap.WeaponSets != nil {
				c.WeaponSets = snap.WeaponSets
			}
			if snap != nil && difficulty <= 2 {
				dest := &c.Quests
				if difficulty > 0 {
					dest = &c.HigherQuests[difficulty-1]
				}
				for slot, bits := range snap.Stages {
					c.QuestStages[difficulty][slot] |= bits
					dest[slot*2] |= (snap.Completed[slot/8] >> uint(slot%8)) & 1
				}
			}
			c.StarterReceived = true
			c.Items = append([]d2rSavedItem(nil), (*items)...)
			c.Merc = nil
			if merc != nil && merc.Kind != 0 {
				cp := *merc
				c.Merc = &cp
			}
		}
		if minProgression > c.Progression {
			c.Progression = minProgression
		}
		if before != nil {
			if err := journalDrop(subject, c, before); err != nil {
				log.Printf("D2GS: cannot protect drop character=%d: %v", id, err)
				return false
			}
		}
		return commitRosterLocked(subject, i, c, writes)
	}
	return false
}

// markActClearedQuests sets the classic Diablo II Act-boss completion and
// next-Act travel bits in a 96-byte quest buffer so Waypoint & Quest Log tabs
// for unlocked Acts II-V appear on the client.
func markActClearedQuests(q *[96]byte, actCleared uint32) {
	// 48 u16 quest slots; low bit 0x01 marks completed / travelled.
	switch {
	case actCleared >= 1:
		q[6*2] |= 0x01 // Act I Q6 (Andariel)
		q[7*2] |= 0x01 // Able to go to Act II
	}
	if actCleared >= 2 {
		q[14*2] |= 0x01 // Act II Q6 (Duriel)
		q[15*2] |= 0x01 // Able to go to Act III
	}
	if actCleared >= 3 {
		q[22*2] |= 0x01 // Act III Q6 (Mephisto)
		q[23*2] |= 0x01 // Able to go to Act IV
	}
	if actCleared >= 4 {
		q[26*2] |= 0x01 // Terror's End
		q[28*2] |= 0x01 // Able to go to Act V
	}
	if actCleared >= 5 {
		q[40*2] |= 0x01 // Act V Q6 (Baal)
	}
}

func (c *d2rCharacter) canSaveBookSkills(difficulty, bookStage byte) bool {
	return difficulty <= 2 && bookStage&16 == c.QuestStages[difficulty][9]&16
}

// setCharacterSkills persists all allocated skill ranks and remaining skill points.
func setCharacterSkills(subject string, id uint64, skills map[uint16]uint8, skillPts uint16, difficulty, bookStage byte) bool {
	if subject == "" || id == 0 {
		return false
	}
	charMu.Lock()
	defer charMu.Unlock()
	roster := charRosters[subject]
	for i := range roster {
		if roster[i].ID != id {
			continue
		}
		c := roster[i].withDefaults()
		if !c.canSaveBookSkills(difficulty, bookStage) {
			return false
		}
		c.Skills = maps.Clone(skills)
		c.SkillPts = skillPts
		return commitRosterLocked(subject, i, c, nil)
	}
	return false
}

// listAllLadderCharacters returns every character across all accounts that has
// the Ladder flag (0x40) set.
func listAllLadderCharacters() []d2rLadderChar {
	charMu.Lock()
	defer charMu.Unlock()
	var out []d2rLadderChar
	for subj, roster := range charRosters {
		for _, c := range roster {
			if c.Flags&0x40 != 0 {
				out = append(out, d2rLadderChar{Subject: subj, Char: c.withDefaults()})
			}
		}
	}
	return out
}

// updateCharacterQuests persists updated quest flags alongside optional act progression.
func updateCharacterQuests(subject string, id uint64, quests [96]byte, minProgression uint64, difficulty byte) bool {
	if subject == "" || id == 0 {
		return false
	}
	charMu.Lock()
	defer charMu.Unlock()
	roster := charRosters[subject]
	for i := range roster {
		if roster[i].ID != id {
			continue
		}
		c := roster[i].withDefaults()
		if difficulty == 0 {
			c.Quests = quests
		} else if difficulty <= 2 {
			c.HigherQuests[difficulty-1] = quests
		} else {
			return false
		}
		if minProgression > c.Progression {
			c.Progression = minProgression
		}
		return commitRosterLocked(subject, i, c, nil)
	}
	return false
}

// convertCharacterToExpansion flips a Classic character to Expansion (Field4=2)
// and persists the change.
func convertCharacterToExpansion(subject string, id uint64) bool {
	if subject == "" || id == 0 {
		return false
	}
	charMu.Lock()
	defer charMu.Unlock()
	if _, busy := playingCharacters.Load(characterKey{subject, id}); busy {
		return false
	}
	roster := charRosters[subject]
	for i := range roster {
		if roster[i].ID != id {
			continue
		}
		// Preserve the act within each difficulty as the stride grows
		// from four acts to five. An existing expansion save is unchanged.
		original := roster[i]
		if roster[i].actsPerDifficulty() == 4 {
			roster[i].Progression += roster[i].Progression / 4
		}
		roster[i].Field4 = 2
		roster[i].Flags |= 0x20
		if !saveCharacterLocked(subject, roster[i]) {
			roster[i] = original
			return false
		}
		return true
	}
	return false
}

// removeCharacter deletes a character from its owner's roster only: an ID on
// another account's roster is not found.
func removeCharacter(subject string, id uint64) (removed bool, left int) {
	charMu.Lock()
	defer charMu.Unlock()
	if _, busy := playingCharacters.Load(characterKey{subject, id}); busy {
		return false, len(charRosters[subject])
	}
	var kept []d2rCharacter
	for _, c := range charRosters[subject] {
		if c.ID == id {
			removed = true
			continue
		}
		kept = append(kept, c)
	}
	if !removed {
		return false, len(charRosters[subject])
	}
	if rewardsDB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		tag, err := rewardsDB.pool.Exec(ctx, `DELETE FROM d2r_characters WHERE id=$1 AND subject=$2`, int64(id), subject)
		if err != nil || tag.RowsAffected() != 1 {
			log.Printf("CHARACTERS: could not delete id=%d", id)
			return false, len(charRosters[subject])
		}
	}
	previous := charRosters[subject]
	if len(kept) == 0 {
		delete(charRosters, subject)
	} else {
		charRosters[subject] = kept
	}
	if rewardsDB == nil && !saveCharactersLocked() {
		charRosters[subject] = previous
		return false, len(previous)
	}
	return true, len(kept)
}

// findCharacter looks a character up on its owner's roster.
func findCharacter(subject string, id uint64) (d2rCharacter, bool) {
	charMu.Lock()
	defer charMu.Unlock()
	for _, c := range charRosters[subject] {
		if c.ID == id {
			return c, true
		}
	}
	return d2rCharacter{}, false
}

// parseCreateCharacter reads the request the client actually sends.
func parseCreateCharacter(body []byte) (d2rCharacter, bool) {
	var c d2rCharacter
	for len(body) > 0 {
		num, typ, n := protowire.ConsumeTag(body)
		if n < 0 {
			return d2rCharacter{}, false
		}
		body = body[n:]
		switch num {
		case 1:
			v, m := protowire.ConsumeBytes(body)
			if typ != protowire.BytesType || m < 0 || !utf8.Valid(v) {
				return d2rCharacter{}, false
			}
			c.Name = string(v)
			body = body[m:]
		case 2, 3, 4:
			v, m := protowire.ConsumeVarint(body)
			if typ != protowire.VarintType || m < 0 {
				return d2rCharacter{}, false
			}
			switch num {
			case 2:
				c.Class = v
			case 3:
				c.Flags = v
			case 4:
				c.Field4 = v
			}
			body = body[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, body)
			if m < 0 {
				return d2rCharacter{}, false
			}
			body = body[m:]
		}
	}
	return c, c.Name != ""
}

// characterSummary encodes classic.protocol.external.v1.character.CharacterSummary.
// Layout from the LITE parser at text 0x16c0ea0, cross-checked against the
// serializer at 0x16c11f4: field 1 varint (obj+0x38), field 2 length-delimited
// through the bytes helper 0x105bd4c (obj+0x40), field 3 length-delimited
// through the UTF-8-checked string helper 0x105be5c (obj+0x48).
// Field assignment was first narrowed by two live renders:
//
//	field 2 = "Hansolo", field 3 = "Hansolo"  -> the name appeared
//	field 2 = empty,     field 3 = "Hansolo"  -> the name was GONE
//
// The 2026-09-21 consumer trace settled all three fields: field 1 is the
// character ID, field 2 is the name, and field 3 is the character-data string.
// The runtime builder treats field 3 shorter than 51 bytes as a legacy binary
// statstring and otherwise parses JSON containing class, level, flags,
// appearance and progression.
func characterSummary(c d2rCharacter) []byte {
	out := pbVarint(1, c.ID)
	out = append(out, pbBytes(2, []byte(c.Name))...)
	return append(out, pbBytes(3, characterData(c))...)
}

// characterData emits the fixed-offset statstring used by the working online
// character-select path. A live A/B test established that the JSON decoder
// renders metadata but changes the online quick action to New Character and
// loses the Classic/Expansion presentation; the populated legacy decoder
// renders the model and metadata while preserving Play and the badges.
// Research-only formats remain hot-switchable without a server restart.
func characterData(c d2rCharacter) []byte {
	extra := characterJSONExtra()
	if raw, ok := extra["_format"]; ok {
		var format string
		if json.Unmarshal(raw, &format) == nil {
			switch format {
			case "legacy-empty":
				return nil
			case "json":
				delete(extra, "_format")
				return characterJSONData(c, extra)
			}
		}
	}
	return characterLegacyData(c)
}

// characterJSONData retains the alternate >=51-byte decoder as a diagnostic
// surface. It is not the production encoding; select it explicitly with
// {"_format":"json"} in the tune file.
func characterJSONData(c d2rCharacter, extra map[string]json.RawMessage) []byte {
	flags := c.runtimeFlags()
	doc, err := json.Marshal(struct {
		Version    uint64   `json:"version"`
		Appearance []uint64 `json:"appearance"`
		Class      uint64   `json:"class"`
		Level      uint64   `json:"level"`
		CharFlags  uint64   `json:"charflags"`
	}{
		Version:    0,
		Appearance: []uint64{},
		Class:      c.Class,
		Level:      c.Level,
		CharFlags:  flags,
	})
	if err != nil {
		return []byte("{}")
	}
	if len(extra) > 0 {
		var m map[string]any
		if err := json.Unmarshal(doc, &m); err != nil {
			return doc
		}
		for k, v := range extra {
			var val any
			if err := json.Unmarshal(v, &val); err != nil {
				continue
			}
			m[k] = val
		}
		if merged, err := json.Marshal(m); err == nil {
			return merged
		}
	}
	return doc
}

// characterLegacyData builds the fixed-offset character statstring consumed
// when field 3 is shorter than 51 bytes. The offsets come directly from the
// client's legacy branch: appearance 2..12, class+1 at 13, level at 25,
// 7-bit-split charflags at 26/27, and current act at 30. Zero appearance
// components describe an unequipped character while remaining valid UTF-8.
func characterLegacyData(c d2rCharacter) []byte {
	data := make([]byte, 31)
	data[13] = byte(c.Class + 1)
	lvl := c.Level
	if lvl == 0 {
		lvl = 1
	}
	if lvl > 99 {
		lvl = 99
	}
	data[25] = byte(lvl)
	flags := c.runtimeFlags()
	data[26] = byte(flags & 0x7f)
	data[27] = byte((flags >> 7) & 0x7f)
	if c.CurrentAct > 0 && c.CurrentAct <= 4 {
		data[30] = c.CurrentAct
	}
	return data
}

// characterJSONExtra returns optional research overrides for field 3. The
// reserved _format key selects "legacy-empty" or "json"; absent, unknown and
// "legacy" values all keep the production legacy statstring.
//
// This is a probe surface for the playable-marking keys (acts, equipment,
// questRecords and friends are recognized by the client but their shapes are
// not settled, so they are not baked into the code). The file is re-read on
// every ReadCharacterList, which the title re-requests each time the player
// backs out and re-enters the character screen — so each edit takes effect
// with no restart and no dropped session. Fold the settled keys into
// characterData and drop this knob when the remaining probes conclude.
func characterJSONExtra() map[string]json.RawMessage {
	path := env("BATTLENET_CHARACTER_JSON_TUNE", "/var/lib/battlenet/character.json")
	blob, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if len(strings.TrimSpace(string(blob))) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(blob, &m); err != nil {
		log.Printf("CHARACTERS: ignoring invalid %s: %v", path, err)
		return nil
	}
	return m
}

// readCharacterListBody encodes the roster.
//
// ponytail: the carrier is the message whose parser is 0x16c186c —
// {1 varint, 2 repeated CharacterSummary}, element merge `bl 0x16c0ea0`,
// vtable 0x1ec7df8. ReadCharacterListResponse's own block (GetTypeName
// 0x16c2500, parser 0x16c2740) dispatches ONLY field 1, so either 0x16c186c
// is the real response class or the list arrives some other way. Sending both
// shapes at once costs two fields and settles it on the wire: if characters
// appear, 0x16c186c is the response.
func readCharacterListBody(roster []d2rCharacter) []byte {
	out := pbVarint(1, 0)
	for _, c := range roster {
		out = append(out, pbBytes(2, characterSummary(c))...)
	}
	return out
}

// createCharacterBody encodes CreateCharacterResponse. The success adapter
// forwards only field 1, the new character's uint64 ID.
func createCharacterBody(c d2rCharacter) []byte {
	return pbVarint(1, c.ID)
}

// parseDeleteCharacter reads DeleteCharacterRequest. The live client sent
// 08 01 10 00 for character 1: field 1 is the character ID (field 2 carries
// a zero value the server ignores).
func parseDeleteCharacter(body []byte) uint64 {
	for len(body) > 0 {
		num, typ, n := protowire.ConsumeTag(body)
		if n < 0 {
			break
		}
		body = body[n:]
		if num == 1 && typ == protowire.VarintType {
			v, m := protowire.ConsumeVarint(body)
			if m < 0 {
				return 0
			}
			return v
		}
		m := protowire.ConsumeFieldValue(num, typ, body)
		if m < 0 {
			return 0
		}
		body = body[m:]
	}
	return 0
}

// handleCharacterRPC answers the Character service for the session's account.
// Returns false when the method is not ours, so the caller falls back to the
// empty-body answer. A session that never proved an account (no AuthSession,
// or a token that does not verify) has no roster: it reads an empty list and
// cannot create or delete. Character names never reach the log.
func handleCharacterRPC(s *gatewaySession, h d2rHeader) ([]byte, bool) {
	switch h.method {
	case charCreate:
		c, valid := parseCreateCharacter(h.body)
		if !valid {
			return []byte{}, true
		}
		if s.subject == "" {
			log.Printf("D2RSVC %s: CreateCharacter refused: session has no account", s.remote)
			return []byte{}, true
		}
		if c.Class >= uint64(len(classStartingTable)) {
			return []byte{}, true
		}
		mode := os.Getenv("BATTLENET_D2_STARTING_EQUIPMENT")
		if mode == "1" || (mode == "" && c.supportsStartingKit()) {
			c.Items = classStartingItems(c.Class)
			c.StarterReceived = true
		}
		c, count := addCharacter(s.subject, c)
		if c.ID == 0 {
			return []byte{}, true
		}
		log.Printf("D2RSVC %s: CreateCharacter class=%d flags=%d field4=%d id=%d (%d on this account's roster)",
			s.remote, c.Class, c.Flags, c.Field4, c.ID, count)
		return createCharacterBody(c), true
	case charReadList:
		var roster []d2rCharacter
		if s.subject != "" {
			roster = characterList(s.subject)
		}
		body := readCharacterListBody(roster)
		log.Printf("D2RSVC %s: ReadCharacterList -> %d character(s), %d-byte body", s.remote, len(roster), len(body))
		return body, true
	case charDelete:
		id := parseDeleteCharacter(h.body)
		removed, count := false, 0
		if s.subject != "" {
			removed, count = removeCharacter(s.subject, id)
			if removed {
				cancelCharacterJoins(s.subject, id, false)
			}
		}
		log.Printf("D2RSVC %s: DeleteCharacter id=%d removed=%v (%d on this account's roster)",
			s.remote, id, removed, count)
		return []byte{}, true
	case charConvert:
		id := parseDeleteCharacter(h.body)
		converted := false
		if s.subject != "" {
			converted = convertCharacterToExpansion(s.subject, id)
			if converted {
				cancelCharacterJoins(s.subject, id, true)
			}
		}
		log.Printf("D2RSVC %s: ConvertCharacter id=%d converted=%v", s.remote, id, converted)
		return []byte{}, true
	case charUse:
		id := parseDeleteCharacter(h.body)
		selected := preferCharacter(s.subject, id, true)
		log.Printf("D2RSVC %s: UseCharacter id=%d selected=%v", s.remote, id, selected)
		return []byte{}, true
	}
	return nil, false
}
