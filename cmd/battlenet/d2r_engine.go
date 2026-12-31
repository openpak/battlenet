package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Clean-room d2engine subprocess bridge.
//
// When BATTLENET_D2_DATA_DIR is set (pointing to a runtime directory holding
// excel/*.txt, strings/*.tbl, blobs/{ds1_blob.bin,dt1_blob.bin,PresetObjectTable.bin})
// and the d2engine binary is present, battlenet starts one persistent d2engine
// process and routes every live D2R game through it for full 5-act DRLG map
// generation, monster AI, combat, skills, TreasureClass loot, warps, and
// character progression.
//
// When BATTLENET_D2_DATA_DIR is unset (e.g. unit tests or minimal deploys),
// engineAvailable() returns false and battlenet serves its built-in pure-Go
// social Act I town world without error.

const (
	engOpCreateGame   = 0x01
	engOpDestroyGame  = 0x02
	engOpAddClient    = 0x03
	engOpRemoveClient = 0x04
	engOpClientCmd    = 0x05
	engOpClientPos    = 0x06
	engOpClientStat   = 0x07
	engOpClientWarp   = 0x08
	engOpTickAll      = 0x09
	engOpQuerySnap    = 0x0A
	engOpPing         = 0x0B
	engOpClientHeal   = 0x0C
	engOpLoadState    = 0x0D
	engOpQueryState   = 0x0E
	engOpParty        = 0x0F
	engOpStageDrop    = 0x10
	engOpPublishDrop  = 0x11
	engOpDeathGold    = 0x12
	engOpRetractDrop  = 0x13
	engOpReturnTown   = 0x14

	engRepGameCreated  = 0x81
	engRepOK           = 0x82
	engRepClientJoined = 0x83
	engRepClientSnap   = 0x84
	engRepClientState  = 0x85
	engRepTickDone     = 0x89
	engRepPong         = 0x8B
	engEvtS2CPackets   = 0x90
	engEvtLevelRooms   = 0x91
	engEvtGameEvent    = 0x92

	engEventMonsterKill = 1
	engEventBossKill    = 2
	engEventLevelUp     = 3
	engEventActClear    = 4
	engEventQuest       = 5
	engEventStage       = 6
	engEventPickup      = 7
	engEventDeathChange = 8
)

type engineRoom struct {
	TileX uint16
	TileY uint16
	Area  byte
	TileW uint8
	TileH uint8
}

type engineJoinResult struct {
	initialUPD []byte // frozen before the first tick can mutate the player
	lifetime   context.Context
	GameID     uint32
	ConnID     uint32
	PlayerGUID uint32
	Act        byte
	LevelID    uint16
	Seed       uint32
	X, Y       uint16
	Rooms      []engineRoom
	Burst114d  []byte
}

type engineLevelRooms struct {
	GameID  uint32
	ConnID  uint32
	Act     byte
	LevelID uint16
	Seed    uint32
	X, Y    uint16
	Rooms   []engineRoom
}

type engineS2C struct {
	GameID  uint32
	ConnID  uint32
	Raw114d []byte
}

type engineEvent struct {
	GameID uint32
	ConnID uint32
	Kind   byte
	Arg1   uint32
	Arg2   uint32
}

type charSnapshot struct {
	WeaponSets   *weaponSets
	GameID       uint32
	ConnID       uint32
	Level        uint64
	Strength     uint16
	Dexterity    uint16
	Vitality     uint16
	Energy       uint16
	HP           uint32
	MaxHP        uint32
	Mana         uint32
	MaxMana      uint32
	Stamina      uint32
	MaxStamina   uint32
	Gold         uint32
	StashGold    uint32
	HasStashGold bool
	SharedGold   *tabGold
	PastGold     *tabGold
	XP           uint32
	StatPts      uint16
	SkillPts     uint16
	Skills       map[uint16]uint8 // nil when the engine supplied no skill book
	CurrentAct   byte
	Stages       [48]byte
	Completed    [6]byte
}

type d2EngineProc struct {
	// A tick can consume visibility changes exactly once. Keep it outside
	// AddClient, gear restoration and world publication. Take before mu.
	tickGate     sync.RWMutex
	lifetime     context.Context
	cancel       context.CancelFunc
	reader       *os.File
	writer       *os.File
	mu           sync.Mutex
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	stdout       *bufio.Reader
	binPath      string
	dataDir      string
	alive        bool
	pendingRooms []engineLevelRooms
}

var (
	d2Engine     *d2EngineProc
	d2EngineOnce sync.Once
)

func resolveEngineBin() string {
	if p := os.Getenv("BATTLENET_D2_ENGINE_BIN"); p != "" {
		return p
	}
	for _, cand := range []string{
		"/d2engine",
		"./d2engine",
		"./engine/zig-out/bin/d2engine",
		filepath.Join("..", "..", "engine", "zig-out", "bin", "d2engine"),
	} {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	return ""
}

// startD2Engine initializes the clean-room d2engine subprocess when
// BATTLENET_D2_DATA_DIR is configured. Safe to call even without data: logs
// and stays in built-in social-town mode.
func startD2Engine(ctx context.Context) {
	d2EngineOnce.Do(func() {
		dataDir := os.Getenv("BATTLENET_D2_DATA_DIR")
		if dataDir == "" {
			log.Printf("D2ENGINE: BATTLENET_D2_DATA_DIR unset; running built-in social-town world")
			return
		}
		bin := resolveEngineBin()
		if bin == "" {
			bin = "/d2engine"
		}
		p := &d2EngineProc{binPath: bin, dataDir: dataDir}
		if err := p.spawnLocked(); err != nil {
			log.Printf("D2ENGINE: startup failed, will retry on game creation: %v", err)
		} else {
			log.Printf("D2ENGINE: running clean-room 5-act engine (%s, data=%s)", bin, dataDir)
		}
		d2Engine = p
		context.AfterFunc(ctx, func() { p.close() })
		go runEngineTicker(ctx)
	})
}

func engineAvailable() bool {
	return d2Engine != nil
}

func (p *d2EngineProc) spawnLocked() error {
	cmd := exec.Command(p.binPath)
	cmd.Env = append(os.Environ(), "BATTLENET_D2_DATA_DIR="+p.dataDir)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	p.lifetime, p.cancel = context.WithCancel(context.Background())
	p.reader, _ = stdout.(*os.File)
	p.writer, _ = stdin.(*os.File)
	p.cmd = cmd
	p.stdin = stdin
	p.stdout = bufio.NewReaderSize(stdout, 256*1024)
	p.alive = true

	// Verify liveness with PING/PONG.
	if err := p.writeFrameLocked(engOpPing, nil); err != nil {
		p.killLocked()
		return err
	}
	op, version, err := p.readFrameLocked()
	if err != nil || op != engRepPong {
		p.killLocked()
		return errors.New("d2engine failed ping handshake")
	}
	// Older engines cannot restore a held item without a backpack cell.
	if len(version) != 4 || binary.LittleEndian.Uint32(version) != 7 {
		p.killLocked()
		return errors.New("d2engine protocol mismatch: held loot requires version 7")
	}
	return nil
}

func (p *d2EngineProc) killLocked() {
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}
	p.reader, p.writer = nil, nil
	p.alive = false
	p.pendingRooms = nil
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
	}
	p.cmd = nil
	p.stdin = nil
	p.stdout = nil
}

func (p *d2EngineProc) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.killLocked()
}

func (p *d2EngineProc) ensureAliveLocked() error {
	if p.alive {
		return nil
	}
	return p.spawnLocked()
}

func (p *d2EngineProc) writeFrameLocked(op byte, body []byte) error {
	// Bound both sides of the exchange, including a child stuck before
	// reading its next command. All frames in a reply share the deadline.
	if p.reader != nil && p.writer != nil {
		deadline := time.Now().Add(15 * time.Second)
		if err := p.reader.SetReadDeadline(deadline); err != nil {
			p.killLocked()
			return err
		}
		if err := p.writer.SetWriteDeadline(deadline); err != nil {
			p.killLocked()
			return err
		}
	}
	var hdr [5]byte
	binary.LittleEndian.PutUint32(hdr[0:4], uint32(len(body)+1))
	hdr[4] = op
	if _, err := p.stdin.Write(hdr[:]); err != nil {
		p.killLocked()
		return err
	}
	if len(body) > 0 {
		if _, err := p.stdin.Write(body); err != nil {
			p.killLocked()
			return err
		}
	}
	return nil
}

func (p *d2EngineProc) readFrameLocked() (byte, []byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(p.stdout, lenBuf[:]); err != nil {
		p.killLocked()
		return 0, nil, err
	}
	n := binary.LittleEndian.Uint32(lenBuf[:])
	if n == 0 || n > 16*1024*1024 {
		p.killLocked()
		return 0, nil, errors.New("invalid engine frame length")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(p.stdout, buf); err != nil {
		p.killLocked()
		return 0, nil, err
	}
	return buf[0], buf[1:], nil
}

// readReplyLocked reads frames until a non-event reply arrives, collecting any
// interleaved EVT_LEVEL_ROOMS frames emitted by prior fire-and-forget commands
// (e.g. OP_CLIENT_CMD warping via a portal or stair) so the caller can dispatch
// them without desyncing the IPC pipe.
func (p *d2EngineProc) readReplyLocked() (byte, []byte, []engineLevelRooms, error) {
	var rooms []engineLevelRooms
	for {
		op, rep, err := p.readFrameLocked()
		if err != nil {
			return 0, nil, rooms, err
		}
		if op == engEvtLevelRooms {
			if lr, ok := parseLevelRoomsFrame(rep); ok {
				rooms = append(rooms, lr)
			}
			continue
		}
		return op, rep, rooms, nil
	}
}

// Commands can emit room transitions before the next synchronous reply.
func (p *d2EngineProc) responseLocked() (byte, []byte, error) {
	op, data, rooms, err := p.readReplyLocked()
	p.pendingRooms = append(p.pendingRooms, rooms...)
	return op, data, err
}

func parseRooms(body []byte, count int) ([]engineRoom, int) {
	rooms := make([]engineRoom, 0, count)
	off := 0
	for i := 0; i < count && off+7 <= len(body); i++ {
		tw := body[off+5]
		th := body[off+6]
		if tw == 0 {
			tw = 8
		}
		if th == 0 {
			th = 8
		}
		rooms = append(rooms, engineRoom{
			TileX: binary.LittleEndian.Uint16(body[off : off+2]),
			TileY: binary.LittleEndian.Uint16(body[off+2 : off+4]),
			Area:  body[off+4],
			TileW: tw,
			TileH: th,
		})
		off += 7
	}
	return rooms, off
}

func parseLevelRoomsFrame(body []byte) (engineLevelRooms, bool) {
	if len(body) < 21 {
		return engineLevelRooms{}, false
	}
	rcount := int(binary.LittleEndian.Uint16(body[19:21]))
	rooms, _ := parseRooms(body[21:], rcount)
	return engineLevelRooms{
		GameID:  binary.LittleEndian.Uint32(body[0:4]),
		ConnID:  binary.LittleEndian.Uint32(body[4:8]),
		Act:     body[8],
		LevelID: binary.LittleEndian.Uint16(body[9:11]),
		Seed:    binary.LittleEndian.Uint32(body[11:15]),
		X:       binary.LittleEndian.Uint16(body[15:17]),
		Y:       binary.LittleEndian.Uint16(body[17:19]),
		Rooms:   rooms,
	}, true
}

func parseSnapshotFrame(body []byte) (*charSnapshot, bool) {
	var skills map[uint16]uint8
	if len(body) >= 121 && body[112]&0x80 != 0 {
		groups := int(body[112] >> 1 & 3)
		end := 121 + 12*groups
		if groups > 2 || body[112]&0x78 != 0 || len(body) != end+512 {
			return nil, false
		}
		skills = make(map[uint16]uint8)
		for id, rank := range body[end:] {
			if rank > 0 {
				skills[uint16(id)] = rank
			}
		}
		body = body[:end]
	}
	if len(body) != 54 && len(body) != 108 && len(body) != 112 && len(body) != 121 && len(body) != 133 && len(body) != 145 {
		return nil, false
	}
	snap := &charSnapshot{
		Skills:     skills,
		GameID:     binary.LittleEndian.Uint32(body[0:4]),
		ConnID:     binary.LittleEndian.Uint32(body[4:8]),
		Level:      uint64(body[8]),
		Strength:   binary.LittleEndian.Uint16(body[9:11]),
		Dexterity:  binary.LittleEndian.Uint16(body[11:13]),
		Vitality:   binary.LittleEndian.Uint16(body[13:15]),
		Energy:     binary.LittleEndian.Uint16(body[15:17]),
		HP:         binary.LittleEndian.Uint32(body[17:21]),
		MaxHP:      binary.LittleEndian.Uint32(body[21:25]),
		Mana:       binary.LittleEndian.Uint32(body[25:29]),
		MaxMana:    binary.LittleEndian.Uint32(body[29:33]),
		Stamina:    binary.LittleEndian.Uint32(body[33:37]),
		MaxStamina: binary.LittleEndian.Uint32(body[37:41]),
		Gold:       binary.LittleEndian.Uint32(body[41:45]),
		XP:         binary.LittleEndian.Uint32(body[45:49]),
		StatPts:    binary.LittleEndian.Uint16(body[49:51]),
		SkillPts:   binary.LittleEndian.Uint16(body[51:53]),
		CurrentAct: body[53],
	}
	for off := 121; off < len(body); off += 12 {
		var gold tabGold
		for i := range gold {
			gold[i] = binary.LittleEndian.Uint32(body[off+4*i:])
		}
		if !gold.valid() {
			return nil, false
		}
		if off == 121 {
			snap.SharedGold = &gold
		} else {
			snap.PastGold = &gold
		}
	}
	if len(body) >= 121 {
		if skills == nil && body[112] > 1 {
			return nil, false
		}
		snap.WeaponSets = &weaponSets{
			Alternate:    body[112]&1 != 0,
			ActiveLeft:   binary.LittleEndian.Uint16(body[113:115]),
			ActiveRight:  binary.LittleEndian.Uint16(body[115:117]),
			ReserveLeft:  binary.LittleEndian.Uint16(body[117:119]),
			ReserveRight: binary.LittleEndian.Uint16(body[119:121]),
		}
	}
	if len(body) >= 112 {
		snap.StashGold = binary.LittleEndian.Uint32(body[108:])
		snap.HasStashGold = true
	}
	if len(body) >= 108 {
		copy(snap.Stages[:], body[54:102])
		copy(snap.Completed[:], body[102:108])
	}
	return snap, true
}

func engineCreateGame(gameID, seed uint32, difficulty, act byte) bool {
	if d2Engine == nil {
		return false
	}
	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	if err := d2Engine.ensureAliveLocked(); err != nil {
		return false
	}
	var body [10]byte
	binary.LittleEndian.PutUint32(body[0:4], gameID)
	binary.LittleEndian.PutUint32(body[4:8], seed)
	body[8] = difficulty
	body[9] = act
	if err := d2Engine.writeFrameLocked(engOpCreateGame, body[:]); err != nil {
		return false
	}
	op, rep, err := d2Engine.responseLocked()
	return err == nil && op == engRepGameCreated && len(rep) == 5 && binary.LittleEndian.Uint32(rep) == gameID && rep[4] == 1
}

func engineDestroyGame(gameID uint32) {
	if d2Engine == nil {
		return
	}
	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	if !d2Engine.alive {
		return
	}
	var body [4]byte
	binary.LittleEndian.PutUint32(body[0:4], gameID)
	if err := d2Engine.writeFrameLocked(engOpDestroyGame, body[:]); err != nil {
		return
	}
	_, _, _ = d2Engine.responseLocked()
}

func engineAddClient(gameID, connID uint32, c d2rCharacter) (*engineJoinResult, bool) {
	if d2Engine == nil {
		return nil, false
	}
	c = c.withDefaults()
	name := c.Name
	if len(name) > 60 {
		name = name[:60]
	}
	body := make([]byte, 55+len(name))
	binary.LittleEndian.PutUint32(body[0:4], gameID)
	binary.LittleEndian.PutUint32(body[4:8], connID)
	body[8] = byte(c.Class)
	body[9] = byte(c.Level)
	binary.LittleEndian.PutUint16(body[10:12], c.Strength)
	binary.LittleEndian.PutUint16(body[12:14], c.Dexterity)
	binary.LittleEndian.PutUint16(body[14:16], c.Vitality)
	binary.LittleEndian.PutUint16(body[16:18], c.Energy)
	binary.LittleEndian.PutUint32(body[18:22], c.HP)
	binary.LittleEndian.PutUint32(body[22:26], c.MaxHP)
	binary.LittleEndian.PutUint32(body[26:30], c.Mana)
	binary.LittleEndian.PutUint32(body[30:34], c.MaxMana)
	binary.LittleEndian.PutUint32(body[34:38], c.Stamina)
	binary.LittleEndian.PutUint32(body[38:42], c.MaxStamina)
	binary.LittleEndian.PutUint32(body[42:46], c.Gold)
	binary.LittleEndian.PutUint32(body[46:50], c.XP)
	binary.LittleEndian.PutUint16(body[50:52], c.StatPts)
	binary.LittleEndian.PutUint16(body[52:54], c.SkillPts)
	body[54] = byte(len(name))
	copy(body[55:], name)
	body = append(body, 0)
	if c.StarterReceived {
		body[len(body)-1] = 1
	}
	if c.Flags&4 != 0 {
		body[len(body)-1] |= 2
	}
	body[len(body)-1] |= 4 | c.anyaRewards<<3
	if c.runtimeFlags()&0x40 != 0 {
		body[len(body)-1] |= 32
	}
	if c.Flags&0x20 != 0 || c.Field4 == 2 {
		body[len(body)-1] |= 64
	}
	body = append(body, c.Quests[:]...)
	body = append(body, c.QuestStages[c.activeDifficulty][:]...)
	body[55+len(name)] |= 128 // Personal stash balance precedes skill ranks.
	body = binary.LittleEndian.AppendUint32(body, c.StashGold)
	for id, rank := range c.Skills {
		if id >= 512 {
			continue
		}
		body = append(body, byte(id), byte(id>>8), rank)
	}
	if sets := c.WeaponSets; sets != nil {
		// Reserved skill ID terminates the rank list before the set state.
		body = append(body, 255, 255, 0)
		if sets.Alternate {
			body[len(body)-1] = 1
		}
		for _, id := range []uint16{sets.ActiveLeft, sets.ActiveRight, sets.ReserveLeft, sets.ReserveRight} {
			body = binary.LittleEndian.AppendUint16(body, id)
		}
	}

	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	// A replacement process cannot contain a previously created game.
	if !d2Engine.alive {
		return nil, false
	}
	if err := d2Engine.writeFrameLocked(engOpAddClient, body); err != nil {
		return nil, false
	}
	op, rep, err := d2Engine.responseLocked()
	if err != nil || op != engRepClientJoined {
		return nil, false
	}
	result, valid := parseEngineJoin(gameID, connID, rep, d2Engine.lifetime)
	if !valid {
		d2Engine.snapshotLocked(gameID, connID, engOpRemoveClient)
	}
	return result, valid
}

func parseEngineJoin(gameID, connID uint32, rep []byte, lifetime context.Context) (*engineJoinResult, bool) {
	if len(rep) < 29 || binary.LittleEndian.Uint32(rep) != gameID || binary.LittleEndian.Uint32(rep[4:]) != connID || binary.LittleEndian.Uint32(rep[8:]) == 0 {
		return nil, false
	}
	rcount := int(binary.LittleEndian.Uint16(rep[23:]))
	off := 25 + 7*rcount
	if off+4 > len(rep) || uint64(binary.LittleEndian.Uint32(rep[off:])) != uint64(len(rep)-off-4) {
		return nil, false
	}
	rooms, _ := parseRooms(rep[25:off], rcount)
	burst := rep[off+4:]
	return &engineJoinResult{
		lifetime:   lifetime,
		GameID:     binary.LittleEndian.Uint32(rep[0:4]),
		ConnID:     binary.LittleEndian.Uint32(rep[4:8]),
		PlayerGUID: binary.LittleEndian.Uint32(rep[8:12]),
		Act:        rep[12],
		LevelID:    binary.LittleEndian.Uint16(rep[13:15]),
		Seed:       binary.LittleEndian.Uint32(rep[15:19]),
		X:          binary.LittleEndian.Uint16(rep[19:21]),
		Y:          binary.LittleEndian.Uint16(rep[21:23]),
		Rooms:      rooms,
		Burst114d:  burst,
	}, true
}

func engineRemoveClient(gameID, connID uint32) (*charSnapshot, bool) {
	return engineSnapshot(gameID, connID, engOpRemoveClient)
}
func engineSnapshot(gameID, connID uint32, opCode byte) (*charSnapshot, bool) {
	if d2Engine == nil {
		return nil, false
	}
	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	return d2Engine.snapshotLocked(gameID, connID, opCode)
}

func (p *d2EngineProc) snapshotLocked(gameID, connID uint32, opCode byte) (*charSnapshot, bool) {
	if !p.alive {
		return nil, false
	}
	var body [8]byte
	binary.LittleEndian.PutUint32(body[0:4], gameID)
	binary.LittleEndian.PutUint32(body[4:8], connID)
	if err := p.writeFrameLocked(opCode, body[:]); err != nil {
		return nil, false
	}
	op, rep, err := p.responseLocked()
	if err != nil || op != engRepClientSnap {
		return nil, false
	}
	snap, ok := parseSnapshotFrame(rep)
	if !ok || snap.GameID != gameID || snap.ConnID != connID {
		return nil, false
	}
	return snap, true
}

// A drop is private to the engine connection until the owner checkpoint
// commits. A replay or a rejected command needs neither a save nor publication.
func (p *d2EngineProc) dropCommand(op byte, gameID, connID uint32, raw []byte) (changed, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dropCommandLocked(op, gameID, connID, raw)
}

func (p *d2EngineProc) dropCommandLocked(op byte, gameID, connID uint32, raw []byte) (changed, ok bool) {
	status, received := p.dropStatusLocked(op, gameID, connID, raw)
	return received && status == 1, received && (status == 1 || (op == engOpStageDrop && status == 2))
}

// Distinguish an explicit rejection from a lost publication reply.
func (p *d2EngineProc) dropStatusLocked(op byte, gameID, connID uint32, raw []byte) (byte, bool) {
	if !p.alive {
		return 0, false
	}
	body := binary.LittleEndian.AppendUint32(nil, gameID)
	body = binary.LittleEndian.AppendUint32(body, connID)
	body = append(body, raw...)
	if err := p.writeFrameLocked(op, body); err != nil {
		return 0, false
	}
	reply, data, err := p.responseLocked()
	if err != nil || reply != engRepOK || len(data) != 9 || !bytes.Equal(data[:8], body[:8]) {
		return 0, false
	}
	return data[8], true
}

func engineClientCmd(gameID, connID uint32, raw114d []byte) {
	if d2Engine == nil || len(raw114d) == 0 {
		return
	}
	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	if !d2Engine.alive {
		return
	}
	body := make([]byte, 8+len(raw114d))
	binary.LittleEndian.PutUint32(body[0:4], gameID)
	binary.LittleEndian.PutUint32(body[4:8], connID)
	copy(body[8:], raw114d)
	_ = d2Engine.writeFrameLocked(engOpClientCmd, body)
}

type partyChange struct {
	connID uint32
	party  uint16
}

func engineParty(gameID, connID uint32, party uint16) {
	enginePartyChanges(gameID, []partyChange{{connID, party}})
}

// Hold the engine lock across both assignments so a tick never sees
// only one member of a newly formed party.
func enginePartyChanges(gameID uint32, changes []partyChange) {
	if d2Engine == nil {
		return
	}
	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	if !d2Engine.alive {
		return
	}
	var body [10]byte
	binary.LittleEndian.PutUint32(body[:4], gameID)
	for _, change := range changes {
		binary.LittleEndian.PutUint32(body[4:8], change.connID)
		binary.LittleEndian.PutUint16(body[8:], change.party)
		if d2Engine.writeFrameLocked(engOpParty, body[:]) != nil {
			return
		}
	}
}

// A room transition can precede this reply. Leave it queued for the
// tick so assignment and visibility changes keep their existing order.
func engineAnalogPosition(gameID, connID uint32, level, x, y, stick uint16) (uint16, uint16, bool) {
	if d2Engine == nil {
		return 0, 0, false
	}
	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	if !d2Engine.alive {
		return 0, 0, false
	}
	var request [16]byte
	binary.LittleEndian.PutUint32(request[:4], gameID)
	binary.LittleEndian.PutUint32(request[4:8], connID)
	binary.LittleEndian.PutUint16(request[8:10], x)
	binary.LittleEndian.PutUint16(request[10:12], y)
	binary.LittleEndian.PutUint16(request[12:14], level)
	binary.LittleEndian.PutUint16(request[14:], stick)
	if d2Engine.writeFrameLocked(engOpClientPos, request[:]) != nil {
		return 0, 0, false
	}
	op, rep, err := d2Engine.responseLocked()
	if err != nil || op != engRepOK || len(rep) != 14 || !bytes.Equal(rep[:8], request[:8]) || level == 0 || binary.LittleEndian.Uint16(rep[8:10]) != level {
		return 0, 0, false
	}
	return binary.LittleEndian.Uint16(rep[10:12]), binary.LittleEndian.Uint16(rep[12:]), true
}

func engineClientPos(gameID, connID uint32, x, y uint16) {
	if d2Engine == nil {
		return
	}
	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	if !d2Engine.alive {
		return
	}
	var body [12]byte
	binary.LittleEndian.PutUint32(body[0:4], gameID)
	binary.LittleEndian.PutUint32(body[4:8], connID)
	binary.LittleEndian.PutUint16(body[8:10], x)
	binary.LittleEndian.PutUint16(body[10:12], y)
	_ = d2Engine.writeFrameLocked(engOpClientPos, body[:])
}

func engineClientStat(gameID, connID uint32, statID, count uint16) (*charSnapshot, bool) {
	if d2Engine == nil {
		return nil, false
	}
	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	if !d2Engine.alive {
		return nil, false
	}
	var body [12]byte
	binary.LittleEndian.PutUint32(body[0:4], gameID)
	binary.LittleEndian.PutUint32(body[4:8], connID)
	binary.LittleEndian.PutUint16(body[8:10], statID)
	binary.LittleEndian.PutUint16(body[10:12], count)
	if err := d2Engine.writeFrameLocked(engOpClientStat, body[:]); err != nil {
		return nil, false
	}
	op, rep, err := d2Engine.responseLocked()
	if err != nil || op != engRepClientSnap {
		return nil, false
	}
	return parseSnapshotFrame(rep)
}

func engineClientWarp(gameID, connID uint32, destLevel uint16) {
	if d2Engine == nil {
		return
	}
	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	if !d2Engine.alive {
		return
	}
	var body [10]byte
	binary.LittleEndian.PutUint32(body[0:4], gameID)
	binary.LittleEndian.PutUint32(body[4:8], connID)
	binary.LittleEndian.PutUint16(body[8:10], destLevel)
	_ = d2Engine.writeFrameLocked(engOpClientWarp, body[:])
}

func engineClientHeal(gameID, connID uint32) {
	engineClientAction(engOpClientHeal, gameID, connID)
}

func engineReturnTown(gameID, connID uint32) {
	engineClientAction(engOpReturnTown, gameID, connID)
}

func engineClientAction(op byte, gameID, connID uint32) {
	if d2Engine == nil {
		return
	}
	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	if !d2Engine.alive {
		return
	}
	var body [8]byte
	binary.LittleEndian.PutUint32(body[0:4], gameID)
	binary.LittleEndian.PutUint32(body[4:8], connID)
	_ = d2Engine.writeFrameLocked(op, body[:])
}

const engineFillerSize = 32
const engineNameOffset = 55 + 6*engineFillerSize
const engineChargeOffset = engineNameOffset + 16
const engineStaffOffset = engineChargeOffset + 8
const engineItemSize = engineStaffOffset + 6

func putSocketFillers(buf []byte, fillers [6]socketFiller) {
	for i, f := range fillers {
		rec := buf[i*engineFillerSize:][:engineFillerSize]
		copy(rec[:3], f.Code)
		rec[3] = f.Quality
		rec[4] = f.ItemLevel
		binary.LittleEndian.PutUint32(rec[6:], f.ItemSeed)
		binary.LittleEndian.PutUint16(rec[10:], f.Prefix)
		binary.LittleEndian.PutUint16(rec[12:], f.Suffix)
		binary.LittleEndian.PutUint16(rec[14:], f.Unique)
		for j, id := range f.Modifiers {
			binary.LittleEndian.PutUint16(rec[16+2*j:], id)
		}
	}
}

func readSocketFillers(buf []byte) (fillers [6]socketFiller) {
	for i := range fillers {
		rec := buf[i*engineFillerSize:][:engineFillerSize]
		if rec[0] == 0 {
			continue
		}
		f := &fillers[i]
		f.Code = string(rec[:3])
		f.Quality = rec[3]
		f.ItemLevel = rec[4]
		f.ItemSeed = binary.LittleEndian.Uint32(rec[6:])
		f.Prefix = binary.LittleEndian.Uint16(rec[10:])
		f.Suffix = binary.LittleEndian.Uint16(rec[12:])
		f.Unique = binary.LittleEndian.Uint16(rec[14:])
		for j := range f.Modifiers {
			f.Modifiers[j] = binary.LittleEndian.Uint16(rec[16+2*j:])
		}
	}
	return
}

// The wire record has fixed-size strings and a dense list of socket
// contents. Refuse lossy conversions before sending or saving a character.
func (it d2rSavedItem) fitsEngineRecord() bool {
	if len(it.Code) == 0 || len(it.Code) > 4 || strings.IndexByte(it.Code, 0) >= 0 || it.Quality > 8 || it.Sockets > 6 || it.Quantity < 0 || len(it.Personalized) > 15 || strings.IndexByte(it.Personalized, 0) >= 0 {
		return false
	}
	for i, entry := range it.StaffMods {
		if entry == 0 {
			continue
		}
		id, rank := entry&511, entry>>9
		if it.Quality == 0 || it.Quality == 5 || it.Quality == 7 || rank == 0 || rank > 3 || id < 36 || id > 280 || (id > 155 && id < 221) {
			return false
		}
		for _, previous := range it.StaffMods[:i] {
			if previous == 0 || previous&511 == id {
				return false
			}
		}
	}
	for i, f := range it.Fillers {
		if f == (socketFiller{}) {
			continue
		}
		if i >= int(it.Sockets) || len(f.Code) != 3 || strings.IndexByte(f.Code, 0) >= 0 || i > 0 && it.Fillers[i-1].Code == "" {
			return false
		}
	}
	return true
}

func engineLoadState(gameID, connID uint32, items []d2rSavedItem, merc *d2rMerc) bool {
	return engineLoadTabs(gameID, connID, items, merc, nil)
}
func engineLoadTabs(gameID, connID uint32, items []d2rSavedItem, merc *d2rMerc, stash *stashLease) bool {
	if d2Engine == nil {
		return false
	}
	hasMerc := byte(0)
	mercBytes := 0
	if merc != nil && merc.Kind != 0 {
		hasMerc = 1
		mercBytes = 16
	}
	count := len(items)
	if count > 800 || (count > 512 && (stash == nil || stash.past == nil)) {
		return false
	}
	body := make([]byte, 9+mercBytes+2+count*engineItemSize)
	binary.LittleEndian.PutUint32(body[0:4], gameID)
	binary.LittleEndian.PutUint32(body[4:8], connID)
	body[8] = hasMerc
	groups := stash.groups()
	for i, group := range groups {
		if !group.initialGold.valid() {
			return false
		}
		body[8] |= 128 | 64
		if i == 1 {
			body[8] |= 32
		}
		for _, amount := range group.initialGold {
			body = binary.LittleEndian.AppendUint32(body, amount)
		}
	}
	off := 9
	if hasMerc != 0 {
		binary.LittleEndian.PutUint16(body[off:off+2], merc.Kind)
		binary.LittleEndian.PutUint16(body[off+2:off+4], merc.HireID)
		binary.LittleEndian.PutUint16(body[off+4:off+6], merc.NameID)
		binary.LittleEndian.PutUint32(body[off+6:off+10], merc.Seed)
		body[off+10] = merc.Level
		binary.LittleEndian.PutUint32(body[off+11:off+15], merc.XP)
		if merc.Profile > 60 {
			return false
		}
		body[off+15] = merc.Profile << 1
		if merc.Alive {
			body[off+15] |= 1
		}
		off += 16
	}
	binary.LittleEndian.PutUint16(body[off:off+2], uint16(count))
	off += 2
	for i := 0; i < count; i++ {
		it := items[i]
		if !it.fitsEngineRecord() {
			return false
		}
		rec := body[off : off+engineItemSize]
		rec[0] = it.Container
		rec[1] = it.BodyLoc
		rec[2] = it.X
		rec[3] = it.Y
		copy(rec[4:8], it.Code)
		// The engine uses its item tables to distinguish empty stacks
		// from unstackable gear with an omitted count.
		binary.LittleEndian.PutUint32(rec[8:12], uint32(max(0, it.Quantity)))
		rec[12] = it.Quality
		rec[13] = it.ItemLevel
		binary.LittleEndian.PutUint16(rec[14:16], it.PrefixID)
		binary.LittleEndian.PutUint16(rec[16:18], it.SuffixID)
		binary.LittleEndian.PutUint16(rec[18:20], it.UniqueID)
		binary.LittleEndian.PutUint16(rec[20:22], it.SetID)
		binary.LittleEndian.PutUint32(rec[22:26], it.ItemSeed)
		rec[26] = it.Wear
		rec[49] = it.Sockets & 7
		if it.Recharged {
			rec[49] |= 16
		}
		binary.LittleEndian.PutUint16(rec[50:52], it.CraftRecipe)
		rec[52] = it.LevelPenalty
		binary.LittleEndian.PutUint16(rec[53:], it.Runeword)
		putSocketFillers(rec[55:engineNameOffset], it.Fillers)
		copy(rec[engineNameOffset:engineChargeOffset-1], it.Personalized)
		copy(rec[engineChargeOffset:engineStaffOffset], it.ChargeUses[:])
		for j, entry := range it.StaffMods {
			binary.LittleEndian.PutUint16(rec[engineStaffOffset+j*2:], entry)
		}
		if it.Ethereal {
			rec[49] |= 8
		}
		for j, id := range it.Modifiers {
			binary.LittleEndian.PutUint16(rec[27+2*j:], id)
		}
		off += engineItemSize
	}

	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	if !d2Engine.alive {
		return false
	}
	if err := d2Engine.writeFrameLocked(engOpLoadState, body); err != nil {
		return false
	}
	// An earlier command may already have queued a transition. Preserve
	// arrival order even if a different client is restoring equipment.
	op, rep, err := d2Engine.responseLocked()
	if len(groups) > 0 {
		if err != nil || op != engRepOK || len(rep) != 8+12*len(groups) {
			return false
		}
		seen := map[uint32]bool{}
		for g, group := range groups {
			for i := range group.ids {
				id := binary.LittleEndian.Uint32(rep[8+g*12+i*4:])
				if id == 0 || id == 0xffffffff || seen[id] {
					return false
				}
				seen[id] = true
				group.ids[i] = id
			}
		}
		rep = rep[:8]
	}
	return err == nil && op == engRepOK && len(rep) == 8 && binary.LittleEndian.Uint32(rep) == gameID && binary.LittleEndian.Uint32(rep[4:]) == connID
}

func engineQueryState(gameID, connID uint32) ([]d2rSavedItem, *d2rMerc, bool) {
	if d2Engine == nil {
		return nil, nil, false
	}
	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	return d2Engine.stateLocked(gameID, connID)
}

// Keep the tick loop out until both halves of a save describe the same frame.
// Collect the save before removing the client so a lost removal reply is recoverable.
func (p *d2EngineProc) checkpoint(gameID, connID uint32, leave bool) (*charSnapshot, []d2rSavedItem, *d2rMerc, bool) {
	if p == nil {
		return nil, nil, nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	items, merc, loaded := p.stateLocked(gameID, connID)
	snap, ok := p.snapshotLocked(gameID, connID, engOpQuerySnap)
	if leave {
		final, removed := p.snapshotLocked(gameID, connID, engOpRemoveClient)
		if removed {
			snap, ok = final, true
		} else {
			log.Printf("D2ENGINE: missing removal reply game=%d connection=%d checkpoint=%t", gameID, connID, ok && loaded)
		}
	}
	return snap, items, merc, ok && loaded
}

func (p *d2EngineProc) stateLocked(gameID, connID uint32) ([]d2rSavedItem, *d2rMerc, bool) {
	if !p.alive {
		return nil, nil, false
	}
	var body [8]byte
	binary.LittleEndian.PutUint32(body[0:4], gameID)
	binary.LittleEndian.PutUint32(body[4:8], connID)
	if err := p.writeFrameLocked(engOpQueryState, body[:]); err != nil {
		return nil, nil, false
	}
	op, rep, err := p.responseLocked()
	if err != nil || op != engRepClientState || len(rep) < 11 || !bytes.Equal(body[:], rep[:8]) {
		return nil, nil, false
	}
	off := 8
	hasMerc := rep[off]
	off++
	var merc *d2rMerc
	if hasMerc > 1 {
		return nil, nil, false
	}
	if hasMerc != 0 {
		if off+16 > len(rep) {
			return nil, nil, false
		}
		merc = &d2rMerc{
			Kind:    binary.LittleEndian.Uint16(rep[off : off+2]),
			HireID:  binary.LittleEndian.Uint16(rep[off+2 : off+4]),
			NameID:  binary.LittleEndian.Uint16(rep[off+4 : off+6]),
			Seed:    binary.LittleEndian.Uint32(rep[off+6 : off+10]),
			Level:   rep[off+10],
			XP:      binary.LittleEndian.Uint32(rep[off+11 : off+15]),
			Alive:   rep[off+15]&1 != 0,
			Profile: rep[off+15] >> 1,
		}
		off += 16
	}
	if off+2 > len(rep) {
		return nil, nil, false
	}
	count := int(binary.LittleEndian.Uint16(rep[off : off+2]))
	off += 2
	if count > 800 || len(rep)-off != count*engineItemSize {
		return nil, nil, false
	}
	items := make([]d2rSavedItem, 0, count)
	for i := 0; i < count && off+engineItemSize <= len(rep); i++ {
		rec := rep[off : off+engineItemSize]
		off += engineItemSize
		end := 4
		for end > 0 && (rec[4+end-1] == 0 || rec[4+end-1] == ' ') {
			end--
		}
		var mods [11]uint16
		for j := range mods {
			mods[j] = binary.LittleEndian.Uint16(rec[27+2*j:])
		}
		var staffMods [3]uint16
		for j := range staffMods {
			staffMods[j] = binary.LittleEndian.Uint16(rec[engineStaffOffset+j*2:])
		}
		items = append(items, d2rSavedItem{StaffMods: staffMods, Modifiers: mods, Runeword: binary.LittleEndian.Uint16(rec[53:]), Fillers: readSocketFillers(rec[55:engineNameOffset]), ChargeUses: [8]uint8(rec[engineChargeOffset:engineStaffOffset]), Personalized: string(bytes.TrimRight(rec[engineNameOffset:engineChargeOffset], "\x00")),
			Container: rec[0],
			BodyLoc:   rec[1],
			X:         rec[2],
			Y:         rec[3],
			Code:      string(rec[4 : 4+end]),
			Quantity:  int32(binary.LittleEndian.Uint32(rec[8:12])),
			Quality:   rec[12],
			ItemLevel: rec[13],
			PrefixID:  binary.LittleEndian.Uint16(rec[14:16]),
			SuffixID:  binary.LittleEndian.Uint16(rec[16:18]),
			UniqueID:  binary.LittleEndian.Uint16(rec[18:20]),
			SetID:     binary.LittleEndian.Uint16(rec[20:22]),
			ItemSeed:  binary.LittleEndian.Uint32(rec[22:26]), Wear: rec[26], Sockets: rec[49] & 7, Ethereal: rec[49]&8 != 0, Recharged: rec[49]&16 != 0, CraftRecipe: binary.LittleEndian.Uint16(rec[50:52]), LevelPenalty: rec[52],
		})
		if !items[i].fitsEngineRecord() {
			return nil, nil, false
		}
	}
	return items, merc, true
}

func engineTickAll(gameID uint32) ([]engineS2C, []engineLevelRooms, []engineEvent) {
	if d2Engine == nil {
		return nil, nil, nil
	}
	d2Engine.tickGate.Lock()
	defer d2Engine.tickGate.Unlock()
	d2Engine.mu.Lock()
	defer d2Engine.mu.Unlock()
	if !d2Engine.alive {
		return nil, nil, nil
	}
	var body [4]byte
	binary.LittleEndian.PutUint32(body[0:4], gameID)
	if err := d2Engine.writeFrameLocked(engOpTickAll, body[:]); err != nil {
		return nil, nil, nil
	}
	var pkts []engineS2C
	rooms := d2Engine.pendingRooms
	d2Engine.pendingRooms = nil
	var events []engineEvent
	for {
		op, rep, err := d2Engine.readFrameLocked()
		if err != nil {
			return pkts, rooms, events
		}
		switch op {
		case engRepTickDone:
			return pkts, rooms, events
		case engEvtS2CPackets:
			if len(rep) > 8 {
				pkts = append(pkts, engineS2C{
					GameID:  binary.LittleEndian.Uint32(rep[0:4]),
					ConnID:  binary.LittleEndian.Uint32(rep[4:8]),
					Raw114d: append([]byte(nil), rep[8:]...),
				})
			}
		case engEvtLevelRooms:
			if lr, ok := parseLevelRoomsFrame(rep); ok {
				rooms = append(rooms, lr)
			}
		case engEvtGameEvent:
			if len(rep) >= 17 {
				events = append(events, engineEvent{
					GameID: binary.LittleEndian.Uint32(rep[0:4]),
					ConnID: binary.LittleEndian.Uint32(rep[4:8]),
					Kind:   rep[8],
					Arg1:   binary.LittleEndian.Uint32(rep[9:13]),
					Arg2:   binary.LittleEndian.Uint32(rep[13:17]),
				})
			}
		}
	}
}

func runEngineTicker(ctx context.Context) {
	const frame = 40 * time.Millisecond
	var nextReport time.Time
	ticker := time.NewTicker(frame) // 25 fps Diablo II game loop
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !hasActiveEngineWorlds() {
				continue
			}
			started := time.Now()
			pkts, rooms, events := engineTickAll(0)
			for _, lr := range rooms {
				dispatchEngineLevelRooms(lr)
			}
			for _, p := range pkts {
				dispatchEngineS2C(p)
			}
			for _, ev := range events {
				dispatchEngineEvent(ev)
			}
			advanceDeaths(time.Now())
			if elapsed := time.Since(started); elapsed > frame && !started.Before(nextReport) {
				log.Printf("D2ENGINE: slow frame %s (%d batches, %d rooms, %d events)", elapsed, len(pkts), len(rooms), len(events))
				nextReport = started.Add(10 * time.Second)
			}
		}
	}
}
