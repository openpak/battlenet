package main

import (
	"encoding/csv"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/protobuf/encoding/protowire"
)

// Diablo II: Resurrected Ladder Seasons & Leaderboards.
//
// Two RPC surfaces work together:
//   1. D2R-services (`classic.protocol.v1.leaderboard.Leaderboard`, hash 0x0b62a8a1):
//      - GetServerTime (0x4b1c3b85) -> current unix timestamp
//      - GetLeaderboardIds (0x7b9daa7c) -> active season leaderboard IDs
//      - SetSeasonInfo (0xa723d9ac, server push after AuthSession) -> active season metadata
//   2. BGS Gateway (`bgs.protocol.leaderboard.v1.client.LeaderboardService`, hash 0x90f1f83d):
//      - Methods 11..16 (GetRanks, GetRanksByPosition, GetRanksByPositionRange,
//        GetRanksByEntityRange, GetRanksByEntityIds, GetRanksByClubId)
//      serving live ranked Ladder characters (Flags & 0x40 != 0) from d2r_characters.

const (
	d2rLeaderboardHash       = uint32(0x0b62a8a1) // classic.protocol.v1.leaderboard.Leaderboard
	d2rLeaderboardServerTime = uint32(0x4b1c3b85) // GetServerTime
	d2rLeaderboardGetIds     = uint32(0x7b9daa7c) // GetLeaderboardIds
	d2rLeaderboardSetSeason  = uint32(0xa723d9ac) // SetSeasonInfo (server push)

	bgsLeaderboardHash = uint32(0x90f1f83d) // bgs.protocol.leaderboard.v1.client.LeaderboardService
)

func currentLadderSeason() uint64 {
	season, err := strconv.ParseUint(env("BATTLENET_D2_SEASON", "1"), 10, 32)
	if err != nil || season == 0 {
		return 1
	}
	return season
}

// pushSeasonInfo pushes classic.protocol.v1.leaderboard.SetSeasonInfoRequest to
// inform the client of the active Ladder season.
func pushSeasonInfo(s *gatewaySession) {
	season := currentLadderSeason()
	// SeasonInfo { 1: uint64 seasonId, 2: string name }
	info := append(pbVarint(1, season), pbBytes(2, []byte(fmt.Sprintf("Season %d", season)))...)
	// SetSeasonInfoRequest { 1: repeated SeasonInfo, 2: uint64 currentSeason }
	req := append(pbBytes(1, info), pbVarint(2, season)...)
	s.send(d2rPush(d2rLeaderboardHash, d2rLeaderboardSetSeason, 4, req))
	log.Printf("D2RSVC %s: pushed SetSeasonInfo (season=%d)", s.remote, season)
}

// handleD2RLeaderboardRPC answers classic.protocol.v1.leaderboard.Leaderboard RPCs.
func handleD2RLeaderboardRPC(s *gatewaySession, h d2rHeader) ([]byte, bool) {
	switch h.method {
	case d2rLeaderboardServerTime:
		return pbVarint(1, uint64(now().Unix())), true
	case d2rLeaderboardGetIds:
		// GetLeaderboardIdsResponse { 1: repeated SeasonInfo { 1: uint64 id, 2: string name } }.
		// The client parses each string for "seasonid-N" and the prefix before '~',
		// storing non-class entries as overall prefix and "class-" entries as per-class prefix.
		var out []byte
		var names []string
		season := currentLadderSeason()
		// Preserve the original eight Expansion IDs, then advertise the
		// other supported modes. Classic has the first five classes.
		for _, mode := range []string{"expansion", "expansionhardcore", "standard", "standardhardcore"} {
			suffix := fmt.Sprintf("gamemode-%s.platform-nintendo.seasonid-%d", mode, season)
			names = append(names, "d2r~"+suffix)
			classes := classIDToName[:]
			if strings.HasPrefix(mode, "standard") {
				classes = classes[:5]
			}
			for _, class := range classes {
				names = append(names, "d2r~class-"+class+"."+suffix)
			}
		}
		for i, name := range names {
			idMsg := append(pbVarint(1, uint64(i+1)), pbBytes(2, []byte(name))...)
			out = append(out, pbBytes(1, idMsg)...)
		}
		return out, true
	default:
		return nil, false
	}
}

type ladderFilter struct {
	season      uint64
	hasSeason   bool
	invalid     bool
	hardcore    *bool
	expansion   *bool
	classFilter int // -1 = overall (all classes), 0..6 = specific class
}

var classNameToID = map[string]int{
	"amazon":      0,
	"ama":         0,
	"sorceress":   1,
	"sor":         1,
	"necromancer": 2,
	"nec":         2,
	"paladin":     3,
	"pal":         3,
	"barbarian":   4,
	"bar":         4,
	"druid":       5,
	"dru":         5,
	"assassin":    6,
	"ass":         6,
}

func parseLeaderboardFilter(leaderboardID string) ladderFilter {
	f := ladderFilter{classFilter: -1}
	low := strings.ToLower(leaderboardID)

	if idx := strings.Index(low, "seasonid-"); idx >= 0 {
		rest := low[idx+len("seasonid-"):]
		end := 0
		for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
			end++
		}
		v, err := strconv.ParseUint(rest[:end], 10, 64)
		if err != nil || v == 0 || (end < len(rest) && !strings.ContainsAny(rest[end:end+1], ".~_/ ")) {
			f.invalid = true
		} else {
			f.season = v
			f.hasSeason = true
		}
	}

	if idx := strings.Index(low, "class-"); idx >= 0 {
		rest := low[idx+len("class-"):]
		end := strings.IndexAny(rest, ".~_/ ")
		tok := rest
		if end >= 0 {
			tok = rest[:end]
		}
		if id, ok := classNameToID[tok]; ok {
			f.classFilter = id
		} else if n, err := strconv.Atoi(tok); err == nil && n >= 0 && n <= 6 {
			f.classFilter = n
		} else {
			f.invalid = true
		}
	}

	if _, rest, ok := strings.Cut(low, "gamemode-"); ok {
		mode := rest
		if end := strings.IndexAny(rest, ".~_/ "); end >= 0 {
			mode = rest[:end]
		}
		switch mode {
		case "standard", "standardhardcore", "expansion", "expansionhardcore", "modern", "modernhardcore", "classic", "classichardcore", "lod", "lodhardcore", "exp", "exphardcore":
			hc := strings.HasSuffix(mode, "hardcore")
			exp := !strings.HasPrefix(mode, "standard") && !strings.HasPrefix(mode, "classic")
			f.hardcore, f.expansion = &hc, &exp
		case "hc", "hcl", "hardcore", "sc", "scl", "softcore":
			hc := strings.HasPrefix(mode, "h")
			f.hardcore = &hc
		default:
			f.invalid = true
		}
		return f
	}

	// Hardcore vs Softcore mode tokens (e.g. gamemode-expansion, gamemode-expansionhardcore,
	// gamemode-standard, gamemode-standardhardcore, gamemode-modern, gamemode-modernhardcore, scl/hcl).
	hcTrue, hcFalse := true, false
	switch {
	case strings.Contains(low, "hardcore") || strings.Contains(low, "gamemode-hc") || strings.Contains(low, "hcl"):
		f.hardcore = &hcTrue
	case strings.Contains(low, "softcore") || strings.Contains(low, "gamemode-sc") || strings.Contains(low, "scl") ||
		strings.Contains(low, "gamemode-expansion.") || strings.Contains(low, "gamemode-standard.") || strings.Contains(low, "gamemode-modern."):
		f.hardcore = &hcFalse
	}

	// Classic ("standard") vs Expansion ("expansion"/"modern") tokens.
	expTrue, expFalse := true, false
	switch {
	case (strings.Contains(low, "classic") || strings.Contains(low, "gamemode-standard")) && !strings.Contains(low, "exp"):
		f.expansion = &expFalse
	case strings.Contains(low, "expansion") || strings.Contains(low, "gamemode-exp") || strings.Contains(low, "gamemode-modern") || strings.Contains(low, "lod"):
		f.expansion = &expTrue
	}
	return f
}

func rankedLadderEntries(leaderboardID string) []d2rLadderChar {
	f := parseLeaderboardFilter(leaderboardID)
	season := currentLadderSeason()
	if f.invalid || (f.hasSeason && f.season != season) {
		return nil
	}
	all := listAllLadderCharacters()
	out := make([]d2rLadderChar, 0, len(all))
	for _, entry := range all {
		c := entry.Char
		if c.Class >= uint64(len(classIDToName)) || max(c.Season, 1) != season {
			continue
		}
		if f.classFilter >= 0 && int(c.Class) != f.classFilter {
			continue
		}
		isHC := c.Flags&0x04 != 0
		if f.hardcore != nil && isHC != *f.hardcore {
			continue
		}
		isExp := c.Field4 == 2 || c.Flags&0x20 != 0
		if (!isExp && c.Class >= 5) || (f.expansion != nil && isExp != *f.expansion) {
			continue
		}
		entry.Char.XP = ladderXP(c)
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Char.Level != out[j].Char.Level {
			return out[i].Char.Level > out[j].Char.Level
		}
		if out[i].Char.XP != out[j].Char.XP {
			return out[i].Char.XP > out[j].Char.XP
		}
		return out[i].Char.ID < out[j].Char.ID
	})
	return out
}

var classIDToName = [7]string{
	"amazon",
	"sorceress",
	"necromancer",
	"paladin",
	"barbarian",
	"druid",
	"assassin",
}

// The client derives level from XP. Older characters can have a level
// without saved XP. Use the same threshold table as the hosted engine.
var ladderFloors = sync.OnceValue(func() [100]uint32 {
	var floors [100]uint32
	dir := os.Getenv("BATTLENET_D2_DATA_DIR")
	if dir == "" {
		return floors
	}
	file, err := os.Open(filepath.Join(dir, "excel", "Experience.txt"))
	if err != nil {
		return floors
	}
	defer file.Close()
	r := csv.NewReader(file)
	r.Comma = '\t'
	rows, err := r.ReadAll()
	if err != nil || len(rows) == 0 || len(rows[0]) < 2 || rows[0][0] != "Level" || rows[0][1] != "Amazon" {
		return floors
	}
	for _, row := range rows[1:] {
		level, err := strconv.ParseUint(row[0], 10, 8)
		if err != nil || level >= 99 {
			continue
		}
		xp, err := strconv.ParseUint(row[1], 10, 32)
		if err == nil {
			floors[level+1] = uint32(xp)
		}
	}
	return floors
})

func ladderXP(c d2rCharacter) uint32 {
	if c.XP != 0 || c.Level <= 1 || c.Level > 99 {
		return c.XP
	}
	return ladderFloors()[c.Level]
}

func accountBattleTag(id uint64) string {
	return fmt.Sprintf("OpenPak#%04d", id%10000)
}

// encodeLeaderboardRank encodes bgs.protocol.leaderboard.v1.client.Rank:
//
//	1: Identity user (AccountId + GameAccountHandle)
//	2: string leaderboard_id
//	3: string entity_id
//	4: string battle_tag
//	5: uint64 creation_time_ms
//	6: uint64 position (0-based)
//	7: Score { 1: string type ("experience"), 2: double value }
//	8: bytes payload (D2R rank payload 0x2114ac0: {1: name, 2: battleTag, 3: className, 4: xp, 5: hexId})
//	9: uint64 version
func encodeLeaderboardRank(leaderboardID string, pos uint64, entry d2rLadderChar) []byte {
	c := entry.Char
	acctNum, _ := strconv.ParseUint(entry.Subject, 10, 64)
	battleTag := accountBattleTag(acctNum)

	// bgs.protocol.account.v2.Identity { 1: AccountId{1: fixed32 id}, 2: GameAccountHandle }
	acctID := pbFixed32U32(1, uint32(acctNum))
	gaHandle := pbFixed32U32(1, uint32(acctNum))
	gaHandle = append(gaHandle, pbFixed32U32(2, d2rProgram)...)
	gaHandle = append(gaHandle, pbVarint(3, 1)...)
	identity := append(pbBytes(1, acctID), pbBytes(2, gaHandle)...)

	xp := uint64(ladderXP(c))

	// Score { 1: string type, 2: double value (wire type 1 fixed64 IEEE754) }
	score := pbBytes(1, []byte("experience"))
	score = append(score, pbFixed64Value(2, math.Float64bits(float64(xp)))...)

	// D2R client rank payload (vtable 0x2114ac0, decoded at 0x1f6ad8):
	//   1: string charName
	//   2: string battleTag
	//   3: string className ("amazon", "sorceress", "necromancer", "paladin", "barbarian", "druid", "assassin")
	//   4: uint64 experience (client derives level via Experience.txt)
	//   5: string hexId (Switch 64-bit hex NSA ID resolved by 0xe17390 -> platform display name)
	className := classIDToName[0]
	if c.Class < uint64(len(classIDToName)) {
		className = classIDToName[c.Class]
	}
	hexID := c.NSAID
	if hexID == "" {
		hexID = lookupSubjectNSAID(entry.Subject)
	}

	payload := pbBytes(1, []byte(c.Name))
	payload = append(payload, pbBytes(2, []byte(battleTag))...)
	payload = append(payload, pbBytes(3, []byte(className))...)
	payload = append(payload, pbVarint(4, xp)...)
	if hexID != "" {
		payload = append(payload, pbBytes(5, []byte(hexID))...)
	}

	rank := pbBytes(1, identity)
	rank = append(rank, pbBytes(2, []byte(leaderboardID))...)
	rank = append(rank, pbBytes(3, []byte(strconv.FormatUint(c.ID, 10)))...)
	rank = append(rank, pbBytes(4, []byte(battleTag))...)
	if c.CreatedMS != 0 {
		rank = append(rank, pbVarint(5, c.CreatedMS)...)
	}
	rank = append(rank, pbVarint(6, pos)...)
	rank = append(rank, pbBytes(7, score)...)
	rank = append(rank, pbBytes(8, payload)...)
	rank = append(rank, pbVarint(9, 1)...)
	return rank
}

// Entity IDs are canonical. Keep the older name lookup only for
// unambiguous names, never in preference to a character ID.
func rankIndices(entries []d2rLadderChar) map[string]int {
	index := make(map[string]int, len(entries)*2)
	for i, e := range entries {
		if e.Char.Name == "" {
			continue
		}
		if _, found := index[e.Char.Name]; found {
			index[e.Char.Name] = -1
		} else {
			index[e.Char.Name] = i
		}
	}
	for i, e := range entries {
		index[strconv.FormatUint(e.Char.ID, 10)] = i
	}
	return index
}

// handleBGSLeaderboardRPC serves bgs.protocol.leaderboard.v1.client.LeaderboardService
// (hash 0x90f1f83d, methods 11..16).
func handleBGSLeaderboardRPC(viewer string, method uint64, req []byte) []byte {
	var (
		leaderboardID string
		clubID        uint64
		continuation  uint64
		count         uint64
		startPos      uint64
		endPos        uint64
		entityID      string
		ranksAbove    uint64
		ranksBelow    uint64
		positions     []uint64
		entityIDs     []string
	)
	for b := req; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil
			}
			leaderboardID = string(v)
			b = b[m:]
		case num == 2 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return nil
			}
			switch method {
			case 16:
				clubID = v
			case 11:
				continuation = v
			case 12:
				positions = append(positions, v)
			case 13:
				startPos = v
			}
			b = b[m:]
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil
			}
			switch method {
			case 12: // packed repeated uint64 positions
				for pb := v; len(pb) > 0; {
					pv, pm := protowire.ConsumeVarint(pb)
					if pm < 0 {
						return nil
					}
					positions = append(positions, pv)
					pb = pb[pm:]
				}
			case 14:
				entityID = string(v)
			case 15:
				entityIDs = append(entityIDs, string(v))
			}
			b = b[m:]
		case num == 3 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return nil
			}
			switch method {
			case 11:
				count = v
			case 13:
				endPos = v
			case 14:
				ranksAbove = v
			case 16:
				continuation = v
			}
			b = b[m:]
		case num == 4 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return nil
			}
			if method == 14 {
				ranksBelow = v
			}
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return nil
			}
			b = b[m:]
		}
	}

	entries := rankedLadderEntries(leaderboardID)
	total := uint64(len(entries))
	log.Printf("LEADERBOARD BGS method=%d id=%q total=%d", method, leaderboardID, total)

	switch method {
	case 11: // GetRanks -> { 1: total_count, 2: continuation, 3: repeated Rank }
		if count == 0 || count > 200 {
			count = 100
		}
		start := int(continuation)
		if start < 0 || start > len(entries) {
			start = len(entries)
		}
		end := start + int(count)
		if end > len(entries) {
			end = len(entries)
		}
		var out []byte
		out = append(out, pbVarint(1, total)...)
		if end < len(entries) {
			out = append(out, pbVarint(2, uint64(end))...)
		}
		for i := start; i < end; i++ {
			out = append(out, pbBytes(3, encodeLeaderboardRank(leaderboardID, uint64(i), entries[i]))...)
		}
		return out

	case 12: // GetRanksByPosition -> { 1: repeated Rank } (0-based positions)
		var out []byte
		for _, pos := range positions {
			if pos < total {
				out = append(out, pbBytes(1, encodeLeaderboardRank(leaderboardID, pos, entries[pos]))...)
			}
		}
		return out

	case 13: // GetRanksByPositionRange -> { 1: total_count, 2: repeated Rank } (0-based range)
		if endPos < startPos {
			endPos = startPos + 99
		}
		var out []byte
		out = append(out, pbVarint(1, total)...)
		for pos := startPos; pos <= endPos && pos < total; pos++ {
			out = append(out, pbBytes(2, encodeLeaderboardRank(leaderboardID, pos, entries[pos]))...)
		}
		return out

	case 14: // GetRanksByEntityRange -> { 1: repeated Rank }
		targetIdx, found := rankIndices(entries)[entityID]
		if !found || targetIdx < 0 {
			return nil
		}
		lo := targetIdx - int(min(ranksAbove, total))
		if lo < 0 {
			lo = 0
		}
		hi := targetIdx + int(min(ranksBelow, total))
		if hi >= len(entries) {
			hi = len(entries) - 1
		}
		var out []byte
		for i := lo; i <= hi; i++ {
			out = append(out, pbBytes(1, encodeLeaderboardRank(leaderboardID, uint64(i), entries[i]))...)
		}
		return out

	case 15: // GetRanksByEntityIds -> { 1: repeated Rank }
		wanted := make(map[int]bool)
		index := rankIndices(entries)
		for _, id := range entityIDs {
			if pos, ok := index[id]; ok && pos >= 0 {
				wanted[pos] = true
			}
		}
		var out []byte
		for i, e := range entries {
			if wanted[i] {
				out = append(out, pbBytes(1, encodeLeaderboardRank(leaderboardID, uint64(i), e))...)
			}
		}
		return out

	case 16:
		return clubRanks(viewer, leaderboardID, clubID, continuation, entries)
	}
	return nil
}

// Club membership is keyed by account subject, so all eligible characters are
// included. Preserve global positions and paginate only the matching entries.
func clubRanks(viewer, board string, clubID, offset uint64, entries []d2rLadderChar) []byte {
	if clubID == 0 || offset >= uint64(len(entries)) {
		return nil
	}
	members := clubMembers(clubID, viewer)
	if len(members) == 0 {
		return nil
	}
	var out []byte
	var seen uint64
	for i, e := range entries {
		if !members[e.Subject] {
			continue
		}
		if seen == offset+100 {
			return append(out, pbVarint(2, seen)...)
		}
		if seen >= offset {
			out = append(out, pbBytes(1, encodeLeaderboardRank(board, uint64(i), e))...)
		}
		seen++
	}
	return out
}
