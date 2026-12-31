package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"log"
	"maps"
	"net"
	"sync"
	"time"
)

// The shared world of a D2R game:
//
// When d2engine is active (BATTLENET_D2_DATA_DIR set), each game hosts a live
// 5-act clean-room Diablo II simulation (DRLG map generation, full room reveal
// for every act/level, real NPC presets, monsters, combat, skills, missiles,
// shrines/chests/doors/waypoints, warps, item drops, XP and progression) with
// every 1.14d packet translated to D2R Switch v1.0.34.0 on the fly.
//
// When d2engine is unavailable (minimal/test deploys), the world runs in
// built-in social Act I town mode with full multiplayer visibility, analog and
// click movement relay, roster/party panels (5B/5C/4F/8B/8C/8D), emote shouts
// (3D->2C), persisted stats/quests/waypoints, and townsfolk dialogs.

const maxPlayersPerGame = 8

// Town bounds used only in built-in fallback mode (the 3x3 reveal cells).
const (
	townMinX = 0x460 * 5
	townMaxX = (0x470 + 8) * 5
	townMinY = 0x448 * 5
	townMaxY = (0x458 + 8) * 5
)

const noPartyID = uint16(0xFFFF)

// Serialize join and final teardown for a game without holding worldsMu during IPC.
var gameLifecycle [64]sync.Mutex

type characterKey struct {
	subject string
	id      uint64
}

// Keep a character exclusive through its final checkpoint, including when
// the second connection targets a different game.
var playingCharacters sync.Map

// Tick work belongs to one connection. Never hold the queue lock during
// engine IPC or storage. The final checkpoint drains accepted work first.
type tickSave struct {
	event                     engineEvent
	waypoints                 [12]byte
	unlock, fallen, inventory bool
}

type gsPlayer struct {
	tickMu     sync.Mutex
	tickQueue  []tickSave
	tickDone   chan struct{}
	tickClosed bool
	tabSaving  bool // guarded by worldsMu, defer only this owner's engine deltas

	stash *stashLease
	// Keep an engine read and its durable write in the same order, even
	// when the tick and socket readers both save this character.
	saveMu  sync.Mutex
	retired bool              // guarded by saveMu
	pending *pendingInventory // last failed full write, guarded by saveMu

	stopEngineClose func() bool

	sendMu        sync.Mutex
	closed        bool
	id            uint32
	connID        uint32
	charID        uint64
	subject       string
	class         byte
	level         uint16
	name          string
	char          d2rCharacter
	act           byte
	levelID       uint16
	x, y          uint16
	dead          bool
	rates         playerRates // local animation percentages since the last area change
	livePools     bool        // received the first 0x18 for this session
	diedAt        time.Time
	deathFinal    bool
	returning     bool
	awaitingSpawn bool
	spawnRetry    time.Time
	spawnFallback time.Time
	waypointOpen  bool
	partyID       uint16
	invitedBy     map[uint32]bool     // sender unit ids that invited this player
	visiblePeers  map[uint32]bool     // guarded by worldsMu
	monsterPaths  monsterPaths        // movement actually sent to this viewer, guarded by worldsMu
	knownRooms    map[engineRoom]bool // rooms received from d2engine for current act
	activeRooms   map[engineRoom]bool // rooms currently loaded on client via 0x07/0x08
	ready         bool                // join burst queued: may receive and be seen
	pendingEngine [][]byte            // engine S2C/room frames queued before enterTown()
	out           chan []byte
	pongs         chan heartbeatReply
	conn          net.Conn
	world         *gsWorld
}

type gsWorld struct {
	partyMu      sync.Mutex // serialize membership changes through engine delivery
	gameID       uint32
	seed         uint32
	difficulty   byte
	createdAt    time.Time
	engineBacked bool
	nextPartyID  uint16
	players      map[uint32]*gsPlayer
	byConn       map[uint32]*gsPlayer
	departures   map[uint32]bool // player GUID -> engine removal finished, guarded by worldsMu
}

var (
	worldsMu sync.Mutex
	worlds   = map[uint32]*gsWorld{}
	// A seat can be claimed before the old world's last teardown completes.
	// Engine replies in flight must not match the first player in a rebuilt world.
	nextEngineConn uint32 // guarded by worldsMu, passed to a signed engine handle

)

func randomSeed() uint32 {
	var b [4]byte
	if _, err := rand.Read(b[:]); err == nil {
		if s := binary.LittleEndian.Uint32(b[:]); s != 0 {
			return s
		}
	}
	return townSeed
}

// joinWorld seats a new player in the game's world (creating the world and,
// when d2engine is available, the 5-act engine GameInstance) and starts its
// writer. ok=false when the game is full.
func joinWorld(join pendingJoin, conn net.Conn) (*gsPlayer, *engineJoinResult, bool) {
	if join.difficulty > 2 {
		return nil, nil, false
	}
	key := characterKey{join.subject, join.charID}
	if key.subject == "" || key.id == 0 {
		return nil, nil, false
	}
	if _, busy := playingCharacters.LoadOrStore(key, struct{}{}); busy {
		return nil, nil, false
	}
	var stash *stashLease
	held := true
	defer func() {
		if held {
			stash.release()
			playingCharacters.Delete(key)
		}
	}()
	if saved, ok := findCharacter(join.subject, join.charID); ok && saved.runtimeFlags()&0x64 == join.char.runtimeFlags()&0x64 {
		join.char = saved
	} else {
		return nil, nil, false
	}
	c := join.char.forDifficulty(join.difficulty)
	if c.fallen() || !c.canPlayDifficulty(uint64(join.difficulty)) {
		return nil, nil, false
	}
	c.Skills = maps.Clone(c.Skills)
	if c.Name == "" {
		c.Name = join.name
	}
	if c.Name == "" {
		c.Name = "Player"
	}

	// Reading a leased stash can wait on storage. Do it before either
	// the lifecycle lock or tick gate. The reservation protects the copy.
	var items []d2rSavedItem
	if join.gameID != 0 && engineAvailable() {
		stash = acquireStash(join.subject, c)
		var valid bool
		items, valid = stash.restore(c)
		if !valid {
			return nil, nil, false
		}
	}
	lock := &gameLifecycle[join.gameID%64]
	lock.Lock()
	defer lock.Unlock()
	worldsMu.Lock()
	w := worlds[join.gameID]
	created := false
	if join.gameID == 0 || w == nil {
		seed := uint32(townSeed)
		if engineAvailable() {
			seed = randomSeed()
		}
		w = &gsWorld{
			gameID:      join.gameID,
			seed:        seed,
			difficulty:  join.difficulty,
			createdAt:   time.Now().UTC(),
			nextPartyID: 1,
			players:     map[uint32]*gsPlayer{},
			byConn:      map[uint32]*gsPlayer{},
		}
		if join.gameID != 0 {
			worlds[join.gameID] = w
		}
		created = true
	}
	if len(w.players) >= maxPlayersPerGame {
		worldsMu.Unlock()
		return nil, nil, false
	}
	for {
		nextEngineConn = nextEngineConn%0x7fffffff + 1
		if w.byConn[nextEngineConn] == nil {
			break
		}
	}
	connID := nextEngineConn
	fallbackID := uint32(1)
	for w.players[fallbackID] != nil {
		fallbackID++
	}
	worldsMu.Unlock()

	// Spin up engine game & client outside worldsMu so slow DRLG generation never
	// stalls other games' movement relays. Never route unassociated probes
	// (gameID == 0) through d2engine so stale/probe sockets cannot collide on ID 0.
	var engJoin *engineJoinResult
	if engineAvailable() && w.gameID != 0 {
		if created {
			if !engineCreateGame(w.gameID, w.seed, w.difficulty, c.CurrentAct) {
				worldsMu.Lock()
				delete(worlds, w.gameID)
				worldsMu.Unlock()
				return nil, nil, false
			}
			worldsMu.Lock()
			w.engineBacked = true
			worldsMu.Unlock()
		}
		worldsMu.Lock()
		useEng := w.engineBacked
		worldsMu.Unlock()
		if useEng {
			d2Engine.tickGate.RLock()
			defer d2Engine.tickGate.RUnlock()
			res, ok := engineAddClient(w.gameID, connID, c)
			if !ok || !engineLoadTabs(w.gameID, connID, items, c.Merc, stash) {
				if ok {
					engineRemoveClient(w.gameID, connID)
				}
				if created {
					worldsMu.Lock()
					delete(worlds, w.gameID)
					worldsMu.Unlock()
					engineDestroyGame(w.gameID)
				}
				return nil, nil, false
			}
			engJoin = res
		}
	}

	if engJoin == nil {
		stash.release()
		stash = nil
	}
	p := &gsPlayer{
		stash:       stash,
		id:          fallbackID,
		connID:      connID,
		charID:      join.charID,
		subject:     join.subject,
		class:       join.class,
		level:       uint16(c.Level),
		name:        c.Name,
		char:        c,
		act:         c.CurrentAct,
		levelID:     townArea,
		x:           spawnX,
		y:           spawnY,
		partyID:     noPartyID,
		invitedBy:   map[uint32]bool{},
		knownRooms:  map[engineRoom]bool{},
		activeRooms: map[engineRoom]bool{},
		out:         make(chan []byte, 512),
		pongs:       make(chan heartbeatReply, 512),
		conn:        conn,
		world:       w,
	}
	if engJoin != nil {
		if engJoin.lifetime != nil {
			p.stopEngineClose = context.AfterFunc(engJoin.lifetime, func() { _ = conn.Close() })
		}
		p.id = engJoin.PlayerGUID
		p.act = engJoin.Act
		p.levelID = engJoin.LevelID
		p.x = engJoin.X
		p.y = engJoin.Y
		// Build the initial room window and character snapshot before
		// publishing byConn. Later movement must not reset that window.
		engJoin.initialUPD = engineJoinBurst(p, engJoin, join.flags())
	}

	worldsMu.Lock()
	w.players[p.id] = p
	w.byConn[p.connID] = p
	worldsMu.Unlock()

	held = false
	go p.writer(join.load)
	return p, engJoin, true
}

type heartbeatReply struct {
	data     []byte
	received time.Time
}

// A single writer keeps the join burst and each game update intact.
// Prefer an outstanding ping between updates. If both queues stay
// busy, alternate so neither gameplay nor control traffic can starve.
func (p *gsPlayer) nextWrite(preferUpdate bool) ([]byte, time.Time) {
	if preferUpdate {
		select {
		case b := <-p.out:
			return b, time.Time{}
		default:
		}
	} else {
		select {
		case reply := <-p.pongs:
			return reply.data, reply.received
		default:
		}
	}
	select {
	case b := <-p.out:
		return b, time.Time{}
	case reply := <-p.pongs:
		return reply.data, reply.received
	}
}

func (p *gsPlayer) writer(load *joinLoad) {
	var preferUpdate bool
	for {
		var b []byte
		var received time.Time
		if load != nil {
			b = <-p.out
		} else {
			b, received = p.nextWrite(preferUpdate)
		}
		if b == nil { // leave closed the update queue
			return
		}
		preferUpdate = !received.IsZero()
		_ = p.conn.SetWriteDeadline(time.Now().Add(2 * time.Minute))
		if n, err := p.conn.Write(b); err != nil || n != len(b) {
			log.Printf("D2GS player %d: write stopped sent=%d expected=%d heartbeat=%t updates=%d", p.id, n, len(b), preferUpdate, len(p.out))
			p.conn.Close()
			for range p.out {
			}
			return
		}
		if preferUpdate && time.Since(received) >= time.Second {
			log.Printf("D2GS player %d: delayed pong elapsed_ms=%d updates=%d", p.id, time.Since(received).Milliseconds(), len(p.out))
		}
		if load != nil && len(b) > 0 && load.burst.CompareAndSwap(&b[0], nil) {
			load.progress(true)
			load = nil
		}
	}
}

// send queues bytes for this player in order. A client too slow to drain 512
// queued packets is cut off rather than allowed to stall the game.
func (p *gsPlayer) send(b []byte) {
	if len(b) == 0 {
		return
	}
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	if p.closed {
		return
	}
	select {
	case p.out <- b:
	default:
		// Callers may hold worldsMu. A TLS close can block on network I/O.
		// Stop accepting sends before scheduling exactly one disconnect.
		p.closed = true
		go p.conn.Close()
		log.Printf("D2GS player %d: send queue full, closing", p.id)
	}
}

// Match GameInstance.inRange for gateway-originated updates. The engine
// uses a circular radius in subtiles, independent of room boundaries.
func (p *gsPlayer) inPeerRange(x, y uint16) bool {
	const viewRadius = 90
	dx, dy := int64(p.x)-int64(x), int64(p.y)-int64(y)
	return dx*dx+dy*dy <= viewRadius*viewRadius
}

// The first visibility update can arrive on either side of enterTown.
// Assign a peer once per viewer until it leaves view or changes levels.
func (p *gsPlayer) assignPeerLocked(id uint32, class byte, name string, x, y uint16) []byte {
	if _, gone := p.world.departures[id]; gone || p.visiblePeers[id] {
		return nil
	}
	var out []byte
	if p.world.engineBacked {
		var ok bool
		out, ok = p.ensureRoomForSubtileLocked(x, y)
		if !ok {
			return nil
		}
	}
	if p.visiblePeers == nil {
		p.visiblePeers = make(map[uint32]bool)
	}
	p.visiblePeers[id] = true
	out = append(out, assignPlayer(id, class, name, x, y)...)
	return append(out, buildPlayerAlignmentA8(id)...)
}

// enterTown runs once the player's own join burst is queued: every player
// receives PlayerInGame (5B) roster entries and AssignPlayer (59) units for
// players in the same level.
func (p *gsPlayer) enterTown() {
	worldsMu.Lock()
	defer worldsMu.Unlock()
	p.ready = true
	// Flush any engine S2C packets emitted between engineAddClient and enterTown
	// (e.g. tick-1 town NPCs, objects, and warps) so nothing is ever lost.
	for _, buf := range p.pendingEngine {
		p.send(buf)
	}
	p.pendingEngine = nil
	// Announce self to self for the Party/Roster screen.
	p.send(buildPlayerInGame5B(p.id, p.class, p.name, p.level, p.partyID))
	for _, o := range p.world.players {
		if o == p || !o.ready {
			continue
		}
		// Roster entries both ways (game-wide, regardless of act/level).
		p.send(buildPlayerInGame5B(o.id, o.class, o.name, o.level, o.partyID))
		o.send(buildPlayerInGame5B(p.id, p.class, p.name, p.level, p.partyID))
		// Physical unit assignment when in the same level.
		if o.levelID == p.levelID && (!p.world.engineBacked || p.inPeerRange(o.x, o.y)) {
			p.send(p.assignPeerLocked(o.id, o.class, o.name, o.x, o.y))
			o.sendOrQueueEngineLocked(o.assignPeerLocked(p.id, p.class, p.name, p.x, p.y))
		}
	}
}

func (p *gsPlayer) checkpointInventory() {
	p.checkpointEvent(nil)
}

// A death pile stays private until both carried and stashed gold are
// durable. The engine repeats an unacknowledged pile ID once a second.
func (p *gsPlayer) checkpointEvent(death *engineEvent) {
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	if p.retired {
		return
	}
	snap, items, merc, ok := d2Engine.checkpoint(p.world.gameID, p.connID, false)
	if !ok {
		return
	}
	p.applySnapshot(snap)
	if death != nil {
		p.send(buildStatU32(statExperience, snap.XP))
	}
	saved := p.saveInventory(snap, items, merc, 0, nil)
	if saved && death != nil && death.Arg2 != 0 {
		raw := binary.LittleEndian.AppendUint32(nil, death.Arg2)
		if _, ok := d2Engine.dropCommand(engOpDeathGold, p.world.gameID, p.connID, raw); !ok {
			log.Printf("D2GS: death pile not published game=%d connection=%d", p.world.gameID, p.connID)
		}
	}
}

// leave removes the player, persists its character snapshot to Postgres, tells
// other players to drop its unit (0A) and roster entry (5C), and tears down
// empty engine worlds.
func (p *gsPlayer) leave() {
	p.tickMu.Lock()
	p.tickClosed = true
	done := p.tickDone
	p.tickMu.Unlock()
	if done != nil {
		<-done
	}
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	if p.retired {
		return
	}
	p.retired = true
	defer func() {
		key := characterKey{p.subject, p.charID}
		// Hand off only a live session's reservation. Neither a stale rejoin
		// nor a second character can spend these items while storage is down.
		if p.pending != nil && holdFinalInventory(key, p.pending) {
			log.Printf("D2GS: holding final inventory for retry character=%d", key.id)
			return
		}
		p.stash.release()
		playingCharacters.Delete(key)
	}()
	if p.stopEngineClose != nil {
		p.stopEngineClose()
	}
	lock := &gameLifecycle[p.world.gameID%64]
	lock.Lock()
	p.world.partyMu.Lock()
	worldsMu.Lock()
	engineBacked := p.world.engineBacked
	gameID := p.world.gameID
	connID := p.connID
	delete(p.world.players, p.id)
	delete(p.world.byConn, p.connID)
	empty := len(p.world.players) == 0
	if empty && worlds[gameID] == p.world {
		delete(worlds, gameID)
	}
	if engineBacked && !empty {
		// A tick can already contain this player, or still see it until
		// the engine processes the final checkpoint.
		if p.world.departures == nil {
			p.world.departures = make(map[uint32]bool)
		}
		p.world.departures[p.id] = false
	}
	for _, o := range p.world.players {
		delete(o.invitedBy, p.id)
		visible := o.visiblePeers[p.id]
		delete(o.visiblePeers, p.id)
		// A physical assignment may precede either roster entry. Keep
		// removal behind that assignment through loading and stash saves.
		var out []byte
		if visible {
			out = binary.LittleEndian.AppendUint32([]byte{0x0a, 0}, p.id)
		}
		if p.ready && o.ready {
			out = append(out, buildPlayerLeft5C(p.id)...)
		}
		o.sendOrQueueEngineLocked(out)
	}
	changes := p.world.disbandSoloLocked(p.partyID, nil)
	p.sendMu.Lock()
	p.closed = true
	close(p.out)
	p.sendMu.Unlock()
	worldsMu.Unlock()
	if engineBacked && len(changes) != 0 {
		enginePartyChanges(gameID, changes)
	}
	p.world.partyMu.Unlock()

	if engineBacked {
		snap, items, merc, ok := d2Engine.checkpoint(gameID, connID, true)
		if empty {
			engineDestroyGame(gameID)
		} else {
			worldsMu.Lock()
			p.world.departures[p.id] = true
			worldsMu.Unlock()
		}
		// The engine seat is gone. Keep character and stash reservations
		// through persistence, without delaying unrelated game lifecycles.
		lock.Unlock()
		if ok {
			p.saveInventory(snap, items, merc, 0, nil)
		}
	} else {
		lock.Unlock()
		// Persist any stat/gold/quest changes made in fallback mode.
		snap := &charSnapshot{
			Level:      p.char.Level,
			Strength:   p.char.Strength,
			Dexterity:  p.char.Dexterity,
			Vitality:   p.char.Vitality,
			Energy:     p.char.Energy,
			HP:         p.char.HP,
			MaxHP:      p.char.MaxHP,
			Mana:       p.char.Mana,
			MaxMana:    p.char.MaxMana,
			Stamina:    p.char.Stamina,
			MaxStamina: p.char.MaxStamina,
			Gold:       p.char.Gold,
			XP:         p.char.XP,
			StatPts:    p.char.StatPts,
			SkillPts:   p.char.SkillPts,
			Skills:     p.char.Skills,
			CurrentAct: p.act,
			Stages:     p.char.QuestStages[p.world.difficulty],
		}
		saveCharacterSnapshot(p.subject, p.charID, snap, 0, nil, nil, p.world.difficulty)
	}
}

func (p *gsPlayer) broadcastLevel(b []byte) {
	worldsMu.Lock()
	defer worldsMu.Unlock()
	p.broadcastLevelLocked(b)
}

func (p *gsPlayer) broadcastLevelLocked(b []byte) {
	for _, o := range p.world.players {
		if o != p && o.ready && o.levelID == p.levelID {
			o.send(b)
		}
	}
}

func (p *gsPlayer) broadcastGame(b []byte, includeSelf bool) {
	worldsMu.Lock()
	defer worldsMu.Unlock()
	p.broadcastGameLocked(b, includeSelf)
}

func (p *gsPlayer) broadcastGameLocked(b []byte, includeSelf bool) {
	for _, o := range p.world.players {
		if !o.ready {
			continue
		}
		if o == p && !includeSelf {
			continue
		}
		o.send(b)
	}
}

func inTown(x, y uint16) bool {
	return x >= townMinX && x < townMaxX && y >= townMinY && y < townMaxY
}

// analogMove handles c2s 42 `42 | u16 stick | u16 curX | u16 curY`.
func (p *gsPlayer) analogMove(pkt []byte) {
	stick := binary.LittleEndian.Uint16(pkt[1:3])
	x, y := binary.LittleEndian.Uint16(pkt[3:5]), binary.LittleEndian.Uint16(pkt[5:7])
	worldsMu.Lock()
	eng, level := p.world.engineBacked, p.levelID
	allowed := p.canMoveLocked(x, y)
	worldsMu.Unlock()
	if !allowed || (!eng && !inTown(x, y)) {
		return
	}
	// Never hold the world lock over IPC. The engine may reject a stale
	// report or transfer the player before the next room event arrives.
	ax, ay := x, y
	if eng {
		var ok bool
		ax, ay, ok = engineAnalogPosition(p.world.gameID, p.connID, level, x, y, stick)
		if !ok {
			return
		}
	}
	worldsMu.Lock()
	defer worldsMu.Unlock()
	if p.levelID != level || !p.canMoveLocked(x, y) {
		return
	}
	if ax != x || ay != y {
		p.x, p.y = ax, ay
		if add, ok := p.ensureRoomForSubtileLocked(ax, ay); ok {
			p.sendOrQueueEngineLocked(append(add, playerReassign(p.id, ax, ay)...))
		}
		return
	}
	p.commitMoveLocked(ax, ay)
	if eng {
		p.sendOrQueueEngineLocked(p.syncRoomWindowLocked(ax, ay))
	}
	out := make([]byte, 13)
	out[0] = 0x24
	binary.LittleEndian.PutUint32(out[2:6], p.id)
	binary.LittleEndian.PutUint16(out[6:8], stick)
	binary.LittleEndian.PutUint16(out[9:11], x)
	binary.LittleEndian.PutUint16(out[11:13], y)
	if !eng {
		p.broadcastLevelLocked(out)
		return
	}
	// Stick reports can arrive between a removal and the next visibility
	// tick. Let the engine introduce the player again before relaying them.
	for _, o := range p.world.players {
		if o == p || !o.ready || o.levelID != level || !o.visiblePeers[p.id] || !o.inPeerRange(ax, ay) {
			continue
		}
		room, ok := o.ensureRoomForSubtileLocked(ax, ay)
		if !ok {
			continue
		}
		update := out
		if len(room) != 0 {
			update = append(room, out...)
		}
		o.sendOrQueueEngineLocked(update)
	}
}

// walkTo handles c2s 01 (walk) / 03 (run): target @1, current position @5.
func (p *gsPlayer) walkTo(pkt []byte) {
	tx, ty := binary.LittleEndian.Uint16(pkt[1:3]), binary.LittleEndian.Uint16(pkt[3:5])
	cx, cy := binary.LittleEndian.Uint16(pkt[5:7]), binary.LittleEndian.Uint16(pkt[7:9])
	worldsMu.Lock()
	if p.world.engineBacked {
		// Confirm the reported spawn, but only engine steps can advance
		// the player or tell peers which cells the path actually crossed.
		allowed := p.canMoveLocked(cx, cy)
		if allowed && p.awaitingSpawn {
			p.commitMoveLocked(p.x, p.y)
		}
		worldsMu.Unlock()
		if !allowed {
			return
		}
		if raw := translateC2SUPDTo114d(pkt); len(raw) > 0 {
			engineClientCmd(p.world.gameID, p.connID, raw)
		}
		return
	}
	worldsMu.Unlock()
	if !inTown(tx, ty) || !inTown(cx, cy) || !p.acceptMove(cx, cy, tx, ty) {
		return
	}
	mode := byte(0x01) // walk
	if pkt[0] == 0x03 {
		mode = 0x17 // run
	}
	out := make([]byte, 16)
	out[0] = 0x0F
	binary.LittleEndian.PutUint32(out[2:6], p.id)
	out[6] = mode
	binary.LittleEndian.PutUint16(out[7:9], tx)
	binary.LittleEndian.PutUint16(out[9:11], ty)
	binary.LittleEndian.PutUint16(out[12:14], cx)
	binary.LittleEndian.PutUint16(out[14:16], cy)
	p.broadcastLevel(out)
}

// handleShout handles c2s 3D (emote wheel shouts) by broadcasting S2C 2C PlaySound.
func (p *gsPlayer) handleShout(pkt []byte) {
	if len(pkt) < 3 {
		return
	}
	soundID := binary.LittleEndian.Uint16(pkt[1:3])
	p.broadcastGame(buildPlaySound2C(0, p.id, soundID), true)
}

// Once grouped, a player cannot accept a competing or reciprocal offer.
// Members of the new party receive their shared relation below.
func (p *gsPlayer) clearInvitationsLocked() {
	for id := range p.invitedBy {
		if other := p.world.players[id]; other != nil && other.ready && other.partyID != p.partyID {
			other.send(buildPartyRelation8B(p.id, 0))
			p.send(buildPartyRelation8B(id, 0))
		}
	}
	clear(p.invitedBy)
}

// Called with partyMu and worldsMu held. A dissolved party must not leave
// a member unable to receive fresh invitations, even in a different area.
func (w *gsWorld) disbandSoloLocked(id uint16, changes []partyChange) []partyChange {
	if id == noPartyID || id == 0 {
		return changes
	}
	var last *gsPlayer
	for _, member := range w.players {
		if member.partyID != id {
			continue
		}
		if last != nil {
			return changes
		}
		last = member
	}
	if last != nil {
		changes = append(changes, last.releasePartyLocked())
	}
	return changes
}

func (p *gsPlayer) releasePartyLocked() partyChange {
	p.partyID = noPartyID
	for _, o := range p.world.players {
		if !o.ready {
			continue
		}
		o.send(buildAssignToParty8D(p.id, noPartyID))
		if o.invitedBy[p.id] {
			delete(o.invitedBy, p.id)
			o.send(buildPartyRelation8B(p.id, 0))
			p.send(buildPartyRelation8B(o.id, 0))
		}
	}
	return partyChange{p.connID, noPartyID}
}

// handlePartyAction handles D2R UPD c2s 4F `4F | u8 action | u32 targetPlayerId`
// (verified against D2R Switch v1.0.35.0 0x2e1cc0 + 0x2e1de0):
//   - 0x04: invite player to party (8B state=2 "ACCEPT" to target, state=4 "CANCEL" to inviter)
//   - 0x05: cancel invite (8B state=0 to both)
//   - 0x06: accept invite (forms or joins party; 8D + 8B state=1; emits d2r_party_sessions Reward!)
//   - 0x07: leave party (8D noPartyID + 8B state=0)
func (p *gsPlayer) handlePartyAction(pkt []byte) {
	if len(pkt) < 6 {
		return
	}
	action := pkt[1]
	targetID := binary.LittleEndian.Uint32(pkt[2:6])

	var partyEmit []string
	var gameID uint32
	var createdNano int64

	w := p.world
	w.partyMu.Lock()
	worldsMu.Lock()
	if !p.ready || w.players[p.id] != p {
		worldsMu.Unlock()
		w.partyMu.Unlock()
		return
	}
	var changes []partyChange
	gameID = w.gameID
	createdNano = w.createdAt.UnixNano()
	target := w.players[targetID]

	switch action {
	case 0x04: // invite
		if target != nil && target != p && target.ready && target.partyID == noPartyID && !target.invitedBy[p.id] {
			target.invitedBy[p.id] = true
			target.send(buildPartyRelation8B(p.id, 2)) // 2 = they invited you (ACCEPT)
			p.send(buildPartyRelation8B(target.id, 4)) // 4 = you invited them (CANCEL)
		}
	case 0x05: // cancel invite
		if target != nil && target != p && target.ready && target.invitedBy[p.id] {
			delete(target.invitedBy, p.id)
			if p.invitedBy[target.id] {
				// The reverse offer is still open.
				target.send(buildPartyRelation8B(p.id, 4))
				p.send(buildPartyRelation8B(target.id, 2))
			} else {
				target.send(buildPartyRelation8B(p.id, 0))
				p.send(buildPartyRelation8B(target.id, 0))
			}
		}
	case 0x06: // accept invite from target
		if target != nil && target != p && target.ready && p.partyID == noPartyID && p.invitedBy[target.id] {
			pid := target.partyID
			if pid == noPartyID {
				pid = w.nextPartyID
				w.nextPartyID++
				if w.nextPartyID == noPartyID || w.nextPartyID == 0 {
					w.nextPartyID = 1
				}
				target.partyID = pid
				changes = append(changes, partyChange{target.connID, pid})
			}
			p.partyID = pid
			changes = append(changes, partyChange{p.connID, pid})
			for _, o := range w.players {
				if !o.ready {
					continue
				}
				o.send(buildAssignToParty8D(target.id, pid))
				o.send(buildAssignToParty8D(p.id, pid))
			}
			// Both newly grouped players may have other pending offers.
			// Publish the roster first so neutral updates cannot overwrite
			// the final in-party relation on either client.
			p.clearInvitationsLocked()
			target.clearInvitationsLocked()
			for _, o := range w.players {
				if !o.ready || o == p || o.partyID != pid {
					continue
				}
				p.send(buildPartyRelation8B(o.id, 1))
				o.send(buildPartyRelation8B(p.id, 1))
			}
			// Record Rewards party session for both players.
			if p.subject != "" {
				partyEmit = append(partyEmit, p.subject)
			}
			if target.subject != "" {
				partyEmit = append(partyEmit, target.subject)
			}
		}
	case 0x07: // leave party (client sends targetID == p.id or another member)
		if p.partyID != noPartyID {
			oldParty := p.partyID
			changes = append(changes, p.releasePartyLocked())
			for _, o := range w.players {
				if !o.ready || o.partyID != oldParty {
					continue
				}
				o.send(buildPartyRelation8B(p.id, 0))
				p.send(buildPartyRelation8B(o.id, 0))
			}
			changes = w.disbandSoloLocked(oldParty, changes)
		}
	}
	engineBacked := w.engineBacked
	worldsMu.Unlock()
	if engineBacked && len(changes) != 0 {
		enginePartyChanges(gameID, changes)
	}
	w.partyMu.Unlock()

	for _, subj := range partyEmit {
		emitD2RPartySession(subj, gameID, createdNano)
	}
}

// handleStatAlloc handles c2s 3A `3A | u16 stat | u16 count`.
func (p *gsPlayer) handleStatAlloc(pkt []byte) {
	if len(pkt) < 5 {
		return
	}
	statID := binary.LittleEndian.Uint16(pkt[1:3])
	count := binary.LittleEndian.Uint16(pkt[3:5])
	if statID > 3 {
		return
	}
	if count == 0 {
		count = 1
	}

	worldsMu.Lock()
	eng := p.world.engineBacked
	worldsMu.Unlock()

	if eng {
		p.saveMu.Lock()
		defer p.saveMu.Unlock()
		if p.retired {
			return
		}
		if snap, ok := engineClientStat(p.world.gameID, p.connID, statID, count); ok {
			p.applySnapshot(snap)
			saveCharacterSnapshot(p.subject, p.charID, snap, 0, nil, nil, p.world.difficulty)
			p.sendLiveStats()
		}
		return
	}

	worldsMu.Lock()
	if p.char.StatPts > 0 {
		spend := count
		if spend > p.char.StatPts {
			spend = p.char.StatPts
		}
		switch statID {
		case statStrength:
			p.char.Strength += spend
		case statEnergy:
			p.char.Energy += spend
			p.char.MaxMana += uint32(spend) * 2
			p.char.Mana = p.char.MaxMana
		case statDexterity:
			p.char.Dexterity += spend
		case statVitality:
			p.char.Vitality += spend
			p.char.MaxHP += uint32(spend) * 2
			p.char.HP = p.char.MaxHP
			p.char.MaxStamina += uint32(spend)
			p.char.Stamina = p.char.MaxStamina
		}
		p.char.StatPts -= spend
	}
	c := p.char
	worldsMu.Unlock()
	p.send(buildCharacterStats(c))
}

func (p *gsPlayer) sendLiveStats() {
	worldsMu.Lock()
	defer worldsMu.Unlock()
	p.sendOrQueueEngineLocked(p.liveStatsLocked())
}

func (p *gsPlayer) applySnapshot(snap *charSnapshot) {
	if snap == nil {
		return
	}
	worldsMu.Lock()
	defer worldsMu.Unlock()
	if snap.WeaponSets != nil {
		p.char.WeaponSets = snap.WeaponSets
	}
	if snap.Level > 0 {
		p.char.Level = snap.Level
		p.level = uint16(snap.Level)
	}
	if snap.Strength > 0 {
		p.char.Strength = snap.Strength
	}
	if snap.Dexterity > 0 {
		p.char.Dexterity = snap.Dexterity
	}
	if snap.Vitality > 0 {
		p.char.Vitality = snap.Vitality
	}
	if snap.Energy > 0 {
		p.char.Energy = snap.Energy
	}
	if snap.MaxHP > 0 {
		p.char.MaxHP = snap.MaxHP
		if !p.livePools {
			p.char.HP = snap.HP
		}
	}
	if snap.MaxMana > 0 {
		p.char.MaxMana = snap.MaxMana
		if !p.livePools {
			p.char.Mana = snap.Mana
		}
	}
	if snap.MaxStamina > 0 {
		p.char.MaxStamina = snap.MaxStamina
		if !p.livePools {
			p.char.Stamina = snap.Stamina
		}
	}
	p.char.Gold = snap.Gold
	if snap.HasStashGold {
		p.char.StashGold = snap.StashGold
	}
	p.char.XP = snap.XP
	p.char.StatPts = snap.StatPts
	p.char.SkillPts = snap.SkillPts
	if snap.Skills != nil {
		p.char.Skills = maps.Clone(snap.Skills)
	}
	p.char.CurrentAct = snap.CurrentAct
}

// A movement includes the client's current position. Never let a delayed
// report from the death site take the character straight back out of town.
func (p *gsPlayer) acceptMove(cx, cy, x, y uint16) bool {
	worldsMu.Lock()
	defer worldsMu.Unlock()
	if !p.canMoveLocked(cx, cy) {
		return false
	}
	p.commitMoveLocked(x, y)
	return true
}

func (p *gsPlayer) canMoveLocked(cx, cy uint16) bool {
	if p.dead || p.returning {
		return false
	}
	if p.awaitingSpawn {
		dx, dy := int(cx)-int(p.x), int(cy)-int(p.y)
		// Outdoor transitions can include both sides of the town boundary.
		// Nearby coordinates alone do not confirm the client left combat.
		if dx >= -32 && dx <= 32 && dy >= -32 && dy <= 32 {
			for room := range p.knownRooms {
				if uint16(room.Area) == p.levelID && roomContainsTile(room, int(cx)/5, int(cy)/5) {
					return true
				}
			}
		}

		if p.spawnRetry.IsZero() {
			p.spawnRetry = time.Now().Add(250 * time.Millisecond)
		}
		return false
	}
	return true
}

func (p *gsPlayer) commitMoveLocked(x, y uint16) {
	p.awaitingSpawn = false
	p.spawnRetry, p.spawnFallback = time.Time{}, time.Time{}
	p.x, p.y = x, y
}

func playerReassign(id uint32, x, y uint16) []byte {
	b := binary.LittleEndian.AppendUint32([]byte{0x15, 0}, id)
	b = binary.LittleEndian.AppendUint16(b, x)
	b = binary.LittleEndian.AppendUint16(b, y)
	return append(b, 1)
}

// worldPlayerInfo snapshots the live players in a game for GameDetail.
type worldPlayerInfo struct {
	Name  string
	Class byte
	Level uint16
}

func liveWorldPlayers(gameID uint32) []worldPlayerInfo {
	worldsMu.Lock()
	defer worldsMu.Unlock()
	w := worlds[gameID]
	if w == nil {
		return nil
	}
	out := make([]worldPlayerInfo, 0, len(w.players))
	for _, p := range w.players {
		out = append(out, worldPlayerInfo{Name: p.name, Class: p.class, Level: p.level})
	}
	return out
}

// The single ticker calls this only after dispatching the previous frame.
// A completed removal cannot appear in the next engine snapshot. Keep
// unfinished departures blocked even if the checkpoint spans several ticks.
func beginEngineFrame() bool {
	worldsMu.Lock()
	defer worldsMu.Unlock()
	active := false
	for _, w := range worlds {
		if !w.engineBacked || len(w.players) == 0 {
			continue
		}
		active = true
		for id, removed := range w.departures {
			if removed {
				delete(w.departures, id)
			}
		}
	}
	return active
}

func lookupWorldPlayer(gameID, connID uint32) *gsPlayer {
	worldsMu.Lock()
	defer worldsMu.Unlock()
	w := worlds[gameID]
	if w == nil {
		return nil
	}
	return w.byConn[connID]
}

// roomAddRadiusTiles / roomRemoveRadiusTiles bound the client's active 0x07
// room pool (~20-36 rooms around the player, matching real Battle.net and
// avoiding D2R's client room-pool overflow when sending whole-act room lists).
// Distances are measured to each 8x8 room rectangle so every tile within
// VIEW_RADIUS (90 subtiles = 18 tiles) is guaranteed to have an active room.
const (
	roomTileSpan          = 8
	roomAddRadiusTiles    = 20
	roomRemoveRadiusTiles = 32
)

func roomTileBounds(rm engineRoom) (w, h int) {
	w, h = int(rm.TileW), int(rm.TileH)
	if w <= 0 {
		w = roomTileSpan
	}
	if h <= 0 {
		h = roomTileSpan
	}
	return w, h
}

func roomContainsTile(rm engineRoom, tx, ty int) bool {
	w, h := roomTileBounds(rm)
	return tx >= int(rm.TileX) && tx < int(rm.TileX)+w &&
		ty >= int(rm.TileY) && ty < int(rm.TileY)+h
}

func roomRectDistTiles(rm engineRoom, px, py uint16) int {
	ptx, pty := int(px)/5, int(py)/5
	w, h := roomTileBounds(rm)
	minX, maxX := int(rm.TileX), int(rm.TileX)+w-1
	minY, maxY := int(rm.TileY), int(rm.TileY)+h-1
	var dx, dy int
	if ptx < minX {
		dx = minX - ptx
	} else if ptx > maxX {
		dx = ptx - maxX
	}
	if pty < minY {
		dy = minY - pty
	} else if pty > maxY {
		dy = pty - maxY
	}
	if dx > dy {
		return dx
	}
	return dy
}

// ensureRoomForSubtileLocked guarantees that the client has an active 0x07
// room covering subtile (x, y). Returns (addPkt, true) if already active or
// newly added from knownRooms, or (nil, false) if (x, y) is outside all known
// rooms (in which case the caller drops the coordinate packet to avoid a
// client pRoom1 == NULL assertion in S2C 0x15).
func (p *gsPlayer) ensureRoomForSubtileLocked(x, y uint16) ([]byte, bool) {
	tx, ty := int(x)/5, int(y)/5
	for rm := range p.activeRooms {
		if roomContainsTile(rm, tx, ty) {
			return nil, true
		}
	}
	for rm := range p.knownRooms {
		if roomContainsTile(rm, tx, ty) {
			p.activeRooms[rm] = true
			return buildAddRoom07(rm.TileX, rm.TileY, rm.Area), true
		}
	}
	return nil, false
}

// selectInitialRooms returns the rooms within roomAddRadiusTiles of (px, py)
// for engineJoinBurst and records them in p.activeRooms.
// Only called before this player is visible to the ticker.
func (p *gsPlayer) selectInitialRooms(rooms []engineRoom, px, py uint16) []engineRoom {
	clear(p.activeRooms)
	var picked []engineRoom
	for _, rm := range rooms {
		p.knownRooms[rm] = true
		if roomRectDistTiles(rm, px, py) <= roomAddRadiusTiles && !p.activeRooms[rm] {
			p.activeRooms[rm] = true
			picked = append(picked, rm)
		}
	}
	// Fallback: if no room was within 20 tiles, include up to 16 nearest rooms.
	if len(picked) == 0 && len(rooms) > 0 {
		limit := len(rooms)
		if limit > 16 {
			limit = 16
		}
		for _, rm := range rooms[:limit] {
			if !p.activeRooms[rm] {
				p.activeRooms[rm] = true
				picked = append(picked, rm)
			}
		}
	}
	return picked
}

// syncRoomWindowLocked diffs p.activeRooms against p.knownRooms around (px, py),
// emitting 0x08 RemoveRoom for far rooms first and 0x07 AddRoom for newly-nearby rooms.
// Small indoor dungeon levels (<= 64 rooms) stay fully loaded so floor-wide warps and
// monsters never fall out of active client rooms.
func (p *gsPlayer) syncRoomWindowLocked(px, py uint16) []byte {
	if !isOutdoorLevel(p.levelID) && len(p.knownRooms) <= 64 {
		return nil
	}
	var out []byte
	for rm := range p.activeRooms {
		if roomRectDistTiles(rm, px, py) > roomRemoveRadiusTiles {
			out = append(out, buildRemoveRoom08(rm.TileX, rm.TileY, rm.Area)...)
			delete(p.activeRooms, rm)
		}
	}
	for rm := range p.knownRooms {
		if !p.activeRooms[rm] && roomRectDistTiles(rm, px, py) <= roomAddRadiusTiles {
			out = append(out, buildAddRoom07(rm.TileX, rm.TileY, rm.Area)...)
			p.activeRooms[rm] = true
		}
	}
	return out
}

// townLevelForAct returns the canonical D2 town area ID for a 0-based act (0..4).
// S2C 0x03 LoadAct always expects wTownLevelId here, even when loading into an indoor level.
func townLevelForAct(act byte) uint16 {
	switch act {
	case 0:
		return 1 // Rogue Encampment
	case 1:
		return 40 // Lut Gholein
	case 2:
		return 75 // Kurast Docks
	case 3:
		return 103 // Pandemonium Fortress
	default:
		return 109 // Harrogath
	}
}

// isOutdoorLevel reports whether levelID is an outdoor walkable area that can
// transition seamlessly across a shared border without a 0x03 LoadAct reload.
func isOutdoorLevel(levelID uint16) bool {
	switch levelID {
	case 1, 2, 3, 4, 5, 6, 7, 17, 26, 27, 32, // Act I outdoor
		40, 41, 42, 43, 44, 45, 46, // Act II outdoor
		75, 76, 77, 78, 79, 80, 81, 82, 83, // Act III outdoor
		103, 104, 105, 106, // Act IV outdoor
		109, 110, 111, 112, 117: // Act V outdoor
		return true
	default:
		return false
	}
}

// dispatchEngineLevelRooms streams LoadAct + windowed 0x08/0x07 room diffs +
// ReassignPlayer when a player transitions to a new area or act in d2engine.
func dispatchEngineLevelRooms(lr engineLevelRooms) {
	worldsMu.Lock()
	w := worlds[lr.GameID]
	if w == nil || w.byConn[lr.ConnID] == nil {
		worldsMu.Unlock()
		return
	}
	p := w.byConn[lr.ConnID]
	prevAct := p.act
	prevLevelID := p.levelID
	prevX, prevY := p.x, p.y
	dx := int(lr.X) - int(prevX)
	if dx < 0 {
		dx = -dx
	}
	dy := int(lr.Y) - int(prevY)
	if dy < 0 {
		dy = -dy
	}
	// Seamless room streaming applies when walking across a shared outdoor border
	// within the same act. Same-act warps (waypoints, dungeon stairs) stay inside
	// the live act using 0x07 AddRoom -> 0x15 ReassignPlayer(flag=1) -> 0x08
	// RemoveRoom (matching Blizzard's client warp state machine in S2C 0x15;
	// sending 0x03 LoadAct mid-act tears down pAct while pLocalPlayer still
	// references its previous room/warp). Cross-act transitions perform a full
	// 0x03 LoadAct reload.
	returned := p.returning && lr.LevelID == townLevelForAct(lr.Act)
	if returned {
		p.char.HP = p.char.MaxHP
		p.char.Mana = p.char.MaxMana
		p.returning = false
		p.dead = false
		p.diedAt = time.Time{}
	}
	seamless := !returned && lr.Act == prevAct && dx <= 32 && dy <= 32 && isOutdoorLevel(prevLevelID) && isOutdoorLevel(lr.LevelID)
	fullReload := lr.Act != prevAct
	p.awaitingSpawn = returned && !fullReload
	p.spawnRetry, p.spawnFallback = time.Time{}, time.Time{}
	if p.awaitingSpawn {
		// Allow two client simulation frames for action 7 to clear dead mode.
		now := time.Now()
		p.spawnRetry = now.Add(80 * time.Millisecond)
		p.spawnFallback = now.Add(500 * time.Millisecond)
	}
	sameActWarp := lr.Act == prevAct && !seamless
	var previousPeers map[uint32]bool
	var reset []byte
	if fullReload || sameActWarp || prevLevelID != lr.LevelID {
		// The engine starts a new visibility snapshot at the destination.
		// A seamless crossing has no stat sheet to clear old modifiers.
		if seamless {
			for i, rate := range p.rates {
				if rate != 0 && rate != 100 {
					reset = append(reset, buildStatU16(animationRates[i], 100)...)
				}
			}
		}
		p.rates = playerRates{}
		clear(p.monsterPaths)
		previousPeers, p.visiblePeers = p.visiblePeers, nil
	}

	p.act = lr.Act
	p.char.CurrentAct = lr.Act
	p.waypointOpen = false
	p.levelID = lr.LevelID
	p.x = lr.X
	p.y = lr.Y
	if fullReload {
		clear(p.knownRooms)
		clear(p.activeRooms)
	} else if sameActWarp {
		clear(p.knownRooms)
	}
	for _, rm := range lr.Rooms {
		p.knownRooms[rm] = true
	}
	var addBuf, remBuf []byte
	if (fullReload || sameActWarp) && (len(lr.Rooms) <= 32 || (!isOutdoorLevel(lr.LevelID) && len(lr.Rooms) <= 64)) {
		// Load entire indoor dungeon floor or compact zone in one burst so no
		// room/unit on the floor can ever be OOB.
		for _, rm := range lr.Rooms {
			if !p.activeRooms[rm] {
				addBuf = append(addBuf, buildAddRoom07(rm.TileX, rm.TileY, rm.Area)...)
				p.activeRooms[rm] = true
			}
		}
		if sameActWarp {
			for rm := range p.activeRooms {
				if !p.knownRooms[rm] {
					remBuf = append(remBuf, buildRemoveRoom08(rm.TileX, rm.TileY, rm.Area)...)
					delete(p.activeRooms, rm)
				}
			}
		}
	} else {
		for rm := range p.knownRooms {
			if !p.activeRooms[rm] && roomRectDistTiles(rm, lr.X, lr.Y) <= roomAddRadiusTiles {
				addBuf = append(addBuf, buildAddRoom07(rm.TileX, rm.TileY, rm.Area)...)
				p.activeRooms[rm] = true
			}
		}
		if destAdd, ok := p.ensureRoomForSubtileLocked(lr.X, lr.Y); ok && len(destAdd) > 0 {
			addBuf = append(addBuf, destAdd...)
		}
		if sameActWarp {
			for rm := range p.activeRooms {
				if !p.knownRooms[rm] || roomRectDistTiles(rm, lr.X, lr.Y) > roomRemoveRadiusTiles {
					remBuf = append(remBuf, buildRemoveRoom08(rm.TileX, rm.TileY, rm.Area)...)
					delete(p.activeRooms, rm)
				}
			}
		} else if !fullReload {
			for rm := range p.activeRooms {
				if roomRectDistTiles(rm, lr.X, lr.Y) > roomRemoveRadiusTiles {
					remBuf = append(remBuf, buildRemoveRoom08(rm.TileX, rm.TileY, rm.Area)...)
					delete(p.activeRooms, rm)
				}
			}
		}
	}
	activeCount := len(p.activeRooms)
	c := p.char
	var out []byte
	if fullReload {
		actPkt := make([]byte, 12)
		actPkt[0] = 0x03
		actPkt[1] = lr.Act
		binary.LittleEndian.PutUint32(actPkt[2:6], lr.Seed)
		binary.LittleEndian.PutUint16(actPkt[6:8], townLevelForAct(lr.Act))
		binary.LittleEndian.PutUint32(actPkt[8:12], townSeed2)
		out = append(out, actPkt...)
		out = append(out, addBuf...)
		out = append(out, assignPlayer(p.id, p.class, p.name, lr.X, lr.Y)...)
		local := make([]byte, 6)
		local[0] = 0x0B
		binary.LittleEndian.PutUint32(local[2:6], p.id)
		out = append(out, local...)
		out = append(out, p.liveStatsLocked()...)
		out = append(out, buildPlayerAlignmentA8(p.id)...)
		for skillID, lvl := range c.Skills {
			if lvl > 0 {
				out = append(out, buildUpdateSkill21(p.id, skillID, lvl)...)
			}
		}
		out = append(out, buildQuestList52(c.clientQuests())...)
		out = append(out, buildQuestUpdate28(c.clientQuests())...)
		out = append(out, buildQuestAvailability5E()...)
		out = append(out, 0x04) // LoadDone
		out = append(out, pong(nil)...)
	} else if sameActWarp {
		// Add destination rooms first so pRoom1 exists for S2C 0x15, then
		// reassign local player (flag=1), then unload previous level's rooms.
		out = append(out, addBuf...)
		if returned {
			// The client ignores position changes while dying or dead (0x45fc70).
			out = append(out, playerStopMode(p.id, lr.X, lr.Y, 7, 128)...)
		}
		out = append(out, playerReassign(p.id, lr.X, lr.Y)...)
		out = append(out, remBuf...)
		out = append(out, p.liveStatsLocked()...)
	} else {
		out = append(out, addBuf...)
		out = append(out, remBuf...)
	}
	out = append(out, reset...)
	// A seamless border changes the recipients of movement just like a
	// portal. Publish both sides while positions and membership are stable.
	if p.ready && (fullReload || sameActWarp || prevLevelID != lr.LevelID) {
		for _, o := range w.players {
			if o == p || !o.ready {
				continue
			}
			wasVisible := o.visiblePeers[p.id]
			delete(o.visiblePeers, p.id)
			if o.levelID == lr.LevelID && (!w.engineBacked || p.inPeerRange(o.x, o.y)) {
				out = append(out, p.assignPeerLocked(o.id, o.class, o.name, o.x, o.y)...)
				o.sendOrQueueEngineLocked(o.assignPeerLocked(p.id, p.class, p.name, lr.X, lr.Y))
			} else if o.levelID == prevLevelID {
				// Visibility may already have ended on just one screen.
				if !w.engineBacked || wasVisible {
					o.sendOrQueueEngineLocked(binary.LittleEndian.AppendUint32([]byte{0x0a, 0}, p.id))
				}
				if !fullReload && (!w.engineBacked || previousPeers[o.id]) {
					out = append(out, binary.LittleEndian.AppendUint32([]byte{0x0a, 0}, o.id)...)
				}
			}
		}
	}
	p.sendOrQueueEngineLocked(out)
	worldsMu.Unlock()
	log.Printf("D2GS: level rooms player=%d act=%d->%d area=%d->%d reload=%v warp=%v active=%d add=%d rem=%d pos=(%d,%d)",
		p.id, prevAct, lr.Act, prevLevelID, lr.LevelID, fullReload, sameActWarp, activeCount, len(addBuf)/6, len(remBuf)/6, lr.X, lr.Y)
}

// Call with worldsMu held. send only enqueues and never waits on the writer.
func (p *gsPlayer) sendOrQueueEngineLocked(b []byte) {
	if len(b) == 0 {
		return
	}
	if p.ready && !p.tabSaving {
		p.send(b)
	} else if len(p.pendingEngine) < 512 {
		p.pendingEngine = append(p.pendingEngine, b)
	} else {
		p.sendMu.Lock()
		if !p.closed {
			p.closed = true
			go p.conn.Close()
		}
		p.sendMu.Unlock()
	}
}

func playerStopMode(id uint32, x, y uint16, mode, life byte) []byte {
	b := binary.LittleEndian.AppendUint32([]byte{0x0d, 0}, id)
	b = append(b, mode)
	b = binary.LittleEndian.AppendUint16(b, x)
	b = binary.LittleEndian.AppendUint16(b, y)
	return append(b, 0, life)
}

// Advance death even if the client remains in its first animation frame
// and never produces the normal resurrection request.
func advanceDeaths(now time.Time) {
	var due []*gsPlayer
	worldsMu.Lock()
	for _, w := range worlds {
		if !w.engineBacked {
			continue
		}
		for _, p := range w.players {
			if p.awaitingSpawn && !p.dead && !p.spawnRetry.IsZero() && !now.Before(p.spawnRetry) {
				p.spawnRetry = time.Time{}
				if p.spawnFallback.After(now) {
					p.spawnRetry = p.spawnFallback
				}
				p.spawnFallback = time.Time{}
				p.sendOrQueueEngineLocked(playerReassign(p.id, p.x, p.y))
			}
			if !p.dead || p.returning || p.diedAt.IsZero() {
				continue
			}
			elapsed := now.Sub(p.diedAt)
			if !p.deathFinal && elapsed >= time.Second {
				p.deathFinal = true
				final := playerStopMode(p.id, p.x, p.y, 9, 0)
				// The owner must finish the death transition even during load.
				p.sendOrQueueEngineLocked(final)
				for _, o := range w.players {
					if o == p || !o.ready || o.levelID != p.levelID || !o.visiblePeers[p.id] || !o.inPeerRange(p.x, p.y) {
						continue
					}
					if add, ok := o.ensureRoomForSubtileLocked(p.x, p.y); ok {
						o.sendOrQueueEngineLocked(append(add, final...))
					}
				}
			}
			if elapsed >= 10*time.Second && p.char.Flags&4 == 0 {
				due = append(due, p)
			}
		}
	}
	worldsMu.Unlock()
	for _, p := range due {
		lock := &gameLifecycle[p.world.gameID%64]
		if lock.TryLock() {
			p.returnAfterDeathLocked()
			lock.Unlock()
		} // Busy games are retried on the next frame.
	}
}

func (p *gsPlayer) returnAfterDeath() {
	lock := &gameLifecycle[p.world.gameID%64]
	lock.Lock()
	defer lock.Unlock()
	p.returnAfterDeathLocked()
}

func (p *gsPlayer) returnAfterDeathLocked() {
	w := p.world
	worldsMu.Lock()
	if worlds[w.gameID] != w || w.byConn[p.connID] != p || !p.dead || p.returning || p.char.Flags&4 != 0 || !w.engineBacked {
		worldsMu.Unlock()
		return
	}
	p.returning = true
	worldsMu.Unlock()
	// The host heals on arrival and emits the destination rooms before
	// the next life update. Do not revive the player in the combat zone.
	engineReturnTown(w.gameID, p.connID)
}

func dispatchEngineS2C(msg engineS2C) {
	p := lookupWorldPlayer(msg.GameID, msg.ConnID)
	if p == nil {
		return
	}
	var addedRooms, droppedUnits int
	var unlock, fallen bool
	worldsMu.Lock()
	var window []byte
	// The engine validates interaction distance. Only a successful activation
	// can open a travel menu or discover this level's waypoint.
	for raw := msg.Raw114d; len(raw) > 0; {
		n := s2cPacketLen114d(raw)
		if n <= 0 || n > len(raw) {
			break
		}
		switch raw[0] {
		case 0x15:
			// Local walk echoes do not go back to the owner, but their
			// coordinates drive room admission and later position checks.
			if raw[1] == 0 && binary.LittleEndian.Uint32(raw[2:6]) == p.id {
				x, y := binary.LittleEndian.Uint16(raw[6:]), binary.LittleEndian.Uint16(raw[8:])
				if add, ok := p.ensureRoomForSubtileLocked(x, y); ok {
					window = append(window, add...)
					p.commitMoveLocked(x, y)
					if raw[10] == 0 {
						window = append(window, p.syncRoomWindowLocked(x, y)...)
					}
				}
			}
		case 0x63:
			p.waypointOpen = true
			unlock = discoverWaypoint(&p.char.Waypoints, p.levelID) || unlock
			copy(raw[5:17], p.char.Waypoints[:])
		case 0x28:
			q := p.char.clientQuests()
			copy(raw[7:103], q[:])
		case 0x18:
			p.livePools = true
			p.char.HP = readBitsLE(raw, 8, 15)
			p.char.Mana = readBitsLE(raw, 23, 15)
			p.char.Stamina = readBitsLE(raw, 38, 15)
			if p.char.HP == 0 && !p.dead {
				p.diedAt = time.Now()
				p.deathFinal = false
			}
			p.dead = p.char.HP == 0
			if !p.dead {
				p.returning = false
				p.diedAt = time.Time{}
			}
			if p.dead && p.char.Flags&4 != 0 && !p.char.fallen() {
				fallen = true
			}
		}
		raw = raw[n:]
	}
	wp := p.char.Waypoints
	if p.monsterPaths == nil {
		p.monsterPaths = make(monsterPaths)
	}
	upd := p.monsterPaths.translateForViewer(p, msg.Raw114d, p.id, false, time.Now(), func(x, y uint16) ([]byte, bool) {
		addPkt, ok := p.ensureRoomForSubtileLocked(x, y)
		if !ok {
			droppedUnits++
			return nil, false
		}
		if len(addPkt) > 0 {
			addedRooms++
		}
		return addPkt, true
	})
	if len(window) > 0 {
		upd = append(window, upd...)
	}
	p.sendOrQueueEngineLocked(upd)
	worldsMu.Unlock()
	if fallen {
		// Confirm zero life against the full engine stat, independent of wire packing.
		if snap, ok := engineSnapshot(msg.GameID, msg.ConnID, engOpQuerySnap); ok && snap.MaxHP > 0 && snap.HP == 0 {
			worldsMu.Lock()
			p.char.Flags |= 8
			worldsMu.Unlock()
			p.queueTickSave(tickSave{fallen: true})
		}
	}
	if unlock {
		p.queueTickSave(tickSave{unlock: true, waypoints: wp})
	}
	if addedRooms > 0 || droppedUnits > 0 {
		log.Printf("D2GS: room guard player=%d auto_added=%d dropped_oob=%d", p.id, addedRooms, droppedUnits)
	}
}

func dispatchEngineEvent(ev engineEvent) {
	p := lookupWorldPlayer(ev.GameID, ev.ConnID)
	if p == nil {
		return
	}
	switch ev.Kind {
	case engEventMonsterKill:
		worldsMu.Lock()
		p.char.XP = ev.Arg2
		worldsMu.Unlock()
		p.send(buildStatU32(statExperience, ev.Arg2))
	case engEventPickup:
		p.queueTickSave(tickSave{inventory: true})
	case engEventBossKill, engEventDeathChange, engEventLevelUp, engEventStage, engEventQuest, engEventActClear:
		p.queueTickSave(tickSave{event: ev})
	}
}

func (p *gsPlayer) queueTickSave(job tickSave) {
	p.tickMu.Lock()
	defer p.tickMu.Unlock()
	if p.tickClosed {
		return
	}
	// The engine repeats unconfirmed death piles. Consecutive inventory
	// commands and pickup notifications need only one fresh full read.
	if n := len(p.tickQueue); n > 0 && (job.inventory || job.event.Kind == engEventDeathChange) && p.tickQueue[n-1] == job {
		return
	}
	p.tickQueue = append(p.tickQueue, job)
	if p.tickDone == nil {
		p.tickDone = make(chan struct{})
		go p.runTickSaves()
	}
}

func (p *gsPlayer) waitForTickSaves() {
	p.tickMu.Lock()
	done := p.tickDone
	p.tickMu.Unlock()
	if done != nil {
		<-done
	}
}

func (p *gsPlayer) runTickSaves() {
	for {
		p.tickMu.Lock()
		if len(p.tickQueue) == 0 {
			p.tickQueue = nil
			close(p.tickDone)
			p.tickDone = nil
			p.tickMu.Unlock()
			return
		}
		job := p.tickQueue[0]
		p.tickQueue = p.tickQueue[1:]
		p.tickMu.Unlock()
		p.applyTickSave(job)
	}
}

func (p *gsPlayer) applyTickSave(job tickSave) {
	ev := job.event
	if ev.Kind == engEventDeathChange {
		p.checkpointEvent(&ev)
		return
	}
	if job.inventory {
		p.checkpointInventory()
		return
	}
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	if p.retired {
		return
	}
	if job.fallen {
		markFallen(p.subject, p.charID)
	}
	if job.unlock {
		saveWaypoints(p.subject, p.charID, job.waypoints, p.world.difficulty)
	}
	switch ev.Kind {
	case engEventBossKill:
		log.Printf("D2GS game %d player %d: boss slain (class=%d act=%d)", ev.GameID, p.id, ev.Arg1, ev.Arg2)
		emitD2RBossSlain(p.subject, ev.Arg1)
	case engEventLevelUp:
		newLvl := ev.Arg1
		snap, ok := engineSnapshot(ev.GameID, ev.ConnID, engOpQuerySnap)
		if !ok {
			return
		}
		p.applySnapshot(snap)
		worldsMu.Lock()
		// Queue the roster under the same lock as party changes. Otherwise
		// a delayed level update can restore a party the player just left.
		p.sendOrQueueEngineLocked(p.liveStatsLocked())
		p.broadcastGameLocked(buildPlayerInGame5B(p.id, p.class, p.name, p.level, p.partyID), true)
		worldsMu.Unlock()
		saveCharacterSnapshot(p.subject, p.charID, snap, 0, nil, nil, p.world.difficulty)
		emitD2RLevelUp(p.subject, p.charID, newLvl)
	case engEventStage:
		if ev.Arg1 >= 48 || ev.Arg2 > 255 {
			return
		}
		snap, items, merc, ok := d2Engine.checkpoint(ev.GameID, ev.ConnID, false)
		if !ok {
			return
		}
		worldsMu.Lock()
		p.char.QuestStages[p.world.difficulty][ev.Arg1] |= byte(ev.Arg2)
		q := p.char.clientQuests()
		worldsMu.Unlock()
		p.saveInventory(snap, items, merc, 0, nil)
		if ev.Arg2&128 != 0 && (ev.Arg1 == 3 || ev.Arg1 == 35 || ev.Arg1 == 38) {
			p.send(buildQuestList52(q))
			p.send(buildQuestUpdate28(q))
		}
	case engEventQuest:
		if ev.Arg1 >= 48 || ev.Arg2 > 65535 {
			return
		}
		snap, items, merc, loaded := d2Engine.checkpoint(ev.GameID, ev.ConnID, false)
		if !loaded {
			return
		}
		p.applySnapshot(snap)
		worldsMu.Lock()
		p.char.Quests[ev.Arg1*2] |= 1
		p.char.SkillPts = snap.SkillPts
		c := p.char
		worldsMu.Unlock()
		p.saveInventory(snap, items, merc, c.Progression, &c.Quests)
		p.send(buildQuestList52(c.clientQuests()))
		p.send(buildQuestUpdate28(c.clientQuests()))
		p.sendLiveStats()
	case engEventActClear:
		actNum := ev.Arg1
		diff := ev.Arg2
		// Update character progression (4 acts/diff classic, 5 acts/diff expansion)
		// and quest completion bits so the next Act's Waypoint & Quest tabs unlock.
		worldsMu.Lock()
		step := p.char.actsPerDifficulty()
		prog := uint64(diff)*step + uint64(actNum)
		markActClearedQuests(&p.char.Quests, actNum)
		if prog > p.char.Progression {
			p.char.Progression = prog
		}
		q := p.char.Quests
		visible := p.char.clientQuests()
		if actNum < 5 && (actNum < 4 || step == 5) {
			discoverWaypoint(&p.char.Waypoints, townLevelForAct(byte(actNum)))
		}
		wp := p.char.Waypoints
		worldsMu.Unlock()
		saveWaypoints(p.subject, p.charID, wp, p.world.difficulty)
		updateCharacterQuests(p.subject, p.charID, q, prog, p.world.difficulty)
		p.send(buildQuestList52(visible))
		p.send(buildQuestUpdate28(visible))
		emitD2RActClear(p.subject, actNum, diff)
	}
}

// assignPlayer is s2c 59 (71 bytes on the update build): u32 id, u8 class,
// char name[61], u16 x, u16 y in subtiles.
func assignPlayer(id uint32, class byte, name string, x, y uint16) []byte {
	b := make([]byte, 71)
	b[0] = 0x59
	binary.LittleEndian.PutUint32(b[1:5], id)
	b[5] = class
	copy(b[6:66], name)
	binary.LittleEndian.PutUint16(b[67:69], x)
	binary.LittleEndian.PutUint16(b[69:71], y)
	return b
}
