//! GameInstance — the D2 GAMESERVER: one live game (a party of clients joins). This is the whole
//! server-side game, independent of transport: it produces each client's packets into a BUFFER and
//! hands them to a write sink. The networked host wires that sink to a socket; a single-player or
//! clientless driver wires it to an in-memory buffer — same server, no OS handle required. The only
//! transport touchpoint is `Client.conn`, an opaque token the server never interprets.
//!
//! A game is TRAVERSABLE: it hosts MULTIPLE levels, generated on demand and kept in a
//! registry keyed by level id (`levels`). Each LevelState owns that level's world — its
//! unit table (players + monsters), tick-local movement/AI/missile/item state, a
//! pathfinding grid, and its outgoing inter-level warps (from d2-drlg's real Levels.txt
//! Vis/Warp graph). A client carries its CURRENT level id; `tick()` steps every populated
//! level and streams each client the visibility deltas of ITS level over the d2-net S<->C
//! protocol. Inbound C->S commands (walk/run/attack/interact/cast/chat) are dispatched
//! against the client's current level via `handleCommand`.
//!
//! Warp/traversal: a level's outgoing warps are streamed as AssignLevelWarp (0x09) units;
//! a client interacts with one (C->S 0x13) to transition — the target level is generated
//! if needed, the player unit moves to it, the client receives a fresh LoadAct + its new
//! surroundings, and the old level's units drop out of its visibility.
//!
//! Persistence goes through the `CharStore` port (a domain interface the host implements with file
//! I/O): on join a client's persisted state is loaded and applied to its player unit + quest state;
//! it is saved on leave. The gameserver itself never touches a file — the wasm/libc-free mandate.
//!
//! Positions are D2 world SUBTILES (the on-wire unit coordinate space). Monster positions
//! and the player entry are placeholders (room centers) — see d2-drlg monpop residuals.

const std = @import("std");
// This file IS part of d2-game, so it reaches the package's own symbols through the root module
// (lib.zig) under the historical `sim.` prefix — same names the host used when this lived outside.
const sim = @import("lib.zig");
pub const online = @import("online.zig");
const items = @import("d2-item");
const pf = @import("d2-pathfinding");
const drlg = sim.world;

/// Anya (Betrayal of Harrogath) quest all-resist reward per difficulty: +10 / +20 / +30.
/// Assumed CLAIMED for this lvl-99 char (documented assumption). Indexed by eDifficulty.
const ANYA_RESIST = [_]i32{ 10, 20, 30 };

const events = sim.events;

const sc = sim.net.sc;
const cs = sim.net.cs;

/// Monster-AI tunables (aggro/melee/step/cooldown) — decisions live in d2-game's ai module.
const AI_CONFIG: sim.ai.AiConfig = .{};
/// Pathfinder per-axis delta gate (PATH_CalculatePath rejects >=100 subtiles).
const PATH_GATE: i32 = 99;

const MonsterAI = sim.ai.MonsterAI;

/// The main inventory grid (Inventory.txt "inventory" panel): 10 cells wide x 4 tall.
const INV_W: u8 = 10;
const INV_H: u8 = 4;
/// Personal stash grid (D2R expanded 10x10 panel).
const STASH_W: u8 = 10;
const STASH_H: u8 = 10;

pub const Filler = items.model.Filler;

const ThrowStats = struct {
    capacity: i32 = 0,
    replenish: i32 = 0,
};

/// Owned item with its rolled identity, stack, footprint and grid position.
pub const StoredItem = struct {
    guid: u32,
    code: [4]u8,
    quantity: i32 = 1,
    refill_progress: i32 = 0,
    throw_stats: ?ThrowStats = null,
    x: u8,
    y: u8,
    w: u8,
    h: u8,
    /// The item's rolled identity (quality + affix/unique/set selection) and its mod-roll seed, so its
    /// stat mods can be reproduced via items.properties.rollDropStats when it is equipped. Zero/`.invalid`
    /// for a plain code-only item (e.g. gold/quiver or a pickup whose provenance wasn't threaded yet).
    drop: items.Drop = .{},
    item_seed: u32 = 0,
    wear: u8 = 0,
};

/// A dropped ground item (moved to d2-game — see levelstate.zig).
const GroundItem = sim.GroundItem;

/// An inter-level warp instantiated in a level (moved to d2-game — see levelstate.zig).
const Warp = sim.Warp;

/// A seeded world object — shrine / chest / well / door / waypoint (moved to d2-game — levelstate.zig).
const WorldObject = sim.WorldObject;

/// OperateFn families acted on (indices into OBJECTSOPERATEFN @0x732d18, values from
/// Objects.txt). Lootables share the open-with-drops flow; the rest are named handlers.
const OPFN_CASKET: i32 = 1;
const OPFN_SHRINE: i32 = 2;
const OPFN_URN: i32 = 3;
const OPFN_CHEST: i32 = 4;
const OPFN_DOOR: i32 = 8;
const OPFN_WELL: i32 = 22;

/// Simple visibility radius (world subtiles). Placeholder: large enough that a joining
/// client sees the level's monsters even with room-center placeholder positions.
pub const VIEW_RADIUS: i32 = 90;

/// Straight-line movement step per tick (world subtiles). Placeholder pacing.
const MOVE_STEP: i32 = 6;

/// Default left-hand skill a joining client is armed with (normal Attack, Skills.txt Id 0).
const DEFAULT_SKILL: u16 = 0;

/// Ice Bolt's Skills.txt Id (1.14d): the cold single-target bolt the stock sorc left-clicks
/// with. Routing the left attack to this id makes the bot's 0x06 spam cast Ice Bolt.
const SKILL_ICE_BOLT: u16 = 39;

/// Teleport's Skills.txt Id (1.14d, srvdofunc DOFUNC_TELEPORT=27). The sorc right-clicks this to
/// instant-reposition to a passable target cell, ignoring intervening walls/monsters.
const SKILL_TELEPORT: u16 = 54;

/// Maximum teleport hop distance in world subtiles. Skills.txt gives Teleport `range=none` (no
/// engine collision-range gate — it is a reposition, not a targeted-at-unit skill); the CLIENT
/// caps the cast to what is on screen. D2's on-screen teleport reach is roughly a screen ≈ 40
/// subtiles per axis; we use a straight-line cap of 40 subtiles as the faithful client-side gate.
const TELEPORT_RANGE: i32 = 40;

/// Per-client outbound scratch buffer size (one tick's worth of deltas).
const OUT_BUF = 64 * 1024;

const MoveTarget = sim.MoveTarget;

/// A single hosted level's live world state. Moved to d2-game (levelstate.zig) — the runtime world
/// model is pure game state, not hosting. The host still owns the per-tick logic that mutates it.
pub const LevelState = sim.LevelState;

const StrikeSequence = struct {
    skill: u16,
    ed: i32,
    due: u64,
    spacing: u64,
    hands: [2]u32,
    targets: [12]u32 = @splat(0),
    count: usize = 0,
    next: usize = 1,
    limit: usize,
    index: u8 = 1,

    fn weapons(gi: *GameInstance, c: *Client) [2]u32 {
        var ids: [2]u32 = @splat(0);
        for ([_]u8{ 4, 5 }, 0..) |slot, i| {
            if (c.equipped.get(slot)) |item| {
                if (!gi.brokenGear(&item)) ids[i] = item.guid;
            }
        }
        return ids;
    }
};

const Charge = struct {
    count: u8 = 0,
    expires: u64 = 0,
};
const charge_ids = [_]u16{ 254, 259, 265, 269, 274, 280 };

const Storm = struct {
    id: u16,
    cast: sim.spell.Cast,
    radius: i32,
    next: u64,
    end: u64,
    interval: u64,
    previous: u32 = 0,
    physical_bonus: i32,
    fire_bonus: i32,
    requires_gear: bool,
};

const RecoveryBody = struct {
    id: u32 = 0,
    level: u16 = 0,
    x: i32 = 0,
    y: i32 = 0,
    refund: u32 = 0,
    visible: bool = false,
};

const DeathGold = struct {
    id: u32 = 0,
    level: u16 = 0,
    x: i32 = 0,
    y: i32 = 0,
    amount: i32 = 0,
    retry: u64 = 0,
};

/// A connected client. Carries its current level id, its player unit GUID, cached position,
/// per-hand active skills, the visibility sets it currently knows (units/items/missiles/
/// warps, each a separate diff space), its persisted identity + quest state, and an owned
/// outbound scratch buffer. `pending_loadact` flags a just-warped client so the next diff
/// leads with a fresh LoadAct before re-populating its new surroundings.
pub const Client = struct {
    const VisibleState = struct { flags: u64 = 0, velocity: u16 = 100, attack: u16 = 100 };
    const stock_limit = 48;
    const Remedy = struct {
        frames: u32 = 0,
        bonus: i32 = 0,
        cap: i32 = 0,

        fn adjust(self: Remedy, u: *sim.Unit, slot: usize, sign: i32) void {
            switch (slot) {
                0 => {
                    u.stats.add(.poisonresist, self.bonus * sign);
                    u.stats.add(.maxpoisonresist, self.cap * sign);
                },
                1 => {
                    u.stats.add(.coldresist, self.bonus * sign);
                    u.stats.add(.maxcoldresist, self.cap * sign);
                },
                2 => u.stats.add(.staminarecoverybonus, self.bonus * sign),
                else => unreachable,
            }
        }
    };

    fn tickRemedies(self: *Client, u: *sim.Unit) void {
        for (&self.remedies, 0..) |*remedy, i| {
            if (remedy.frames == 0) continue;
            if (u.isAlive()) {
                if (i == 2) u.set(.stamina, u.get(.maxstamina));
                remedy.frames -= 1;
            } else remedy.frames = 0;
            if (remedy.frames == 0) remedy.adjust(u, i, -1);
        }
    }

    const Recovery = struct {
        remaining: i32 = 0,
        frames: i32 = 0,
        total: i64 = 0,
        duration: i64 = 0,
        fraction: i64 = 0,
        fn add(self: *Recovery, amount: i32, duration: i32) void {
            self.remaining +|= amount;
            self.frames +|= duration;
            self.duration = self.frames;
            self.total = self.remaining;
            self.fraction = 0;
        }
        fn next(self: *Recovery) i32 {
            if (self.frames == 0) return 0;
            self.fraction += self.total;
            const delta: i32 = @intCast(@divTrunc(self.fraction, self.duration));
            self.fraction = @rem(self.fraction, self.duration);
            self.remaining -= delta;
            self.frames -= 1;
            return delta;
        }
    };

    /// Transport-neutral connection token. The gameserver never interprets it — it just hands it back
    /// to the write sink. The networked host stores the socket fd here; a single-player/clientless
    /// driver stores a buffer index (or -1). This is the ONLY thing standing between the server and a
    /// socket: swap the sink and the same server drives a buffer with no OS handle in sight.
    conn: i32,
    player_guid: u32,
    level_id: u16,
    x: i32 = 0,
    y: i32 = 0,
    last_hp: i32 = -1,
    last_mana: i32 = -1,
    last_stamina: i32 = -1,
    starter_received: bool = false,
    expansion: bool = false,
    hardcore: bool = false,
    ladder: bool = false,
    corpse_id: u32 = 0,
    bodies: [16]RecoveryBody = @splat(.{}),
    death_gold: [16]DeathGold = @splat(.{}),
    experience: u32 = 0,
    death_changed: bool = false,
    refunded: bool = false,
    mana_fraction: i64 = 0,
    stamina_fraction: i64 = 0,
    shrine: ?*const sim.shrines.Row = null,
    shrine_until: u64 = 0,
    next_cast: [sim.skill.MAX_SKILLS]u64 = @splat(0),
    sequence: ?StrikeSequence = null,
    light_phase: u8 = 255,
    pickup_target: u32 = 0,
    pickup_until: u64 = 0,
    pickup_completed: bool = false,
    stages: [48]u8 = @splat(0),
    pending_quests: u64 = 0,
    completed_turnins: u64 = 0,
    dirty_stages: u64 = 0,

    stash_gold: u32 = 0,
    active_npc: u32 = 0,
    travel_npc: u32 = 0,
    travel_until: u64 = 0,
    stock: [stock_limit]StoredItem = undefined,
    shop: [stock_limit]u32 = @splat(0),
    gambling: bool = false,
    pending_loadact: bool = false,
    skill_sources: [4]u32 = @splat(0xffffffff),
    left_skill: u16 = DEFAULT_SKILL,
    right_skill: u16 = DEFAULT_SKILL,
    alternate_set: bool = false,
    alternate_left: u16 = DEFAULT_SKILL,
    alternate_right: u16 = DEFAULT_SKILL,
    /// The caster's cold-tree skill build (d2-game) — the effective (hard-point) levels the sim
    /// elemental damage path reads to build an Ice Bolt Cast (skill + synergies + cold mastery).
    /// Populated at spawn from the standalone's stock Hell-Mephisto cold sorc.
    build: sim.character.SorcColdBuild = .{},
    learned: ?sim.skill.SkillBook = null,
    charm_effects: GameInstance.SetEffects = .{},
    set_effects: GameInstance.SetEffects = .{},
    merc_sets: GameInstance.SetEffects = .{},
    remedies: [3]Remedy = @splat(.{}),
    life_potion: Recovery = .{},
    mana_potion: Recovery = .{},
    cursor: ?u32 = null,
    party: u16 = 0xffff,
    awake_level: u16 = 0,
    awake_x: i32 = 0,
    awake_y: i32 = 0,

    /// Active timed buffs on this player (Battle Orders / Frozen Armor / Enchant / ...): granted on
    /// cast, ticked down each frame, removed on expiry. Modifies the player unit's StatList.
    storms: [3]?Storm = @splat(null),
    buffs: sim.buff.BuffList = .{},
    merc_buffs: sim.buff.BuffList = .{},
    death_triggered: bool = false,
    /// The paladin's currently-active aura skill id (0 = none). Only one aura is active at a time;
    /// casting another replaces it. tickAuras re-applies its stats to units in range each frame.
    active_aura: u16 = 0,
    /// This player's single active golem (guid, 0 = none). A Necromancer has ONE golem regardless of
    /// type — summoning any golem replaces the previous one (enforced in the summon dispatch).
    golem_guid: u32 = 0,
    /// Active shapeshift form (Wearwolf / Wearbear / Delirium), 0 = human. A toggle: casting the same
    /// form skill reverts to human; casting a different one swaps. The form grants its aurastat bonuses
    /// as a near-permanent buff (removed on revert).
    form_skill: u16 = 0,
    charges: [charge_ids.len]Charge = @splat(.{}),

    /// Guids of this player's active Revived monsters, oldest-first — capped at the skill's petmax
    /// (=skill level); reviving past the cap retires the oldest. Distinct from skeleton/golem pets,
    /// which the summon column identifies, so revives need their own tally.
    revives: std.ArrayListUnmanaged(u32) = .empty,
    known: std.AutoHashMapUnmanaged(u32, [2]u16) = .empty,
    known_states: std.AutoHashMapUnmanaged(u32, VisibleState) = .empty,
    known_items: std.AutoHashMapUnmanaged(u32, void) = .empty,
    known_missiles: std.AutoHashMapUnmanaged(u32, void) = .empty,
    known_warps: std.AutoHashMapUnmanaged(u32, void) = .empty,
    known_objects: std.AutoHashMapUnmanaged(u32, void) = .empty,
    /// Server-side main inventory (the INV_W x INV_H grid). A picked-up item lands here and occupies its
    /// footprint until moved/dropped, instead of vanishing.
    belt: std.ArrayListUnmanaged(StoredItem) = .empty,
    inventory: std.ArrayListUnmanaged(StoredItem) = .empty,
    /// Cube (3x4) and personal stash (10x10) are independent persisted grids.
    cube: std.ArrayListUnmanaged(StoredItem) = .empty,
    stash: std.ArrayListUnmanaged(StoredItem) = .empty,
    shared: [6]std.ArrayListUnmanaged(StoredItem) = @splat(.empty),
    shared_ids: [6]u32 = @splat(0),
    shared_gold: [6]u32 = @splat(0),
    /// Worn gear keyed by BodyLocs slot id (head 1, torso 3, r-arm/weapon 4, …). An equipped item's
    /// rolled mods are added to the player unit's stats on equip and removed on unequip.
    equipped: std.AutoHashMapUnmanaged(u8, StoredItem) = .empty,
    /// Active Town Portal pair owned by this player (field <-> Act town).
    tp_field_level: u16 = 0,
    tp_field_guid: u32 = 0,
    tp_town_level: u16 = 0,
    tp_town_guid: u32 = 0,
    /// Active or dead hired Mercenary state, persisted across sessions.
    merc_guid: u32 = 0,
    jab: ?struct { due: u64, target: u32, ed: i32, ar: i32 } = null,
    merc_gear: [6]?StoredItem = @splat(null),
    merc_kind: u16 = 0,
    merc_profile: u8 = 0,
    merc_hire_id: u16 = 0,
    merc_name_id: u16 = 0,
    merc_seed: u32 = 0,
    merc_alive: bool = false,
    merc_level: u8 = 0,
    merc_xp: u32 = 0,
    outbuf: []u8,
    /// Event packets queued by command handlers between frames (pickup confirmations
    /// etc.), flushed ahead of the visibility diff each tick. Mirrors the engine's
    /// per-client packet buffer the NET_D2GS_SERVER_Send_* helpers append to, drained
    /// by FlushAllClientPackets @0x52e440 once per frame.
    pending: std.ArrayListUnmanaged(u8) = .empty,

    // Persisted identity + quest state (from the .d2s save on join).
    account_buf: [32]u8 = undefined,
    account_len: u8 = 0,
    charname_buf: [16]u8 = undefined,
    charname_len: u8 = 0,
    quests: sim.QuestState = .{},

    pub fn advance(self: *Client, slot: u6, bits: u8) void {
        if (self.quests.isDone(slot) or self.stages[slot] & bits == bits) return;
        self.stages[slot] |= bits;
        self.dirty_stages |= @as(u64, 1) << slot;
    }
    fn claimReward(self: *Client, slot: u6) void {
        self.stages[slot] |= 128;
        self.dirty_stages |= @as(u64, 1) << slot;
    }
    fn finish(self: *Client, slot: u6, requires: u8) void {
        if (!self.quests.isDone(slot) and self.stages[slot] & requires == requires) self.pending_quests |= @as(u64, 1) << slot;
    }
    fn questObject(self: *Client, id: i32) void {
        switch (id) {
            30 => if (self.level_id == 5) {
                self.advance(4, 1);
            },
            17...21 => if (self.level_id == 4 and self.stages[4] & 3 == 3) {
                self.advance(4, @as(u8, 4) << @intCast(id - 17));
            },
            26 => if (self.level_id == 38) {
                self.advance(4, 128);
            },
            108 => if (self.level_id == 28) {
                self.advance(3, 1);
            },
            354 => if (self.level_id == 60) {
                self.advance(10, 1);
            },
            356 => if (self.level_id == 64) {
                self.advance(10, 2);
            },
            149 => if (self.level_id == 61) {
                self.advance(10, 4);
                self.finish(11, 0);
            },
            193 => if (self.level_id == 94) {
                self.advance(17, 1);
            },
            251 => if (self.level_id == 78) {
                self.advance(19, 1);
            },
            405...407 => switch (self.level_id) {
                85 => self.advance(18, 1),
                91 => self.advance(18, 2),
                93 => self.advance(18, 4),
                else => {},
            },
            558 => if (self.level_id == 114) {
                if (self.stages[37] & 2 != 0) self.advance(37, 4) else self.advance(37, 1);
            },
            else => {},
        }
    }
    fn hasQuestWeapon(c: *const Client, code: *const [3]u8) bool {
        if (c.corpse_id != 0) return false;
        for ([_]u8{ 4, 5 }) |slot| {
            const it = c.equipped.get(slot) orelse continue;
            if (std.mem.eql(u8, it.code[0..3], code)) return true;
        }
        return false;
    }

    fn carriesQuestItem(c: *const Client, code: *const [3]u8) bool {
        for (c.inventory.items) |it| if (std.mem.eql(u8, it.code[0..3], code)) return true;
        return false;
    }

    fn canEnterKeep(self: *const Client) bool {
        // Older characters may already have defeated Baal before the Summit gate.
        return self.quests.isDone(39) or self.quests.isDone(40);
    }

    fn visibleInTown(self: *const Client, u: *const sim.Unit) bool {
        if (self.level_id != 109 or u.unit_type != .monster) return true;
        return switch (u.class_id) {
            512 => self.quests.isDone(37),
            514 => !self.quests.isDone(37),
            else => true,
        };
    }

    fn questNpc(self: *Client, id: u32) void {
        switch (id) {
            148 => {
                if (self.stages[4] & 1 != 0) self.advance(4, 2);
                self.finish(4, 128);
            },
            154 => self.finish(3, 1),
            254 => {
                self.finish(17, 1);
                self.finish(20, 2);
            },
            255 => self.finish(19, 3),
            264 => if (self.stages[20] & 1 != 0) {
                self.advance(20, 2);
            },
            513 => {
                if (self.stages[37] & 1 != 0) self.advance(37, 2);
                self.finish(37, 4);
            },
            515 => self.finish(36, 7),
            else => {},
        }
    }
    pub fn account(self: *const Client) []const u8 {
        return self.account_buf[0..self.account_len];
    }
    pub fn charname(self: *const Client) []const u8 {
        return self.charname_buf[0..self.charname_len];
    }

    fn hireProfile(self: *const Client) u8 {
        return if (self.merc_profile == 0) online.legacyProfile(self.merc_kind) else self.merc_profile;
    }

    pub fn deinit(self: *Client, gpa: std.mem.Allocator) void {
        self.revives.deinit(gpa);
        self.known.deinit(gpa);
        self.known_states.deinit(gpa);
        self.known_items.deinit(gpa);
        self.known_missiles.deinit(gpa);
        self.known_warps.deinit(gpa);
        self.known_objects.deinit(gpa);
        self.belt.deinit(gpa);
        self.inventory.deinit(gpa);
        self.stash.deinit(gpa);
        for (&self.shared) |*tab| tab.deinit(gpa);
        self.cube.deinit(gpa);
        self.equipped.deinit(gpa);
        self.pending.deinit(gpa);
        gpa.free(self.outbuf);
        gpa.destroy(self);
    }

    /// True if grid cell (cx,cy) is covered by an item already in this inventory.
    fn invCellOccupied(self: *const Client, cx: u8, cy: u8) bool {
        for (self.inventory.items) |it| {
            if (cx >= it.x and cx < it.x + it.w and cy >= it.y and cy < it.y + it.h) return true;
        }
        return false;
    }

    /// Find the top-left cell of the first free w x h rectangle in the grid (row-major), or null when the
    /// inventory has no room. Mirrors the engine's left-to-right, top-to-bottom auto-placement scan.
    fn invFindSlot(self: *const Client, w: u8, h: u8) ?[2]u8 {
        if (w == 0 or h == 0 or w > INV_W or h > INV_H) return null;
        var y: u8 = 0;
        while (y + h <= INV_H) : (y += 1) {
            var x: u8 = 0;
            cell: while (x + w <= INV_W) : (x += 1) {
                var dy: u8 = 0;
                while (dy < h) : (dy += 1) {
                    var dx: u8 = 0;
                    while (dx < w) : (dx += 1) {
                        if (self.invCellOccupied(x + dx, y + dy)) continue :cell;
                    }
                }
                return .{ x, y };
            }
        }
        return null;
    }

    // A stored Cube is accessible only while its containing stash is.
    // Ownership alone still prevents collecting a second Cube in the field.
    fn canAccessGrid(c: *const Client, ls: *LevelState, page: u32) bool {
        if (page == 0) return true;
        if (page == 3) {
            for (c.inventory.items) |it| {
                if (std.mem.eql(u8, it.code[0..3], "box")) return true;
            }
            if (!c.hasCube()) return false;
        } else if (page != 4) return false;
        const player = ls.units.getPtr(c.player_guid) orelse return false;
        return GameInstance.nearStash(ls, player);
    }

    const GridSource = struct { page: u8, grid: *std.ArrayListUnmanaged(StoredItem), index: usize };

    fn gridSource(c: *Client, ls: *LevelState, guid: u32) ?GridSource {
        if (c.cursor != null and c.cursor != guid) return null;
        for ([_]u8{ 0, 3, 4 }, [_]*std.ArrayListUnmanaged(StoredItem){ &c.inventory, &c.cube, &c.stash }) |page, grid| {
            for (grid.items, 0..) |item, index| {
                if (item.guid != guid) continue;
                if (c.cursor != guid and !c.canAccessGrid(ls, page)) return null;
                return .{ .page = page, .grid = grid, .index = index };
            }
        }
        return null;
    }

    fn socketOrStackTarget(c: *Client, ls: *LevelState, packet: []const u8, dst: u32, slot: u32, page: u32) ?*StoredItem {
        return if (page == 255 and slot >= 1 and slot <= 12) c.equipped.getPtr(@intCast(slot)) else find: {
            if (slot != 0 or !c.canAccessGrid(ls, page)) return null;
            const grid = switch (page) {
                0 => c.inventory.items,
                3 => c.cube.items,
                4 => c.stash.items,
                else => return null,
            };
            for (grid) |*it| {
                if (it.guid == dst and it.x == std.mem.readInt(u16, packet[17..19], .little) and it.y == std.mem.readInt(u16, packet[19..21], .little)) break :find it;
            }
            return null;
        };
    }

    fn hasCube(self: *const Client) bool {
        for (self.inventory.items) |it| if (std.mem.eql(u8, it.code[0..3], "box")) return true;
        for (self.stash.items) |it| if (std.mem.eql(u8, it.code[0..3], "box")) return true;
        return false;
    }

    fn storageSlot(self: *const Client, page: u32, si: StoredItem, x: u8, y: u8) ?[2]u8 {
        const width: u8 = if (page == 3) 3 else STASH_W;
        const height: u8 = if (page == 3) 4 else STASH_H;
        const contents = switch (page) {
            3 => self.cube.items,
            4 => self.stash.items,
            6...11 => self.shared[page - 6].items,
            else => return null,
        };
        if (si.w == 0 or si.h == 0 or si.w > width or si.h > height) return null;
        // Try the requested cell first, then scan in row order for quick moves.
        var index: u8 = 0;
        cell: while (index <= width * height) : (index += 1) {
            const col = if (index == 0) x else (index - 1) % width;
            const row = if (index == 0) y else (index - 1) / width;
            if (col > width - si.w or row > height - si.h) continue;
            for (contents) |other| {
                if (col < other.x + other.w and other.x < col + si.w and row < other.y + other.h and other.y < row + si.h) continue :cell;
            }
            return .{ col, row };
        }
        return null;
    }

    fn invFitsAt(self: *const Client, x: u8, y: u8, w: u8, h: u8) bool {
        if (w == 0 or h == 0 or @as(u16, x) + w > INV_W or @as(u16, y) + h > INV_H) return false;
        var dy: u8 = 0;
        while (dy < h) : (dy += 1) {
            var dx: u8 = 0;
            while (dx < w) : (dx += 1) {
                if (self.invCellOccupied(x + dx, y + dy)) return false;
            }
        }
        return true;
    }

    fn expireCharges(c: *Client, now: u64) void {
        for (&c.charges) |*charge| {
            if (now >= charge.expires) charge.* = .{};
        }
    }

    fn hasCharges(c: *const Client) bool {
        for (c.charges) |charge| {
            if (charge.count > 0) return true;
        }
        return false;
    }

    fn skillBook(self: *const Client, sk: *const sim.skill.Skills) sim.skill.SkillBook {
        return self.learned orelse self.build.book(sk);
    }
};

/// Minimal spinlock guarding shared GameInstance state (std.Thread.Mutex was removed in
/// this Zig's 0.16 Io migration). Holds are short and contention is low.
pub const SpinLock = struct {
    locked: std.atomic.Value(bool) = std.atomic.Value(bool).init(false),

    pub fn lock(self: *SpinLock) void {
        while (self.locked.cmpxchgWeak(false, true, .acquire, .monotonic) != null) {
            std.atomic.spinLoopHint();
        }
    }
    pub fn unlock(self: *SpinLock) void {
        self.locked.store(false, .release);
    }
};

pub const GameInstance = struct {
    gpa: std.mem.Allocator,
    game_id: u32,
    seed: u32,
    act: u8,
    difficulty: drlg.Difficulty,
    /// The game's starting level id (where joining clients spawn).
    level_id: u16,

    /// Every hosted level, keyed by level id; generated + populated on demand.
    levels: std.AutoHashMapUnmanaged(u16, *LevelState) = .empty,
    /// One A* scratch for the whole game — generation-stamped, so it is reused by every path query
    /// on every level without clearing. `path_buf` is the waypoint list those queries write into.
    pather: pf.Pather,
    path_buf: std.ArrayListUnmanaged(pf.Point) = .empty,
    clients: std.ArrayListUnmanaged(*Client) = .empty,

    /// The map-generation world (one reused d2-drlg Ctx + per-act cache). Lazily built
    /// on first level generation. Routes outdoor (wilderness) levels through the act
    /// placement path and interior levels through single-level generation.
    world: ?drlg.World = null,

    /// Shared data tables (lazily loaded, no external assets).
    skills: ?sim.Skills = null,
    missile_data: ?sim.Missiles = null,
    /// MonLvl-scaled combat stats (AC/AR/attack damage) per (class, monlevel, diff) —
    /// MONSTER_CalculateLevelScaledStats 0x6538a0 via sim.montable. Loaded once, mirrors skills.
    mon_combat: ?sim.MonCombatTables = null,
    /// Cached class id of "baalclone" (Baal's summoned copy); -2 = not yet resolved, -1 = not found.
    baal_clone_class: i32 = -2,
    /// Cache of each monster CLASS's resolved castable skills (MonStats Skill1..8 -> Skills ids +
    /// levels), built lazily on first cast attempt. Keyed by class id (the MonStats row index).
    monster_casters: std.AutoHashMapUnmanaged(u16, sim.skill.MonsterCaster) = .empty,
    /// Owns the ItemStatCost table for driving timed buffs (loaded with the skill tables).
    buff_ctx: ?sim.buff.BuffContext = null,
    triggered: std.ArrayListUnmanaged(TriggeredCast) = .empty,
    resolving_trigger: bool = false,
    item_tables: ?items.Tables = null,
    /// Shrines.txt view — the shrine function pool + effects. Loaded lazily at level-gen time
    /// so shrine objects can be assigned their rolled effect.
    shrine_tables: ?sim.shrines.Table = null,
    tc_set: ?items.TCSet = null,
    torch_dropped: bool = false,
    summit_cleared: bool = false,
    drop_seed: items.rng.Seed = .{},
    game_seed: items.rng.Seed = .{}, // per-item roll stream for rollDrop (distinct from the TC-walk drop_seed)
    combat_seed: sim.Seed = .{},

    next_guid: u32 = 1,
    tick_count: u64 = 0,
    /// Per-act environment cycle counter (DRLGENV_UpdateCycleIndex @0x61c040 nTicks). Advanced each
    /// tick by updateActEnvironments; drives the periodic equipped-item recalc.
    env_ticks: u64 = 0,

    /// Character-save root (mirrors the realm data dir); empty disables persistence.
    char_store: ?sim.CharStore = null,

    /// Optional hook fired whenever a monster dies (class_id, mlvl, level_id, x, y).
    on_den_cleared: ?*const fn (?*anyopaque, i32) void = null,
    on_monster_death: ?*const fn (ctx: ?*anyopaque, level_id: u16, class_id: i32, mlvl: i32, x: i32, y: i32, attacker: u32, unique: bool, base_xp: u64) void = null,
    event_ctx: ?*anyopaque = null,

    mutex: SpinLock = .{},

    pub fn init(gpa: std.mem.Allocator, game_id: u32, seed: u32, act: u8, difficulty: drlg.Difficulty) GameInstance {
        return .{
            .gpa = gpa,
            .game_id = game_id,
            .seed = seed,
            .act = act,
            .difficulty = difficulty,
            .level_id = actStartLevel(act),
            .combat_seed = sim.Seed.fromValue(seed),
            .drop_seed = items.rng.Seed.fromValue(seed),
            .pather = pf.Pather.init(gpa),
        };
    }

    /// Override the starting level id (e.g. host a monster-bearing level instead of a town).
    pub fn setLevel(self: *GameInstance, level_id: u16) void {
        self.level_id = level_id;
    }

    pub fn deinit(self: *GameInstance) void {
        for (self.clients.items) |c| c.deinit(self.gpa);
        self.clients.deinit(self.gpa);
        var it = self.levels.valueIterator();
        while (it.next()) |lp| {
            lp.*.deinit(self.gpa);
            self.gpa.destroy(lp.*);
        }
        self.levels.deinit(self.gpa);
        self.pather.deinit();
        self.path_buf.deinit(self.gpa);
        self.triggered.deinit(self.gpa);
        if (self.world) |*w| w.deinit();
        if (self.skills) |*s| s.deinit();
        if (self.missile_data) |*m| m.deinit();
        if (self.mon_combat) |*t| t.deinit();
        self.monster_casters.deinit(self.gpa);
        if (self.buff_ctx) |*b| b.deinit();
        if (self.tc_set) |*s| s.deinit();
        if (self.item_tables) |*t| t.deinit();
        if (self.shrine_tables) |*t| t.deinit();
    }

    fn allocGuid(self: *GameInstance) u32 {
        const g = self.next_guid;
        self.next_guid += 1;
        return g;
    }

    // --- level registry -----------------------------------------------------

    /// Get (or generate + populate) the level with `level_id`. Generation runs the REAL
    /// d2-drlg map generation, instantiates a sim.Unit per monster spawn, and instantiates
    /// this level's outgoing warps from the real Vis/Warp adjacency.
    fn ensureWorld(self: *GameInstance) !*drlg.World {
        if (self.world == null) self.world = try drlg.World.init(self.gpa, self.seed, self.difficulty);
        return &self.world.?;
    }

    fn objectivePoint(ls: *LevelState, i: usize, mask: u16) drlg.Point {
        const x = ls.entry_x + 10 + @as(i32, @intCast(i % 3)) * 6;
        const y = ls.entry_y + 8 - @as(i32, @intCast(i / 3)) * 12;
        return ls.freeNear(x, y, mask, 32) orelse ls.freeNear(ls.entry_x, ls.entry_y, mask, 16) orelse .{ .x = x, .y = y };
    }

    // Some generated layouts lack the preset room or its superunique placement.
    // Keep native placements, filling only missing objectives on walkable subtiles.
    fn ensureObjectives(self: *GameInstance, ls: *LevelState) !void {
        const objects: []const i32 = switch (ls.level_id) {
            4 => &.{ 17, 18, 19, 20, 21 },
            5 => &.{30},
            38 => &.{ 26, 60, 268 },
            109, 121 => &.{60},
            28 => &.{108},
            60 => &.{354},
            61 => &.{149},
            64 => &.{356},
            54 => &.{298},
            66...72 => if (ls.level_id == drlg.bossTomb(self.seed)) &.{152} else &.{},
            74 => &.{357},
            78 => &.{251},
            83 => &.{404},
            85 => &.{405},
            91 => &.{406},
            93 => &.{407},
            94 => &.{193},
            107 => &.{376},
            108 => &.{ 392, 393, 394, 395, 396 },
            114 => &.{558},
            120 => &.{ 546, 547 },
            else => &.{},
        };
        const monsters: []const i32 = switch (ls.level_id) {
            17 => &.{267},
            25 => &.{45},
            37 => &.{156},
            49 => &.{229},
            73 => &.{211},
            74 => &.{250},
            83 => &.{ 345, 346, 347 },
            102 => &.{242},
            105 => &.{256},
            107 => &.{409},

            110 => &.{479},
            111 => &.{ 434, 434, 434 },
            124 => &.{526},
            132 => &.{544},
            39 => &.{391},
            133 => &.{707},
            134 => &.{708},
            135 => &.{706},
            136 => &.{ 704, 705, 709 },
            else => &.{},
        };
        for (objects, 0..) |id, i| {
            for (ls.objects.items) |o| {
                if ((o.class_id == id and id != 60) or (id >= 405 and id <= 407 and o.class_id >= 405 and o.class_id <= 407)) break;
            } else {
                const pt = objectivePoint(ls, i, PLAYER_MASK);
                try ls.objects.append(self.gpa, .{ .guid = self.allocGuid(), .class_id = id, .x = pt.x, .y = pt.y, .portal_dest_level = if (id == 60) switch (ls.level_id) {
                    109 => 121,
                    121 => 109,
                    else => 4,
                } else 0 });
            }
        }
        for (monsters, 0..) |id, i| {
            var it = ls.units.valueIterator();
            var count: usize = 0;
            while (it.next()) |mob| {
                if (mob.class_id != id) continue;
                if ((id == 45 or id == 479 or (id >= 345 and id <= 347)) and !mob.quest_unique) continue;
                count += 1;
            }
            if (count > if (id == 434) i else @as(usize, 0)) continue;
            const pt = objectivePoint(ls, i + 3, MONSTER_MASK);
            const guid = self.spawnHostileMonster(ls, ls.level_id, id, pt.x, pt.y);
            if (ls.units.getPtr(guid)) |mob| mob.quest_unique = id != 434 and id != 391;
        }
    }

    // Outdoor rosters are generated before terrain collision is attached.
    // Resolve each spawn against walls and previously placed units before
    // sending its first position. Never move a blocked spawn during a walk.
    fn placeMonster(ls: *LevelState, u: *sim.Unit) bool {
        if (ls.level == null) return true;
        const pos = ls.freeNear(u.x, u.y, u.collision.path_mask, 32) orelse return false;
        u.x = pos.x;
        u.y = pos.y;
        return true;
    }

    const PackRank = sim.Unit.PackRank;

    fn modConstant(index: u8, fallback: i32) i32 {
        const row = sim.monster_umods.byId(index) orelse return fallback;
        return row.constants;
    }

    // Life, defense and experience use the base level. Only attack stats
    // and hit checks use the promoted level. Apply once, before visibility.
    fn promoteMonster(self: *GameInstance, u: *sim.Unit, rank: PackRank) void {
        if (rank == .ordinary or u.pack_rank != .ordinary) return;
        const tables = if (self.mon_combat) |*t| t else return;
        const d: u8 = @intCast(@backingInt(self.difficulty));
        const champ = rank.isChampion();
        u.pack_rank = rank;
        u.quest_unique = rank != .minion;
        const level = u.level() + rank.levelBonus();
        u.set(.level, level);
        if (tables.scaled(@intCast(u.class_id), level, @fromBackingInt(@intCast(d)))) |attack| {
            u.set(.tohit, attack.attack_rating_a1);
            u.set(.mindamage, attack.a1_min);
            u.set(.maxdamage, attack.a1_max);
        }
        const start: u8 = if (champ) 4 else if (rank == .minion) 1 else 7;
        const hp_bonus = modConstant(start + d, 0);
        const hp_scale = if (rank == .possessed) @as(i32, 2) else 1;
        const hp = @max(1, sim.combat.applyPercent(u.get(.maxhp), (100 + hp_bonus) * hp_scale, if (rank == .berserker) 400 else 100));
        u.set(.maxhp, hp);
        u.setLife(hp);
        const regen = self.world.?.monDamageRegen(@intCast(u.class_id));
        if (regen > 0) u.set(.hpregen, sim.combat.applyPercent(hp, regen, 16));
        if (!champ) return;
        const bonus = online.championDamage[d];
        const ar = if (rank == .berserker) bonus * 3 else sim.combat.applyPercent(bonus, modConstant(10, 75), 100);
        u.set(.item_tohit_percent, u.get(.item_tohit_percent) + ar);
        u.set(.damagepercent, u.get(.damagepercent) + if (rank == .berserker) bonus * 3 else bonus);
        switch (rank) {
            .fanatic => {
                u.set(.armorclass, sim.combat.applyPercent(u.get(.armorclass), 30, 100));
                u.set(.velocitypercent, u.get(.velocitypercent) + 100);
            },
            .ghostly => u.set(.damageresist, 80),
            .berserker => {},
            else => u.set(.velocitypercent, u.get(.velocitypercent) + 20),
        }
    }

    // MonUMod IDs. Selection and application are separate so each companion
    // inherits its leader's roll without retaining a pointer across map growth.
    const Mod = struct {
        const strong = 5;
        const fast = 6;
        const cursed = 7;
        const resistant = 8;
        const fire = 9;
        const lightning = 17;
        const cold = 18;
        const poison = 23;
        const mana = 25;
        const spectral = 27;
        const stone = 28;
        const teleport = 26;
        const multishot = 29;
    };

    fn uniqueRoll(self: *GameInstance, seed: *sim.Seed, base: i32, monster: *const sim.montable.MonCombat, fixed: u8) [3]u8 {
        const d: usize = @intCast(@backingInt(self.difficulty));
        var mods: [3]u8 = .{ fixed, 0, 0 };
        for (@as(usize, @intFromBool(fixed != 0))..d + 1) |slot| {
            var total: u32 = 0;
            for (sim.monster_umods.rows()) |row| {
                if (!row.enabled or row.champion or std.mem.indexOfScalar(u8, &mods, row.id) != null) continue;
                switch (row.id) {
                    Mod.fast => if (monster.velocity <= 0) continue,
                    Mod.teleport => if (!monster.can_teleport or monster.velocity <= 0) continue,
                    Mod.multishot => if (!monster.can_multishot) continue,
                    Mod.lightning => if (base == 78) continue, // sandleaper
                    Mod.strong, Mod.cursed, Mod.resistant, Mod.fire, Mod.cold, Mod.mana, Mod.spectral, Mod.stone => {},
                    else => continue,
                }
                const weights = [_]u16{ row.upick, row.upick_n, row.upick_h };
                const weight = weights[d];
                if (weight == 0) continue;
                total += weight;
                if (seed.pick(total) < weight) mods[slot] = row.id;
            }
        }
        return mods;
    }

    fn addUniqueResist(u: *sim.Unit, stat: sim.Stat, amount: i32) void {
        if (u.get(stat) + amount >= 100) {
            var immune: usize = 0;
            for ([_]sim.Stat{ .damageresist, .magicresist, .fireresist, .lightresist, .coldresist, .poisonresist }) |res| {
                if (u.get(res) >= 100) immune += 1;
            }
            if (immune >= 2) return;
        }
        u.stats.add(stat, amount);
    }

    fn applyUniqueMods(self: *GameInstance, u: *sim.Unit, mods: [3]u8, base: i32) void {
        const minion = u.pack_rank == .minion;
        const d = @backingInt(self.difficulty);
        for (mods, 0..) |id, i| {
            if (id == 0 or u.unique_mods[i] != 0) continue;
            if (minion) switch (id) {
                Mod.strong, Mod.fast => {},
                Mod.fire, Mod.lightning, Mod.cold, Mod.poison, Mod.mana => if (d == 0) continue,
                else => continue,
            };
            u.unique_mods[i] = id;
            switch (id) {
                Mod.strong => {
                    const bonus = online.championDamage[d];
                    const rating = if (minion) modConstant(12, 50) else modConstant(13, 100);
                    const damage = if (minion) modConstant(14, 75) else modConstant(15, 150);
                    u.stats.add(.item_tohit_percent, sim.combat.applyPercent(bonus, rating, 100));
                    u.stats.add(.damagepercent, sim.combat.applyPercent(bonus, damage, if (base == 118) 200 else 100));
                },
                Mod.fast => u.stats.add(.velocitypercent, 100),
                Mod.stone => {
                    u.set(.armorclass, u.get(.armorclass) *| 2);
                    addUniqueResist(u, .damageresist, 50);
                },
                Mod.resistant, Mod.spectral => {
                    for ([_]sim.Stat{ .coldresist, .fireresist, .lightresist }) |res| {
                        if (id == Mod.resistant and u.get(res) < 100) addUniqueResist(u, res, 40);
                        if (id == Mod.spectral and u.get(res) < 75) addUniqueResist(u, res, 20);
                    }
                },
                Mod.fire => if (!minion) addUniqueResist(u, .fireresist, 75),
                Mod.lightning => if (!minion) addUniqueResist(u, .lightresist, 75),
                Mod.cold => if (!minion) addUniqueResist(u, .coldresist, 75),
                Mod.poison => if (!minion) addUniqueResist(u, .poisonresist, 75),
                Mod.mana => if (!minion) addUniqueResist(u, .magicresist, 20),
                else => {},
            }
        }
    }

    fn killExperience(self: *GameInstance, u: *const sim.Unit) u64 {
        const base = online.experience(u.class_id, u.level() - u.pack_rank.levelBonus(), @backingInt(self.difficulty));
        return @as(u64, base) * u.pack_rank.xpMultiplier();
    }

    // Place companions only after all leaders have claimed their cells.
    // A group roll is local to this spawn and never advances the room,
    // combat or treasure stream. Companions do not roll packs themselves.
    fn populatePack(self: *GameInstance, ls: *LevelState, spawn: drlg.Spawn, guid: u32, index: usize) void {
        if (spawn.preset or ls.level == null) return;
        const leader = ls.units.getPtr(guid) orelse return;
        if (!ls.ai.contains(guid)) return;
        const x = leader.x;
        const y = leader.y;
        const stats = self.world.?.montbl.stat(spawn.class_id) orelse return;
        const row = self.mon_combat.?.combat(spawn.class_id) orelse return;
        var seed = sim.Seed.fromValue(self.seed +% (@as(u32, ls.level_id) << 16) +% @as(u32, @truncate(index)));
        const single = stats.base_id == 19 or stats.base_id == 91;
        const champions = spawn.unique and seed.pick(100) < @as(u32, @intCast(std.math.clamp(modConstant(0, 20), 0, 100)));
        const size = if (champions) seed.rollRange(2, 5) else if (spawn.unique) seed.rollRange(4, 8) else if (single) 1 else seed.rollRange(spawn.count, stats.max_grp + 1);
        const party = if (spawn.unique or row.minion[0] < 0) 0 else seed.rollRange(row.party_min, row.party_max + 1);
        var mods: [3]u8 = @splat(0);
        if (champions) {
            const variants = [_]PackRank{ .champion, .berserker, .fanatic, .ghostly, .possessed };
            self.promoteMonster(leader, variants[seed.pick(variants.len)]);
        } else if (spawn.unique) {
            self.promoteMonster(leader, .unique);
            var mod_seed = seed;
            mods = self.uniqueRoll(&mod_seed, stats.base_id, row, 0);
            self.applyUniqueMods(leader, mods, stats.base_id);
        }
        var i: i32 = 1;
        while (i < size + party) : (i += 1) {
            const cls = if (i < size) spawn.class_id else if (row.minion[1] >= 0) row.minion[seed.pick(2)] else row.minion[0];
            const collision = self.world.?.monCollision(cls, false);
            const search = struct {
                ls: *LevelState,
                x: i32,
                y: i32,
                mask: u16,

                fn accept(ctx: @This(), px: i32, py: i32) bool {
                    if (px == ctx.x and py == ctx.y) return false;
                    return ctx.ls.passable(px, py, ctx.mask) and ctx.ls.hasLineOfSight(ctx.x, ctx.y, px, py);
                }
            };
            const query = search{ .ls = ls, .x = x, .y = y, .mask = collision.path_mask | pf.Colbit.monster };
            const at = @import("d2-world").ringSearch(query, x, y, 8, search.accept) orelse continue;
            const member = self.spawnHostileMonster(ls, ls.level_id, cls, at.x, at.y);
            if (spawn.unique) {
                if (ls.units.getPtr(member)) |u| {
                    self.promoteMonster(u, if (champions) .champion else .minion);
                    if (!champions) self.applyUniqueMods(u, mods, stats.base_id);
                }
            }
        }
    }

    pub fn ensureLevel(self: *GameInstance, level_id: u16) !*LevelState {
        if (self.levels.get(level_id)) |ls| return ls;

        const world = try self.ensureWorld();
        try self.ensureMonCombat();
        try self.ensureSkillTables();
        const pop = try world.populated(level_id);
        defer self.gpa.free(pop.spawns);
        defer self.gpa.free(pop.warps);
        defer self.gpa.free(pop.objects);

        const ls = try self.gpa.create(LevelState);
        errdefer self.gpa.destroy(ls);
        ls.* = .{
            .level_id = level_id,
            .summary = pop.summary,
            .entry_x = pop.entry_x,
            .entry_y = pop.entry_y,
            .level = pop.level, // borrowed from self.world; the LevelState does not own it
        };
        errdefer ls.deinit(self.gpa);

        const leaders = try self.gpa.alloc(u32, pop.spawns.len);
        defer self.gpa.free(leaders);
        @memset(leaders, 0);
        for (pop.spawns, leaders) |spawn, *leader| {
            if (level_id == 120 and spawn.class_id >= 540 and spawn.class_id <= 542) continue;
            if ((level_id == 108 and spawn.class_id == 243) or (level_id == 131 and spawn.class_id == 544)) continue; // released by the fifth seal
            const guid = self.allocGuid();
            var u = self.buildMonsterUnit(guid, spawn.class_id, spawn.x, spawn.y, level_id, spawn.unique);
            if (self.aiScript(spawn.class_id) != .passive) {
                if (!placeMonster(ls, &u)) {
                    // Keep unique encounters even if their preset is
                    // outside the playable map.
                    if (!spawn.unique) continue;
                    u.x = ls.entry_x;
                    u.y = ls.entry_y;
                    if (!placeMonster(ls, &u)) continue;
                }
            }
            try ls.units.put(self.gpa, guid, u);
            ls.settle(guid, &u);
            // A passive-AI unit is a non-combat NPC (town folk / neutral): it's placed at its real DS1
            // preset position, is interactable (opens the NPC menu), and gets NO AI-think or stat-regen
            // timers. Everything else is a monster: arm MONSTER_StartAiAndRegenTimers @0x5738d0 (delay 0
            // -> immediate, self-rescheduling).
            if (self.aiScript(spawn.class_id) == .passive) {
                try ls.npcs.put(self.gpa, guid, {});
            } else {
                leader.* = guid;
                try ls.ai.put(self.gpa, guid, .{});
                ls.timers.trigger(self.gpa, guid, @backingInt(sim.UnitType.monster), .aithink) catch {};
                ls.timers.trigger(self.gpa, guid, @backingInt(sim.UnitType.monster), .statregen) catch {};
            }
        }

        for (pop.spawns, leaders, 0..) |spawn, guid, index| {
            if (guid != 0) self.populatePack(ls, spawn, guid, index);
        }

        // Instantiate outgoing warps at their exact DS1 UNIT_TILE preset tile when present,
        // falling back to DRLG exit room centres and finally an entry offset.
        for (pop.warps, 0..) |wt, i| {
            var wx = ls.entry_x + @as(i32, @intCast((i + 1) * 24));
            var wy = ls.entry_y;
            if (ls.level) |lvl| {
                var matched_preset = false;
                if (wt.warp_type > 0) {
                    for (lvl.presets) |pu| {
                        if (pu.etype == 5 and pu.txt_file_no == wt.warp_type) {
                            wx = lvl.origin_x * 5 + pu.x;
                            wy = lvl.origin_y * 5 + pu.y;
                            matched_preset = true;
                            break;
                        }
                    }
                }
                if (!matched_preset) {
                    for (lvl.exits) |ex| {
                        if (ex.kind == .warp and ex.to_level == wt.dest_level) {
                            wx = lvl.origin_x * 5 + ex.x;
                            wy = lvl.origin_y * 5 + ex.y;
                            break;
                        }
                    }
                }
            }
            try ls.warps.append(self.gpa, .{
                .guid = self.allocGuid(),
                .class_id = wt.warp_type,
                .x = wx,
                .y = wy,
                .dest_level = wt.dest_level,
            });
        }

        // Instantiate this level's seeded objects (shrines/chests/wells/doors/waypoints).
        // Faithful class id + world-subtile position from the DRLG object population; their
        // footprints are already blocked in the path grid. Interaction arms reset timers.
        self.ensureShrineTables() catch {};
        for (pop.objects) |o| {
            const guid = self.allocGuid();
            var wo = WorldObject{
                .guid = guid,
                .class_id = o.class_id,
                .x = o.x,
                .y = o.y,
                .operate_fn = o.operate_fn,
            };
            // Roll a shrine object's function once at spawn (Objects_InitFn01 @0x54f9d0):
            // flat-uniform over Shrines.txt gated by LevelMin vs this level. We use the "any"
            // category (Objects.txt Parm=0) until the object Parm is surfaced from the DRLG,
            // and a per-object seed off the game seed for determinism. LevelMin compares the
            // engine's eLevelId, so we pass this level's id.
            if (o.operate_fn == OPFN_SHRINE) {
                if (self.shrine_tables) |*st| {
                    var sseed = sim.Seed.fromValue(self.seed ^ guid);
                    if (st.pick(&sseed, .any, @intCast(ls.level_id))) |ri| {
                        wo.shrine_effect = st.rows[ri].effect;
                        wo.shrine_reset_min = @intCast(st.rows[ri].reset_minutes);
                    }
                }
            }
            try ls.objects.append(self.gpa, wo);
        }

        try self.ensureObjectives(ls);
        // The terrain entry was resolved before the population. A monster
        // footprint may now cover it, especially in narrow preset rooms.
        if (ls.freeNear(ls.entry_x, ls.entry_y, PLAYER_MASK, 32)) |entry| {
            ls.entry_x = entry.x;
            ls.entry_y = entry.y;
        }
        try self.levels.put(self.gpa, level_id, ls);
        return ls;
    }

    /// Ensure the starting level exists (kept for the create-game bootstrap + tests).
    pub fn generateLevel(self: *GameInstance) !*LevelState {
        return self.ensureLevel(self.level_id);
    }

    /// Total live monsters across all hosted levels (status).
    pub fn monsterCount(self: *const GameInstance) u32 {
        var n: u32 = 0;
        var it = self.levels.valueIterator();
        while (it.next()) |lp| n += lp.*.monsterCount();
        return n;
    }

    // --- clients ------------------------------------------------------------

    /// Register a new client: create its player unit at the starting level's entry point
    /// (loading + applying its persisted save when an account/charname are given), record
    /// the client, and return it. Caller then sends the join packets (buildJoinPackets).
    pub fn addClient(self: *GameInstance, conn: i32, account: []const u8, charname: []const u8) !*Client {
        const start = try self.ensureLevel(self.level_id);

        const guid = self.allocGuid();
        var build = sim.character.SorcColdBuild{};
        var u = sim.Unit.init(.player);
        u.unit_id = guid;
        u.class_id = 1; // sorceress
        u.set(.level, build.level);
        u.set(.strength, build.strength);
        u.set(.energy, build.energy);
        u.set(.dexterity, build.dexterity);
        u.set(.vitality, build.vitality);
        // Base defense: a naked char has armorclass 0; GetDefense (0x6223f0) adds dexterity/4, so the
        // sorc's real base defense is dex/4 (no armor modeled). Item defense would fold in via the
        // char save; resolveMonsterAttack reads this through getDefense for the monster to-hit roll.
        u.set(.armorclass, 0);
        // Faithful life/mana from the CharStats.txt derivation (derive.zig): the sorc's real
        // maxLife/maxMana at this level + spent vitality/energy. A vit-heavy clvl-85 cold sorc.
        const d = build.derived();
        u.set(.maxhp, d.max_life);
        u.set(.maxmana, d.max_mana);
        u.set(.mana, d.max_mana); // start at full mana (no mana regen model yet — see castSkill/tryTeleport)
        u.setLife(d.max_life);
        u.weapon = .{ .min_damage = 4, .max_damage = 9 };
        // Real character: override the synthetic derived stats with the actual .d2s attributes
        // (level + str/dex/vit/energy + the geared max life/mana D2 persists post-gear). Resistances/
        // defense/+skills still need the save-format gear decoder; life is faithful from here.
        const rc = if (self.char_store) |store| store.realChar(self.gpa) else sim.RealChar{};
        if (rc.has_attrs) {
            u.set(.level, @intCast(rc.level));
            u.set(.strength, @intCast(rc.strength));
            u.set(.dexterity, @intCast(rc.dexterity));
            u.set(.vitality, @intCast(rc.vitality));
            u.set(.energy, @intCast(rc.energy));
            if (rc.maxhp > 0) {
                u.set(.maxhp, @intCast(rc.maxhp));
                u.setLife(@intCast(rc.maxhp));
            }
            if (rc.maxmana > 0) {
                u.set(.maxmana, @intCast(rc.maxmana));
                u.set(.mana, @intCast(rc.maxmana));
            }
        }

        // Real character: fold the DECODED gear+charm stats onto the player unit. The .d2s stores
        // resists/defense/+skills per-item (not in the attribute block), so this is the payoff of
        // the save-item decoder — faithful NET resist after the per-difficulty penalty (from
        // sim.resistPenalty / DifficultyLevels.txt: Normal 0 / NM -40 / Hell -100) and the Anya reward
        // (+10/+20/+30). The sim's combat elemental path only reads the unit's stored resist, so
        // the HOST computes NET here (the sim does NOT apply the difficulty penalty).
        if (rc.has_gear) {
            const diff: usize = @backingInt(self.difficulty);
            const pen = sim.resistPenalty(@fromBackingInt(@intCast(diff))); // DifficultyLevels.txt ResistPenalty
            const anya = ANYA_RESIST[diff];
            const netRes = struct {
                fn f(gear: i32, an: i32, p: i32) i32 {
                    return std.math.clamp(gear + an + p, -100, 75); // D2 caps resist at 75
                }
            }.f;
            u.set(.fireresist, netRes(rc.fire, anya, pen));
            u.set(.coldresist, netRes(rc.cold, anya, pen));
            u.set(.lightresist, netRes(rc.light, anya, pen));
            u.set(.poisonresist, netRes(rc.poison, anya, pen));
            // Defense = summed item base armor (stat 31, equipped). Enhanced-def% not folded yet.
            u.set(.armorclass, rc.defense);
            // +skills: bump the cold tree by allSkills(127)+addClassSkills(83) so Ice Bolt +
            // synergies + Cold Mastery reflect the geared char. Mutating `build` before it is
            // stored on the Client means c.build.iceBoltCast() casts at the geared level.
            const bump = rc.allskills + rc.classskills;
            build.ice_bolt += bump;
            build.frost_nova += bump;
            build.ice_blast += bump;
            build.glacial_spike += bump;
            build.blizzard += bump;
            build.frozen_orb += bump;
            build.cold_mastery += bump;
        }

        var quests = sim.QuestState{};
        if (account.len > 0) {
            if (self.char_store) |store| {
                if (store.load(self.gpa, account, charname)) |csv| {
                    sim.character.applyToUnit(&u, csv);
                    quests = csv.quests;
                }
            }
        }
        u.x = start.entry_x;
        u.y = start.entry_y;
        u.collision = sim.unit.Collision.player(PLAYER_SIZE_X);
        try start.units.put(self.gpa, guid, u);
        start.settle(guid, start.units.getPtr(guid).?);
        errdefer _ = start.units.remove(guid);

        const c = try self.gpa.create(Client);
        errdefer self.gpa.destroy(c);
        c.* = .{
            .conn = conn,
            .player_guid = guid,
            .level_id = self.level_id,
            .x = start.entry_x,
            .y = start.entry_y,
            .quests = quests,
            .build = build,
            // Default both hands to Normal Attack (skill 0) until SelectSkill (0x3C)
            // equips a class skill, so fresh characters swing their weapon cleanly.
            .left_skill = DEFAULT_SKILL,
            .right_skill = DEFAULT_SKILL,
            .outbuf = try self.gpa.alloc(u8, OUT_BUF),
        };
        errdefer self.gpa.free(c.outbuf);
        const an = @min(account.len, c.account_buf.len);
        @memcpy(c.account_buf[0..an], account[0..an]);
        c.account_len = @intCast(an);
        const cn = @min(charname.len, c.charname_buf.len);
        @memcpy(c.charname_buf[0..cn], charname[0..cn]);
        c.charname_len = @intCast(cn);

        try self.clients.append(self.gpa, c);
        return c;
    }

    pub fn removeClient(self: *GameInstance, c: *Client) void {
        self.saveClient(c);
        self.removePortalObject(c.tp_town_level, c.tp_town_guid);
        self.removePortalObject(c.tp_field_level, c.tp_field_guid);
        for (self.clients.items, 0..) |it, i| {
            if (it == c) {
                _ = self.clients.swapRemove(i);
                break;
            }
        }
        // The gateway removes the player from peers. Do not send a
        // monster removal or a death animation for a disconnected player.
        for (self.clients.items) |peer| {
            _ = peer.known.remove(c.player_guid);
            _ = peer.known_states.remove(c.player_guid);
        }
        var levels = self.levels.valueIterator();
        while (levels.next()) |lp| {
            const ls = lp.*;
            var units = ls.units.valueIterator();
            while (units.next()) |u| {
                if (u.influence) |fx| {
                    if (fx.caster == c.player_guid) ls.clearCurse(u);
                }
                if (u.conversion) |fx| {
                    if (fx.caster == c.player_guid) restoreAllegiance(u);
                }
                if (u.wound) |w| {
                    if (w.owner == c.player_guid or (c.merc_guid != 0 and w.owner == c.merc_guid)) u.wound = null;
                }
                if (u.isPet() and u.owner_id == c.player_guid) removePet(ls, u.unit_id);
            }
            removeUnit(ls, c.player_guid);
            var effects = &ls.ground_effects;
            var i: usize = 0;
            while (i < effects.items.len) {
                if (effects.items[i].owner == c.player_guid) _ = effects.swapRemove(i) else i += 1;
            }
            var dots = ls.poison_dots.iterator();
            while (dots.next()) |entry| {
                if (entry.value_ptr.owner == c.player_guid) {
                    _ = ls.poison_dots.remove(entry.key_ptr.*);
                } else if (entry.value_ptr.first) |first| {
                    if (first.owner == c.player_guid) entry.value_ptr.first = null;
                }
            }
        }
        c.deinit(self.gpa);
    }

    /// Persist a client's character (level/stats + quest bitfield) via the realm save path.
    pub fn saveClient(self: *GameInstance, c: *Client) void {
        if (c.account_len == 0) return;
        const store = self.char_store orelse return;
        const ls = self.levels.get(c.level_id) orelse return;
        const u = ls.units.getPtr(c.player_guid) orelse return;
        store.saveChar(self.gpa, c.account(), c.charname(), sim.character.fromUnit(u, c.quests));
    }

    // --- load handshake / join burst ----------------------------------------

    pub fn encodeGameFlags(self: *const GameInstance, out: []u8) []const u8 {
        var pw = sc.PacketWriter.init(out);
        pw.add(sc.GameFlags{
            .difficulty = @backingInt(self.difficulty),
            .expansion = true,
        });
        return pw.bytes();
    }

    /// Build the world-entry packets a client receives after ENTERGAME (0x6B): LoadAct
    /// (carries the map seed + its current level) and its own CreatePlayer.
    pub fn buildJoinPackets(self: *GameInstance, c: *Client, out: []u8) []const u8 {
        var pw = sc.PacketWriter.init(out);
        pw.add(sc.LoadAct{
            .act = self.act,
            .map_seed = self.seed,
            .area = c.level_id,
            .automap = 0xFFFFFFFF,
        });
        // Use the loaded character's real class + name (from its .d2s), not a placeholder.
        const class_id: u8 = if (self.levels.get(c.level_id)) |ls|
            if (ls.units.getPtr(c.player_guid)) |pu| @intCast(@min(@max(0, pu.class_id), 6)) else 1
        else
            1;
        var cp = sc.CreatePlayer{
            .guid = c.player_guid,
            .class_id = class_id,
            .x = clampU16(c.x),
            .y = clampU16(c.y),
        };
        cp.setName(if (c.charname_len > 0) c.charname() else "Player");
        pw.add(cp);
        c.known.put(self.gpa, c.player_guid, .{ 0, 0 }) catch {};
        return pw.bytes();
    }

    /// Build the 0x03 LoadAct packet for this game's starting level (used by tests).
    pub fn encodeLoadAct(self: *const GameInstance, out: []u8) []u8 {
        const pkt = sc.LoadAct{
            .act = self.act,
            .map_seed = self.seed,
            .area = self.level_id,
            .automap = 0xFFFFFFFF,
        };
        return pkt.encode(out);
    }

    // --- server frame (D2Game::Game::Server::ServerGameLoop @0x52d870) -------
    //
    // One `tick()` is one iteration of the real 25-fps per-game server loop. Step
    // order and the periodic cadence below mirror the decompiled ServerGameLoop
    // exactly; every step cites its 1.14d function. Subsystems we already model are
    // wired to their d2-game kernel; the rest are honest stubs (the engine runs them,
    // we don't yet). A game hosts several levels at once — the engine's unit lists are
    // game-wide across all active acts/rooms, so the unit-update and cleanup steps loop
    // our per-level worlds while the frame ordering + cadence stay at the game level.
    //
    // Cross-referenced against Ghidra ServerGameLoop @0x52d870 (all 10 callee addresses verified):
    // step order + cadence (0x14/0xc/0xb, FreeUnusedItems self-gates 1500f) match 1:1. The engine's
    // debug dwUpdateTick modes 1-4 (crash/alloc test hooks: DAT_00000000=0, AllocClientMemory, …) are
    // intentionally NOT modelled — they exist only to fault the process under test harnesses.

    /// ServerGameLoop @0x52d870. `writeFn` (conn token, bytes)->written is the client-update sink —
    /// a socket write for the networked host, a buffer append for a single-player/clientless driver.
    pub fn tick(self: *GameInstance, writeFn: *const fn (i32, []const u8) isize) void {
        self.tick_count += 1; // pGame->dwGameFrame++

        self.updateActEnvironments(); //    UpdateActEnvironments    @0x52d7b0
        // The gateway measures the frame across IPC and fan-out.

        // Each engine step is ONE game-wide pass over pGame's unit lists (which span all hosted
        // acts/levels). We loop our per-level worlds once PER step — never interleaved — so the
        // whole-game ordering matches the decompile: all InitNewRooms, THEN all EVENT_DispatchAllTimers.
        // Before anything reads the map: bring the occupancy layer in line with the unit tables, so
        // every collision test this tick sees where everyone actually is. The engine keeps this true
        // continuously via the room unit lists; we reconcile once and then keep it true within the
        // tick by settling each unit as it moves.
        var lit = self.levels.valueIterator();
        while (lit.next()) |lp| {
            self.tickWounds(lp.*);
            self.expireSummons(lp.*);
            lp.*.syncOccupancy(self.gpa);
        }
        lit = self.levels.valueIterator();
        while (lit.next()) |lp| self.initNewRooms(lp.*); //        InitNewRooms            @0x52d160
        lit = self.levels.valueIterator();
        while (lit.next()) |lp| self.dispatchAllTimers(lp.*); //   EVENT_DispatchAllTimers @0x5414d0 (AITHINK + timers)
        lit = self.levels.valueIterator();
        while (lit.next()) |lp| self.driveBaalWaves(lp.*); //      Baal Throne minion-wave sequencer (AI_Function1_BaalThrone)

        // The engine tick-downs poison/curse/aura/buff via per-unit STATE-expiry events fired INSIDE
        // EVENT_DispatchAllTimers above; we drive them here as an explicit continuation of that phase —
        // still BEFORE UpdateClients, so the resulting hp/state changes broadcast the same frame.
        self.tickGroundEffects(); // pulse Fire Wall / Blaze damage to foes standing in them
        self.tickAuras(); // refresh each paladin's active ally aura on itself (before the buff tick-down)
        self.tickBuffs(); // count down each player's timed buffs; expire (remove stats) at 0
        for (self.clients.items) |c| {
            const ls = self.levels.get(c.level_id) orelse continue;
            const u = ls.units.getPtr(c.player_guid) orelse continue;
            c.tickRemedies(u);
            if (c.shrine != null and (!u.isAlive() or self.tick_count >= c.shrine_until)) self.clearShrine(c, u);
            if (u.isAlive()) recoverStamina(c, u, ls.moved.contains(u.unit_id)) else c.stamina_fraction = 0;
            if (!u.isAlive()) {
                c.life_potion = .{};
                c.mana_potion = .{};
                continue;
            }
            if (c.life_potion.frames > 0) u.setLife(@min(u.get(.maxhp), u.life() + c.life_potion.next()));
            if (c.mana_potion.frames > 0) u.set(.mana, @min(u.get(.maxmana), u.get(.mana) + c.mana_potion.next()));
        }
        self.tickPoison(); // deal each active poison DoT's per-frame damage; drop it when it runs out
        self.tickCurses(); // count down each enemy's curse; lift the debuff on expiry

        for (self.clients.items) |c| {
            const zone = self.levels.get(c.level_id) orelse continue;
            const player = zone.units.getPtr(c.player_guid) orelse continue;
            if (!player.isAlive()) {
                if (!c.death_triggered) {
                    c.death_triggered = true;
                    self.trigger(zone, player, zone.units.getPtr(player.last_attacker) orelse player, .death, 0);
                    if (!c.hardcore and c.learned != null and !isTownLevelId(c.level_id)) self.playerDeath(c, player);
                }
                zone.cure(c.player_guid);
                c.tickRemedies(player);
                c.life_potion = .{};
                c.mana_potion = .{};
                c.pickup_target = 0;
                c.sequence = null;
                c.charges = @splat(.{});
                continue;
            }
            c.death_triggered = false;
            // Player units have no monster timer registration. Apply gear
            // regeneration once per living player, including after warps.
            self.statRegen(zone, player);
            if (player.isAlive()) {
                self.replenishThrows(c);
                self.repairGearOverTime(c);
            }
            if (c.learned != null and player.get(.mana) < player.get(.maxmana)) {
                c.mana_fraction += @as(i64, @max(0, player.get(.maxmana))) * std.math.clamp(100 + player.get(.manarecoverybonus), 0, 10000);
                const gain: i32 = @intCast(@divTrunc(c.mana_fraction, 300000));
                c.mana_fraction = @rem(c.mana_fraction, 300000);
                player.set(.mana, @min(player.get(.maxmana), player.get(.mana) + gain));
            }
            if (c.pickup_target != 0) {
                const target = c.pickup_target;
                c.pickup_target = 0;
                if (self.tick_count < c.pickup_until) self.pickUpAndNotify(c, zone, target, PICKUP_RANGE);
                if (c.pickup_target == 0) _ = zone.targets.remove(c.player_guid);
            }
            for (&c.bodies) |*body| {
                if (body.id == 0 or body.level != c.level_id or @abs(player.x - body.x) > 4 or @abs(player.y - body.y) > 4 or !zone.hasLineOfSight(player.x, player.y, body.x, body.y)) continue;
                if (body.id == c.corpse_id) self.recoverGear(c, player);
                if (body.refund != 0) {
                    c.experience = @min(online.threshold(98), c.experience +| body.refund);
                    c.refunded = true;
                }
                if (body.visible) {
                    var buf: [6]u8 = undefined;
                    self.queueToClient(c, (sc.RemoveObject{ .unit_type = 0, .guid = body.id }).encode(&buf));
                }
                body.* = .{};
            }
        }
        self.drainTriggers();
        self.updateClients(writeFn); //     UpdateClients            @0x52d440

        lit = self.levels.valueIterator();
        while (lit.next()) |lp| self.processUnitUpdateFlags(lp.*); // ProcessUnitUpdateFlags @0x53b000
        self.drainTriggers();
        // Level ownership is released in freeDungeons after iteration finishes.

        if (self.tick_count % 20 == 0) self.processQuestTimers(); // QUEST_ProcessQuestTimers  (0x14)
        if (self.tick_count % 12 == 0) self.cleanupIdleRooms(); //  CleanupIdleRooms  @0x52d240 (0xc)
        if (self.tick_count % 11 == 0) self.freeDungeons(); //      FreeDungeons ×5   @0x61aa20 (0xb)
        self.freeUnusedItems(); //          FreeUnusedItems (self-gates ~1500f) @0x52d310
    }

    fn playerDeath(self: *GameInstance, c: *Client, player: *sim.Unit) void {
        const level = std.math.clamp(player.get(.level), 1, 99);
        const carried: u32 = @intCast(@max(0, player.get(.gold)));
        const rate: u64 = @intCast(@min(20, level));
        const cost: u32 = @intCast((@as(u64, carried) + c.stash_gold) * rate / 100);
        const remaining = carried -| cost;
        if (cost > carried) self.setBank(c, c.stash_gold - (cost - carried));
        if (carried > 0) {
            // A pile cannot be claimed until the gateway commits the debit.
            var retained: u32 = remaining;
            if (remaining > 0) {
                for (&c.death_gold) |*pile| {
                    if (pile.id != 0) continue;
                    pile.* = .{ .id = self.allocGuid(), .level = c.level_id, .x = player.x, .y = player.y, .amount = @intCast(remaining) };
                    retained = 0;
                    break;
                }
            }
            self.setGold(c, player, @intCast(retained));
        }
        var loss: u32 = 0;
        if (self.difficulty != .normal and level < 99) {
            const floor = if (level == 1) 0 else online.threshold(level - 1);
            const interval = online.threshold(level) -| floor;
            const penalty = if (@backingInt(self.difficulty) == 1) interval / 20 else interval / 10;
            loss = @min(c.experience -| floor, penalty);
            c.experience -= loss;
        }
        c.death_changed = loss != 0 or carried != 0 or cost != 0;
        const gear = c.corpse_id == 0 and c.equipped.count() > 0;
        const refund = if (c.expansion) loss * 3 / 4 else 0;
        if (!gear and refund == 0) return;
        for (&c.bodies) |*body| {
            if (body.id != 0) continue;
            body.* = .{ .id = self.allocGuid(), .level = c.level_id, .x = player.x, .y = player.y, .refund = refund };
            if (!gear) return;
            c.corpse_id = body.id;
            var equipped = c.equipped.iterator();
            while (equipped.next()) |eq| {
                if (eq.key_ptr.* <= 10) self.applyItemMods(player, eq.value_ptr, false);
                self.emitOwnedItem(c, 0x08, eq.value_ptr, 1, eq.key_ptr.*, 0);
            }
            self.refreshEquipmentSkills(c, player);
            player.setLife(0);
            return;
        }
    }

    pub fn publishDeathGold(self: *GameInstance, c: *Client, id: u32) bool {
        if (id == 0) return false;
        for (&c.death_gold) |*pile| {
            if (pile.id != id) continue;
            const ls = self.levels.get(pile.level) orelse return false;
            ls.ground_items.ensureUnusedCapacity(self.gpa, 1) catch return false;
            self.spawnGold(ls, pile.x, pile.y, pile.amount);
            pile.* = .{};
            return true;
        }
        return false;
    }

    fn recoverGear(self: *GameInstance, c: *Client, player: *sim.Unit) void {
        var gear = c.equipped.iterator();
        while (gear.next()) |eq| {
            if (eq.key_ptr.* <= 10) self.applyItemMods(player, eq.value_ptr, true);
            self.emitOwnedItem(c, 0x06, eq.value_ptr, 1, eq.key_ptr.*, 0);
        }
        c.corpse_id = 0;
        self.refreshEquipmentSkills(c, player);
    }

    /// The client uses six lighting intervals. Synchronize on entry and transitions.
    fn updateActEnvironments(self: *GameInstance) void {
        self.env_ticks += 1;
        if (self.env_ticks % ENV_CYCLE_FRAMES != 0) return;
        for (self.clients.items) |c| self.recalcEquippedItems(c);
    }

    /// Frames per environment-cycle transition — ~1 minute at the 25fps tick. A documented cadence for
    /// the periodic equipped-item recalc (the engine's exact day/night period is a follow-up).
    const ENV_CYCLE_FRAMES: u64 = 1500;

    /// ITEMS_RecalcEquippedItemStates @0x55dbc0 (standalone form): re-apply each equipped item's mods to
    /// the player. Deterministic (same item seed) so remove+re-add nets zero today; the structure is in
    /// place for when time-conditional stats / requirement-disabling arrive.
    fn recalcEquippedItems(self: *GameInstance, c: *Client) void {
        if (c.corpse_id != 0) return;
        const ls = self.levels.get(c.level_id) orelse return;
        const player = ls.units.getPtr(c.player_guid) orelse return;
        var it = c.equipped.iterator();
        while (it.next()) |entry| {
            if (entry.key_ptr.* > 10) continue;
            const si = entry.value_ptr;
            self.applyItemMods(player, si, false); // clear
            self.applyItemMods(player, si, true); // re-apply
        }
    }

    fn wakeMonster(self: *GameInstance, ls: *LevelState, id: u32) void {
        if (!ls.sleeping.contains(id)) return;
        ls.timers.trigger(self.gpa, id, @backingInt(sim.UnitType.monster), .aithink) catch return;
        _ = ls.sleeping.remove(id);
    }

    /// Wake the destination immediately after a warp or a move across a room boundary.
    fn initNewRooms(self: *GameInstance, ls: *LevelState) void {
        if (ls.sleeping.count() == 0) return;
        for (self.clients.items) |c| {
            if (c.level_id != ls.level_id) continue;
            const p = ls.units.getPtr(c.player_guid) orelse continue;
            if (c.awake_level == ls.level_id and @abs(p.x - c.awake_x) < 16 and @abs(p.y - c.awake_y) < 16) continue;
            c.awake_level = ls.level_id;
            c.awake_x = p.x;
            c.awake_y = p.y;
            var it = ls.ai.keyIterator();
            while (it.next()) |id| {
                const m = ls.units.getPtr(id.*) orelse continue;
                if (@abs(m.x - p.x) <= 128 and @abs(m.y - p.y) <= 128) self.wakeMonster(ls, id.*);
            }
        }
    }

    /// ProcessUnitUpdateFlags @0x53b000 — flush each unit's dirty/update flags after the
    /// frame's timer callbacks. Two jobs the engine routes through the unit update-list
    /// here: (1) broadcast monster health-bar changes (0xAB, queued by UnitQueuePacket0xAB
    /// then flushed by PacketUpdateForClient); (2) death resolution — a monster killed this
    /// frame rolls its drops and is removed (the engine frees the corpse later via the
    /// deferred-delete + FreeUnusedItems path). Runs AFTER UpdateClients, exactly as the
    /// engine. Viewers see death before the corpse is registered for skills.
    fn processUnitUpdateFlags(self: *GameInstance, ls: *LevelState) void {
        if (ls.summitActive()) {
            for (self.clients.items) |c| {
                if (c.level_id != 120) continue;
                const p = ls.units.getPtr(c.player_guid) orelse continue;
                if (p.isAlive()) break;
            } else self.resetSummit(ls);
        }
        // All viewers have now seen this frame. Deaths swept below
        // produce fresh drops for the next visibility pass.
        for (ls.ground_items.items) |*item| item.fresh = false;
        self.broadcastHpChanges(ls);
        self.sweepDeaths(ls);
    }

    fn monsterHealth(u: *const sim.Unit) u8 {
        const maximum = u.get(.maxhp);
        if (maximum <= 0) return 128;
        if (u.life() <= 0) return 0;
        return @intCast(std.math.clamp(@divTrunc(@as(i64, u.life()) * 128, maximum), 1, 128));
    }

    /// Emit 0xAB UnitHpPercent for any live monster whose hp% (128-scale) has moved more
    /// than 4 from the value last sent (seeded 0x80), to every client on this level that
    /// knows the unit — mirroring the engine's last_sent_hp_pct gate + per-viewer send.
    fn broadcastHpChanges(self: *GameInstance, ls: *LevelState) void {
        var it = ls.units.iterator();
        while (it.next()) |e| {
            const guid = e.key_ptr.*;
            const u = e.value_ptr;
            if (u.unit_type != .monster or !u.isAlive()) continue;
            const maxhp = u.get(.maxhp);
            if (maxhp <= 0) continue;
            const pct = monsterHealth(u);
            const last = ls.hp_pct_sent.get(guid) orelse 0x80;
            if (@abs(@as(i32, pct) - @as(i32, last)) <= 4) continue;
            ls.hp_pct_sent.put(self.gpa, guid, pct) catch {};
            var scratch: [sc.UnitHpPercent.SIZE]u8 = undefined;
            const wire = (sc.UnitHpPercent{
                .unit_type = @backingInt(sim.UnitType.monster),
                .guid = guid,
                .hp_pct = pct,
            }).encode(&scratch);
            for (self.clients.items) |c| {
                if (c.level_id == ls.level_id and c.known.contains(guid)) self.queueToClient(c, wire);
            }
        }
    }

    /// The Den of Evil clears only after at least one hostile has died and no
    /// living hostiles remain. A failed or empty map generation cannot grant it.
    fn processQuestTimers(self: *GameInstance) void {
        const callback = self.on_den_cleared orelse return;
        const den = self.levels.get(8) orelse return;
        if (!den.den_started) return;
        var units = den.units.valueIterator();
        while (units.next()) |u| {
            if (u.unit_type == .monster and !u.isPet() and u.isAlive() and !den.npcs.contains(u.unit_id)) return;
        }
        for (self.clients.items) |c| {
            if (c.level_id == 8 and !c.quests.isDone(1)) callback(self.event_ctx, c.conn);
        }
        den.den_started = false;
    }

    /// Pause distant monster decisions without deleting their health, drops or AI state.
    fn cleanupIdleRooms(self: *GameInstance) void {
        var levels = self.levels.valueIterator();
        while (levels.next()) |entry| {
            const ls = entry.*;
            // Sleeping monsters retain their health timers but release their AI timer.
            var mobs = ls.ai.keyIterator();
            while (mobs.next()) |guid| {
                const m = ls.units.getPtr(guid.*) orelse continue;
                if (m.isPet() or !m.isAlive()) continue;
                for (self.clients.items) |c| {
                    if (c.level_id != ls.level_id) continue;
                    const p = ls.units.getPtr(c.player_guid) orelse continue;
                    if (@abs(m.x - p.x) <= 128 and @abs(m.y - p.y) <= 128) {
                        self.wakeMonster(ls, guid.*);
                        break;
                    }
                } else ls.sleeping.put(self.gpa, guid.*, {}) catch {};
            }
            const timers = &ls.timers.immediate[@backingInt(sim.UnitType.monster)];
            var i: usize = 0;
            while (i < timers.items.len) {
                const timer = timers.items[i];
                if (timer.timer_type == .aithink and ls.sleeping.contains(timer.unit_guid)) {
                    _ = timers.swapRemove(i);
                } else i += 1;
            }
        }
    }

    /// FreeDungeons @0x61aa20 (every ~11 frames) — free fully-idle dungeon levels. A level with no player
    /// present (engine nActiveCount==0) is torn down once it has stayed empty past the idle timeout
    /// (~10 FreeDungeons ticks); its layout regenerates deterministically from the seed on re-entry
    /// (kill/loot state is not persisted — matching the engine). Towns aren't special-cased: they simply
    /// keep a player and so never go idle. Room-granularity GC (CleanupIdleRooms) isn't modelled — the
    /// host is level-scoped, not room-scoped.
    fn freeDungeons(self: *GameInstance) void {
        var to_free: [64]u16 = undefined;
        var nf: usize = 0;
        var lit = self.levels.iterator();
        while (lit.next()) |e| {
            const ls = e.value_ptr.*;
            const occupied = active: for (self.clients.items) |c| {
                for (c.bodies) |body| if (body.level == ls.level_id) break :active true;
                for (c.death_gold) |pile| if (pile.level == ls.level_id) break :active true;
                if (c.level_id == ls.level_id or (c.tp_field_guid != 0 and (c.tp_field_level == ls.level_id or c.tp_town_level == ls.level_id))) break true;
            } else false;
            // Do not discard loot or a return portal while another level is active.
            if (occupied or ls.cube_portal or ls.ground_items.items.len != 0) {
                ls.empty_since = 0;
                continue;
            }
            if (ls.empty_since == 0) {
                ls.empty_since = @max(1, self.tick_count); // mark the frame it went empty (1 so 0 stays "occupied")
                continue;
            }
            if (self.tick_count -% ls.empty_since >= LEVEL_IDLE_FRAMES and nf < to_free.len) {
                to_free[nf] = ls.level_id;
                nf += 1;
            }
        }
        for (to_free[0..nf]) |lid| {
            if (self.levels.fetchRemove(lid)) |kv| {
                kv.value.deinit(self.gpa);
                self.gpa.destroy(kv.value);
                if (self.world) |*world| {
                    const act = world.actOf(lid);
                    var keys = self.levels.keyIterator();
                    while (keys.next()) |key| {
                        if (world.actOf(key.*) == act) {
                            world.parkLevel(lid);
                            break;
                        }
                    } else world.releaseAct(act);
                }
            }
        }
    }

    /// Idle frames an empty level survives before FreeDungeons reaps it: ~10 FreeDungeons ticks × 11
    /// frames (the engine's dwInactiveFrames=10 countdown on a blocked level @0x61aa20).
    const LEVEL_IDLE_FRAMES: u64 = 110;

    /// FreeUnusedItems @0x52d310 — ground-item + corpse expiry. Called every frame; self-
    /// gates to every 0x5DC (1500) frames = 60s at 25fps (D2Common FreeUnusedItems @0x558b90
    /// removes a ground item once its stored expire frame is reached, comparing the field
    /// the engine keeps in nLinkedPortalY; 0 == persist, the normal case). We sweep expired
    /// ground items across every level; clients drop them via diffClient's item-exit pass.
    /// Monster corpses age independently in sweepDeaths.
    fn freeUnusedItems(self: *GameInstance) void {
        if (self.tick_count % 0x5DC != 0) return;
        var lit = self.levels.valueIterator();
        while (lit.next()) |lp| {
            const ls = lp.*;
            var i: usize = 0;
            while (i < ls.ground_items.items.len) {
                const it = ls.ground_items.items[i];
                if (it.expire_frame != 0 and it.expire_frame <= self.tick_count) {
                    _ = ls.ground_items.swapRemove(i);
                } else i += 1;
            }
        }
    }

    // --- EVENT_DispatchAllTimers @0x5414d0 -----------------------------------

    /// Routes a fired timer to its per-unit callback. Models the engine's fpTimerFunction
    /// / per-type default callback: given a due timer, run the work for (unit_type,
    /// timer_type). Returns whether the owning unit is still valid — a false return tells
    /// the queue to drop the timer (the engine frees a dead unit's timers likewise).
    const FireCtx = struct {
        gi: *GameInstance,
        ls: *LevelState,
        pub fn fire(self: *FireCtx, t: *const events.Timer) bool {
            // Object timers key into ls.objects, not the unit map (OBJECTEVENT callbacks).
            if (@as(sim.UnitType, @fromBackingInt(t.unit_type)) == .object)
                return self.gi.fireObjectTimer(self.ls, t);
            if (t.unit_type == @backingInt(sim.UnitType.player) and t.timer_type == .modechange)
                return self.gi.playerPathStep(self.ls, t.unit_guid);
            const u = self.ls.units.getPtr(t.unit_guid) orelse return false;
            if (!u.isAlive()) return false;
            switch (@as(sim.UnitType, @fromBackingInt(t.unit_type))) {
                .monster => switch (t.timer_type) {
                    .aithink => self.gi.aiThinkMonster(self.ls, t.unit_guid), // MONSTEREVENT AITHINK
                    .statregen => self.gi.statRegen(self.ls, u), //             MONSTEREVENT STATREGEN
                    else => {}, // other monster timer types not modelled yet
                },
                // Player recovery runs in the per-client pass.
                // Object callbacks are handled before the unit lookup.
                else => {},
            }
            return true;
        }
    };

    fn dispatchAllTimers(self: *GameInstance, ls: *LevelState) void {
        ls.moved.clearRetainingCapacity();
        var ctx = FireCtx{ .gi = self, .ls = ls };
        for (events.DISPATCH_ORDER) |kind| {
            if (kind == @backingInt(sim.UnitType.missile)) self.stepMissiles(ls);
            ls.timers.dispatchType(self.gpa, kind, @intCast(self.tick_count), &ctx);
            if (kind == @backingInt(sim.UnitType.player)) {
                for (self.clients.items) |c| {
                    if (c.level_id != ls.level_id) continue;
                    if (c.sequence != null) self.nextStrike(c, ls);
                    if (c.jab != null) self.nextJab(c, ls);
                }
            }
        }
    }

    fn setPath(self: *GameInstance, ls: *LevelState, guid: u32, x: i32, y: i32) !void {
        const kind = @backingInt(sim.UnitType.player);
        // A cancellation followed by another command in the same frame
        // can reuse its still-armed timer. Never grant a second step.
        const entry = try ls.targets.getOrPut(self.gpa, guid);
        entry.value_ptr.* = .{ .x = x, .y = y };
        if (entry.found_existing) return;
        for (ls.timers.immediate[kind].items) |timer| {
            if (timer.unit_guid == guid and timer.timer_type == .modechange) return;
        }
        errdefer _ = ls.targets.remove(guid);
        try ls.timers.trigger(self.gpa, guid, kind, .modechange);
    }

    fn playerPathStep(self: *GameInstance, ls: *LevelState, guid: u32) bool {
        const tgt = ls.targets.get(guid) orelse return false;
        if (ls.units.getPtr(guid)) |u| {
            if (u.isAlive() and !self.moveUnitToward(ls, u, guid, tgt.x, tgt.y, MOVE_STEP, true)) return true;
        }
        _ = ls.targets.remove(guid);
        return false;
    }

    /// Carry fractional wound damage separately from poison and regeneration.
    /// broadcastHpChanges sends the health delta to existing viewers.
    fn tickWounds(self: *GameInstance, ls: *LevelState) void {
        var units = ls.units.valueIterator();
        while (units.next()) |u| {
            const w = if (u.wound) |*active| active else continue;
            if (self.tick_count >= w.expires or !u.isAlive()) {
                u.wound = null;
                continue;
            }
            w.fraction += w.rate;
            const whole = w.fraction >> 8;
            w.fraction &= 255;
            if (whole == 0) continue;
            const hand = w.hand;
            u.last_attacker = w.owner;
            sim.combat.applyToLife(u, whole);
            if (!u.isAlive()) u.killing_hand = hand;
        }
    }

    fn statRegen(self: *GameInstance, ls: *LevelState, u: *sim.Unit) void {
        const delta = u.get(.hpregen); // <<8 per-frame life delta
        if (delta <= 0 or u.wound != null or self.tick_count < u.heal_blocked_until or ls.poison_dots.contains(u.unit_id)) return;
        const maxhp = u.get(.maxhp);
        if (u.life() >= maxhp) return;
        const acc = (ls.regen_acc.get(u.unit_id) orelse 0) + delta;
        const whole = acc >> 8;
        ls.regen_acc.put(self.gpa, u.unit_id, acc & 0xFF) catch {};
        if (whole > 0) u.setLife(@min(u.life() + whole, maxhp));
    }

    // --- UpdateClients @0x52d440 ---------------------------------------------

    /// Build + send each client the visibility deltas of its current level, then flush.
    /// The engine splits build (UpdateClients) from the TASK-path FlushAllClientPackets
    /// @0x52e440; the host writes straight to the socket, so build+flush are one pass.
    fn updateClients(self: *GameInstance, writeFn: *const fn (i32, []const u8) isize) void {
        for (self.clients.items) |c| {
            const ls = self.levels.get(c.level_id) orelse continue;
            var pw = sc.PacketWriter.init(c.outbuf);
            pw.sink = writeFn;
            pw.conn = c.conn;
            // Event packets queued by command handlers go out first (chronologically
            // earlier than this frame's diff) — FlushAllClientPackets @0x52e440 order.
            if (c.pending.items.len > 0) {
                // Keep the entire visibility buffer available. A partial
                // event would shift every subsequent opcode on the raw stream.
                _ = writeFn(c.conn, c.pending.items);
                c.pending.clearRetainingCapacity();
            }
            const knew_merc = c.known.contains(c.merc_guid);
            self.diffClient(c, ls, &pw);
            const bytes = pw.bytes();
            // Send the flush RAW — no length prefix. We declare AF00 (compression OFF) in the
            // handshake, so the whole S->C stream is a raw concatenation of opcode-framed packets
            // and the client splits it by the per-opcode size table (nExpectedSize). The length
            // header of SendPacketToClient @0x52b330 is COMPRESSED-path (AF01) only; emitting it on
            // an AF00 stream desyncs the client (its length byte gets read as an opcode).
            if (bytes.len > 0) _ = writeFn(c.conn, bytes);
            // The hireling must be assigned before the client sees its gear.
            if (!knew_merc and c.merc_alive and c.known.contains(c.merc_guid)) {
                self.sendHireProgress(c);
                for (&c.merc_gear, 0..) |*gear, slot| {
                    if (gear.*) |*it| self.emitForOwner(c, true, 6, it, 1, @intCast(slot), 0, 1);
                }
                if (c.pending.items.len != 0) {
                    _ = writeFn(c.conn, c.pending.items);
                    c.pending.clearRetainingCapacity();
                }
            }
        }
    }

    // 1.14d state flags. The gateway widens the state number for Switch.
    // Send removals first when swapping mutually exclusive effects.
    fn diffStates(self: *GameInstance, c: *Client, ls: *LevelState, pw: *sc.PacketWriter, u: *const sim.Unit) void {
        const ids = [_]u8{ 23, 156, 9, 19, 60, 61, 113, 153, 157, 159, 114, 56, 59, 57, 27, 53, 21, 17, 10, 33, 34, 36, 37, 40, 44, 43, 175, 176, 11, 1, 128, 129, 130, 131, 132, 133, 134, 135, 136, 137, 180, 30 };
        const guid = u.unit_id;
        var active: u64 = 0;
        if (self.tick_count < (ls.chilled.get(guid) orelse 0)) active |= 1 << 28;
        if (self.tick_count < (ls.frozen.get(guid) orelse 0)) active |= 1 << 29;
        if (u.conversion != null) active |= 1 << 15;
        if (self.tick_count < u.stunned_until) active |= 1 << 16;
        if (u.influence) |fx| active |= switch (fx.skill) {
            77 => @as(u64, 1) << 11,
            81 => @as(u64, 1) << 12,
            86 => @as(u64, 1) << 13,
            137 => @as(u64, 1) << 14,
            else => 0,
        };
        if (ls.curses.getPtr(guid)) |list| {
            if (list.isActive(310)) active |= 1 << 10;
            for ([_]u16{ 71, 264, 66, 72, 87, 91, 309 }, 0..) |skill, index| {
                if (list.isActive(skill)) active |= @as(u64, 1) << @intCast(index);
            }
        }
        const aura_skills = [_]u16{ 8, 40, 98, 99, 103, 104, 108, 114 };
        if (ls.aura_debuffs.getPtr(guid)) |list| {
            for (aura_skills, 17..) |skill, index| {
                if (list.isActive(skill)) active |= @as(u64, 1) << @intCast(index);
            }
        }
        if (self.hireOwner(u)) |owner| {
            if (u.isAlive()) active |= owner.merc_sets.states;
            if (owner.merc_kind == 338 and u.isAlive()) {
                if (online.hireStats(owner.hireProfile(), owner.merc_level)) |row| {
                    if (row.skills[1].id == 114) active |= 1 << 25;
                }
            }
        }
        if (u.unit_type == .player) {
            for (self.clients.items) |owner| {
                if (owner.player_guid != guid) continue;
                if (u.isAlive()) {
                    active |= owner.set_effects.states;
                    if (u.energy_shield != null) active |= 1 << 41;
                    if (owner.remedies[2].frames > 0) active |= 1 << 40;
                    if (owner.shrine) |row| {
                        const states = [_]sim.shrines.Effect{ .armor, .combat, .lightning, .fire, .cold, .poison, .skills, .recharge, .stamina, .experience };
                        for (states, 30..) |effect, index| {
                            if (row.effect == effect) active |= @as(u64, 1) << @intCast(index);
                        }
                    }
                }
                for (aura_skills[0..7], 17..) |skill, index| {
                    if (owner.buffs.isActive(skill)) active |= @as(u64, 1) << @intCast(index);
                }
                if (owner.active_aura == 114 and u.isAlive()) active |= 1 << 25;
                for ([_]u16{ 264, 258, 267 }, 7..) |skill, index| {
                    if (owner.buffs.isActive(skill)) active |= @as(u64, 1) << @intCast(index);
                }
                break;
            }
        } else if (u.get(.fade) > 0) active |= 1 << 9;
        const seen = c.known_states.get(guid) orelse Client.VisibleState{};
        var current = Client.VisibleState{ .flags = active };
        // The gateway initializes monster animation rates to 100 on assignment.
        // Match the movement and strike clocks before the next walk, including
        // restoring the default as slows expire and resending on re-entry.
        if (sim.select.isHostileMonster(u)) {
            const chill = self.chillEffect(ls, u);
            current.velocity = @intCast(std.math.clamp(100 + u.get(.velocitypercent) + chill, 25, 300));
            current.attack = @intCast(std.math.clamp(100 + u.get(.item_fasterattackrate) + u.get(.attackrate) + chill, 15, 1000));
        }
        if (std.meta.eql(current, seen)) return;
        for ([_]sim.Stat{ .velocitypercent, .attackrate }, [_]u16{ seen.velocity, seen.attack }, [_]u16{ current.velocity, current.attack }) |stat, before, after| {
            if (before == after) continue;
            var rate: [8]u8 = undefined;
            rate[0] = 0x9f;
            rate[1] = @intCast(@backingInt(stat));
            std.mem.writeInt(u32, rate[2..6], guid, .little);
            std.mem.writeInt(u16, rate[6..8], after, .little);
            pw.appendBytes(&rate);
        }
        const previous = seen.flags;
        var packet: [7]u8 = undefined;
        packet[1] = @backingInt(u.unit_type);
        std.mem.writeInt(u32, packet[2..6], guid, .little);
        for ([_]u64{ previous & ~active, active & ~previous }, [_]u8{ 0xa9, 0xa7 }) |bits, op| {
            packet[0] = op;
            for (ids, 0..) |state, index| {
                if (bits & (@as(u64, 1) << @intCast(index)) == 0) continue;
                packet[6] = state;
                pw.appendBytes(&packet);
            }
        }
        if (std.meta.eql(current, Client.VisibleState{})) {
            _ = c.known_states.remove(guid);
        } else c.known_states.put(self.gpa, guid, current) catch {};
    }

    fn diffClient(self: *GameInstance, c: *Client, ls: *LevelState, pw: *sc.PacketWriter) void {
        // A just-warped client leads with a fresh LoadAct, then drops its old-level item/
        // missile/warp visibility (the client resets its world on LoadAct); its old units
        // fall out below as "gone" -> RemoveObject.
        if (c.pending_loadact) {
            pw.add(sc.LoadAct{
                .act = self.act,
                .map_seed = self.seed,
                .area = ls.level_id,
                .automap = 0xFFFFFFFF,
            });
            c.pending_loadact = false;
            c.known_states.clearRetainingCapacity();
            c.known_items.clearRetainingCapacity();
            c.known_missiles.clearRetainingCapacity();
            c.known_warps.clearRetainingCapacity();
            c.known_objects.clearRetainingCapacity();
            // Re-announce owned inventory, stash, and equipped items so the client's unit table
            // retains carried gear across LoadAct level/act transitions.
            for (c.inventory.items) |*si| {
                self.emitOwnedItemPage(c, 0x04, si, 0, si.x, si.y, 1);
            }
            for (c.stash.items) |*si| {
                self.emitOwnedItemPage(c, 0x04, si, 0, si.x, si.y, 5);
            }
            for (c.cube.items) |*si| self.emitOwnedItemPage(c, 0x04, si, 0, si.x, si.y, 4);
            for (c.belt.items) |*si| self.emitOwnedItemPage(c, 0x0e, si, 2, si.x, 0, 0);
            c.light_phase = 255;
            for (&c.bodies) |*body| body.visible = false;
            var eq_it = c.equipped.iterator();
            while (eq_it.next()) |eq| {
                if (c.corpse_id != 0) break;
                self.emitOwnedItem(c, 0x06, eq.value_ptr, 1, eq.key_ptr.*, 0);
            }
        }

        const px = if (ls.units.getPtr(c.player_guid)) |pu| pu.x else c.x;
        const py = if (ls.units.getPtr(c.player_guid)) |pu| pu.y else c.y;

        if (c.learned != null) {
            const phase: u8 = @intCast((self.env_ticks / ENV_CYCLE_FRAMES + 2) % 6);
            if (ls.level_id == 44) c.advance(11, 1);
            const eclipse = ls.level_id >= 40 and ls.level_id <= 74 and c.stages[11] != 0 and !c.quests.isDone(11);
            const state = phase + @as(u8, if (eclipse) 6 else 0);
            if (c.light_phase != state) {
                const angle = if (eclipse) [_]u32{ 300, 0, 60, 120, 180, 240 } else [_]u32{ 320, 340, 0, 160, 180, 200 };
                var light: [10]u8 = @splat(0);
                light[0] = 0x53;
                std.mem.writeInt(u32, light[1..5], phase, .little);
                std.mem.writeInt(u32, light[5..9], angle[phase], .little);
                light[9] = @intFromBool(eclipse);
                pw.appendBytes(&light);
                c.light_phase = state;
            }
        }
        for (&c.bodies) |*site| {
            if (site.id == 0 or site.level != c.level_id or site.visible or !inRange(px, py, site.x, site.y)) continue;
            if (ls.units.getPtr(c.player_guid)) |p| {
                if (p.isAlive()) {
                    var body = sc.CreatePlayer{ .guid = site.id, .class_id = @intCast(std.math.clamp(p.class_id, 0, 6)), .x = clampU16(site.x), .y = clampU16(site.y) };
                    body.setName(c.charname());
                    pw.add(body);
                    var link: [10]u8 = @splat(0);
                    link[0] = 0x74;
                    // This is an existing body seen after respawn. A nonzero
                    // flag replays the death transition on its living owner.
                    link[1] = 0;
                    std.mem.writeInt(u32, link[2..6], c.player_guid, .little);
                    std.mem.writeInt(u32, link[6..10], site.id, .little);
                    pw.appendBytes(&link);
                    site.visible = true;
                }
            }
        }
        // Exits: known units gone/dead/out of range.
        var to_remove: std.ArrayListUnmanaged(u32) = .empty;
        defer to_remove.deinit(self.gpa);
        var kit = c.known.keyIterator();
        while (kit.next()) |kp| {
            const guid = kp.*;
            if (ls.units.getPtr(guid)) |unit| {
                if (unit.unit_type == .monster and !unit.isAlive() and !unit.isPet() and
                    !ls.npcs.contains(guid) and inRange(px, py, unit.x, unit.y))
                {
                    // As for players, the sentinel records that this viewer
                    // already saw the death. Keep the unit targetable by
                    // corpse skills until the level actually removes it.
                    const last = c.known.getPtr(guid).?;
                    if (last[0] != 0xffff) {
                        var death: [12]u8 = @splat(0);
                        death[0] = 0x69;
                        std.mem.writeInt(u32, death[1..5], guid, .little);
                        death[5] = 8;
                        std.mem.writeInt(u16, death[6..8], clampU16(unit.x), .little);
                        std.mem.writeInt(u16, death[8..10], clampU16(unit.y), .little);
                        pw.appendBytes(&death);
                        last[0] = 0xffff;
                    }
                    continue;
                }
                if (unit.unit_type == .player and !unit.isAlive() and inRange(px, py, unit.x, unit.y)) {
                    const last = c.known.getPtr(guid).?;
                    if (last[0] != 0xffff) {
                        // Switch action 8 reads coordinates, including for a local death.
                        var death: [13]u8 = @splat(0);
                        death[0] = 0x0d;
                        std.mem.writeInt(u32, death[2..6], guid, .little);
                        death[6] = 8;
                        std.mem.writeInt(u16, death[7..9], clampU16(unit.x), .little);
                        std.mem.writeInt(u16, death[9..11], clampU16(unit.y), .little);
                        pw.appendBytes(&death);
                        last[0] = 0xffff;
                    }
                    continue;
                }
                if (unit.unit_type == .player and unit.isAlive() and c.known.get(guid).?[0] == 0xffff) {
                    c.known.getPtr(guid).?.* = .{ clampU16(unit.x), clampU16(unit.y) };
                    var stand: [13]u8 = @splat(0);
                    stand[0] = 0x0d;
                    std.mem.writeInt(u32, stand[2..6], guid, .little);
                    stand[6] = 7;
                    std.mem.writeInt(u16, stand[7..9], clampU16(unit.x), .little);
                    std.mem.writeInt(u16, stand[9..11], clampU16(unit.y), .little);
                    stand[12] = 128;
                    pw.appendBytes(&stand);
                }
            }
            if (guid == c.player_guid) continue;
            const u = ls.units.getPtr(guid);
            // A raised monster may reuse the corpse ID. Reassign the live
            // unit below instead of trying to walk a dead client instance.
            const raised = u != null and u.?.unit_type == .monster and u.?.isAlive() and c.known.get(guid).?[0] == 0xffff;
            const gone = u == null or raised or !c.visibleInTown(u.?) or !u.?.isAlive() or !inRange(px, py, u.?.x, u.?.y);
            if (gone) {
                const utype: u8 = if (u) |uu| @backingInt(uu.unit_type) else @backingInt(sim.UnitType.monster);
                pw.add(sc.RemoveObject{ .unit_type = utype, .guid = guid });
                to_remove.append(self.gpa, guid) catch {};
            }
        }
        for (to_remove.items) |guid| {
            _ = c.known.remove(guid);
            _ = c.known_states.remove(guid);
        }

        // Enters + moves.
        var uit = ls.units.iterator();
        while (uit.next()) |e| {
            const guid = e.key_ptr.*;
            const u = e.value_ptr;
            if (!u.isAlive()) continue;
            if (!c.visibleInTown(u) or !inRange(px, py, u.x, u.y)) continue;
            const known = c.known.contains(guid);
            if (!known) {
                self.emitCreate(pw, guid, u);
                c.known.put(self.gpa, guid, .{ clampU16(u.x), clampU16(u.y) }) catch {};
            }
            self.diffStates(c, ls, pw, u);
            // Commands can displace a monster before dispatchAllTimers clears
            // moved. Compare the last coordinates each viewer actually saw.
            if (known and (u.unit_type == .monster or ls.moved.contains(guid))) {
                if (u.unit_type == .monster) {
                    const last = c.known.getPtr(guid).?;
                    const x = clampU16(u.x);
                    const y = clampU16(u.y);
                    if (x == last[0] and y == last[1]) continue;
                    const teleported = if (ls.ai.getPtr(guid)) |ai| ai.last_teleport == self.tick_count else false;
                    const walking = !teleported and @abs(u.x - @as(i32, last[0])) <= 8 and @abs(u.y - @as(i32, last[1])) <= 8;
                    defer last.* = .{ x, y };
                    if (walking) {
                        // Switch 0x67 carries the destination, previous position and an optional path.
                        var move: [22]u8 = @splat(0);
                        move[0] = 0x67;
                        std.mem.writeInt(u32, move[1..5], guid, .little);
                        move[5] = 1; // Coordinate walk action selects monster mode WL (2).
                        std.mem.writeInt(u16, move[6..8], x, .little);
                        std.mem.writeInt(u16, move[8..10], y, .little);
                        std.mem.writeInt(u16, move[10..12], last[0], .little);
                        std.mem.writeInt(u16, move[12..14], last[1], .little);
                        pw.appendBytes(&move);
                        continue;
                    }
                }
                pw.add(sc.ReassignPlayer{
                    .unit_type = @backingInt(u.unit_type),
                    .guid = guid,
                    .x = clampU16(u.x),
                    .y = clampU16(u.y),
                    .move_flag = if (u.unit_type == .player and guid == c.player_guid) 0 else 1,
                });
            }
        }

        // Outgoing warps the client hasn't seen -> AssignLevelWarp (UNIT_TILE = 5).
        // Skip borderless outdoor seams (warp_type == 0) and town presets (multi-room
        // town presets like Lut Gholein have pRoom2->pRoomTiles == NULL at their preset
        // center, causing D2R's tile lookup loop at 0xa1a4cc to spin forever).
        const is_town = ls.level_id == 1 or ls.level_id == 40 or ls.level_id == 75 or ls.level_id == 103 or ls.level_id == 109;
        if (!is_town) {
            for (ls.warps.items) |*w| {
                if (w.class_id == 0) continue;
                const wdx = px - w.x;
                const wdy = py - w.y;
                if (wdx * wdx + wdy * wdy > 45 * 45) continue;
                if (c.known_warps.contains(w.guid)) continue;
                pw.add(sc.AssignLevelWarp{
                    .unit_type = 5, // UNIT_TILE
                    .guid = w.guid,
                    .class_id = w.class_id,
                    .x = clampU16(w.x),
                    .y = clampU16(w.y),
                });
                c.known_warps.put(self.gpa, w.guid, {}) catch {};
            }
        }

        // Object exits: remove dynamic objects (such as replaced Town Portals) that are no longer present.
        var obj_remove: std.ArrayListUnmanaged(u32) = .empty;
        defer obj_remove.deinit(self.gpa);
        var okit = c.known_objects.keyIterator();
        while (okit.next()) |kp| {
            const guid = kp.*;
            const present = for (ls.objects.items) |*o| {
                if (o.guid == guid) break true;
            } else false;
            if (!present) {
                pw.add(sc.RemoveObject{ .unit_type = @backingInt(sim.UnitType.object), .guid = guid });
                obj_remove.append(self.gpa, guid) catch {};
            }
        }
        for (obj_remove.items) |guid| _ = c.known_objects.remove(guid);

        // Seeded objects in range the client hasn't seen -> CreateObject.
        // Skip out-of-range DS1 special preset IDs (> 572, outside Objects.txt 0..572).
        for (ls.objects.items) |*o| {
            if (o.class_id < 1 or o.class_id > 572) continue;
            if (!inRange(px, py, o.x, o.y)) continue;
            if (o.portal_dest_level == 121 and !c.quests.isDone(37)) continue;
            if (c.known_objects.contains(o.guid)) continue;
            if (o.class_id == 59 and o.portal_dest_level != 0) {
                self.emitPortalPackets(pw, o);
            } else {
                pw.add(sc.CreateObject{
                    .unit_type = @backingInt(sim.UnitType.object),
                    .guid = o.guid,
                    .class_id = @truncate(@as(u32, @bitCast(o.class_id))),
                    .x = clampU16(o.x),
                    .y = clampU16(o.y),
                    .state = switch (o.class_id) {
                        152 => if (c.quests.isDone(10) or c.quests.isDone(14)) 2 else 0,
                        376 => if (c.quests.isDone(27)) 2 else if (c.stages[27] & 4 != 0) 1 else 0,
                        404 => if (c.quests.isDone(18)) 2 else 0,
                        547 => if (c.canEnterKeep()) 2 else 0,
                        else => if (o.operate_fn == 23 or o.portal_dest_level != 0) 2 else o.anim_mode,
                    },
                    .interaction = @truncate(o.portal_dest_level),
                });
            }
            c.known_objects.put(self.gpa, o.guid, {}) catch {};
        }

        // Ground-item exits: a known item that no longer exists (expired via
        // FreeUnusedItems, or picked up) or left range -> RemoveObject. Without this the
        // client would keep a ghost item on the ground forever (items were add-only).
        var it_remove: std.ArrayListUnmanaged(u32) = .empty;
        defer it_remove.deinit(self.gpa);
        var ikit = c.known_items.keyIterator();
        while (ikit.next()) |kp| {
            const guid = kp.*;
            const present = for (ls.ground_items.items) |*gi| {
                if (gi.guid == guid) break inRange(px, py, gi.x, gi.y);
            } else false;
            if (!present) {
                pw.add(sc.RemoveObject{ .unit_type = @backingInt(sim.UnitType.item), .guid = guid });
                it_remove.append(self.gpa, guid) catch {};
            }
        }
        for (it_remove.items) |guid| _ = c.known_items.remove(guid);

        // Ground items in range not yet seen -> ItemAction (add). A ROLLED item (from a monster/chest
        // drop) is serialized as its full on-ground item bit-stream (items.wire.writeItem) so the client
        // renders it with its real quality + affixes; gold and code-only spawns keep the light stub body.
        for (ls.ground_items.items) |*gi| {
            if (!inRange(px, py, gi.x, gi.y)) continue;
            if (c.known_items.contains(gi.guid)) continue;
            var body: [239]u8 = @splat(0);
            var n: usize = 0;
            if (!gi.is_gold and gi.drop.quality != .invalid) {
                const si = StoredItem{ .guid = gi.guid, .code = gi.code, .quantity = gi.quantity, .wear = gi.wear, .drop = gi.drop, .item_seed = gi.drop.item_seed, .x = 0, .y = 0, .w = 1, .h = 1 };
                n = self.serializeItem(&body, &si, 3, clampU16(gi.x), clampU16(gi.y)); // dest 3 = on ground
            } else {
                var it = items.wire.Item{
                    .flags = items.wire.flag.COMPACT,
                    .version = 0x60,
                    .dest = 3,
                    .on_ground = true,
                    .x = clampU16(gi.x),
                    .y = clampU16(gi.y),
                    .code = gi.code,
                    .compact = true,
                    .quantity = @intCast(@max(1, gi.quantity)),
                    .d2r_v105 = true,
                };
                var cl: u8 = 0;
                while (cl < 4 and gi.code[cl] != 0 and gi.code[cl] != ' ') cl += 1;
                it.code_len = cl;
                n = items.wire.writeItemInto(&body, &it);
            }
            // The first 32 bits are flags for both compact and rolled
            // items. Keep NEW out of saved items and later range updates.
            if (gi.fresh and n >= 4) {
                const flags = std.mem.readInt(u32, body[0..4], .little);
                std.mem.writeInt(u32, body[0..4], flags | items.wire.flag.NEW, .little);
            }
            pw.add(sc.ItemAction{ .action = 0, .guid = gi.guid, .body = body[0..n] });
            c.known_items.put(self.gpa, gi.guid, {}) catch {};
        }

        // Missiles: create/move/remove via the generic object packets.
        var mi_remove: std.ArrayListUnmanaged(u32) = .empty;
        defer mi_remove.deinit(self.gpa);
        var mkit = c.known_missiles.keyIterator();
        while (mkit.next()) |kp| {
            const guid = kp.*;
            if (sim.missile.find(ls.missiles.items, guid)) |mm| {
                if (inRange(px, py, mm.x, mm.y)) continue;
            }
            pw.add(sc.RemoveObject{ .unit_type = @backingInt(sim.UnitType.missile), .guid = guid });
            mi_remove.append(self.gpa, guid) catch {};
        }
        for (mi_remove.items) |guid| _ = c.known_missiles.remove(guid);

        for (ls.missiles.items) |*mm| {
            if (!inRange(px, py, mm.x, mm.y)) continue;
            if (!c.known_missiles.contains(mm.guid)) {
                pw.add(sc.CreateObject{
                    .unit_type = @backingInt(sim.UnitType.missile),
                    .guid = mm.guid,
                    .class_id = mm.id,
                    .x = clampU16(mm.x),
                    .y = clampU16(mm.y),
                });
                c.known_missiles.put(self.gpa, mm.guid, {}) catch {};
            } else {
                pw.add(sc.ReassignPlayer{
                    .unit_type = @backingInt(sim.UnitType.missile),
                    .guid = mm.guid,
                    .x = clampU16(mm.x),
                    .y = clampU16(mm.y),
                    .move_flag = 1,
                });
            }
        }

        // Own player hp change -> Life packet.
        if (ls.units.getPtr(c.player_guid)) |pu| {
            if (pu.life() != c.last_hp or pu.get(.mana) != c.last_mana or pu.get(.stamina) != c.last_stamina) {
                c.last_stamina = pu.get(.stamina);
                c.last_mana = pu.get(.mana);
                c.last_hp = pu.life();
                const stam = pu.get(.stamina);
                pw.add(sc.Life{
                    .opcode = sc.Life.OP_LIFE,
                    .hp = @intCast(@max(0, pu.life())),
                    .mp = @intCast(@max(0, pu.get(.mana))),
                    .stamina = @intCast(if (pu.get(.maxstamina) > 0) @max(0, stam) else 84),
                    .x = clampU16(pu.x),
                    .y = clampU16(pu.y),
                });
            }
        }
    }

    fn emitCreate(self: *GameInstance, pw: *sc.PacketWriter, guid: u32, u: *const sim.Unit) void {
        switch (u.unit_type) {
            .player => {
                var cp = sc.CreatePlayer{
                    .guid = guid,
                    .class_id = @intCast(@min(@max(0, u.class_id), 6)),
                    .x = clampU16(u.x),
                    .y = clampU16(u.y),
                };
                var pname: []const u8 = "Player";
                for (self.clients.items) |cl| {
                    if (cl.player_guid == guid and cl.charname_len > 0) {
                        pname = cl.charname();
                        break;
                    }
                }
                cp.setName(pname);
                pw.add(cp);
            },
            .monster => {
                pw.add(sc.AssignMonster{
                    .guid = guid,
                    .monster_class = @intCast(@as(u16, @truncate(@as(u32, @bitCast(u.class_id))))),
                    .x = clampU16(u.x),
                    .y = clampU16(u.y),
                    .hp_pct = monsterHealth(u),
                });
                for (self.clients.items) |cl| {
                    if (cl.merc_guid == guid and cl.merc_alive and cl.merc_kind != 0) {
                        pw.add(sc.AssignMerc{
                            .subtype = 7, // PETTYPE_HIRELING (0x2e2940 -> 0x4a4a50)
                            .merc_kind = cl.merc_kind,
                            .owner_id = cl.player_guid,
                            .merc_guid = guid,
                            // The Switch translator separates the descriptor and 16-bit name.
                            .name_id = cl.merc_name_id | (@as(u32, (cl.hireProfile() - 1) % 30 + 1) << 16),
                            .seed = cl.merc_seed,
                        });
                        break;
                    }
                }
            },
            else => {
                pw.add(sc.CreateObject{
                    .unit_type = @backingInt(u.unit_type),
                    .guid = guid,
                    .class_id = @intCast(@as(u16, @truncate(@as(u32, @bitCast(u.class_id))))),
                    .x = clampU16(u.x),
                    .y = clampU16(u.y),
                });
            },
        }
    }

    // --- inbound C->S -------------------------------------------------------

    /// Dispatch one fully-framed C->S command for `c` against its current level. Returns
    /// bytes consumed, or 0 if the buffer doesn't hold a complete packet yet.
    pub fn handleCommand(self: *GameInstance, c: *Client, buf: []const u8) usize {
        if (buf.len == 0) return 0;
        const op: cs.Op = @fromBackingInt(buf[0]);
        const n = csPacketSize(buf) orelse return 0;
        if (buf.len < n) return 0;

        const ls = self.levels.get(c.level_id) orelse return n;
        const actor = ls.units.getPtr(c.player_guid) orelse return n;
        if (!actor.isAlive()) return n;
        if (c.corpse_id != 0) switch (op) {
            .equip_item, .unequip_item, .swap_body, .repair => return n,
            else => {},
        };
        if (op == .walk_to_location or op == .run_to_location or op == .walk_to_entity or op == .run_to_entity) c.pickup_target = 0;

        switch (op) {
            .walk_to_location, .run_to_location => {
                // Walk (0x01) and run (0x03) share the CoordCmd payload; decode the coords
                // directly so both opcodes are accepted (cs.WalkToLocation.decode is
                // opcode-gated on 0x01 and would reject a 0x03 run).
                const x = std.mem.readInt(u16, buf[1..3], .little);
                const y = std.mem.readInt(u16, buf[3..5], .little);
                self.setPath(ls, c.player_guid, x, y) catch {};
            },
            .walk_to_entity, .run_to_entity => {
                // Walk (0x02) and run (0x04) share the EntityCmd payload; decode the guid
                // directly (the opcode-gated decoders would reject the other opcode).
                const guid = std.mem.readInt(u32, buf[5..9], .little);
                if (ls.units.getPtr(guid)) |t| {
                    self.setPath(ls, c.player_guid, t.x, t.y) catch {};
                }
            },
            .select_skill => {
                const cmd = cs.SelectSkill.decode(buf) catch return n;
                if (c.learned) |book| {
                    const source = if (cmd.item_guid == 0) 0xffffffff else cmd.item_guid;
                    if (source != 0xffffffff) {
                        if (self.itemCharge(c, source, cmd.skill_id) == null) return n;
                    } else if (cmd.skill_id >= 6 and cmd.skill_id != 219 and cmd.skill_id != 220 and book.get(cmd.skill_id) == 0) return n;
                    c.skill_sources[@intFromBool(!cmd.left)] = source;
                }
                if (cmd.left) c.left_skill = cmd.skill_id else {
                    c.right_skill = cmd.skill_id;
                    if (c.learned != null) {
                        self.ensureSkillTables() catch return n;
                        c.active_aura = 0;
                        if (self.skills.?.byId(cmd.skill_id)) |sd| {
                            if (sd.is_aura) c.active_aura = cmd.skill_id;
                        }
                    }
                }
                if (c.learned != null) self.sendSelectedSkill(c, cmd.left);
            },
            .left_skill_on_entity, .right_skill_on_entity => {
                const target_id = std.mem.readInt(u32, buf[5..9], .little);
                if (std.mem.readInt(u32, buf[1..5], .little) == 2) {
                    if (objectByGuid(ls, target_id)) |obj| {
                        if (obj.class_id == 404 or obj.class_id == 376) self.operateObject(c, ls, obj);
                    }
                    return n;
                }
                const skill_id = if (op == .left_skill_on_entity) c.left_skill else c.right_skill;
                var target = CastTarget{ .guid = target_id, .source = c.skill_sources[@intFromBool(op == .right_skill_on_entity)] };
                if (ls.units.getPtr(target_id)) |unit| {
                    target.x = std.math.cast(u16, unit.x) orelse return n;
                    target.y = std.math.cast(u16, unit.y) orelse return n;
                }
                self.castSkill(c, ls, skill_id, target);
            },
            .left_skill_on_location, .right_skill_on_location => {
                // Left (0x05) and right (0x0C) share the CoordCmd payload; decode the coords
                // directly (the opcode-gated LeftSkillOnLocation.decode would reject 0x0C).
                const x = std.mem.readInt(u16, buf[1..3], .little);
                const y = std.mem.readInt(u16, buf[3..5], .little);
                const skill_id = if (op == .left_skill_on_location) c.left_skill else c.right_skill;
                var target_guid: u32 = 0;
                // A controller ground cast must resolve to a reachable enemy before
                // spending mana. Rank candidates by distance to the aim point.
                self.ensureSkillTables() catch return n;
                const aim_reach = if (skill_id == 253) hammer_reach else self.strikeReach(c, skill_id);
                if (aim_reach) |reach| {
                    const caster = ls.units.getPtr(c.player_guid) orelse return n;
                    var best: i64 = std.math.maxInt(i64);
                    var uit = ls.units.iterator();
                    while (uit.next()) |entry| {
                        const mu = entry.value_ptr;
                        if (ls.npcs.contains(entry.key_ptr.*) or !canStrike(ls, caster, mu, reach)) continue;
                        const dx: i64 = mu.x - @as(i32, x);
                        const dy: i64 = mu.y - @as(i32, y);
                        const d = dx * dx + dy * dy;
                        if (d > 14 * 14) continue;
                        if (d < best or (d == best and entry.key_ptr.* < target_guid)) {
                            best = d;
                            target_guid = entry.key_ptr.*;
                        }
                    }
                    if (target_guid == 0) return n;
                }
                self.castSkill(c, ls, skill_id, .{ .x = x, .y = y, .guid = target_guid, .source = c.skill_sources[@intFromBool(op == .right_skill_on_location)] });
            },
            .interact_with_entity => {
                // A warp interaction transitions the player to the warp's destination
                // level; an object interaction operates it (SERVER_InteractOrPick's
                // OBJECT branch -> InteractWithObject @0x584420 OperateFn dispatch).
                const cmd = cs.InteractWithEntity.decode(buf) catch return n;
                for (ls.warps.items) |w| {
                    if (w.guid == cmd.guid) {
                        if (ls.level_id == 131 and w.dest_level == 132 and !ls.baal_spawned) return n;
                        self.warpClient(c, w.dest_level);
                        return n;
                    }
                }
                if (ls.npcs.contains(cmd.guid)) {
                    const target = ls.units.getPtr(cmd.guid) orelse return n;
                    if (!c.visibleInTown(target) or !withinConversation(actor, target)) return n;
                    c.travel_npc = 0;
                    c.active_npc = cmd.guid;
                    c.shop = @splat(0);
                    c.questNpc(target.class_id);
                    switch (target.class_id) {
                        148, 178, 255, 405, 513 => {
                            ls.cure(c.player_guid);
                            actor.setLife(actor.get(.maxhp));
                            actor.set(.mana, actor.get(.maxmana));
                        },
                        else => {},
                    }
                    // Hiring may grow the level unit map and invalidate actor and target.
                    self.townReward(c, ls, target.class_id, actor);
                    self.openNpcInteraction(c, cmd.guid);
                    return n;
                }
                for (ls.objects.items) |*o| {
                    if (o.guid == cmd.guid) {
                        self.operateObject(c, ls, o);
                        break;
                    }
                }
            },
            .pick_up_item => {
                const cmd = cs.PickUpItem.decode(buf) catch return n;
                self.pickUpItem(c, ls, cmd);
            },
            .to_cursor => {
                // Reserve the original cells until placement succeeds. Disconnects restore the item.
                const guid = std.mem.readInt(u32, buf[1..5], .little);
                if (c.cursor != null) return n;
                for ([_][]const StoredItem{ c.inventory.items, c.cube.items, c.stash.items }, [_]u8{ 1, 4, 5 }) |grid, page| {
                    if (!c.canAccessGrid(ls, page - 1)) continue;
                    for (grid) |si| {
                        if (si.guid != guid) continue;
                        c.cursor = guid;
                        if (si.drop.isCharm()) self.refreshEquipmentSkills(c, actor);
                        self.emitOwnedItemPage(c, 0x05, &si, 4, 0, 0, page);
                        return n;
                    }
                }
            },
            .swap_body => {
                const a = std.mem.readInt(u32, buf[1..5], .little);
                const b = std.mem.readInt(u32, buf[5..9], .little);
                var equipped = c.equipped.iterator();
                while (equipped.next()) |entry| {
                    const current = entry.value_ptr.guid;
                    if (current != b) continue;
                    const incoming = a;
                    _ = self.equipItem(c, ls, incoming, entry.key_ptr.*);
                    break;
                }
            },
            .drop_item => self.dropOwned(c, ls, actor, buf),
            .item_to_buffer => {
                if (buf.len >= 17) {
                    const item_guid = std.mem.readInt(u32, buf[1..5], .little);
                    const dst_x = bufferCoord(std.mem.readInt(u32, buf[5..9], .little)) orelse return n;
                    const dst_y = bufferCoord(std.mem.readInt(u32, buf[9..13], .little)) orelse return n;
                    const container = std.mem.readInt(u32, buf[13..17], .little);
                    _ = self.moveItemToBuffer(c, ls, item_guid, dst_x, dst_y, container);
                }
            },
            .belt_remove => {
                const guid = std.mem.readInt(u32, buf[1..5], .little);
                for (c.belt.items) |item| {
                    if (item.guid != guid) continue;
                    _ = self.moveItemToBuffer(c, ls, guid, 255, 255, 0);
                    break;
                }
            },
            .merge_stacks => self.mergeStacks(c, ls, buf),
            .item_to_cube => self.itemToCube(c, ls, buf),
            .socket_item => self.socketItem(c, ls, buf),
            .scroll_to_book => self.scrollToBook(c, buf),
            .belt_move => self.placeBelt(c, ls, std.mem.readInt(u32, buf[1..5], .little), std.mem.readInt(u32, buf[5..9], .little), std.mem.readInt(u32, buf[9..13], .little)),
            .use_item => {
                if (buf.len >= 5) {
                    const item_guid = std.mem.readInt(u32, buf[1..5], .little);
                    if (!self.tryCube(c, actor, item_guid, buf)) self.useItem(c, ls, item_guid);
                }
            },
            .close_npc => {
                // The Switch closes the dialog immediately before requesting passage.
                const guid = std.mem.readInt(u32, buf[1..5], .little);
                c.travel_npc = if (guid == c.active_npc) guid else 0;
                c.travel_until = self.tick_count + 50;
                c.active_npc = 0;
                c.shop = @splat(0);
            },
            .npc_menu => {
                const action = std.mem.readInt(u32, buf[1..5], .little);
                const npc = std.mem.readInt(u32, buf[5..9], .little);
                if (townMerchant(c, ls, npc) != null and (action == 1 or action == 2)) {
                    c.shop = @splat(0);
                    self.openShop(c, ls, action == 2);
                }
            },
            .repair => {
                const npc_id = std.mem.readInt(u32, buf[1..5], .little);
                const item_id = std.mem.readInt(u32, buf[5..9], .little);
                const paid = self.repairGear(c, ls, actor, npc_id, item_id);
                var response: [15]u8 = @splat(0);
                response[0] = 0x2a;
                response[2] = if (paid) 0 else 0x0c;
                std.mem.writeInt(u32, response[7..11], item_id, .little);
                std.mem.writeInt(u32, response[11..15], @intCast(@max(0, actor.get(.gold))), .little);
                self.queueToClient(c, &response);
            },
            .vendor_buy, .vendor_sell => {
                const npc = std.mem.readInt(u32, buf[1..5], .little);
                const guid = std.mem.readInt(u32, buf[5..9], .little);
                const result: u8 = if (townMerchant(c, ls, npc) != null) self.trade(c, ls, actor, guid, op == .vendor_sell) else 0x0c;
                var response: [15]u8 = @splat(0);
                response[0] = 0x2a;
                response[2] = result;
                std.mem.writeInt(u32, response[7..11], guid, .little);
                std.mem.writeInt(u32, response[11..15], @intCast(@max(0, actor.get(.gold))), .little);
                self.queueToClient(c, &response);
            },
            .hire_merc => {
                if (buf.len >= 9) {
                    const npc_guid = std.mem.readInt(u32, buf[1..5], .little);
                    const hire_id = std.mem.readInt(u32, buf[5..9], .little);
                    self.hireMerc(c, ls, npc_guid, hire_id);
                }
            },
            .resurrect_merc => {
                const npc_id = std.mem.readInt(u32, buf[1..5], .little);
                const npc = townMerchant(c, ls, npc_id) orelse return n;
                if (isMercCaptain(@intCast(npc.class_id))) self.resurrectMerc(c, ls);
            },
            .equip_item => {
                // ItemToBody @0x54ad90: move the inventory item into its body slot + apply its mods.
                const cmd = cs.EquipItem.decode(buf) catch return n;
                _ = self.equipItem(c, ls, cmd.guid, cmd.body_loc);
            },
            .unequip_item => {
                // BodyToInventory @0x54aec0: move the worn item back to the grid + remove its mods.
                const cmd = cs.UnequipItem.decode(buf) catch return n;
                _ = self.unequipItem(c, ls, @intCast(cmd.body_loc & 0xFF));
            },
            .chat_message => {
                // Decoded so the cursor advances by the real length; there is no chat routing
                // yet, and a library has no business writing to a host's stderr.
                _ = cs.ChatMessage.decode(buf) catch return n;
            },
            else => {},
        }
        return n;
    }

    /// Transition `c`'s player to `dest_level`: generate the target if needed, move the
    /// player unit into it at its entry point, and flag the client for a fresh LoadAct so
    /// the next diff re-populates its surroundings (and drops the old level's visibility).
    pub fn warpClient(self: *GameInstance, c: *Client, dest_level: u16) void {
        self.warpClientTo(c, dest_level, null, null);
    }

    fn moveEffects(self: *GameInstance, src: *LevelState, dst: *LevelState, guid: u32) void {
        inline for (.{ "poison_dots", "chilled", "frozen", "regen_acc", "cast_rotation", "curses" }) |name| {
            if (@field(src, name).fetchRemove(guid)) |entry|
                @field(dst, name).put(self.gpa, guid, entry.value) catch {};
        }
    }

    pub fn warpClientTo(self: *GameInstance, c: *Client, dest_level: u16, target_x: ?i32, target_y: ?i32) void {
        // Preserve access for characters who cleared the act before item checks.
        if (dest_level == 73 and !c.quests.isDone(10) and !c.quests.isDone(14)) return;
        if (dest_level >= 100 and dest_level <= 102 and !c.quests.isDone(18) and !c.quests.isDone(22)) return;
        if (dest_level >= 128 and dest_level <= 132 and !c.canEnterKeep()) return;
        const src = self.levels.get(c.level_id) orelse return;
        const dst = self.ensureLevel(dest_level) catch return;
        if (dst == src) return;

        var mobile: u32 = 0;
        var pets = src.units.valueIterator();
        while (pets.next()) |pet| {
            if (pet.isPet() and pet.owner_id == c.player_guid and pet.isAlive() and !src.stationary.contains(pet.unit_id)) mobile += 1;
        }
        dst.units.ensureUnusedCapacity(self.gpa, mobile + 1) catch return;
        dst.ai.ensureUnusedCapacity(self.gpa, mobile) catch return;
        dst.curses.ensureUnusedCapacity(self.gpa, mobile + 1) catch return;
        dst.timers.immediate[@backingInt(sim.UnitType.monster)].ensureUnusedCapacity(self.gpa, 2 * mobile) catch return;
        const removed = src.units.fetchRemove(c.player_guid) orelse return;
        c.sequence = null;
        _ = src.targets.remove(c.player_guid);
        _ = src.moved.remove(c.player_guid);
        src.unsettle(c.player_guid);

        var u = removed.value;
        var dest_x = target_x orelse dst.entry_x;
        var dest_y = target_y orelse dst.entry_y;
        if (target_x != null and target_y != null) {
            if (dst.freeNear(dest_x, dest_y, PLAYER_MASK, 10)) |free| {
                dest_x = free.x;
                dest_y = free.y;
            }
        } else {
            // Prefer spawning on a verified walkable tile at/near the destination level's
            // Waypoint object (operate_fn == 23) so waypoint travel lands on the pad without
            // clipping into brazier/pillar collision (e.g. Catacombs Level 2).
            var found_wp = false;
            for (dst.objects.items) |o| {
                if (o.operate_fn == 23) {
                    found_wp = true;
                    if (dst.freeNear(o.x, o.y, PLAYER_MASK, 12)) |free| {
                        dest_x = free.x;
                        dest_y = free.y;
                    } else {
                        dest_x = o.x;
                        dest_y = o.y;
                    }
                    break;
                }
            }
            if (!found_wp) {
                if (dst.freeNear(dest_x, dest_y, PLAYER_MASK, 12)) |free| {
                    dest_x = free.x;
                    dest_y = free.y;
                }
            }
        }
        u.x = dest_x;
        u.y = dest_y;
        if (!u.isAlive()) u.setLife(u.get(.maxhp));
        dst.units.put(self.gpa, c.player_guid, u) catch {
            // Put it back on failure so the player isn't lost.
            src.units.put(self.gpa, c.player_guid, u) catch {};
            src.settle(c.player_guid, src.units.getPtr(c.player_guid).?);
            return;
        };
        dst.settle(c.player_guid, dst.units.getPtr(c.player_guid).?);

        if (removed.value.isAlive()) {
            self.moveEffects(src, dst, c.player_guid);
        } else {
            src.clearCurse(dst.units.getPtr(c.player_guid).?);
            src.cure(c.player_guid);
        }

        // Mobile summons and hirelings travel together. A trap cannot keep
        // attacking on a map where its caster can no longer receive credit.
        var companions = src.units.valueIterator();
        while (companions.next()) |pet| {
            if (!pet.isPet() or pet.owner_id != c.player_guid or !pet.isAlive()) continue;
            const guid = pet.unit_id;
            if (!src.stationary.contains(guid)) {
                var copy = pet.*;
                const free = dst.freeNear(dest_x + 2, dest_y + 2, PLAYER_MASK, 10);
                copy.x = if (free) |p| p.x else dest_x;
                copy.y = if (free) |p| p.y else dest_y;
                dst.units.putAssumeCapacity(guid, copy);
                dst.settle(guid, &copy);
                dst.ai.putAssumeCapacity(guid, src.ai.get(guid) orelse .{});
                self.moveEffects(src, dst, guid);
                dst.timers.trigger(self.gpa, guid, @backingInt(sim.UnitType.monster), .aithink) catch unreachable;
                dst.timers.trigger(self.gpa, guid, @backingInt(sim.UnitType.monster), .statregen) catch unreachable;
            }
            removePet(src, guid);
            _ = c.known.remove(guid);
        }

        c.pickup_target = 0;
        c.jab = null;
        c.level_id = dest_level;
        if (dest_level == 74) c.finish(12, 0);
        c.awake_level = 0;
        c.x = dest_x;
        c.y = dest_y;
        c.active_npc = 0;
        c.travel_npc = 0;
        c.last_hp = -1; // force a fresh Life packet
        c.pending_loadact = true;
        _ = c.known.remove(c.player_guid); // re-emit CreatePlayer after LoadAct
    }

    /// Pickup adjacency in subtiles. SERVER_InteractOrPick @0x548b00's UNIT_ITEM branch
    /// only picks up when GetDistanceBetweenUnits < 5 AND no wall/door between; the outer
    /// gate allows a bounded approach. The hosted pickup tolerance is wider to
    /// accommodate position updates. Our distance is Euclidean over
    /// subtiles, an approximation of the engine's metric.
    const PICKUP_RANGE: i32 = 12;

    /// C->S 0x16 (SCMD_0x16_InteractWithEntityEx @0x54aad0 -> SERVER_InteractOrPick):
    /// an ITEM target picks the ground item up (bSetting 0 = to-inventory, else cursor).
    /// Gold folds into the gold stat, clamped to the inventory limit GetInventoryGoldLimit
    /// @0x622e70 = level * 10000; the client is notified with GoldPickup 0x19 for amounts
    /// < 255, else SetDWordAttr 0x1F carrying stat 0x0E (gold) and the NEW total — the exact
    /// size switch of the 0x19 sender @0x53e9b0. Items: confirm with ItemAction action=1
    /// (picked) and retain the item on the owning client for later use or drop.
    fn pickUpItem(self: *GameInstance, c: *Client, ls: *LevelState, cmd: cs.PickUpItem) void {
        self.pickUpWithin(c, ls, cmd, PICKUP_RANGE, false);
    }
    // A walk or Telekinesis can complete outside the direct pickup command.
    fn pickUpAndNotify(self: *GameInstance, c: *Client, ls: *LevelState, guid: u32, reach: i32) void {
        self.pickUpWithin(c, ls, .{ .guid = guid, .unit_type = 4 }, reach, true);
    }

    fn shareGold(self: *GameInstance, picker: *Client, ls: *LevelState, player: *sim.Unit, amount: i32) bool {
        // Gold follows level membership, without the experience radius.
        // Count the picker once even for a standalone session.
        var count: i32 = 1;
        var peer_room = false;
        for (self.clients.items) |peer| {
            if (peer == picker or !samePartyArea(picker, peer)) continue;
            const unit = ls.units.getPtr(peer.player_guid) orelse continue;
            count += 1;
            peer_room = peer_room or goldRoom(unit) > 0;
        }
        const share = @divTrunc(amount, count);
        const first = share + @rem(amount, count);
        // Do not split or renew piles indefinitely when nobody can gain.
        if (goldRoom(player) == 0 and (share == 0 or !peer_room)) return false;
        // Reserve room for every possible overflow before crediting anyone.
        ls.ground_items.ensureUnusedCapacity(self.gpa, @intCast(count)) catch return false;
        self.creditGold(picker, ls, player, first, false);
        if (share > 0) {
            for (self.clients.items) |peer| {
                if (peer == picker or !samePartyArea(picker, peer)) continue;
                const unit = ls.units.getPtr(peer.player_guid) orelse continue;
                self.creditGold(peer, ls, unit, share, true);
            }
        }
        return true;
    }

    fn goldRoom(unit: *const sim.Unit) i32 {
        return @max(0, 10000 * @max(1, unit.get(.level)) - unit.get(.gold));
    }

    fn creditGold(self: *GameInstance, c: *Client, ls: *LevelState, player: *sim.Unit, amount: i32, notify: bool) void {
        const gain = @min(amount, goldRoom(player));
        if (gain < amount) self.spawnGold(ls, player.x, player.y, amount - gain);
        if (gain == 0) return;
        const total = player.get(.gold) + gain;
        if (gain < 255) {
            player.set(.gold, total);
            var scratch: [16]u8 = undefined;
            self.queueToClient(c, (sc.GoldPickup{ .amount = @intCast(gain) }).encode(&scratch));
        } else self.setGold(c, player, total);
        if (notify) c.pickup_completed = true;
    }

    // The bottom item selects the column. Potion grades share a type,
    // but different scrolls must never refill each other's columns.
    fn pickupBeltSlot(self: *GameInstance, c: *Client, code: []const u8) ?u8 {
        const tables = if (self.item_tables) |*t| t else return null;
        const ref = tables.itemRef(code) orelse return null;
        if (ref.table != .misc) return null;
        const misc = tables.itemTable(.misc);
        if (misc.int(ref.row, "belt") != 1) return null;
        const kind = misc.str(ref.row, "type");
        const capacity = self.beltCapacity(c);
        var occupied: [16]bool = @splat(false);
        var matching: [4]bool = @splat(false);
        for (c.belt.items) |it| {
            if (it.x >= capacity) continue;
            occupied[it.x] = true;
            if (it.x >= 4) continue;
            const base = std.mem.sliceTo(&it.code, 0);
            if (std.mem.eql(u8, base, code)) {
                matching[it.x] = true;
            } else if (bookForScroll(code) == null and kind.len != 0) {
                const other = tables.itemRef(base) orelse continue;
                matching[it.x] = other.table == .misc and std.mem.eql(u8, kind, misc.str(other.row, "type"));
            }
        }
        for (4..capacity) |slot| {
            if (!occupied[slot] and matching[slot % 4]) return @intCast(slot);
        }
        if (misc.int(ref.row, "autobelt") == 1) {
            for (0..4) |slot| if (!occupied[slot]) return @intCast(slot);
        }
        return null;
    }

    fn looseScrollSlot(c: *const Client) ?[2]u8 {
        var x = INV_W;
        while (x > 0) {
            x -= 1;
            var y = INV_H;
            while (y > 0) {
                y -= 1;
                if (!c.invCellOccupied(x, y)) return .{ x, y };
            }
        }
        return null;
    }

    fn pickUpWithin(self: *GameInstance, c: *Client, ls: *LevelState, cmd: cs.PickUpItem, reach: i32, notify: bool) void {
        const player = ls.units.getPtr(c.player_guid) orelse return;
        const idx = for (ls.ground_items.items, 0..) |*gi, i| {
            if (gi.guid == cmd.guid) break i;
        } else return;
        const gi = ls.ground_items.items[idx];
        if (std.mem.eql(u8, gi.code[0..3], "box") and c.hasCube()) return;

        // Beyond the controller reach, ordinary pickup queues a walk.
        const dx = player.x - gi.x;
        const dy = player.y - gi.y;
        const dist = @as(i64, dx) * dx + @as(i64, dy) * dy;
        if (dist >= reach * reach) {
            if (reach != PICKUP_RANGE) return;
            if (dist < 51 * 51 and ls.hasLineOfSight(player.x, player.y, gi.x, gi.y)) {
                self.setPath(ls, c.player_guid, gi.x, gi.y) catch return;
                if (!notify) c.pickup_until = self.tick_count + 125;
                c.pickup_target = gi.guid;
            }
            return;
        }
        if (dist > 0 and !ls.hasLineOfSight(player.x, player.y, gi.x, gi.y)) return;
        // A direct selection in reach supersedes the queued walk. Leave
        // unrelated movement and remote skill pickups alone.
        if (!notify and c.pickup_target != 0) {
            c.pickup_target = 0;
            _ = ls.targets.remove(c.player_guid);
        }

        if (gi.is_gold) {
            if (!self.shareGold(c, ls, player, @max(1, gi.quantity))) return;
        } else {
            // Try a tome and the belt before requiring backpack space.
            const code_slice = std.mem.sliceTo(&gi.code, 0);
            if (duplicateCharm(c, &gi.drop)) return;
            if (self.refillBook(c, code_slice, null)) {
                self.finishPickup(c, ls, idx, notify);
                return;
            }
            const dims: [2]u8 = if (self.item_tables) |*t| (t.itemDims(code_slice) orelse .{ 1, 1 }) else .{ 1, 1 };
            if (dims[0] == 1 and dims[1] == 1) {
                if (self.pickupBeltSlot(c, code_slice)) |belt_slot| {
                    const incoming = StoredItem{
                        .guid = gi.guid,
                        .code = gi.code,
                        .wear = gi.wear,
                        .quantity = self.stackQuantity(code_slice, gi.quantity),
                        .x = belt_slot,
                        .y = 0,
                        .w = 1,
                        .h = 1,
                        .drop = gi.drop,
                        .item_seed = gi.drop.item_seed,
                    };
                    c.pending.ensureUnusedCapacity(self.gpa, 6 + 8 + 255) catch return;
                    c.belt.append(self.gpa, incoming) catch return;
                    // Retire the ground instance before reusing its GUID in the belt.
                    self.finishPickup(c, ls, idx, notify);
                    self.emitOwnedItemPage(c, 0x0e, &incoming, 2, belt_slot, 0, 0);
                    return;
                }
            }
            const slot = (if (bookForScroll(code_slice) != null) looseScrollSlot(c) else c.invFindSlot(dims[0], dims[1])) orelse return;
            c.inventory.append(self.gpa, .{
                .guid = gi.guid,
                .code = gi.code,
                .wear = gi.wear,
                .quantity = self.stackQuantity(code_slice, gi.quantity),
                .x = slot[0],
                .y = slot[1],
                .w = dims[0],
                .h = dims[1],
                .drop = gi.drop, // carry the rolled identity so the item is equippable with its stats
                .item_seed = gi.drop.item_seed,
            }) catch return;
            if (gi.drop.isCharm()) self.refreshEquipmentSkills(c, player);

            var body: [239]u8 = @splat(0);
            var n: usize = 0;
            if (gi.drop.quality != .invalid) {
                const si = StoredItem{ .guid = gi.guid, .code = gi.code, .quantity = gi.quantity, .wear = gi.wear, .drop = gi.drop, .item_seed = gi.drop.item_seed, .x = slot[0], .y = slot[1], .w = dims[0], .h = dims[1] };
                n = self.serializeItem(&body, &si, 0, slot[0], slot[1]); // dest 0 = stored in inventory
            } else {
                var it = items.wire.Item{
                    .flags = items.wire.flag.COMPACT,
                    .version = 0x60,
                    .dest = 0,
                    .x = slot[0],
                    .y = slot[1],
                    .page_raw = 1, // Inventory
                    .code = gi.code,
                    .compact = true,
                    .d2r_v105 = true,
                };
                var cl: u8 = 0;
                while (cl < 4 and gi.code[cl] != 0 and gi.code[cl] != ' ') cl += 1;
                it.code_len = cl;
                n = items.wire.writeItemInto(&body, &it);
            }
            var abuf: [255]u8 = undefined;
            self.queueToClient(c, (sc.ItemAction{ .action = 1, .guid = gi.guid, .body = body[0..n] }).encode(&abuf));
            self.emitSocketContents(c, &c.inventory.items[c.inventory.items.len - 1]);
            // The ItemAction moves it off the ground client-side; drop it from the picker's known set so
            // finishPickup doesn't also send RemoveObject.
            _ = c.known_items.remove(gi.guid);
        }
        self.finishPickup(c, ls, idx, notify);
    }

    // A player can drop the same GUID again before the next visibility
    // pass. End the old pile's lifetime now, including any queued walks.
    fn finishPickup(self: *GameInstance, picker: *Client, ls: *LevelState, idx: usize, notify: bool) void {
        // Gold overflow can replace a consumed pile with several others.
        if (notify) picker.pickup_completed = true;
        const picked = ls.ground_items.swapRemove(idx);
        const guid = picked.guid;
        var buf: [16]u8 = undefined;
        const remove = (sc.RemoveObject{ .unit_type = @backingInt(sim.UnitType.item), .guid = guid }).encode(&buf);
        for (self.clients.items) |peer| {
            if (peer.level_id != picker.level_id) continue;
            if (peer.pickup_target == guid) {
                peer.pickup_target = 0;
                _ = ls.targets.remove(peer.player_guid);
            }
            // Ordinary pickups already moved the picker's item with ItemAction.
            // Gold and scroll refills also need a removal for the picker.
            if (peer.known_items.remove(guid)) self.queueToClient(peer, remove);
        }
        if (!picked.is_gold) {
            // Switch player event 1 selects item_pickup. Only the picker hears it.
            var sound = [_]u8{ 0x2c, 0, 0, 0, 0, 0, 1, 0 };
            std.mem.writeInt(u32, sound[2..6], picker.player_guid, .little);
            self.queueToClient(picker, &sound);
        }
    }

    /// Queue an event packet on a client's pending buffer (the engine's per-client packet
    /// buffer), flushed ahead of the visibility diff next UpdateClients.
    fn queueToClient(self: *GameInstance, c: *Client, bytes: []const u8) void {
        c.pending.appendSlice(self.gpa, bytes) catch {};
    }

    /// What each kind of thing collides with, straight out of the engine's mask table. Every
    /// collision question the host asks names one of these instead of asking "is this cell walkable",
    /// which was never a real question: a bolt flies over the object a player has to walk around,
    /// and a monster is stopped by pets a player passes through.
    const PLAYER_MASK: u16 = pf.Colmask.player_path;
    /// GetUnitSizeX for a player — PlayerType SizeX is 2 for every class.
    const PLAYER_SIZE_X: i32 = 2;
    const MONSTER_MASK: u16 = pf.Colmask.monster_path;
    const MISSILE_MASK: u16 = pf.Colmask.missile_flight;

    /// Interact range for objects — SERVER_InteractOrPick @0x548b00 gates the OBJECT
    /// branch at distance < 0x33 subtiles and checks line of sight.
    const OBJECT_INTERACT_RANGE: i32 = 0x33;

    /// Stamp or clear an object's collision on the terrain grid. A door that opens stops blocking
    /// the way through it, which no amount of occupancy bookkeeping covers: the object's bits are
    /// baked into the generated grid by `AddPresetUnitToDrlgMap`, and the engine's own
    /// `TileLibrary_UpdateCollision` (0x64c860) rewrites them in place when the tile swaps. So does
    /// this. Terrain can become MORE passable, so the edit bumps the level's generation and every
    /// search cache built on it rebuilds — see `Level.editTerrain`.
    fn setObjectCollision(self: *GameInstance, ls: *LevelState, o: WorldObject, present: bool) void {
        const lv = ls.level orelse return;
        const world = if (self.world) |*w| w else return;
        const prof = world.objCollision(o.class_id) orelse return;
        const box = switch (prof.stamp) {
            .box => |b| b,
            else => return,
        };
        const at = lv.fromWorld(.{ .x = o.x, .y = o.y });
        const rect = drlg.Level.Rect{
            .x0 = at.x - @divTrunc(box.w, 2),
            .y0 = at.y - @divTrunc(box.h, 2),
            .x1 = at.x + @divTrunc(box.w - 1, 2),
            .y1 = at.y + @divTrunc(box.h - 1, 2),
        };
        _ = lv.editTerrain(rect, if (present) .{ .add = prof.flag } else .{ .remove = prof.flag });
    }

    /// Door re-operate debounce in game frames — the engine gates OBJOP_ToggleDoor on GetTickCount +
    /// 500ms; at the 25fps server tick that is 12.5 frames, rounded to 13.
    const DOOR_DEBOUNCE_FRAMES: u64 = 13;

    /// Operate a world object — InteractWithObject @0x584420: dispatch on the object's
    /// Objects.txt OperateFn. Modelled families: lootables (1 casket / 3 urn / 4 chest)
    /// open once and roll their drop; doors (8) toggle open/close; shrines (2) grant their
    /// rolled Shrines.txt effect (Refill tops life+mana) and schedule a reset event
    /// nResetTimeInMins later; wells (22) reset after 750 frames.
    /// Every mode change is broadcast to the level via ObjectState 0x0E; the engine
    /// routes that through UNITFLAG_DOUPDATE -> PacketUpdateForClient @0x581ad0.
    pub fn questIngredient(self: *GameInstance, c: *Client, slot: u16, code: *const [3]u8) bool {
        if (slot != 0 and c.quests.isDone(slot)) return true;
        const final: *const [3]u8 = switch (slot) {
            10 => "hst",
            18 => "qf2",
            else => code,
        };
        for ([_][]const StoredItem{ c.inventory.items, c.stash.items, c.cube.items }) |grid| {
            for (grid) |it| if (std.mem.eql(u8, it.code[0..3], code) or std.mem.eql(u8, it.code[0..3], final)) return true;
        }
        var equipped = c.equipped.valueIterator();
        while (equipped.next()) |it| if (std.mem.eql(u8, it.code[0..3], code) or std.mem.eql(u8, it.code[0..3], final)) return true;
        self.ensureItemTables() catch return false;
        const dims = self.item_tables.?.itemDims(code) orelse return false;
        const pos = c.invFindSlot(dims[0], dims[1]) orelse return false;
        const id = code.* ++ [_]u8{0};
        const item = StoredItem{ .guid = self.allocGuid(), .code = id, .w = dims[0], .h = dims[1], .x = pos[0], .y = pos[1], .drop = .{ .kind = .item, .quality = .normal, .item_code = id, .item_level = 1 } };
        c.inventory.append(self.gpa, item) catch return false;
        self.emitOwnedItemPage(c, 0x04, &item, 0, item.x, item.y, 1);
        return true;
    }

    fn consumeQuestItems(self: *GameInstance, c: *Client, ls: *LevelState, codes: []const *const [3]u8) void {
        for ([_]*std.ArrayListUnmanaged(StoredItem){ &c.inventory, &c.cube, &c.stash }) |grid| {
            var i = grid.items.len;
            while (i > 0) {
                i -= 1;
                for (codes) |code| {
                    if (!std.mem.eql(u8, grid.items[i].code[0..3], code)) continue;
                    const item = grid.orderedRemove(i);
                    self.retireOwnedItem(c, item.guid);
                    break;
                }
            }
        }
        for (1..13) |index| {
            const slot: u8 = @intCast(index);
            const it = c.equipped.get(slot) orelse continue;
            for (codes) |code| {
                if (!std.mem.eql(u8, it.code[0..3], code)) continue;
                _ = c.equipped.remove(slot);
                if (c.corpse_id == 0 and slot <= 10) if (ls.units.getPtr(c.player_guid)) |p| {
                    self.applyItemMods(p, &it, false);
                    self.refreshEquipmentSkills(c, p);
                };
                self.retireOwnedItem(c, it.guid);
                break;
            }
        }
    }

    // These objectives are personal. Complete the inventory mutation and
    // quest bit in one command, even when the next operation is a save.
    fn turnIn(self: *GameInstance, c: *Client, ls: *LevelState, o: *const WorldObject, slot: u6) bool {
        if (c.quests.isDone(slot) or c.level_id != ls.level_id) return false;
        if (!self.questReward(c, slot)) return false;
        c.quests.setDone(slot, true);
        c.completed_turnins |= @as(u64, 1) << slot;
        self.sendObjectiveState(c, o, 2);
        return true;
    }

    fn sendObjectiveState(self: *GameInstance, c: *Client, o: *const WorldObject, mode: u8) void {
        var scratch: [sc.ObjectState.SIZE]u8 = undefined;
        self.queueToClient(c, (sc.ObjectState{ .guid = o.guid, .active = 1, .anim_mode = mode }).encode(&scratch));
    }

    fn operateObject(self: *GameInstance, c: *Client, ls: *LevelState, o: *WorldObject) void {
        const player = ls.units.getPtr(c.player_guid) orelse return;
        const dx = player.x - o.x;
        const dy = player.y - o.y;
        if (dx * dx + dy * dy > OBJECT_INTERACT_RANGE * OBJECT_INTERACT_RANGE) return;

        if (ls.level_id == 38 and o.class_id == 268) {
            if (o.anim_mode != 2 and self.questIngredient(c, 0, "leg")) {
                o.anim_mode = 2;
                self.broadcastObjectState(ls, o);
            }
            return;
        }
        // Blue Town Portal (class_id 59): travel bidirectionally to its linked destination.
        if (o.class_id == 59 and o.portal_dest_level != 0) {
            self.warpClientTo(c, o.portal_dest_level, o.portal_dest_x, o.portal_dest_y);
            return;
        }

        // SERVER_InteractOrPick @0x548b00 also requires line of sight (IsObjectInInteractRange): a
        // wall between the player and the object rejects the interact. Our path grid tracks walkability
        // (walls block sight too), so we ray-cast walkability between the two — a faithful approximation.
        if (!ls.hasLineOfSight(player.x, player.y, o.x, o.y)) return;

        if (o.class_id == 60 and o.portal_dest_level != 0) {
            if (o.portal_dest_level == 121 and !c.quests.isDone(37)) return;
            if (o.portal_dest_x != 0) self.warpClientTo(c, o.portal_dest_level, o.portal_dest_x, o.portal_dest_y) else self.warpClient(c, o.portal_dest_level);
            return;
        }
        if (ls.level_id == 120) {
            switch (o.class_id) {
                546 => return self.startSummit(ls, o.x, o.y),
                547 => return self.warpClient(c, 128),
                474...476 => return,
                else => {},
            }
        }
        if (ls.level_id == 54 and o.class_id == 298) {
            self.warpClient(c, 74);
            return;
        }
        if (ls.level_id == 74 and o.class_id == 357 and c.quests.isDone(13)) {
            self.warpClient(c, 46);
            return;
        }
        if (o.class_id == 152) {
            if (ls.level_id != drlg.bossTomb(self.seed)) return;
            if (!c.quests.isDone(10) and !c.quests.isDone(14)) {
                if (!c.carriesQuestItem("hst") and !c.hasQuestWeapon("hst")) return;
                if (!self.turnIn(c, ls, o, 10)) return;
            }
            self.warpClient(c, 73);
            return;
        }
        if (ls.level_id == 83 and o.class_id == 404) {
            if (c.quests.isDone(18)) return;
            if (!c.hasQuestWeapon("qf2")) {
                // A full backpack at the Council kill must not strand the player.
                if (c.stages[18] & 8 != 0) _ = self.questIngredient(c, 18, "qf1");
                return;
            }
            _ = self.turnIn(c, ls, o, 18);
            return;
        }
        if (ls.level_id == 107 and o.class_id == 376) {
            if (c.quests.isDone(27)) return;
            // Older saves recorded the two kills without issuing either item.
            if (c.stages[27] & 1 != 0) _ = self.questIngredient(c, 27, "hfh");
            if (c.stages[27] & 4 == 0) {
                if (c.stages[27] & 2 != 0 or c.quests.isDone(22)) _ = self.questIngredient(c, 27, "mss");
                if (!c.carriesQuestItem("mss")) return;
                self.consumeQuestItems(c, ls, &.{"mss"});
                c.advance(27, 4);
                self.sendObjectiveState(c, o, 1);
                return;
            }
            if (c.hasQuestWeapon("hfh")) _ = self.turnIn(c, ls, o, 27);
            return;
        }
        if (ls.level_id == 108 and o.class_id >= 392 and o.class_id <= 396) {
            const bit = @as(u5, 1) << @intCast(o.class_id - 392);
            if (ls.seals & bit != 0) return;
            if (ls.seals | bit == 31) {
                const pt = objectivePoint(ls, 4, MONSTER_MASK);
                if (self.spawnHostileMonster(ls, 108, 243, pt.x, pt.y) == 0) return;
            }
            ls.seals |= bit;
            o.anim_mode = 2;
            self.broadcastObjectState(ls, o);
            return;
        }
        if (ls.level_id == 60 and o.class_id == 354 and !c.hasCube()) {
            const slot = c.invFindSlot(2, 2) orelse return;
            const code = [4]u8{ 'b', 'o', 'x', 0 };
            const box = StoredItem{ .guid = self.allocGuid(), .code = code, .x = slot[0], .y = slot[1], .w = 2, .h = 2, .drop = .{ .kind = .item, .item_code = code, .quality = .normal, .item_level = 1 } };
            c.inventory.append(self.gpa, box) catch return;
            self.emitOwnedItemPage(c, 0x04, &box, 0, box.x, box.y, 1);
        }
        if (ls.level_id == 64 and o.class_id == 356 and !self.questIngredient(c, 10, "msf")) return;
        if (ls.level_id == 61 and o.class_id == 149 and !self.questIngredient(c, 10, "vip")) return;
        if (o.class_id >= 405 and o.class_id <= 407) {
            const code: *const [3]u8 = switch (ls.level_id) {
                85 => "qey",
                91 => "qbr",
                93 => "qhr",
                else => return,
            };
            if (!self.questIngredient(c, 18, code)) return;
        }
        c.questObject(o.class_id);
        if (ls.level_id == 4 and o.class_id >= 17 and o.class_id <= 21 and (c.quests.isDone(4) or c.stages[4] & 127 == 127)) {
            self.warpClient(c, 38);
            return;
        }
        if (ls.level_id == 78 and o.class_id == 251 and o.anim_mode == 0) {
            if (ls.freeNear(o.x + 6, o.y, MONSTER_MASK, 10)) |pt| {
                const guid = self.spawnHostileMonster(ls, 78, 143, pt.x, pt.y);
                if (ls.units.getPtr(guid)) |mob| {
                    mob.quest_unique = true;
                    o.anim_mode = 1;
                }
            }
            return;
        }
        // Resolve the interaction to Effects (sim.object.operate) and apply each. The decision logic
        // (which OperateFn does what) lives in the pure sim resolver; the host just mutates state.
        var buf: [4]sim.effect.Effect = undefined;
        const ref = sim.object.ObjectRef{
            .guid = o.guid,
            .x = o.x,
            .y = o.y,
            .operate_fn = o.operate_fn,
            .anim_mode = o.anim_mode,
            .shrine_effect = o.shrine_effect,
            .shrine_reset_min = o.shrine_reset_min,
        };
        for (sim.object.operate(ref, &buf)) |e| self.applyEffect(c, ls, e);
    }

    fn objectByGuid(ls: *LevelState, guid: u32) ?*WorldObject {
        for (ls.objects.items) |*o| {
            if (o.guid == guid) return o;
        }
        return null;
    }

    fn recoverStamina(c: *Client, player: *sim.Unit, moving: bool) void {
        const maximum = player.get(.maxstamina);
        if (player.get(.stamina) >= maximum) {
            c.stamina_fraction = 0;
            return;
        }
        const base = if (moving) @divTrunc(maximum, 2) else maximum;
        const bonus = std.math.clamp(100 + player.get(.staminarecoverybonus), 0, 10000);
        c.stamina_fraction += sim.combat.applyPercent(base, bonus, 100);
        const gain: i32 = @intCast(@divTrunc(c.stamina_fraction, 256));
        c.stamina_fraction = @rem(c.stamina_fraction, 256);
        player.set(.stamina, @min(maximum, player.get(.stamina) + gain));
    }

    fn adjustShrine(player: *sim.Unit, row: *const sim.shrines.Row, sign: i32) void {
        const value = @as(i32, @intCast(row.arg0)) * sign;
        switch (row.effect) {
            .armor => player.stats.add(.skill_armor_percent, value),
            .combat => {
                player.stats.add(.item_tohit_percent, value);
                player.stats.add(.damagepercent, @as(i32, @intCast(row.arg1)) * sign);
            },
            .fire => player.stats.add(.fireresist, value),
            .cold => player.stats.add(.coldresist, value),
            .lightning => player.stats.add(.lightresist, value),
            .poison => player.stats.add(.poisonresist, value),
            .recharge => player.stats.add(.manarecoverybonus, value),
            .experience => player.stats.add(.item_addexperience, value),
            else => {},
        }
    }

    fn clearShrine(self: *GameInstance, c: *Client, player: *sim.Unit) void {
        const old = c.shrine orelse return;
        c.shrine = null;
        c.shrine_until = 0;
        adjustShrine(player, old, -1);
        if (old.effect == .skills) self.refreshEquipmentSkills(c, player);
    }

    fn activateShrine(self: *GameInstance, c: *Client, ls: *LevelState, player: *sim.Unit, effect: sim.shrines.Effect) void {
        if (!player.isAlive()) return;
        const grant = sim.shrines.grantFor(effect, player.get(.maxhp), player.get(.maxmana));
        if (grant.life) |v| player.setLife(v);
        if (grant.mana) |v| player.set(.mana, v);
        const table = if (self.shrine_tables) |*t| t else return;
        for (table.rows) |*row| {
            if (row.effect != effect or row.duration_frames <= 0 or effect == .unhandled) continue;
            const duration = sim.combat.applyPercent(@intCast(row.duration_frames), 100 - std.math.clamp(player.get(.curse_resistance), 0, 100), 100);
            if (duration <= 0) return;
            ls.clearCurse(player);
            self.clearShrine(c, player);
            c.shrine = row;
            c.shrine_until = self.tick_count + @as(u64, @intCast(duration));
            adjustShrine(player, row, 1);
            if (effect == .skills) self.refreshEquipmentSkills(c, player);
            if (effect == .stamina) player.set(.stamina, player.get(.maxstamina));
            return;
        }
    }

    /// Apply one resolved Effect against live world state — the single mutation point shared by the
    /// object and (in progress) skill resolvers.
    fn applyEffect(self: *GameInstance, c: *Client, ls: *LevelState, e: sim.effect.Effect) void {
        switch (e) {
            .set_anim_mode => |a| {
                if (objectByGuid(ls, a.guid)) |o| {
                    o.anim_mode = a.mode;
                    if (o.operate_fn == 22 and a.mode == 1) {
                        // Objects.txt Parm0 for healing wells is 750 frames.
                        ls.timers.setEvent(self.gpa, @intCast(self.tick_count), o.guid, @backingInt(sim.UnitType.object), .activestate, 750, 0, 0) catch {
                            o.anim_mode = 0;
                        };
                    }
                    self.broadcastObjectState(ls, o);
                }
            },
            .roll_drops => |d| self.rollChestDrops(ls, d.x, d.y),
            .grant_shrine => |eff| {
                if (ls.units.getPtr(c.player_guid)) |p| {
                    self.activateShrine(c, ls, p, eff);
                }
            },
            .schedule_reset => |r| {
                const frames = sim.shrines.resetDelayFrames(r.minutes);
                if (frames > 0) ls.timers.setEvent(self.gpa, @intCast(self.tick_count), r.guid, @backingInt(sim.UnitType.object), .activestate, frames, 0, 0) catch {};
            },
            .refill_life_mana => {
                if (ls.units.getPtr(c.player_guid)) |p| {
                    ls.cure(c.player_guid);
                    p.setLife(p.get(.maxhp));
                    p.set(.stamina, p.get(.maxstamina));
                    p.set(.mana, p.get(.maxmana));
                }
            },
            .toggle_door => |d| {
                if (objectByGuid(ls, d.guid)) |o| {
                    // 500ms debounce so a client spamming interact can't flutter the door.
                    if (o.last_op_frame != 0 and self.tick_count < o.last_op_frame + DOOR_DEBOUNCE_FRAMES) return;
                    o.last_op_frame = self.tick_count;
                    o.anim_mode = if (o.anim_mode == 0) 5 else 0;
                    self.setObjectCollision(ls, o.*, o.anim_mode == 0);
                    self.broadcastObjectState(ls, o);
                }
            },
            .activate_waypoint => |w| {
                if (objectByGuid(ls, w.guid)) |o| {
                    o.anim_mode = 2;
                    self.broadcastObjectState(ls, o);
                    // Open the client Waypoint destination menu (S2C 0x63, 17 bytes):
                    // [0x63 | u32 objGuid | 0x02 0x01 | 10-byte waypoint bitmask].
                    var wp_pkt: [17]u8 = @splat(0);
                    wp_pkt[0] = 0x63;
                    std.mem.writeInt(u32, wp_pkt[1..5], o.guid, .little);
                    wp_pkt[5] = 0x02;
                    wp_pkt[6] = 0x01;
                    // The host fills discovery bits from this character's saved waypoints.
                    self.queueToClient(c, &wp_pkt);
                }
            },
            .warp_level => |w| self.warpClient(c, w.level_id),
            .open_stash => {
                // S2C 0x77 ButtonAction (0x10 = open personal stash UI).
                const stash_pkt = [_]u8{ 0x77, 0x10 };
                self.queueToClient(c, &stash_pkt);
            },
            .control => |action| self.applyControl(c, ls, action),
            .curse_area => |ca| {
                if (self.skills == null or self.buff_ctx == null) return;
                const sk = &self.skills.?;
                const isc = &self.buff_ctx.?.isc;
                const r2: i64 = @as(i64, ca.radius) * ca.radius;
                var it = ls.units.valueIterator();
                while (it.next()) |u| {
                    if (!sim.select.isHostileMonster(u)) continue;
                    const dx: i64 = u.x - ca.x;
                    const dy: i64 = u.y - ca.y;
                    if (dx * dx + dy * dy > r2) continue;
                    if (attracted(u) or u.pack_rank == .possessed) continue;
                    if (ca.skill_id == 77) {
                        self.influence(ls, u, c.player_guid, 77, ca.level);
                        continue;
                    }
                    if (ca.skill_id == 71) {
                        self.dimVision(ls, u, ca.level);
                        continue;
                    }
                    if (ca.skill_id == 264 and (self.isBoss(u) or !ls.hasLineOfSight(ca.x, ca.y, u.x, u.y))) continue;
                    const gop = ls.curses.getOrPut(self.gpa, u.unit_id) catch continue;
                    if (!gop.found_existing) gop.value_ptr.* = .{};
                    gop.value_ptr.clearAll(u); // one curse per unit
                    gop.value_ptr.apply(u, sk, isc, ca.skill_id, ca.level, ca.duration);
                }
            },
            .fear_area => |fear| {
                const caster = ls.units.getPtr(c.player_guid) orelse return;
                if (fear.level_bonus) |bonus| {
                    const sk = &self.skills.?;
                    const book = c.skillBook(sk);
                    const rank = book.get(130);
                    const w = self.launchWave(ls, caster, null, 130, rank, book, 64) orelse return;
                    w.howl = .{ .x = fear.x, .y = fear.y, .limit = caster.level() + bonus, .frames = fear.frames, .distance = fear.distance };
                } else self.fearPulse(ls, caster, fear.x, fear.y, fear.radius, fear.frames, fear.distance);
            },
            .set_aura => |a| c.active_aura = a.skill_id,
            .reposition => |rp| {
                if (ls.units.getPtr(c.player_guid)) |caster| self.repositionPlayer(ls, c, caster, rp.x, rp.y);
            },
            .teleport => |tp| {
                const caster = ls.units.getPtr(c.player_guid) orelse return;
                var tx: i32 = tp.x;
                var ty: i32 = tp.y;
                if (tp.guid != 0) {
                    if (ls.units.getPtr(tp.guid)) |tu| {
                        tx = tu.x;
                        ty = tu.y;
                    }
                }
                _ = self.teleportPlayer(c, ls, caster, tx, ty, false);
            },
            .buff_self => |b| {
                if (self.buff_ctx) |*bx| {
                    const caster = ls.units.getPtr(c.player_guid) orelse return;
                    const bk = c.skillBook(&self.skills.?);
                    bx.cast(&c.buffs, caster, &self.skills.?, bk, b.skill_id, bk.get(b.skill_id));
                }
            },
            .shapeshift => |sh| {
                if (self.buff_ctx) |*bx| {
                    const caster = ls.units.getPtr(c.player_guid) orelse return;
                    if (c.form_skill == sh.skill_id) {
                        c.buffs.remove(caster, sh.skill_id);
                        c.form_skill = 0;
                    } else {
                        if (c.form_skill != 0) c.buffs.remove(caster, c.form_skill);
                        const bk = c.skillBook(&self.skills.?);
                        c.buffs.apply(caster, &self.skills.?, &bx.isc, sh.skill_id, bk.get(sh.skill_id), std.math.maxInt(i32));
                        c.form_skill = sh.skill_id;
                    }
                }
            },
            .poison_dot => |pd| {
                if (self.skills == null) return;
                const tu = ls.units.getPtr(pd.target_guid) orelse return;
                const sk = &self.skills.?;
                const caster = ls.units.getPtr(c.player_guid) orelse return;
                const row = sk.rowById(pd.skill_id) orelse return;
                const poison = sim.skill.castDirectElemental(sk, c.skillBook(sk), pd.skill_id, pd.level, tu, &self.combat_seed);
                const sd = sk.byId(pd.skill_id) orelse return;
                const hit = sim.combat.resolveAttack(caster, tu, &self.combat_seed, .{
                    .bonus_ar = (sk.table.getInt(i32, row, "ToHit") orelse 0) + @max(0, pd.level - 1) * (sk.table.getInt(i32, row, "LevToHit") orelse 0),
                    .defender_block_factor = self.blockFactor(tu),
                    .poison_raw = poison.raw,
                    .poison_frames = sd.duration(pd.level),
                });
                self.applyWeaponHit(ls, caster, tu, hit, .{});
            },
            .charge_up_strike => |cu| {
                const sk = if (self.skills) |*sk| sk else return;
                const caster = ls.units.getPtr(c.player_guid) orelse return;
                const enemy = ls.units.getPtr(cu.target_guid) orelse return;
                if (!sim.select.isHostileMonster(enemy)) return;
                const hit = sim.combat.resolveAttack(caster, enemy, &self.combat_seed, .{ .defender_block_factor = 0 });
                if (!hit.hit or hit.blocked) return;
                self.applyWeaponHit(ls, caster, enemy, hit, .{});
                const duration = sk.evalCalc(c.skillBook(sk), 0, cu.skill_id, cu.level, "auralencalc");
                if (duration <= 0) return;
                for (charge_ids, &c.charges) |id, *charge| {
                    if (id != cu.skill_id) continue;
                    charge.count = @min(3, charge.count + 1);
                    charge.expires = self.tick_count + @as(u64, @intCast(duration));
                }
            },
            .warp_town => self.warpClient(c, townLevelForAct(self.act)),
            .spawn_missiles => |sm| {
                const md = if (self.missile_data) |*m| m else return;
                const sk = if (self.skills) |*s| s else return;
                const book = c.skillBook(sk);
                var syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
                const cst = sim.skill.castElemental(sk, book, sm.skill_id, sm.level, &syn);
                switch (sm.kind) {
                    .spiral => {
                        var hammers: [128]sim.Missile = undefined;
                        const n = sim.skill.castBlessedHammer(sk, md, c.player_guid, sm.skill_id, sm.x, sm.y, sm.level, cst, &hammers);
                        for (hammers[0..n]) |m| {
                            var mm = m;
                            mm.guid = self.allocGuid();
                            ls.missiles.append(self.gpa, mm) catch {};
                        }
                    },
                    .spread => {
                        const shooter = ls.units.getPtr(c.player_guid) orelse return;
                        _ = self.launchFan(ls, shooter, null, sm, book, cst);
                    },
                }
            },
            .corpse_skill => |csk| {
                const sk = if (self.skills) |*s| s else return;
                const corpse_guid = self.findCorpse(ls, csk.x, csk.y, 16) orelse return;
                const corpse = ls.units.getPtr(corpse_guid).?;
                const cx = corpse.x;
                const cy = corpse.y;
                const cmaxhp = corpse.get(.maxhp);
                const clvl = corpse.get(.level);
                const cclass = corpse.class_id;
                const caster_level = if (ls.units.getPtr(c.player_guid)) |u| @max(1, u.get(.level)) else 1;
                const book = c.skillBook(sk);
                switch (csk.kind) {
                    .explode => {
                        const hit = sim.skill.corpseExplosion(sk, book, csk.level, cmaxhp, caster_level, clvl, &self.combat_seed);
                        const radius = sk.evalCalc(book, 0, csk.skill_id, csk.level, "aurarangecalc");
                        const r2: i64 = @as(i64, radius) * radius;
                        const half = @divTrunc(hit.rolled, 2);
                        var uit = ls.units.valueIterator();
                        while (uit.next()) |u| {
                            if (!sim.select.isHostileMonster(u)) continue;
                            const dx: i64 = u.x - cx;
                            const dy: i64 = u.y - cy;
                            if (dx * dx + dy * dy > r2) continue;
                            const fire = sim.combat.incomingDamage(half, .fire, u);
                            const phys = sim.combat.incomingDamage(hit.rolled - half, .none, u);
                            if (fire + phys > 0) u.last_attacker = c.player_guid;
                            sim.combat.applyToLife(u, fire + phys);
                        }
                    },
                    .poison_ring => {
                        if (self.missile_data) |*md| {
                            var syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
                            const cst = sim.skill.castElemental(sk, book, csk.skill_id, csk.level, &syn);
                            var ring: [8]sim.Missile = undefined;
                            const n = sim.skill.castRadialMissiles(sk, md, c.player_guid, csk.skill_id, cx, cy, 8, cst, &ring);
                            for (ring[0..n]) |m| {
                                var mm = m;
                                mm.guid = self.allocGuid();
                                ls.missiles.append(self.gpa, mm) catch {};
                            }
                        }
                    },
                    .revive => {
                        var i: usize = 0;
                        while (i < c.revives.items.len) {
                            const alive = if (ls.units.getPtr(c.revives.items[i])) |ru| ru.isAlive() else false;
                            if (alive) i += 1 else _ = c.revives.orderedRemove(i);
                        }
                        const cap = sk.summonInfo(csk.skill_id, csk.level).count;
                        while (cap > 0 and c.revives.items.len >= @as(usize, @intCast(cap))) {
                            const old = c.revives.orderedRemove(0);
                            removePet(ls, old);
                        }
                        if (self.spawnPet(ls, ls.level_id, @intCast(cclass), cx, cy, c.player_guid) catch null) |g| {
                            c.revives.append(self.gpa, g) catch {};
                        }
                    },
                }
                _ = ls.units.remove(corpse_guid);
                _ = ls.corpses.remove(corpse_guid);
            },
            .weapon_area => |wa| {
                const caster = ls.units.getPtr(c.player_guid) orelse return;
                const reach2: i64 = if (wa.sweep) @as(i64, AI_CONFIG.melee_range) * AI_CONFIG.melee_range else @as(i64, wa.radius) * wa.radius;
                var it = ls.units.valueIterator();
                while (it.next()) |u| {
                    if (!sim.select.isHostileMonster(u)) continue;
                    const inside = if (wa.sweep)
                        segDist2(wa.from_x, wa.from_y, wa.x, wa.y, u.x, u.y) <= reach2
                    else blk: {
                        const dx: i64 = u.x - wa.x;
                        const dy: i64 = u.y - wa.y;
                        break :blk dx * dx + dy * dy <= reach2;
                    };
                    if (!inside) continue;
                    const r = sim.combat.resolveAttack(caster, u, &self.combat_seed, .{ .ed_percent = wa.ed_percent, .defender_block_factor = 0 });
                    self.applyWeaponHit(ls, caster, u, r, .{ .trigger_strike = !wa.sweep });
                }
            },
            .weapon_strike => |ws| {
                if (ws.target_guid == 0 or self.skills == null) return;
                const caster = ls.units.getPtr(c.player_guid) orelse return;
                const tu = ls.units.getPtr(ws.target_guid) orelse return;
                const slot: u8 = if (ws.skill_id == 5 or (pairedStrike(ws.skill_id) and ws.index == 1)) 5 else 4;
                if (ws.skill_id != 97 and self.throwEmpty(c, slot)) return;
                if (ws.reposition) self.repositionPlayer(ls, c, caster, tu.x, tu.y);
                if (!sim.select.isHostileMonster(tu)) return;
                const sk = &self.skills.?;
                const book = c.skillBook(sk);
                const id = ws.skill_id;
                const lvl = book.get(id);
                if (id == 97) return self.smite(c, ls, caster, tu, lvl, ws.ed_percent);
                var params = sim.combat.DamageParams{ .ed_percent = ws.ed_percent, .defender_block_factor = 0 };
                var costs = StrikeCosts{ .ranged = thrownSkill(id), .slot = slot, .skill = id };
                switch (id) {
                    144, 147, 152 => {
                        params.convert_to = .magic;
                        params.convert_pct = sk.evalCalc(book, 0, id, lvl, "calc4");
                    },
                    111 => {
                        for (&params.vengeance, [_][]const u8{ "calc1", "calc2", "calc3" }) |*pct, col| pct.* = sk.evalCalc(book, 0, id, lvl, col);
                    },
                    242 => {
                        costs.life = sk.evalCalc(book, 0, id, lvl, "calc2");
                        costs.mana = sk.evalCalc(book, 0, id, lvl, "calc3");
                    },
                    96 => costs.sacrifice = sk.evalCalc(book, 0, id, lvl, "calc2"),
                    else => {},
                }
                const finisher = switch (id) {
                    0, 255, 260, 270, 275 => true,
                    else => false,
                };
                c.expireCharges(self.tick_count);
                if (finisher) {
                    if (id == 255 or id == 275) params.ed_percent += sk.param(id, 1) + lvl * sk.param(id, 2);
                    for (charge_ids, c.charges) |charge_id, charge| {
                        if (charge.count == 0) continue;
                        const rank = book.get(charge_id);
                        const count: i32 = charge.count;
                        params.bonus_ar += count * sk.evalCalc(book, 0, charge_id, rank, "aurastatcalc2");
                        switch (charge_id) {
                            254 => params.ed_percent += count * sim.skills_assassin.tigerStrikeDamagePercent(sk, rank),
                            259 => {
                                params.convert_to = .fire;
                                params.convert_pct = sk.evalCalc(book, 0, charge_id, rank, "calc1");
                            },
                            265 => {
                                const steal = sk.param(charge_id, 1) + rank * sk.param(charge_id, 2);
                                costs.life += if (count == 3) 2 * steal else steal;
                                if (count >= 2) costs.mana += costs.life;
                            },
                            else => {},
                        }
                    }
                }
                if (id == 26 and c.learned != null) {
                    // Strafe uses full weapon damage. Recompute from the base on every arrow.
                    params.bonus_ar += 30 + 9 * (@as(i32, lvl) - 1);
                    params.ed_percent += 5 * @as(i32, book.get(12)) + 10 * @as(i32, book.get(22));
                } else if (id == 26) {
                    const row = sk.rowById(id) orelse return;
                    params.source_damage = sk.table.getInt(i32, row, "SrcDam") orelse 128;
                }
                if (ws.index == 0 and ws.hits > 1) self.beginStrikes(c, ls, caster, tu, id, ws.ed_percent, ws.hits);
                if (id == 26 and c.learned != null) {
                    const bow = self.launcher(c) orelse return;
                    return self.fireBow(c, ls, caster, tu, bow, id, params, ws.index == 0);
                }
                {
                    var hand: sim.Unit = undefined;
                    var strike_costs = costs;
                    const source = if (pairedStrike(id) and c.learned != null) blk: {
                        hand = self.pairedHand(c, caster, id, ws.index == 1);
                        strike_costs.life += hand.get(.lifedrainmindam) - caster.get(.lifedrainmindam);
                        strike_costs.mana += hand.get(.manadrainmindam) - caster.get(.manadrainmindam);
                        break :blk &hand;
                    } else caster;
                    var r = sim.combat.resolveAttack(source, tu, &self.combat_seed, params);
                    if (r.hit and !r.blocked and (id == 14 or id == 239)) {
                        const elem = sim.skill.castDirectElemental(sk, book, id, lvl, tu, &self.combat_seed);
                        r.damage += elem.applied;
                        r.elem_damage += elem.applied;
                    }
                    self.applyWeaponHit(ls, caster, tu, r, strike_costs);
                    if (id == 24 or id == 34) self.spearLightning(ls, caster, tu, book, id);
                    if (r.hit and !r.blocked and finisher) {
                        if (id == 270) {
                            const damage = sim.combat.applyPercent(r.damage - r.elem_damage, sim.skills_assassin.dragonTailDamagePercent(sk, lvl), 100);
                            self.releaseArea(ls, c.player_guid, tu, sk.param(id, 3), .fire, damage, 0);
                        }
                        if (c.hasCharges()) self.releaseCharges(c, ls, tu);
                    }
                }
            },
            .elemental_area => |ea| {
                if (self.skills == null) return;
                const sk = &self.skills.?;
                const book = c.skillBook(sk);
                var tgts: std.ArrayListUnmanaged(*sim.Unit) = .empty;
                defer tgts.deinit(self.gpa);
                var it = ls.units.valueIterator();
                while (it.next()) |u| {
                    if (sim.select.isHostileMonster(u)) tgts.append(self.gpa, u) catch {};
                }
                if (ea.static) {
                    const cdiff: sim.Difficulty = @fromBackingInt(@intCast(@backingInt(self.difficulty)));
                    _ = sim.skill.castStaticFieldArea(sk, book, ea.level, ea.x, ea.y, ea.radius, cdiff, tgts.items, c.player_guid);
                } else {
                    _ = sim.skill.castAreaOwned(sk, book, ea.skill_id, ea.level, ea.x, ea.y, ea.radius, tgts.items, &self.combat_seed, c.player_guid, .{ .gpa = self.gpa, .dots = &ls.poison_dots });
                }
            },
            .falling => |fx| {
                const caster = ls.units.getPtr(c.player_guid) orelse return;
                _ = self.fallingSpell(ls, caster, null, fx.x, fx.y, fx.skill, fx.rank, c.skillBook(&self.skills.?));
            },
            .storm => |id| self.startStorm(c, id),
            .ground_effect => |g| {
                ls.ground_effects.append(self.gpa, .{
                    .owner = c.player_guid,
                    .book = c.skillBook(&self.skills.?),
                    .skill_id = g.skill_id,
                    .level = g.level,
                    .x = g.x,
                    .y = g.y,
                    .radius = GROUND_EFFECT_RADIUS,
                    .end_frame = self.tick_count + @as(u64, @intCast(@max(0, g.duration))),
                }) catch {};
            },
            .summon => |s| {
                const pet_class = sim.skill.monClassByName(self.gpa, s.monster) orelse return;
                switch (s.kind) {
                    .golem => {
                        if (c.golem_guid != 0) {
                            removePet(ls, c.golem_guid);
                        }
                        c.golem_guid = self.spawnPet(ls, ls.level_id, @intCast(pet_class), s.x, s.y, c.player_guid) catch 0;
                    },
                    .pet, .trap, .hydra_head => {
                        // Six Hydras per owner, each summoned as three consecutive heads.
                        const cap = if (s.kind == .hydra_head) @as(i32, 6 * 3) else s.count;
                        enforcePetCap(ls, c.player_guid, pet_class, cap);
                        if (self.spawnPet(ls, ls.level_id, @intCast(pet_class), s.x, s.y, c.player_guid) catch null) |g| {
                            if (std.ascii.eqlIgnoreCase(s.monster, "druidhawk")) self.setupRaven(c, ls, g);
                            if (s.kind == .trap or s.kind == .hydra_head) {
                                const end = if (s.kind == .hydra_head) self.tick_count + @as(u64, @intCast(@max(1, self.skills.?.param(62, 1)))) else 0;
                                ls.stationary.put(self.gpa, g, end) catch removePet(ls, g);
                            }
                        }
                    },
                }
            },
        }
    }

    /// Open a town NPC's interaction menu — SERVER_InteractOrPick @0x548b00 UNIT_MONSTER
    /// branch -> NPC_BeginInteraction @0x572c10. The client opens the talk/trade dialog on
    /// receipt of S->C 0x27 NpcInfo (guid + unit type), then 0x28 PlayerQuestInfo carries the
    /// quest state. The gossip/dialogue entry list (0x27 aMessages) + the merc list (0x4E) + the
    /// follow-up menu-selection commands (0x2F/0x30/0x38 C->S) are later slices.
    fn openNpcInteraction(self: *GameInstance, c: *Client, npc_guid: u32) void {
        // NPC_BeginInteraction @0x572c10 sequence: 0x27 NpcInfo OPENS the dialog on the client, then
        // 0x28 PlayerQuestInfo carries the quest state. For mercenary captains, also populate the
        // hireling list (0x4F ClearMercList + 0x4E MercForHireList) and dead-merc revive cost (0x9B).
        var b0: [sc.NpcInfo.SIZE]u8 = undefined;
        self.queueToClient(c, (sc.NpcInfo{ .npc_guid = npc_guid }).encode(&b0));
        var b1: [sc.NpcInteract.SIZE]u8 = undefined;
        self.queueToClient(c, (sc.NpcInteract{ .npc_guid = npc_guid }).encode(&b1));
        if (self.levels.get(c.level_id)) |ls| {
            if (ls.units.getPtr(npc_guid)) |npc| {
                const cid: i32 = @intCast(npc.class_id);
                if (!canHire(c, ls, cid) and c.merc_kind == 0) return;
                if (isMercCaptain(cid)) {
                    var clr: [sc.ClearMercList.SIZE]u8 = undefined;
                    self.queueToClient(c, (sc.ClearMercList{}).encode(&clr));
                    if (mercHireBaseForNpc(cid)) |base_id| {
                        var i: u16 = 0;
                        while (i < 6) : (i += 1) {
                            var mb: [sc.MercForHireList.SIZE]u8 = undefined;
                            const mid: u16 = base_id + i;
                            const mseed = self.hireSeed(c, mid);
                            self.queueToClient(c, (sc.MercForHireList{
                                .merc_id = mid,
                                .seed = mseed,
                            }).encode(&mb));
                        }
                    }
                    if (c.merc_kind != 0 and !c.merc_alive) {
                        var rb: [sc.MercReviveCost.SIZE]u8 = undefined;
                        const cost: u32 = online.reviveCost(c.merc_level);
                        self.queueToClient(c, (sc.MercReviveCost{
                            .name_id = c.merc_name_id,
                            .cost = cost,
                        }).encode(&rb));
                    }
                }
            }
        }
    }

    /// OBJECTEVENT callback — a due object timer. The shrine RESET event (type 5) re-enables a
    /// spent shrine: back to Neutral (anim mode 0), re-broadcast so clients can operate it
    /// again. Returns whether the object still exists (a removed object drops its timers).
    fn fireObjectTimer(self: *GameInstance, ls: *LevelState, t: *const events.Timer) bool {
        for (ls.objects.items) |*o| {
            if (o.guid != t.unit_guid) continue;
            switch (t.timer_type) {
                .activestate => { // RESET: re-enable the shrine
                    o.anim_mode = 0;
                    self.broadcastObjectState(ls, o);
                },
                else => {},
            }
            return true;
        }
        return false;
    }

    /// Broadcast an object's new state to every client in its level (ObjectState 0x0E).
    fn broadcastObjectState(self: *GameInstance, ls: *LevelState, o: *const WorldObject) void {
        var scratch: [sc.ObjectState.SIZE]u8 = undefined;
        const wire = (sc.ObjectState{ .guid = o.guid, .active = 1, .anim_mode = o.anim_mode }).encode(&scratch);
        for (self.clients.items) |cl| {
            if (o.class_id == 547 and !cl.canEnterKeep()) continue;
            if (cl.level_id == ls.level_id) self.queueToClient(cl, wire);
        }
    }

    /// Chest drop roll — RollChestDrops @0x585b90: the TC is act + difficulty + a 3-tier
    /// area-mlvl bucket over the act's [first,last] level mlvls (tier 0 below min+span/3,
    /// tier 2 from min+2*(span/3)), resolved to the "Act N [(N)|(H) ]Chest A/B/C" rows of
    /// TreasureClassEx via RollTreasureClass(difficulty, act, tier). Up to 6 drops (the
    /// engine's aResults size); ours land as ground items at the chest.
    fn rollChestDrops(self: *GameInstance, ls: *LevelState, x: i32, y: i32) void {
        self.ensureItemTables() catch return;
        if (self.world == null) return;
        const world = &self.world.?;

        // RollChestDrops @0x585b90 tier math, exact: third = (|max-min| + 1) / 3;
        // tier = 0 if monlvl < min+third, else 1 + (min + 2*third <= monlvl).
        const mlvl = world.monLvl(ls.level_id, self.difficulty);
        const act_no = world.actOf(ls.level_id);
        const b = world.actMonLvlBounds(act_no, self.difficulty);
        const third = @divTrunc(@as(i64, @intCast(@abs(b[1] - b[0]))) + 1, 3);
        var tier: u8 = 0;
        if (mlvl >= b[0] + third) tier = @intCast(1 + @intFromBool(b[0] + 2 * third <= mlvl));

        const diff_tag: []const u8 = switch (self.difficulty) {
            .normal => "",
            .nightmare => "(N) ",
            .hell => "(H) ",
        };
        var tc_buf: [32]u8 = undefined;
        const tc = std.mem.print(&tc_buf, "Act {d} {s}Chest {c}", .{
            @as(i32, act_no + 1), diff_tag, @as(u8, 'A' + tier),
        }) catch return;

        if (items.rollDrop(self.gpa, &self.drop_seed, &self.game_seed, &self.item_tables.?, &self.tc_set.?, tc, @intCast(@max(1, mlvl)), .{})) |drops| {
            defer self.gpa.free(drops);
            var placed: usize = 0;
            for (drops) |d| {
                if (placed >= 6) break; // engine result-slot cap
                switch (d.kind) {
                    .gold => self.spawnGold(ls, x, y, d.quantity),
                    .item, .quiver => self.spawnItemDrop(ls, x, y, d),
                    else => continue,
                }
                placed += 1;
            }
        } else |_| {}
    }

    const CastTarget = struct { source: u32 = 0xffffffff, x: u16 = 0, y: u16 = 0, guid: u32 = 0 };

    // After Skills.txt selects a family, use the matching weights in the
    // area's Potion treasure class. Potion 6 is used by Nightmare and Hell.
    fn potionDrop(self: *GameInstance, level: u16, roll: u32) [4]u8 {
        const base = self.findPotion(roll);
        if (base[0] == 'r') return base;
        self.ensureItemTables() catch return base;
        const tier = if (self.difficulty == .normal) actForLevelId(level) else 5;
        var name = "Potion 1".*;
        name[7] += tier;
        const tc = self.tc_set.?.byName(&name) orelse return base;
        var total: u32 = 0;
        for (tc.entries) |entry| {
            if (entry.prob > 0 and entry.name.len == 3 and std.mem.startsWith(u8, entry.name, base[0..2])) total += @intCast(entry.prob);
        }
        if (total == 0) return base;
        var n = self.drop_seed.pick(total);
        for (tc.entries) |entry| {
            if (entry.prob <= 0 or entry.name.len != 3 or !std.mem.startsWith(u8, entry.name, base[0..2])) continue;
            const weight: u32 = @intCast(entry.prob);
            if (n < weight) return .{ entry.name[0], entry.name[1], entry.name[2], 0 };
            n -= weight;
        }
        return base;
    }

    fn findPotion(self: *GameInstance, roll: u32) [4]u8 {
        const mana = std.math.clamp(self.skills.?.param(131, 3), 0, 100);
        const rejuv = std.math.clamp(self.skills.?.param(131, 4), 0, 100);
        if (roll < mana) return .{ 'm', 'p', '1', 0 };
        if (roll < mana + rejuv) return .{ 'r', 'v', 's', 0 };
        return .{ 'h', 'p', '1', 0 };
    }

    fn telekinesisPickup(self: *GameInstance, code: []const u8) bool {
        self.ensureItemTables() catch return false;
        const tables = &self.item_tables.?;
        const ref = tables.itemRef(code) orelse return false;
        return ref.table == .misc and tables.misc.int(ref.row, "belt") == 1;
    }

    fn utilitySkill(self: *GameInstance, c: *Client, ls: *LevelState, skill: u16, target: CastTarget) bool {
        const player = ls.units.getPtr(c.player_guid) orelse return true;
        switch (skill) {
            3 => { // Unsummon only a minion belonging to this player.
                const pet = ls.units.getPtr(target.guid) orelse return true;
                if (!pet.isPet() or pet.owner_id != c.player_guid or c.merc_guid == target.guid) return true;
                removePet(ls, target.guid);
                if (c.golem_guid == target.guid) c.golem_guid = 0;
            },
            43 => {
                if (objectByGuid(ls, target.guid)) |o| {
                    self.operateObject(c, ls, o);
                } else if (ls.units.getPtr(target.guid)) |victim| {
                    if (!sim.select.isHostileMonster(victim) or !ls.hasLineOfSight(player.x, player.y, victim.x, victim.y)) return true;
                    const rank = c.skillBook(&self.skills.?).get(skill);
                    const damage = sim.combat.applyDamageComponent(@max(1, rank) + @as(i32, @intCast(self.combat_seed.pick(2))), .lightning, victim);
                    sim.combat.applyToLife(victim, damage.applied);
                } else {
                    for (ls.ground_items.items) |it| {
                        if (it.guid != target.guid) continue;
                        const code = std.mem.sliceTo(&it.code, 0);
                        if (it.is_gold or self.telekinesisPickup(code))
                            self.pickUpAndNotify(c, ls, target.guid, 25);
                        break;
                    }
                }
            },
            52, 101 => {
                for (self.clients.items) |ally| {
                    if (ally.player_guid != target.guid or ally.level_id != c.level_id) continue;
                    if (c != ally and (c.party == 0xffff or c.party != ally.party)) return true;
                    const u = ls.units.getPtr(target.guid) orelse return true;
                    if (!u.isAlive() or !inRange(player.x, player.y, u.x, u.y) or !ls.hasLineOfSight(player.x, player.y, u.x, u.y)) return true;
                    const sk = &self.skills.?;
                    const book = c.skillBook(sk);
                    const lvl = book.get(skill);
                    if (skill == 52) {
                        if (self.buff_ctx) |*bx| bx.cast(&ally.buffs, u, sk, book, skill, lvl);
                    } else {
                        const lo = sk.evalCalc(book, player.get(.level), skill, lvl, "calc1");
                        const hi = sk.evalCalc(book, player.get(.level), skill, lvl, "calc2");
                        const gain = lo + @as(i32, @intCast(self.combat_seed.pick(@intCast(@max(1, hi - lo + 1)))));
                        u.setLife(@min(u.get(.maxhp), u.life() + gain));
                    }
                    return true;
                }
                return false;
            },
            131, 142 => {
                const guid = if (target.guid != 0) target.guid else self.findCorpse(ls, player.x, player.y, 8) orelse return true;
                if (!ls.corpses.contains(guid)) return true;
                const corpse = ls.units.getPtr(guid) orelse return true;
                if (corpse.isPet() or (corpse.class_id >= 704 and corpse.class_id <= 709) or @abs(corpse.x - player.x) > 8 or @abs(corpse.y - player.y) > 8) return true;
                const rank = @max(1, c.skillBook(&self.skills.?).get(skill));
                const chance: u32 = @intCast(std.math.clamp(self.skills.?.evalCalc(c.skillBook(&self.skills.?), player.get(.level), skill, rank, "calc1"), 0, 100));
                if (self.combat_seed.pick(100) < chance) {
                    if (skill == 142) self.rollMonsterDrops(ls, corpse.*, c.player_guid) else self.spawnItem(ls, corpse.x, corpse.y, self.potionDrop(ls.level_id, self.combat_seed.pick(100)));
                }
                _ = ls.corpses.remove(guid);
                _ = ls.units.remove(guid);
                _ = ls.stationary.remove(guid);
            },
            else => return false,
        }
        return true;
    }

    fn releaseArea(self: *GameInstance, ls: *LevelState, owner: u32, center: *const sim.Unit, radius: i32, element: sim.spell.Element, damage: i32, freeze: i32) void {
        var it = ls.units.valueIterator();
        while (it.next()) |enemy| {
            if (!sim.select.isHostileMonster(enemy)) continue;
            const dx: i64 = enemy.x - center.x;
            const dy: i64 = enemy.y - center.y;
            if (dx * dx + dy * dy > radius * radius or !ls.hasLineOfSight(center.x, center.y, enemy.x, enemy.y)) continue;
            const applied = sim.combat.applyDamageComponent(damage, element, enemy).applied;
            if (applied <= 0) continue;
            enemy.last_attacker = owner;
            sim.combat.applyToLife(enemy, applied);
            if (freeze > 0 and enemy.isAlive()) ls.frozen.put(self.gpa, enemy.unit_id, self.tick_count + @as(u64, @intCast(freeze))) catch {};
        }
    }

    // Each jump is a new projectile. Only enqueue it after hit resolution
    // so a lethal impact can still supply the origin and a target can move.
    fn chainLink(self: *GameInstance, ls: *LevelState, queue: *std.ArrayListUnmanaged(sim.Missile), origin: *const sim.Unit, parent: *const sim.Missile) void {
        if (parent.chain_jumps == 0) return;
        const md = self.missile_data.?.byId(parent.id) orelse return;
        var flight = parent.flight orelse return;
        if (flight.pierced >= flight.victims.len) return;
        flight.victims[flight.pierced] = origin.unit_id;
        flight.pierced += 1;
        flight.frac_x = 0;
        flight.frac_y = 0;
        var best = @as(i64, parent.chain_radius) * parent.chain_radius;
        var next: ?*sim.Unit = null;
        var it = ls.units.valueIterator();
        while (it.next()) |candidate| {
            if (!sim.select.isHostileMonster(candidate)) continue;
            if (std.mem.indexOfScalar(u32, flight.victims[0..flight.pierced], candidate.unit_id) != null) continue;
            const d = sim.select.dist2(origin.x, origin.y, candidate.x, candidate.y);
            if (d > best or (d == best and next != null and candidate.unit_id >= next.?.unit_id)) continue;
            if (!ls.hasLineOfSight(origin.x, origin.y, candidate.x, candidate.y)) continue;
            next = candidate;
            best = d;
        }
        const victim = next orelse return;
        var bolt = sim.Missile.launch(md, origin, victim, flight);
        bolt.owner_id = parent.owner_id;
        bolt.guid = self.allocGuid();
        bolt.elem_cast = parent.elem_cast;
        bolt.chain_jumps = parent.chain_jumps - 1;
        bolt.chain_radius = parent.chain_radius;
        queue.append(self.gpa, bolt) catch {};
    }

    fn startChain(self: *GameInstance, ls: *LevelState, owner: u32, first: *const sim.Unit, cast: sim.spell.Cast, name: []const u8, radius: i32, jumps: i32) void {
        const md = self.missile_data.?.byName(name) orelse return;
        const parent = sim.Missile{
            .id = md.id,
            .owner_id = owner,
            .elem_cast = cast.seal(),
            .flight = .{ .spell_hostile = false },
            .chain_jumps = @intCast(std.math.clamp(jumps, 0, 64)),
            .chain_radius = @intCast(std.math.clamp(radius, 0, 255)),
        };
        self.chainLink(ls, &ls.missiles, first, &parent);
    }

    fn spearLightning(self: *GameInstance, ls: *LevelState, caster: *const sim.Unit, target: *sim.Unit, book: sim.skill.SkillBook, id: u16) void {
        const sk = &self.skills.?;
        const rank = book.get(id);
        const row = sk.rowById(id) orelse return;
        const name = sk.table.get(row, "srvmissilea");
        var syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
        const cast = sim.skill.castElemental(sk, book, id, rank, &syn).seal();
        if (id == 34) {
            const hit = sim.skill.resolveElementalVsUnit(cast, target, &self.combat_seed);
            if (hit.applied > 0) target.last_attacker = caster.unit_id;
            sim.skill.applyElementalHit(hit, target);
            const hits = sk.evalCalc(book, 0, id, rank, "calc2");
            return self.startChain(ls, caster.unit_id, target, cast, name, sk.param(id, 1), hits - 1);
        }
        const md = self.missile_data.?.byName(name) orelse return;
        const count: usize = @intCast(std.math.clamp(sim.skills_amazon.chargedStrikeBolts(sk, book, rank), 1, 64));
        ls.missiles.ensureUnusedCapacity(self.gpa, count) catch return;
        for (0..count) |i| {
            var bolt = sim.Missile.launch(md, caster, target, .{ .spell_hostile = false });
            bolt.guid = self.allocGuid();
            bolt.elem_cast = cast;
            const dx = target.x - caster.x;
            const dy = target.y - caster.y;
            const offset = @as(i32, @intCast(i * 2 + 1)) - @as(i32, @intCast(count));
            bolt.reaim(caster.x + dx * 8 - dy * offset, caster.y + dy * 8 + dx * offset);
            ls.missiles.appendAssumeCapacity(bolt);
        }
    }

    fn releaseCast(self: *GameInstance, book: sim.skill.SkillBook, id: u16, name: []const u8) ?sim.spell.Cast {
        const missiles = &self.missile_data.?;
        const row = missiles.table.findRow("Missile", name) orelse return null;
        const rank = book.get(id);
        const synergy = self.skills.?.evalBookExpr(book, 0, id, rank, missiles.table.get(row, "EDmgSymPerCalc"));
        return .{ .dmg = missiles.elementalDamage(name) orelse return null, .skill_level = rank, .mastery_percent = synergy };
    }

    fn releaseRing(self: *GameInstance, ls: *LevelState, c: *Client, center: *const sim.Unit, id: u16, name: []const u8, n: usize) void {
        const md = self.missile_data.?.byName(name) orelse return;
        var cast = self.releaseCast(c.skillBook(&self.skills.?), id, name) orelse return;
        cast.e_len = self.missile_data.?.effectLength(name, cast.skill_level);
        const group = self.allocGuid();
        ls.waves.append(self.gpa, .{ .id = group, .remaining = md.range }) catch return;
        for (0..n) |i| {
            const dir = sim.skill.ringDir(i * 64 / n);
            var shot = sim.Missile.create(md, c.player_guid, center.x, center.y, center.x + dir[0], center.y + dir[1], 0, 0);
            shot.guid = self.allocGuid();
            shot.release_group = group;
            shot.wave_id = group;
            shot.flight = .{ .skill = id, .spell_hostile = false };
            shot.range_left = md.range;
            shot.collide_radius = @max(1, md.size);
            shot.caster_derived = true;
            shot.elem_cast = cast;
            ls.missiles.append(self.gpa, shot) catch return;
        }
    }

    fn releaseFire(self: *GameInstance, ls: *LevelState, c: *Client, center: *const sim.Unit, id: u16, name: []const u8, radius: i32) void {
        const md = self.missile_data.?.byName(name) orelse return;
        const sk = &self.skills.?;
        const cast = self.releaseCast(c.skillBook(sk), id, name) orelse return;
        const rank = cast.skill_level;
        const lo: i32 = @intCast(cast.dmg.min256(rank));
        const hi: i32 = @intCast(cast.dmg.max256(rank));
        const fire = sim.combat.applyPercent(sim.combat.rollInclusive(&self.combat_seed, lo, hi), 100 + cast.mastery_percent, 100);
        const duration = md.range;
        if (fire <= 0 or duration <= 0) return;
        ls.ground_effects.append(self.gpa, .{ .skill_id = id, .level = rank, .fire256 = fire, .owner = c.player_guid, .x = center.x, .y = center.y, .radius = radius, .end_frame = self.tick_count + @as(u64, @intCast(duration)) }) catch {};
    }

    fn releaseCharges(self: *GameInstance, c: *Client, ls: *LevelState, center: *sim.Unit) void {
        const sk = &self.skills.?;
        const book = c.skillBook(sk);
        for (charge_ids, &c.charges) |id, *charge| {
            if (charge.count == 0) continue;
            const count = charge.count;
            charge.count -= 1;
            const rank = book.get(id);
            if (id == 280) {
                if (count == 3) {
                    self.releaseRing(ls, c, center, id, "royalstrikechaosice", @intCast(std.math.clamp(sk.param(id, 5), 1, 64)));
                    continue;
                }
                if (count == 1) {
                    const caster = ls.units.getPtr(c.player_guid) orelse continue;
                    _ = self.fallingSpell(ls, caster, null, center.x, center.y, id, rank, book);
                    continue;
                }
                const name = "royalstrikechainlightning";
                const damage = self.releaseCast(book, id, name) orelse continue;
                if (sim.select.isHostileMonster(center)) {
                    const hit = sim.skill.resolveElementalVsUnit(damage, center, &self.combat_seed);
                    if (hit.applied > 0) center.last_attacker = c.player_guid;
                    sim.skill.applyElementalHit(hit, center);
                }
                self.startChain(ls, c.player_guid, center, damage, name, sk.param(id, 1), sk.param(id, 6));
                continue;
            }
            if (id != 259 and id != 269 and id != 274) continue;
            const hit = sim.skill.castDirectElemental(sk, book, id, rank, center, &self.combat_seed);
            const radius = if (count >= 2 and id != 269) sk.param(id, 1) else 0;
            const freeze = if (id == 274 and count == 3) @divTrunc(sk.byId(id).?.e_len, @max(1, sk.param(id, 5))) else 0;
            self.releaseArea(ls, c.player_guid, center, radius, hit.element, hit.raw, freeze);
            if (id == 259 and count == 3) self.releaseFire(ls, c, center, id, "fistsoffirefirewall", sk.param(id, 2));
            if (id == 269 and count >= 2) {
                self.releaseRing(ls, c, center, id, "clawsofthundernova", 64);
                if (count == 3) self.releaseRing(ls, c, center, id, "clawsofthunderbolt", 8);
            }
        }
    }

    fn chillEffect(self: *GameInstance, ls: *LevelState, unit: *const sim.Unit) i32 {
        if (self.tick_count >= (ls.chilled.get(unit.unit_id) orelse 0)) return 0;
        if (unit.unit_type == .player) return -50;
        const tables = if (self.mon_combat) |*t| t else return -50;
        const row = tables.combat(@intCast(unit.class_id)) orelse return -50;
        return row.cold_effect[@backingInt(self.difficulty)];
    }

    // The host runs at 25 frames/sec. Scale the follow-up interval with the
    // character's attack rate and diminishing equipment speed bonus.
    fn strikeSpacing(self: *GameInstance, ls: *LevelState, caster: *const sim.Unit) u64 {
        const ias = std.math.clamp(caster.get(.item_fasterattackrate), 0, 1000);
        const speed = std.math.clamp(100 + caster.get(.attackrate) + self.chillEffect(ls, caster) + @divTrunc(120 * ias, 120 + ias), 15, 250);
        return @intCast(@divTrunc(500 + speed - 1, speed));
    }

    fn beginStrikes(self: *GameInstance, c: *Client, ls: *LevelState, caster: *const sim.Unit, first: *const sim.Unit, id: u16, ed: i32, hits: i32) void {
        const reach = self.strikeReach(c, id) orelse return;
        const spacing = self.strikeSpacing(ls, caster);
        var seq = StrikeSequence{ .skill = id, .ed = ed, .due = self.tick_count + spacing, .spacing = spacing, .hands = StrikeSequence.weapons(self, c), .limit = @intCast(std.math.clamp(hits, 1, 12)) };
        seq.targets[0] = first.unit_id;
        seq.count = 1;
        switch (id) {
            26, 30, 106, 248 => {
                // Keep the selected enemy first and the nearest additional targets
                // in a deterministic order, independent of hash table traversal.
                var distances: [12]i64 = undefined;
                var it = ls.units.valueIterator();
                while (it.next()) |other| {
                    if (other.unit_id == first.unit_id or !canStrike(ls, caster, other, reach)) continue;
                    const dx: i64 = other.x - caster.x;
                    const dy: i64 = other.y - caster.y;
                    const distance = dx * dx + dy * dy;
                    var i: usize = 1;
                    while (i < seq.count and (distances[i] < distance or (distances[i] == distance and seq.targets[i] < other.unit_id))) i += 1;
                    if (i >= seq.limit) continue;
                    seq.count = @min(seq.count + 1, seq.limit);
                    var j = seq.count - 1;
                    while (j > i) : (j -= 1) {
                        seq.targets[j] = seq.targets[j - 1];
                        distances[j] = distances[j - 1];
                    }
                    seq.targets[i] = other.unit_id;
                    distances[i] = distance;
                }
                if (id == 30) seq.limit = seq.count;
                if (id == 26) {
                    const sk = &self.skills.?;
                    const book = c.skillBook(sk);
                    const minimum = sk.evalCalc(book, 0, id, book.get(id), "calc3");
                    seq.limit = @min(seq.limit, @max(seq.count, @as(usize, @intCast(@max(1, minimum)))));
                }
            },
            else => {},
        }
        if (seq.limit > 1) c.sequence = seq;
    }

    fn nextStrike(self: *GameInstance, c: *Client, ls: *LevelState) void {
        var seq = c.sequence orelse return;
        if (self.tick_count < seq.due) return;
        c.sequence = null;
        const caster = ls.units.getPtr(c.player_guid) orelse return;
        if (!caster.isAlive() or c.corpse_id != 0 or c.level_id != ls.level_id or !std.meta.eql(seq.hands, StrikeSequence.weapons(self, c))) return;
        const reach = self.strikeReach(c, seq.skill) orelse return;
        for (0..seq.count) |_| {
            if (seq.next >= seq.count) {
                if (seq.skill == 30) return; // Fend visits a monster at most once.
                seq.next = 0;
            }
            const guid = seq.targets[seq.next];
            seq.next += 1;
            const target = ls.units.getPtr(guid) orelse continue;
            if (!canStrike(ls, caster, target, reach)) continue;
            self.applyEffect(c, ls, .{ .weapon_strike = .{ .skill_id = seq.skill, .target_guid = guid, .ed_percent = seq.ed, .hits = 1, .index = seq.index, .reposition = false } });
            seq.index += 1;
            if (seq.index < seq.limit and caster.isAlive() and std.meta.eql(seq.hands, StrikeSequence.weapons(self, c))) {
                seq.due = self.tick_count + seq.spacing;
                c.sequence = seq;
            }
            return;
        }
    }

    fn throwEmpty(self: *GameInstance, c: *Client, slot: u8) bool {
        const it = c.equipped.getPtr(slot) orelse return false;
        return it.quantity <= 0 and self.throwBase(std.mem.sliceTo(&it.code, 0)) != null;
    }

    // Finish the hit with the original weapon, including leech and
    // retaliation. A broken weapon must not power the next swing.
    fn wearMelee(self: *GameInstance, player: *sim.Unit, slot: u8, skill: u16) void {
        if (slot != 4 and slot != 5) return;
        switch (skill) {
            1, 255, 270, 275 => return, // Kick, Dragon Talon, Tail and Flight
            else => {},
        }
        const tables = if (self.item_tables) |*t| t else return;
        const c = for (self.clients.items) |client| {
            if (client.player_guid == player.unit_id) break client;
        } else return;
        if (c.corpse_id != 0) return;
        const si = c.equipped.getPtr(slot) orelse return;
        const code = std.mem.sliceTo(&si.code, 0);
        const ref = tables.itemRef(code) orelse return;
        if (ref.table != .weapons) return;
        const tbl = tables.itemTable(.weapons);
        const base = tbl.int(ref.row, "durability");
        if (base <= 0 or tbl.int(ref.row, "nodurability") != 0 or self.brokenGear(si)) return;
        const stack = self.throwBase(code) != null;
        if (stack and (si.quantity <= 0 or self.throwStats(si).capacity == 0)) return;
        const chance: i32 = if (skill == 19) blk: {
            const sk = if (self.skills) |*t| t else return;
            const book = c.skillBook(sk);
            break :blk sk.evalCalc(book, 0, 19, book.get(19), "calc2");
        } else if (stack) 10 else 4;
        if (!sim.combat.rollHit(&self.combat_seed, chance)) return;
        if (stack) {
            if (self.indestructible(si)) return;
            const dur = if (si.drop.ethereal) @divTrunc(base, 2) + 1 else base;
            if (skill == 19 or @as(i32, si.wear) + 1 >= dur) {
                si.quantity -= 1;
                si.drop.quantity = si.quantity;
                si.wear = 0;
            } else si.wear += 1;
        } else {
            const life = self.durabilityLeft(si) orelse return;
            if (life == 0) return;
            self.loseDurability(c, player, si, slot, life);
            if (life == 1) {
                c.sequence = null;
                if (self.skills != null) player.weapon = self.attackWeapon(c, DEFAULT_SKILL);
            }
            return;
        }
        self.emitOwnedItem(c, 6, si, 1, slot, 0);
    }

    fn thrownSkill(id: u16) bool {
        return switch (id) {
            2, 4, 15, 20, 25, 35, 140 => true,
            else => false,
        };
    }

    const ThrowPlan = struct {
        rounds: [2]sim.Missile = undefined,
        slots: [2]u8 = .{ 4, 5 },
        count: usize = 1,
    };

    // Validate both hands and reserve space before charging mana or quantity.
    fn planThrow(self: *GameInstance, c: *Client, ls: *LevelState, player: *sim.Unit, id: u16, guid: u32) ?ThrowPlan {
        if (c.corpse_id != 0 or !player.isAlive() or self.tick_count < c.next_cast[0]) return null;
        const target = ls.units.getPtr(guid) orelse return null;
        if (!canStrike(ls, player, target, 40)) return null;
        self.ensureItemTables() catch return null;
        const tables = &self.item_tables.?;
        const sk = &self.skills.?;
        const missiles = &self.missile_data.?;
        const book = c.learned.?;
        const rank = book.get(id);
        const javelin = id == 15 or id == 20 or id == 25 or id == 35;
        const skill_row = sk.rowById(id) orelse return null;
        var plan = ThrowPlan{};
        if (id == 4) plan.slots[0] = 5;
        if (id == 140) plan.count = 2;
        for (0..plan.count) |i| {
            const slot = plan.slots[i];
            const si = c.equipped.getPtr(slot) orelse return null;
            if (si.quantity <= 0 or c.cursor == si.guid) return null;
            const code = std.mem.sliceTo(&si.code, 0);
            const row = self.throwBase(code) orelse return null;
            const weapons = tables.itemTable(.weapons);
            const potion = std.mem.eql(u8, weapons.str(row, "type"), "tpot");
            if (javelin) {
                var types = items.itemtype.typesForItem(self.gpa, tables, code) catch return null;
                defer types.deinit(self.gpa);
                if (!types.has("jave")) return null;
            }
            if (potion and id == 140) return null;
            const md = if (javelin) missiles.byName(sk.table.get(skill_row, "srvmissile")) orelse return null else missiles.byId(@intCast(weapons.int(row, "missiletype"))) orelse return null;
            const other = c.equipped.getPtr(9 - slot);
            const ref = if (other) |it| tables.itemRef(std.mem.sliceTo(&it.code, 0)) else null;
            var hand = player.*;
            if (ref != null and ref.?.table == .weapons) {
                hand = self.pairedHand(c, player, id, slot == 5);
            } else hand.weapon = self.handWeapon(c, id, slot == 5);
            const mastery = if (potion) 0 else book.get(135);
            var f = sim.missile.WeaponFlight{ .skill = id, .throw_item = si.guid, .attack_hand = slot, .potion = potion };
            f.params.always_hit = !md.to_hit;
            f.params.source_damage = sk.table.getInt(i32, skill_row, "SrcDam") orelse 128;
            f.params.bonus_ar = (sk.table.getInt(i32, skill_row, "ToHit") orelse 0) + @max(0, rank - 1) * (sk.table.getInt(i32, skill_row, "LevToHit") orelse 0);
            if (id == 140) f.params.ed_percent = sk.evalCalc(book, 0, id, rank, "calc1");
            if (id == 20) {
                f.params.convert_to = .lightning;
                f.params.convert_pct = 100;
            }
            if (md.pierce) {
                if (book.get(33) > 0) f.pierce_chance = sim.skills_amazon.pierceChance(sk, book.get(33));
                if (mastery > 0) f.pierce_chance += online.throwingMastery(mastery).pierce;
            }
            var shot = sim.Missile.launch(md, &hand, target, f);
            if (javelin) {
                var syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
                shot.elem_cast = sim.skill.castElemental(sk, book, id, rank, &syn).seal();
            } else if (potion) {
                const idx = missiles.table.findByInt("Id", md.id) orelse return null;
                const name = missiles.table.get(idx, "Missile");
                shot.flight.?.cloud_frames = missiles.table.getInt(i32, idx, "Param1") orelse 1;
                const distance = @max(@abs(target.x - player.x), @abs(target.y - player.y));
                shot.range_left = @min(shot.range_left, @as(i32, @intCast(@max(1, distance))));
                var dmg = missiles.elementalDamage(name) orelse return null;
                // Gas potion fields are fixed-point poison rates.
                if (dmg.etype == .poison) dmg.hit_shift = 0;
                shot.elem_cast = .{ .dmg = dmg, .skill_level = 1, .e_len = md.elem_len };
            }
            plan.rounds[i] = shot;
        }
        ls.missiles.ensureUnusedCapacity(self.gpa, plan.count) catch return null;
        return plan;
    }

    fn fireThrow(self: *GameInstance, c: *Client, ls: *LevelState, player: *sim.Unit, plan: ThrowPlan) void {
        c.next_cast[0] = self.tick_count + self.strikeSpacing(ls, player);
        for (0..plan.count) |i| {
            var shot = plan.rounds[i];
            const slot = plan.slots[i];
            const item = c.equipped.getPtr(slot).?;
            const mastery = c.learned.?.get(135);
            const conserve = mastery > 0 and !shot.flight.?.potion and sim.combat.rollHit(&self.combat_seed, online.throwingMastery(mastery).conserve);
            if (!conserve) {
                item.quantity -= 1;
                item.drop.quantity = item.quantity;
                if (item.quantity == 0 and shot.flight.?.potion) {
                    const old = item.*;
                    _ = c.equipped.remove(slot);
                    self.applyItemMods(player, &old, false);
                    self.refreshEquipmentSkills(c, player);
                    self.emitOwnedItem(c, 8, &old, 1, slot, 0);
                } else self.emitOwnedItem(c, 6, item, 1, slot, 0);
            }
            shot.guid = self.allocGuid();
            ls.missiles.appendAssumeCapacity(shot);
        }
    }

    fn replenishCritical(self: *GameInstance, owner: u32, guid: u32) void {
        for (self.clients.items) |cl| {
            if (cl.player_guid != owner or cl.corpse_id != 0) continue;
            for ([_]u8{ 4, 5, 11, 12 }) |slot| {
                const si = cl.equipped.getPtr(slot) orelse continue;
                if (si.guid != guid or si.quantity >= self.throwStats(si).capacity) continue;
                si.quantity += 1;
                si.drop.quantity = si.quantity;
                self.emitOwnedItem(cl, 6, si, 1, slot, 0);
                return;
            }
        }
    }

    const Launcher = struct { ammo_slot: u8, bolt: bool };
    fn launcher(self: *GameInstance, c: *Client) ?Launcher {
        if (c.corpse_id != 0) return null;
        const tables = if (self.item_tables) |*t| t else return null;
        for ([_]u8{ 4, 5 }) |slot| {
            const item = c.equipped.getPtr(slot) orelse continue;
            const ref = tables.itemRef(std.mem.sliceTo(&item.code, 0)) orelse continue;
            if (ref.table != .weapons) continue;
            const anim = tables.itemTable(.weapons).str(ref.row, "wclass");
            const bolt = std.mem.eql(u8, anim, "xbw");
            if (bolt or std.mem.eql(u8, anim, "bow")) return .{ .ammo_slot = 9 - slot, .bolt = bolt };
        }
        return null;
    }

    fn fireBow(self: *GameInstance, c: *Client, ls: *LevelState, shooter: *sim.Unit, target: *sim.Unit, bow: Launcher, id: u16, params: sim.combat.DamageParams, first: bool) void {
        self.launchBow(c, ls, shooter, target, bow, id, params, first, c.skillBook(&self.skills.?));
    }

    fn launchBow(self: *GameInstance, c: *Client, ls: *LevelState, shooter: *sim.Unit, target: *sim.Unit, bow: Launcher, id: u16, params: sim.combat.DamageParams, first: bool, book: sim.skill.SkillBook) void {
        const name: []const u8 = switch (id) {
            0 => if (bow.bolt) "bolt" else "arrow",
            6 => "magicarrow",
            7 => "firearrow",
            11 => "coldarrow",
            12 => "multipleshotarrow",
            16 => "explodingarrow",
            21 => "icearrow",
            22 => "guidedarrow",
            26 => if (bow.bolt) "strafebolt" else "strafearrow",
            27 => "immolationarrow",
            31 => "freezingarrow",
            else => return,
        };
        const md = self.missile_data.?.byName(name) orelse return;
        const sk = &self.skills.?;
        const rank = book.get(id);
        var flight = sim.missile.WeaponFlight{ .skill = id, .params = params, .attack_hand = 9 - bow.ammo_slot };
        if (md.pierce and book.get(33) > 0) flight.pierce_chance = sim.skills_amazon.pierceChance(sk, book.get(33));
        if (id != 0) {
            const row = sk.rowById(id) orelse return;
            const bonus = sk.table.getInt(i32, row, "ToHit") orelse 0;
            const growth = sk.table.getInt(i32, row, "LevToHit") orelse 0;
            flight.params.bonus_ar += bonus + growth * (rank - 1);
        }
        switch (id) {
            6, 7, 11 => {
                const table = &self.missile_data.?.table;
                const row = table.findRow("Missile", name) orelse return;
                flight.params.convert_to = switch (id) {
                    6 => .magic,
                    7 => .fire,
                    else => .cold,
                };
                flight.params.convert_pct = @min(100, (table.getInt(i32, row, "dParam1") orelse 0) + (rank - 1) * (table.getInt(i32, row, "dParam2") orelse 0));
            },
            12 => flight.params.source_damage = md.source_damage,
            22 => {
                flight.params.always_hit = true;
                flight.params.ed_percent = sk.evalCalc(book, 0, id, rank, "calc1");
            },
            else => {},
        }
        var shot = sim.Missile.launch(md, shooter, target, flight);
        if (id == 7 or id == 11 or id == 16 or id == 21 or id == 27 or id == 31) {
            var syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
            shot.elem_cast = sim.skill.castElemental(sk, book, id, rank, &syn).seal();
        }
        shot.homing = id == 22;
        const count: usize = if (id == 12) @intCast(std.math.clamp(sim.skills_amazon.multipleShotCount(sk, book, rank), 1, 24)) else 1;
        ls.missiles.ensureUnusedCapacity(self.gpa, count) catch return;
        if (first and id != 6) {
            const ammo = c.equipped.getPtr(bow.ammo_slot) orelse return;
            if (ammo.quantity <= 0) return;
            if (ammo.quantity == 1) {
                const old = ammo.*;
                _ = c.equipped.remove(bow.ammo_slot);
                self.applyItemMods(shooter, &old, false);
                self.refreshEquipmentSkills(c, shooter);
                self.emitOwnedItem(c, 8, &old, 1, bow.ammo_slot, 0);
                if (c.sequence) |*seq| seq.hands = StrikeSequence.weapons(self, c);
            } else {
                ammo.quantity -= 1;
                ammo.drop.quantity = ammo.quantity;
                self.emitOwnedItem(c, 6, ammo, 1, bow.ammo_slot, 0);
            }
        }
        if (count > 1) shot.release_group = self.allocGuid();
        for (0..count) |i| {
            var arrow = shot;
            arrow.guid = self.allocGuid();
            if (count > 1) {
                const dx: i32 = target.x - shooter.x;
                const dy: i32 = target.y - shooter.y;
                const offset = @as(i32, @intCast(i * 2 + 1)) - @as(i32, @intCast(count));
                arrow.flight.?.trigger_strike = i == count / 2 or i + 1 == count / 2;
                arrow.reaim(shooter.x + dx * 16 - dy * offset, shooter.y + dy * 16 + dx * offset);
            }
            ls.missiles.appendAssumeCapacity(arrow);
        }
    }

    fn hasKnife(self: *GameInstance, c: *Client) bool {
        if (c.corpse_id != 0) return false;
        self.ensureItemTables() catch return false;
        const tables = &self.item_tables.?;
        for ([_]u8{ 4, 5 }) |slot| {
            const item = c.equipped.getPtr(slot) orelse continue;
            if (self.brokenGear(item)) continue;
            const code = std.mem.sliceTo(&item.code, 0);
            const ref = tables.itemRef(code) orelse continue;
            if (ref.table != .weapons) continue;
            var types = items.itemtype.typesForItem(self.gpa, tables, code) catch return false;
            defer types.deinit(self.gpa);
            return types.has("knif");
        }
        return false;
    }

    fn strikeReach(self: *GameInstance, c: *Client, id: u16) ?i32 {
        const melee = 14;
        const ranged = 40;
        if (id == 73 or id == 116) return melee; // Poison Dagger and Conversion
        if (id == 26) return @max(1, self.skills.?.param(id, 5));
        if (c.learned != null and self.launcher(c) != null) switch (id) {
            6, 7, 11, 12, 16, 21, 22, 27, 31 => return ranged,
            else => {},
        };
        if (c.learned != null and thrownSkill(id)) return ranged;
        if (id == 0) return if (self.launcher(c) != null) ranged else melee;
        const sd = self.skills.?.byId(id) orelse return null;
        return switch (sd.doFunc()) {
            .throw_weapon_left_hand, .throw_weapon_right_hand, .double_throw, .charge, .dragon_flight => ranged,
            .generic_melee_hit, .multi_hit_attack, .sacrifice, .smite, .frenzy_melee_hit, .double_swing, .jab, .charged_strike, .lightning_strike, .dragon_talon, .dragon_claw, .dragon_tail_fire_explosion, .melee_attack_with_missile_wrapper, .feral_rage, .rabies, .hunger, .charge_up_stack_melee, .elemental_charge_release => melee,
            else => null,
        };
    }

    fn canStrike(ls: *LevelState, caster: *const sim.Unit, victim: *const sim.Unit, reach: i32) bool {
        if (!sim.select.isHostileMonster(victim) or isTownLevelId(ls.level_id)) return false;
        const dx: i64 = victim.x - caster.x;
        const dy: i64 = victim.y - caster.y;
        // Trace includes the source cell. Adjacent units have no intervening terrain.
        if (@abs(dx) <= 1 and @abs(dy) <= 1) return true;
        return dx * dx + dy * dy <= reach * reach and ls.hasLineOfSight(caster.x, caster.y, victim.x, victim.y);
    }

    const Trigger = enum(u16) { attack = 195, kill = 196, death = 197, strike = 198, level = 199, struck = 201 };
    const Chance = struct {
        event: Trigger,
        skill: u16,
        rank: u8,
        percent: u8,
        hand: u8,
    };
    const Chances = struct {
        entries: [64]Chance = undefined,
        count: usize = 0,

        fn include(self: *Chances, rs: items.properties.RolledStat, hand: u8) void {
            const event: Trigger = switch (rs.stat) {
                195 => .attack,
                196 => .kill,
                197 => .death,
                198 => .strike,
                199 => .level,
                201 => .struck,
                else => return,
            };
            if (rs.value <= 0 or rs.layer < 64 or rs.layer >> 6 >= 512 or rs.layer & 63 == 0) return;
            self.merge(.{ .event = event, .skill = @intCast(rs.layer >> 6), .rank = @intCast(rs.layer & 63), .percent = @intCast(@min(100, rs.value)), .hand = if (event == .attack or event == .strike or event == .kill) hand else 0 });
        }

        fn merge(self: *Chances, chance: Chance) void {
            for (self.entries[0..self.count]) |*old| {
                if (old.event == chance.event and old.skill == chance.skill and old.rank == chance.rank and old.hand == chance.hand) {
                    old.percent = @min(100, old.percent + chance.percent);
                    return;
                }
            }
            if (self.count == self.entries.len) return;
            self.entries[self.count] = chance;
            self.count += 1;
        }
    };
    const TriggeredCast = struct {
        caster: u32,
        level: u16,
        target: CastTarget,
        chance: Chance,
    };

    // Resolve the roll with the equipment present at impact. Delay spell
    // execution until missile and unit iterators no longer hold pointers.
    fn trigger(self: *GameInstance, ls: *LevelState, wearer: *const sim.Unit, target: *const sim.Unit, event: Trigger, hand: u8) void {
        if (self.resolving_trigger or (wearer.unit_type != .player and !wearer.isPet())) return;
        for (self.clients.items) |c| {
            if (c.level_id != ls.level_id) continue;
            const merc = wearer.isPet();
            if (if (merc) c.merc_guid != wearer.unit_id else c.player_guid != wearer.unit_id) continue;
            var combined = Chances{};
            for ([_]*const Chances{ if (merc) &c.merc_sets.chances else &c.set_effects.chances, &c.charm_effects.chances }, 0..) |list, i| {
                if (merc and i == 1) break;
                for (list.entries[0..list.count]) |entry| {
                    if (entry.event != event or (entry.hand != 0 and entry.hand != hand)) continue;
                    var match = entry;
                    match.hand = 0;
                    combined.merge(match);
                }
            }
            for (combined.entries[0..combined.count]) |chance| {
                if (chance.percent < 100 and self.combat_seed.pick(100) >= chance.percent) continue;
                self.triggered.append(self.gpa, .{ .caster = wearer.unit_id, .level = ls.level_id, .target = .{ .guid = target.unit_id, .x = @intCast(std.math.clamp(target.x, 0, 65535)), .y = @intCast(std.math.clamp(target.y, 0, 65535)) }, .chance = chance }) catch return;
            }
            return;
        }
    }

    pub fn levelTrigger(self: *GameInstance, ls: *LevelState, player: *const sim.Unit) void {
        self.trigger(ls, player, player, .level, 0);
    }

    fn drainTriggers(self: *GameInstance) void {
        if (self.triggered.items.len == 0) return;
        self.resolving_trigger = true;
        defer {
            self.resolving_trigger = false;
            self.triggered.clearRetainingCapacity();
        }
        self.ensureSkillTables() catch return;
        const sk = &self.skills.?;
        for (self.triggered.items) |cast| {
            const ls = self.levels.get(cast.level) orelse continue;
            const caster = ls.units.getPtr(cast.caster) orelse continue;
            const id = cast.chance.skill;
            const rank = cast.chance.rank;
            const sd = sk.byId(id) orelse continue;
            if (sd.is_aura or sd.kind() == .passive) continue;
            if (!caster.isAlive() and cast.chance.event != .death) continue;
            for (self.clients.items) |c| {
                if (c.level_id != cast.level) continue;
                if (caster.isPet()) {
                    if (c.merc_guid != cast.caster and !(cast.chance.event == .death and caster.owner_id == c.player_guid)) continue;
                    var book = sim.skill.SkillBook{};
                    book.charged = .{ .id = id, .rank = rank };
                    if (sim.buff.isTimedBuff(sk, id)) {
                        if (self.buff_ctx) |*bx| bx.cast(&c.merc_buffs, caster, sk, book, id, rank);
                    } else if (sd.doFunc() == .cast_curse_aoe) {
                        var ebuf: [4]sim.effect.Effect = undefined;
                        for (sim.skill.resolve(sk, book, id, caster.x, caster.y, cast.target.x, cast.target.y, cast.target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                    } else if (ls.units.getPtr(cast.target.guid)) |victim| {
                        _ = self.castMonsterSkill(ls, caster, victim, id, rank, book);
                    }
                    break;
                }
                if (c.player_guid != cast.caster or c.learned == null) continue;
                const prev = c.learned.?.charged;
                c.learned.?.charged = .{ .id = id, .rank = rank };
                defer c.learned.?.charged = prev;
                if (sd.kind() == .teleport) {
                    _ = self.teleportPlayer(c, ls, caster, cast.target.x, cast.target.y, true);
                } else if (id == 197) {
                    self.fireTrail(ls, caster, cast.target, rank);
                } else self.castSkill(c, ls, id, cast.target);
                break;
            }
        }
    }

    fn fireTrail(self: *GameInstance, ls: *LevelState, caster: *const sim.Unit, target: CastTarget, rank: i32) void {
        const missiles = &self.missile_data.?;
        const md = missiles.byName("diabwallmaker") orelse return;
        const wall = missiles.byName("diabwall") orelse return;
        const fire = missiles.elementalDamage("diabwall") orelse return;
        const phys = missiles.physicalDamage("diabwall") orelse return;
        var bolt = sim.Missile.create(md, caster.unit_id, caster.x, caster.y, target.x, target.y, 0, 0);
        bolt.guid = self.allocGuid();
        bolt.flight = .{ .skill = 197, .spell_hostile = false };
        bolt.range_left = md.range;
        bolt.caster_derived = true;
        bolt.elem_cast = .{ .dmg = fire, .skill_level = rank, .e_len = wall.range };
        bolt.dmg_min = @intCast(phys.min256(rank));
        bolt.dmg_max = @intCast(phys.max256(rank));
        ls.missiles.append(self.gpa, bolt) catch {};
    }

    const StrikeCosts = struct {
        launch: ?*const sim.Unit = null,
        life: i32 = 0,
        mana: i32 = 0,
        sacrifice: i32 = 0,
        ranged: bool = false,
        slot: u8 = 4,
        skill: u16 = 0,
        trigger_strike: bool = true,
        credit: ?u32 = null,
    };

    // Account for each landed hit before a follow-up can overkill the target.
    fn applyWeaponHit(self: *GameInstance, ls: *LevelState, attacker: *sim.Unit, victim: *sim.Unit, hit: sim.combat.AttackResult, input: StrikeCosts) void {
        var costs = input;
        const source = input.launch orelse attacker;
        var wound_chance = source.get(.item_openwounds);
        var prevent = source.get(.item_preventheal);
        if (input.launch == null and (input.slot == 4 or input.slot == 5)) for (self.clients.items) |c| {
            const gear = if (c.player_guid == attacker.unit_id) &c.set_effects else if (c.merc_guid == attacker.unit_id) &c.merc_sets else continue;
            if (!gear.weapons[0] and gear.weapons[1]) costs.slot = 5;
            if (!gear.weapons[1] and gear.weapons[0]) costs.slot = 4;
            wound_chance -= gear.wound[5 - costs.slot];
            prevent -= gear.prevent[5 - costs.slot];
            break;
        };
        if (costs.trigger_strike and !costs.ranged and victim.isAlive()) self.trigger(ls, attacker, victim, .attack, costs.slot);
        if (!hit.hit or hit.blocked or !victim.isAlive()) return;
        if (costs.trigger_strike) self.trigger(ls, attacker, victim, .strike, costs.slot);
        self.trigger(ls, victim, attacker, .struck, 0);
        if (hit.blind_chance > 0 and self.canBlind(victim)) {
            const chance = if (costs.ranged) @divTrunc(hit.blind_chance, 3) else hit.blind_chance;
            const roll: i32 = @intCast(self.combat_seed.pick(100));
            if (roll < chance) self.dimVision(ls, victim, @min(20, 1 + @divTrunc(chance - roll, 5)));
        }
        defer if (!costs.ranged and attacker.unit_type == .player) self.wearMelee(attacker, costs.slot, costs.skill);
        const damaging = hit.damage > 0 or hit.poison_total > 0;
        if (!damaging and (wound_chance <= 0 or victim.life() >= victim.get(.maxhp) or victim.get(.hpregen) <= 0 or victim.wound != null or self.tick_count < victim.heal_blocked_until or ls.poison_dots.contains(victim.unit_id))) return;
        const physical = @min(victim.life(), @max(0, hit.damage - hit.elem_damage));
        // Retain the finishing hireling for experience. The host resolves
        // the owner for party and quest credit.
        var credit = costs.credit orelse attacker.attackOwner();
        if (attacker.isPet()) {
            credit = attacker.owner_id;
            for (self.clients.items) |cl| {
                if (cl.merc_guid == attacker.unit_id) {
                    credit = attacker.unit_id;
                    break;
                }
            }
        }
        const hand: u8 = if (costs.trigger_strike) costs.slot else 0;
        if ((attacker.unit_type == .player or attacker.isPet()) and sim.select.isHostileMonster(victim) and (!costs.ranged or costs.trigger_strike) and hit.damage < victim.life()) {
            if (damaging and prevent > 0 and attacker.unit_type == .player and (victim.class_id < 704 or victim.class_id > 709)) victim.heal_blocked_until = self.tick_count + 120000;
            if (wound_chance >= 100 or (wound_chance > 0 and sim.combat.rollHit(&self.combat_seed, wound_chance))) {
                const expires = self.tick_count + 200;
                if (victim.wound) |*w| {
                    w.expires = expires;
                } else {
                    const level = std.math.clamp(source.get(.level), 1, 99);
                    const rate = switch (level) {
                        1...15 => 9 * level + 31,
                        16...30 => 18 * level - 104,
                        31...45 => 27 * level - 374,
                        46...60 => 36 * level - 779,
                        else => 45 * level - 1319,
                    };
                    victim.wound = .{ .owner = credit, .hand = hand, .expires = expires, .rate = if (victim.quest_unique or self.isBoss(victim)) @divTrunc(rate, 2) else rate };
                }
            }
        }
        if (hit.poison_total > 0) ls.poisonSink(self.gpa).applyFromHand(victim, credit, hit.poison_total, hit.poison_frames, false, hand);
        if (hit.damage <= 0) return;
        victim.last_attacker = credit;
        sim.combat.applyToLife(victim, hit.damage);
        if (!victim.isAlive() and costs.trigger_strike) victim.killing_hand = costs.slot;
        if (physical == 0 or (attacker.unit_type != .player and !attacker.isPet()) or !attacker.isAlive() or victim.unit_type != .monster or victim.isPet()) return;
        const diff: sim.Difficulty = @fromBackingInt(@intCast(@backingInt(self.difficulty)));
        var heal: i32 = 0;
        var mana: i32 = 0;
        if (ls.curses.getPtr(victim.unit_id)) |curse| {
            const rank = curse.activeLevel(82);
            if (rank > 0) heal = sim.combat.applyPercent(physical, sim.skills_necromancer.lifeTap(&self.skills.?, rank).value, 100);
        }
        if (self.mon_combat) |*tables| {
            if (tables.combat(@bitCast(victim.class_id))) |mon| {
                const pct = mon.drain[@backingInt(diff)];
                if (pct > 0 and costs.skill != 97) {
                    const life_pct = attacker.get(.lifedrainmindam) + costs.life;
                    const mana_pct = attacker.get(.manadrainmindam) + costs.mana;
                    heal += sim.combat.applyPercent(sim.combat.leech(physical, life_pct, sim.difficulty.lifeStealDivisor(diff)), pct, 100);
                    mana = sim.combat.applyPercent(sim.combat.leech(physical, mana_pct, sim.difficulty.manaStealDivisor(diff)), pct, 100);
                }
            }
        }
        if (heal > 0) attacker.setLife(@min(attacker.get(.maxhp), attacker.life() +| heal));
        if (mana > 0) attacker.set(.mana, @min(attacker.get(.maxmana), attacker.get(.mana) +| mana));
        if (costs.sacrifice > 0) sim.combat.applyToLife(attacker, sim.combat.applyPercent(physical, costs.sacrifice, 100));
        if (!costs.ranged and attacker.isAlive()) {
            const flat = victim.get(.item_attackertakesdamage);
            if (flat > 0) {
                const reflected = sim.combat.applyDamageComponent(flat, .none, attacker).applied;
                if (reflected > 0) {
                    attacker.last_attacker = victim.unit_id;
                    sim.combat.applyToLife(attacker, reflected);
                }
            }
        }
    }

    // Some Armor exports have zero in both damage columns. Use the
    // Arreat Summit base ranges only for those rows, never for non-shields.
    const ShieldDamage = struct { lo: i32, hi: i32 };

    fn shieldDamage(self: *GameInstance, c: *Client) ?ShieldDamage {
        if (c.corpse_id != 0) return null;
        self.ensureItemTables() catch return null;
        const tables = &self.item_tables.?;
        for ([_]u8{ 5, 4 }) |slot| {
            const it = c.equipped.getPtr(slot) orelse continue;
            if (self.brokenGear(it)) continue;
            const code = std.mem.sliceTo(&it.code, 0);
            const ref = tables.itemRef(code) orelse continue;
            if (ref.table != .armor) continue;
            const armor = tables.itemTable(.armor);
            const kind = armor.str(ref.row, "type");
            if (!std.mem.eql(u8, kind, "shie") and !std.mem.eql(u8, kind, "ashd")) continue;
            const lo = armor.int(ref.row, "mindam");
            const hi = armor.int(ref.row, "maxdam");
            if (lo > 0 and hi >= lo and hi <= 65535) return .{ .lo = @intCast(lo), .hi = @intCast(hi) };
            if (lo != 0 or hi != 0) continue;
            const bases = [_]struct { *const [3]u8, i32, i32 }{
                .{ "buc", 1, 3 }, .{ "sml", 2, 3 }, .{ "lrg", 2, 4 }, .{ "kit", 2, 5 },
                .{ "tow", 1, 5 }, .{ "gts", 2, 6 }, .{ "bsh", 3, 6 }, .{ "spk", 5, 9 },
                .{ "xuc", 8, 12 }, .{ "xml", 7, 14 }, .{ "xrg", 11, 15 }, .{ "xit", 15, 24 },
                .{ "xow", 10, 17 }, .{ "xts", 12, 16 }, .{ "xsh", 14, 20 }, .{ "xpk", 18, 35 },
                .{ "uuc", 16, 30 }, .{ "uml", 17, 29 }, .{ "urg", 14, 32 }, .{ "uit", 12, 34 },
                .{ "uow", 18, 28 }, .{ "uts", 11, 35 }, .{ "ush", 24, 38 }, .{ "upk", 26, 40 },
                .{ "pa1", 2, 6 }, .{ "pa2", 2, 8 }, .{ "pa3", 3, 9 }, .{ "pa4", 4, 10 }, .{ "pa5", 4, 12 },
                .{ "pa6", 12, 16 }, .{ "pa7", 15, 20 }, .{ "pa8", 18, 24 }, .{ "pa9", 20, 28 }, .{ "paa", 24, 32 },
                .{ "pab", 22, 70 }, .{ "pac", 35, 58 }, .{ "pad", 10, 82 }, .{ "pae", 46, 46 }, .{ "paf", 5, 87 },
            };
            for (bases) |base| if (std.mem.eql(u8, code, base[0])) return .{ .lo = base[1], .hi = base[2] };
        }
        return null;
    }

    fn smite(self: *GameInstance, c: *Client, ls: *LevelState, caster: *sim.Unit, victim: *sim.Unit, rank: i32, ed: i32) void {
        const sk = &self.skills.?;
        var damage = self.shieldDamage(c) orelse return;
        const holy = c.buffs.activeLevel(117);
        if (holy > 0) {
            const bonus = physicalSkillDamage(sk, sk.rowById(117) orelse return);
            damage.lo += bonus.minAt(holy);
            damage.hi += bonus.maxAt(holy);
        }
        // Shield strikes bypass attack rating, block, weapon base damage,
        // elemental additions, deadly strike and ordinary life/mana steal.
        const flat = caster.get(.item_normaldamage);
        const gear_ed = caster.get(.item_maxdamage_percent) - c.set_effects.weapon_ed;
        const pct = @max(10, 100 + ed + caster.get(.strength) + caster.get(.damagepercent) + gear_ed);
        const lo = sim.combat.applyPercent(damage.lo + flat, pct, 100);
        const hi = sim.combat.applyPercent(damage.hi + flat, pct, 100);
        const raw = lo + @as(i32, @intCast(self.combat_seed.pick(@intCast(hi - lo + 1))));
        const hit = sim.combat.applyDamageComponent(raw, .none, victim);
        self.applyWeaponHit(ls, caster, victim, .{
            .hit = true, .chance = 100, .ar = 0, .def = 0, .raw_damage = raw, .damage = hit.applied,
        }, .{ .skill = 97, .slot = 4 });
        if (!victim.isAlive() or self.isBoss(victim) or victim.quest_unique) return;
        const frames = sk.evalCalc(c.skillBook(sk), caster.level(), 97, rank, "calc2");
        victim.stunned_until = @max(victim.stunned_until, self.tick_count + @as(u64, @intCast(@max(0, frames))));
        self.knockMonsterBack(ls, caster, victim);
    }

    fn pairedStrike(skill: u16) bool {
        return switch (skill) {
            133, 140, 147, 260 => true,
            else => false,
        };
    }

    // Keep global attributes from both hands, but remove the other weapon's
    // local attack modifiers from this roll without changing the saved player.
    fn pairedHand(self: *GameInstance, c: *Client, caster: *const sim.Unit, id: u16, left: bool) sim.Unit {
        var hand = caster.*;
        hand.weapon = self.handWeapon(c, id, left);
        const inactive = c.equipped.getPtr(if (left) 4 else 5) orelse return hand;
        if (self.brokenGear(inactive)) return hand;
        var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
        defer stats.deinit(self.gpa);
        self.rolledItemStats(&stats, inactive);
        for (stats.items) |rs| {
            if (rs.stat == 204 or rs.stat < 0 or rs.stat >= 512) continue;
            if (!listActive(c.set_effects.masks[if (left) @as(usize, 4) else 5], rs.list)) continue;
            if (rs.stat == 218) hand.stats.add(.maxdamage, -@divTrunc(rs.value * caster.get(.level), 8));
            if (rs.stat == 248) hand.stats.add(.item_openwounds, -@divTrunc(rs.value * caster.get(.level), 8));
            if (rs.stat == 224) hand.stats.add(.tohit, -@divTrunc(rs.value * caster.get(.level), 2));
            const key: sim.Stat = @fromBackingInt(@as(u16, @intCast(rs.stat)));
            switch (key) {
                .item_maxdamage_percent, .item_mindamage_percent, .tohit, .mindamage, .maxdamage, .firemindam, .firemaxdam, .lightmindam, .lightmaxdam, .magicmindam, .magicmaxdam, .coldmindam, .coldmaxdam, .poisonmindam, .poisonmaxdam, .poisonlength, .poison_count, .item_stupidity, .item_normaldamage, .item_tohit_percent, .item_deadlystrike, .item_openwounds, .item_preventheal, .lifedrainmindam, .manadrainmindam => hand.stats.add(key, -rs.value),
                else => {},
            }
        }
        return hand;
    }

    fn validPair(self: *GameInstance, c: *Client, skill: u16) bool {
        if (c.corpse_id != 0) return false;
        self.ensureItemTables() catch return false;
        const t = &self.item_tables.?;
        for ([_]u8{ 4, 5 }) |slot| {
            const it = c.equipped.getPtr(slot) orelse return false;
            if (self.brokenGear(it)) return false;
            const code = std.mem.sliceTo(&it.code, 0);
            const ref = t.itemRef(code) orelse return false;
            if (ref.table != .weapons) return false;
            const tbl = t.itemTable(.weapons);
            if (tbl.int(ref.row, "2handed") != 0 and tbl.int(ref.row, "1or2handed") == 0) return false;
            if (skill == 140 and tbl.int(ref.row, "minmisdam") <= 0) return false;
            if (skill == 260) {
                var types = items.itemtype.typesForItem(self.gpa, t, code) catch return false;
                defer types.deinit(self.gpa);
                if (!types.has("h2h")) return false;
            }
        }
        return true;
    }

    // Resolve from live slots on each cast so death, recovery, swaps and new
    // skill ranks cannot leave stale damage or mastery bonuses on the player.
    fn attackWeapon(self: *GameInstance, c: *Client, skill: u16) sim.Weapon {
        return self.handWeapon(c, skill, skill == 4 or skill == 5);
    }

    fn handWeapon(self: *GameInstance, c: *Client, skill: u16, left: bool) sim.Weapon {
        const fists: sim.Weapon = .{ .min_damage = 1, .max_damage = 2, .str_bonus = 100 };
        if (c.corpse_id != 0 or c.equipped.count() == 0) return fists;
        self.ensureItemTables() catch return fists;
        const t = &self.item_tables.?;
        const sk = &self.skills.?;
        const throwing = thrownSkill(skill);
        const hands = if (left) [_]u8{ 5, 4 } else [_]u8{ 4, 5 };
        for (hands) |slot| {
            const it = c.equipped.getPtr(slot) orelse continue;
            if (self.brokenGear(it)) continue;
            const code = std.mem.sliceTo(&it.code, 0);
            const ref = t.itemRef(code) orelse continue;
            if (ref.table != .weapons) continue;
            const tbl = t.itemTable(.weapons);
            const row = ref.row;
            const missile = throwing and tbl.int(row, "minmisdam") > 0;
            const opposite = c.equipped.getPtr(9 - slot);
            const two = tbl.int(row, "2handed") != 0 and (tbl.int(row, "1or2handed") == 0 or opposite == null or self.brokenGear(opposite.?));
            var w: sim.Weapon = .{
                .min_damage = @intCast(tbl.int(row, if (missile) "minmisdam" else if (two) "2handmindam" else "mindam")),
                .max_damage = @intCast(tbl.int(row, if (missile) "maxmisdam" else if (two) "2handmaxdam" else "maxdam")),
                .str_bonus = @intCast(tbl.int(row, "StrBonus")),
                .dex_bonus = @intCast(tbl.int(row, "DexBonus")),
            };
            if (it.drop.ethereal) {
                w.min_damage += @divTrunc(w.min_damage, 2);
                w.max_damage += @divTrunc(w.max_damage, 2);
            }
            const book = c.learned orelse return w;
            var types = items.itemtype.typesForItem(self.gpa, t, code) catch return w;
            defer types.deinit(self.gpa);
            for ([_]u16{ 127, 128, 129, 134, 135, 136, 252 }) |id| {
                const rank = book.get(id);
                if (rank == 0 or (id == 135) != missile) continue;
                const r = sk.rowById(id) orelse continue;
                if (!types.has(sk.table.get(r, "passiveitype"))) continue;
                w.mastery_ar = sk.evalCalc(book, 0, id, rank, "passivecalc1");
                if (id == 135) w.mastery_ar = online.throwingMastery(rank).rating;
                w.mastery_damage = sk.evalCalc(book, 0, id, rank, "passivecalc2");
                w.mastery_critical = sk.evalCalc(book, 0, id, rank, "passivecalc3");
                break;
            }
            return w;
        }
        return fists;
    }

    // Check affordability before charging. A sustained aura tick is not
    // a new cast, so only skill activation and a valid teleport use this.
    fn spendCastCost(ls: *LevelState, caster: *sim.Unit, cost: i32) bool {
        if (cost <= 0) return true;
        if (caster.get(.mana) < cost) return false;
        if (ls.curses.getPtr(caster.unit_id)) |active| {
            if (active.isActive(310)) {
                sim.combat.applyToLife(caster, cost);
                return caster.isAlive();
            }
        }
        caster.set(.mana, caster.get(.mana) - cost);
        return true;
    }

    fn spellFlight(self: *GameInstance, ls: *LevelState, bolt: *sim.Missile, md: sim.missile.MissileData, hostile: bool, id: u16, book: sim.skill.SkillBook) bool {
        if (md.vel <= 0 or md.range <= 0 or md.collide_type == 0 or bolt.elem_cast == null) return false;
        const sk = &self.skills.?;
        const rank = bolt.elem_cast.?.skill_level;
        bolt.flight = .{ .skill = id, .spell_hostile = hostile };
        bolt.range_left = md.range;
        bolt.collide_radius = @max(1, md.size);
        if (!md.collide_kill) {
            // Lightning and Bone Spear travel through entire packs. Track
            // every victim for the life of the shot, as for a radial wave.
            const group = self.allocGuid();
            ls.waves.append(self.gpa, .{ .id = group, .remaining = md.range }) catch return false;
            bolt.wave_id = group;
        }
        if (md.hit_func == 1) bolt.flight.?.splash = md.hit_param1;
        if (id == 55) {
            bolt.flight.?.splash = sk.evalCalc(book, 0, id, rank, "aurarangecalc");
            bolt.elem_cast.?.e_len = sk.evalCalc(book, 0, id, rank, "auralencalc");
        }
        if (id == 45) {
            const bonus = sk.evalCalc(book, 0, id, rank, "ELenSymPerCalc");
            bolt.elem_cast.?.e_len = sim.combat.applyPercent(bolt.elem_cast.?.e_len, 100 + bonus, 100);
        }
        return true;
    }

    fn launchWave(self: *GameInstance, ls: *LevelState, caster: *const sim.Unit, target: ?*const sim.Unit, id: u16, rank: i32, book: sim.skill.SkillBook, count: usize) ?*LevelState.Wave {
        const sk = &self.skills.?;
        const missiles = if (self.missile_data) |*tables| tables else return null;
        const row = sk.rowById(id) orelse return null;
        var md = missiles.byName(sk.table.get(row, "srvmissilea")) orelse return null;
        if (md.vel <= 0 or md.range <= 0 or count == 0) return null;
        if (id == 130) md.vel += sk.evalCalc(book, caster.level(), id, rank, "calc1");
        var syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
        const base = sim.skill.castElemental(sk, book, id, rank, &syn);
        const cast = if (caster.unit_type == .monster) monsterSpell(caster, base) else base;
        const center = if (sk.byId(id).?.doFunc() == .fire_missile_ring_on_target) target orelse caster else caster;
        const group = self.allocGuid();
        ls.missiles.ensureUnusedCapacity(self.gpa, count) catch return null;
        ls.waves.append(self.gpa, .{ .id = group, .remaining = md.range }) catch return null;
        for (0..count) |i| {
            const dir = sim.skill.ringDir(i * 64 / count);
            var shot = sim.Missile.create(md, if (caster.isPet()) caster.owner_id else caster.unit_id, center.x, center.y, center.x + dir[0], center.y + dir[1], 0, 0);
            shot.wave_id = group;
            shot.range_left = md.range;
            shot.collide_radius = @max(1, md.size);
            shot.flight = .{ .skill = id, .spell_hostile = caster.unit_type == .monster and !caster.isPet() };
            shot.caster_derived = true;
            if (id != 130) shot.elem_cast = cast.seal();
            if (target) |t| shot.setAllegiance(caster, t);
            if (!self.appendVolley(ls, caster, md, shot)) return null;
        }
        return &ls.waves.items[ls.waves.items.len - 1];
    }

    fn fearPulse(self: *GameInstance, ls: *LevelState, caster: *const sim.Unit, x: i32, y: i32, radius: i32, frames: i32, distance: i32) void {
        var units = ls.units.valueIterator();
        while (units.next()) |u| {
            if (sim.select.dist2(u.x, u.y, x, y) > @as(i64, radius) * radius) continue;
            self.timedInfluence(ls, u, caster.unit_id, 77, 1, frames, distance, .{ x, y });
        }
    }

    fn tickWards(self: *GameInstance, ls: *LevelState) void {
        var i: usize = 0;
        while (i < ls.wards.items.len) {
            const ward = &ls.wards.items[i];
            if (self.tick_count >= ward.end or !liveCaster(ls, ward.caster)) {
                _ = ls.wards.swapRemove(i);
                continue;
            }
            if (self.tick_count >= ward.next) {
                self.fearPulse(ls, ls.units.getPtr(ward.caster).?, ward.x, ward.y, ward.radius, ward.frames, ward.distance);
                ward.next = self.tick_count + 25;
            }
            i += 1;
        }
    }

    const ItemCharge = struct {
        item: *StoredItem,
        slot: u8,
        index: usize,
        rank: i16,
        fn spend(charge: ItemCharge, gi: *GameInstance, client: *Client) void {
            charge.item.drop.charge_uses[charge.index] += 1;
            if (charge.slot == 0) gi.emitOwnedItemPage(client, 4, charge.item, 0, charge.item.x, charge.item.y, 1) else gi.emitOwnedItem(client, 6, charge.item, 1, charge.slot, 0);
        }
    };

    fn itemCharge(self: *GameInstance, c: *Client, source: u32, skill: u16) ?ItemCharge {
        if (skill < 6 or skill >= c.next_cast.len or c.corpse_id != 0) return null;
        var gear = c.equipped.iterator();
        while (gear.next()) |entry| {
            const si = entry.value_ptr;
            if (entry.key_ptr.* > 10 or si.guid != source or self.brokenGear(si)) continue;
            return self.resolveCharge(si, entry.key_ptr.*, skill);
        }
        const ls = self.levels.get(c.level_id) orelse return null;
        const player = ls.units.getPtr(c.player_guid) orelse return null;
        for (c.inventory.items, 0..) |*it, i| if (it.guid == source and self.activeCharm(c, i, player.get(.level))) return self.resolveCharge(it, 0, skill);
        return null;
    }

    fn resolveCharge(self: *GameInstance, si: *StoredItem, slot: u8, skill: u16) ?ItemCharge {
        var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
        defer stats.deinit(self.gpa);
        self.rolledItemStats(&stats, si);
        var i: usize = 0;
        for (stats.items) |rs| {
            if (rs.stat != 204) continue;
            if (i >= si.drop.charge_uses.len) break;
            if (rs.layer >> 6 == skill and rs.layer & 63 != 0 and rs.value & 255 > 0)
                return .{ .item = si, .slot = slot, .index = i, .rank = @intCast(rs.layer & 63) };
            i += 1;
        }
        return null;
    }

    fn castSkill(self: *GameInstance, c: *Client, ls: *LevelState, skill_id: u16, target: CastTarget) void {
        const before = if (ls.units.getPtr(target.guid)) |victim| victim.life() else 0;
        defer if (ls.units.getPtr(target.guid)) |victim| {
            if (victim.life() < before) victim.last_attacker = c.player_guid;
        };
        const caster = ls.units.getPtr(c.player_guid) orelse return;
        self.ensureSkillTables() catch return;
        if (ls.units.getPtr(target.guid)) |victim| {
            if (victim.conversion != null and skill_id != 54) return;
        }
        if (!self.resolving_trigger and c.sequence != null) return;
        if ((skill_id == 97 or skill_id == 117) and self.shieldDamage(c) == null) return;
        const charge = if (target.source != 0xffffffff) self.itemCharge(c, target.source, skill_id) orelse return else null;
        if (charge) |ch| {
            if (c.learned == null or !caster.isAlive()) return;
            c.learned.?.charged = .{ .id = skill_id, .rank = ch.rank };
        }
        defer if (charge != null) {
            c.learned.?.charged = null;
        };
        c.expireCharges(self.tick_count);
        if (c.learned != null and !thrownSkill(skill_id) and self.strikeReach(c, skill_id) != null) {
            if (self.throwEmpty(c, if (skill_id == 5) 5 else 4) or (pairedStrike(skill_id) and self.throwEmpty(c, 5))) return;
        }
        if (skill_id == 219 or skill_id == 220) {
            const code: *const [3]u8 = if (skill_id == 219) "tsc" else "tbk";
            for (c.inventory.items) |it| {
                if (it.quantity > 0 and it.guid != c.cursor and std.mem.eql(u8, it.code[0..3], code)) {
                    self.useItem(c, ls, it.guid);
                    break;
                }
            }
            return;
        }
        const hammer_target = if (skill_id == 253) blk: {
            const enemy = ls.units.getPtr(target.guid) orelse return;
            if (!caster.isAlive() or ls.npcs.contains(target.guid) or !canStrike(ls, caster, enemy, hammer_reach)) return;
            break :blk enemy;
        } else null;
        // Resolve the corpse before charging mana or starting the cooldown.
        const ward_corpse = if (skill_id == 150) blk: {
            if (target.guid != 0 and ls.corpses.contains(target.guid)) break :blk target.guid;
            break :blk self.findCorpse(ls, target.x, target.y, 8) orelse return;
        } else 0;
        const throwing = if (c.learned != null and thrownSkill(skill_id)) self.planThrow(c, ls, caster, skill_id, target.guid) orelse return else null;
        const bow = if (c.learned != null) self.launcher(c) else null;
        const shoot = c.learned != null and switch (skill_id) {
            0 => bow != null,
            6, 7, 11, 12, 16, 21, 22, 26, 27, 31 => true,
            else => false,
        };
        if (shoot) {
            const weapon = bow orelse return;
            if (!caster.isAlive() or self.tick_count < c.next_cast[0]) return;
            if (skill_id != 6) {
                const ammo = c.equipped.getPtr(weapon.ammo_slot) orelse return;
                if (ammo.quantity <= 0 or !std.mem.eql(u8, ammo.code[0..3], if (weapon.bolt) "cqv" else "aqv")) return;
            }
            const enemy = ls.units.getPtr(target.guid) orelse return;
            if (!canStrike(ls, caster, enemy, self.strikeReach(c, skill_id) orelse 40)) return;
        }
        if (c.learned) |book| {
            if (skill_id >= 6 and book.get(skill_id) == 0) return;
            if (skill_id == 264 and c.buffs.isActive(264)) return;
            if (skill_id == 73 and !self.hasKnife(c)) return;
            if (pairedStrike(skill_id) and !self.validPair(c, skill_id)) return;
            if (self.strikeReach(c, skill_id)) |reach| {
                const enemy = ls.units.getPtr(target.guid) orelse return;
                if (!canStrike(ls, caster, enemy, reach)) return;
            }
            if (skill_id >= 6) {
                const skill = self.skills.?.byId(skill_id) orelse return;
                if (skill.kind() == .passive) return;
                if (!self.resolving_trigger and self.tick_count < c.next_cast[skill_id]) return;
                if (charge) |ch| {
                    if (skill.is_aura) return;
                    if (skill.kind() == .teleport) {
                        if (target.guid != 0 and !ls.units.contains(target.guid)) return;
                        if (!self.teleportPlayer(c, ls, caster, target.x, target.y, true)) return;
                    }
                    ch.spend(self, c);
                } else if (!self.resolving_trigger and skill.kind() != .teleport and !skill.is_aura) {
                    const rank = book.get(skill_id);
                    const cost = online.castMana(skill_id, rank, skill.manaCostAt(rank));
                    if (!spendCastCost(ls, caster, cost)) return;
                }
                if (!self.resolving_trigger) c.next_cast[skill_id] = self.tick_count + online.castDelay(skill_id, skill.delay);
                if (charge != null and skill.kind() == .teleport) return;
            }
        }
        if (skill_id == 58) {
            if (!caster.isAlive() or caster.get(.mana) <= 0) return;
            const sk = &self.skills.?;
            const book = c.skillBook(sk);
            const rank = book.get(skill_id);
            const percent = sk.evalCalc(book, caster.level(), skill_id, rank, "calc1");
            const cost = sk.evalCalc(book, caster.level(), skill_id, rank, "calc2");
            const frames = sim.buff.buffDuration(sk, book, skill_id, rank);
            if (percent > 0 and cost > 0 and frames > 0) {
                caster.energy_shield = .{ .percent = percent, .cost16 = cost, .frames = frames };
            }
            return;
        }
        if (hammer_target) |enemy| return self.psychicHammer(ls, caster, enemy, c.skillBook(&self.skills.?));
        if (throwing) |plan| return self.fireThrow(c, ls, caster, plan);
        if (self.utilitySkill(c, ls, skill_id, target)) return;
        if (c.learned != null) {
            caster.weapon = self.attackWeapon(c, skill_id);
        }

        if (shoot) {
            c.next_cast[0] = self.tick_count + self.strikeSpacing(ls, caster);
            if (skill_id != 26) return self.fireBow(c, ls, caster, ls.units.getPtr(target.guid).?, bow.?, skill_id, .{}, true);
        }

        if (skill_id == 0 and c.hasCharges()) {
            self.applyEffect(c, ls, .{ .weapon_strike = .{ .skill_id = 0, .target_guid = target.guid, .hits = 1, .ed_percent = 0, .reposition = false } });
            return;
        }

        // Teleport (DOFUNC_TELEPORT): a pure host-side reposition. Resolve the destination:
        // entity-targeted casts jump to (near) the target unit, location casts to (x,y). The move
        // is applied by tryTeleport, which enforces dest-passable + range + mana; it ignores any
        // intervening walls/monsters (that is the real skill's whole point).
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                if (sdd.doFunc() == .teleport) {
                    var ebuf: [4]sim.effect.Effect = undefined;
                    for (sim.skill.resolve(sk, c.skillBook(sk), skill_id, caster.x, caster.y, target.x, target.y, target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                    return;
                }
            }
        }

        // Timed buff (Frozen Armor / Enchant / Battle Orders / ...): grant it to the caster with a
        // table-driven duration (auralencalc), refreshing rather than stacking. It modifies the
        // player's StatList (ticked down + removed on expiry in the per-frame loop). No missile.
        if (skill_id != 264 and std.mem.indexOfScalar(u16, &charge_ids, skill_id) == null and self.skills != null and sim.buff.isTimedBuff(&self.skills.?, skill_id)) {
            self.applyEffect(c, ls, .{ .buff_self = .{ .skill_id = skill_id } });
            // Buff+attack skills carry a state AND strike on cast, so they fall through to the melee/
            // charge-up branch: Frenzy (9), Maul (120), martial-arts charge-ups (34/35). Others stop.
            const also_attacks = if (self.skills.?.byId(skill_id)) |bsd|
                (bsd.doFunc() == .generic_melee_hit or bsd.doFunc() == .frenzy_melee_hit or bsd.doFunc() == .feral_rage or bsd.doFunc() == .charge_up_stack_melee or bsd.doFunc() == .elemental_charge_release)
            else
                false;
            if (!also_attacks) return;
        }

        // Paladin aura (Might / Concentration / Fanaticism / Defiance / ...): a continuous, single-slot
        // effect. Casting one just makes it the active aura (replacing any previous); tickAuras applies
        // its stats to units in range each frame. No missile, no instant apply.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                if (sdd.is_aura) {
                    var ebuf: [4]sim.effect.Effect = undefined;
                    for (sim.skill.resolve(sk, c.skillBook(sk), skill_id, caster.x, caster.y, target.x, target.y, target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                    return;
                }
            }
        }

        // Shapeshift toggle (srvdofunc 116: Wearwolf / Wearbear / Delirium). Casting the active form
        // reverts to human; casting another form swaps. The form grants its aurastat bonuses (wolf:
        // stamina% + attack rating; bear: damage% + defense) as a near-permanent buff, removed on revert.
        // The model / combat-mode change is client-side.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                if (sdd.doFunc() == .werewolf) {
                    self.applyEffect(c, ls, .{ .shapeshift = .{ .skill_id = skill_id } });
                    return;
                }
            }
        }

        // Summon (Raise Skeleton / Skeletal Mage / the golems / Valkyrie / Druid pets): spawn the pet
        // from the skill's summon column with real MonLvl-scaled stats, owned by the caster, enforcing
        // the skill's pet cap (summonInfo count — the oldest rolls off at the cap). Its AI then hunts
        // hostile monsters (and it is owner-safe from the caster's own attacks). No missile, no target.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                if (sdd.is_summon) {
                    var ebuf: [4]sim.effect.Effect = undefined;
                    for (sim.skill.resolve(sk, c.skillBook(sk), skill_id, caster.x, caster.y, target.x, target.y, target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                    return;
                }
            }
        }

        // Necromancer curse (srvdofunc 30: Amplify Damage / Weaken / Decrepify / Lower Resist / Life
        // Tap / ...): apply the curse's aurastat debuff to every hostile monster within the curse
        // radius (aurarangecalc) of the cast point, for auralencalc frames. One curse per unit — a new
        // curse replaces the old (clearAll). tickCurses lifts it on expiry. No missile.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                if (sdd.doFunc() == .cast_curse_aoe or sdd.doFunc() == .inner_sight) {
                    var ebuf: [4]sim.effect.Effect = undefined;
                    const book = c.skillBook(sk);
                    const center = ls.units.getPtr(target.guid);
                    const x = if (center) |u| u.x else target.x;
                    const y = if (center) |u| u.y else target.y;
                    for (sim.skill.resolve(sk, book, skill_id, caster.x, caster.y, x, y, target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                    return;
                }
            }
        }

        // Corpse-consuming skills (Corpse Explosion srvdofunc 55, Poison Explosion 63): pick the
        // nearest corpse to the cast point, then explode it. CE deals corpseExplosion damage (half
        // fire / half physical, a % of the corpse's max life, scaled down if the caster out-levels it)
        // to hostile monsters within aurarangecalc; Poison Explosion spawns the faithful 8-missile
        // poison ring from the corpse (each missile DoTs on hit). Either way the corpse is consumed.
        // Corpse skills (Corpse Explosion 55, Poison Explosion 63, Revive 58): resolve() emits a
        // corpse_skill intent and applyEffect consumes the nearest corpse + runs the mechanic.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                switch (sdd.doFunc()) {
                    .corpse_explosion, .poison_explosion, .revive_corpse_check => {
                        var ebuf: [4]sim.effect.Effect = undefined;
                        for (sim.skill.resolve(sk, c.skillBook(sk), skill_id, caster.x, caster.y, target.x, target.y, target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                        return;
                    },
                    else => {},
                }
            }
        }

        // Resolve caster-following storms separately from fixed ground casts.
        // Unit-targeted inputs can supply a GUID without coordinates.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                switch (sdd.doFunc()) {
                    .blaze_energy_shield, .fire_wall, .meteor_blizzard, .volcano, .armageddon, .thunder_storm => {
                        var ebuf: [4]sim.effect.Effect = undefined;
                        const aim = ls.units.getPtr(target.guid);
                        const effs = sim.skill.resolve(sk, c.skillBook(sk), skill_id, caster.x, caster.y, if (aim) |u| u.x else target.x, if (aim) |u| u.y else target.y, target.guid, &ebuf);
                        if (effs.len > 0) {
                            for (effs) |e| self.applyEffect(c, ls, e);
                            return;
                        }
                    },
                    else => {},
                }
            }
        }

        // A ward stays at the consumed corpse. Howl radiates from the caster.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                if (sdd.doFunc() == .grim_ward or (sdd.doFunc() == .nova_frost_nova and sdd.dmg.etype == .none)) {
                    var ebuf: [4]sim.effect.Effect = undefined;
                    const book = c.skillBook(sk);
                    for (sim.skill.resolve(sk, book, skill_id, caster.x, caster.y, target.x, target.y, target.guid, &ebuf)) |e| {
                        if (ward_corpse == 0) {
                            self.applyEffect(c, ls, e);
                            continue;
                        }
                        const corpse = ls.units.getPtr(ward_corpse) orelse return;
                        const fear = e.fear_area;
                        const duration = sk.evalCalc(book, caster.level(), skill_id, @max(1, book.get(skill_id)), "calc1");
                        if (duration <= 0) return;
                        ls.wards.append(self.gpa, .{ .caster = caster.unit_id, .x = corpse.x, .y = corpse.y, .radius = fear.radius, .frames = fear.frames, .distance = fear.distance, .next = self.tick_count, .end = self.tick_count + @as(u64, @intCast(duration)) }) catch return;
                        removeUnit(ls, ward_corpse);
                        self.tickWards(ls);
                    }
                    return;
                }
            }
        }

        // Blessed Hammer (srvdofunc 73): a magic hammer spiralling out from the paladin — modeled as a
        // magic AoE around the caster dealing the skill's staged magic damage (EType=mag, EMin=12) to
        // hostile monsters within reach. The exact spiral path is bespoke geometry; the magic damage +
        // reach resolve here (reach = the documented GROUND_EFFECT_RADIUS).
        // Blessed Hammer: resolve() emits a spawn_missiles(.spiral) intent.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                if (sdd.doFunc() == .blessed_hammer and self.missile_data != null) {
                    var ebuf: [4]sim.effect.Effect = undefined;
                    for (sim.skill.resolve(sk, c.skillBook(sk), skill_id, caster.x, caster.y, target.x, target.y, target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                    return;
                }
            }
        }

        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                if (sdd.doFunc() == .fist_of_the_heavens) {
                    var ebuf: [4]sim.effect.Effect = undefined;
                    const aim = ls.units.getPtr(target.guid);
                    const effs = sim.skill.resolve(sk, c.skillBook(sk), skill_id, caster.x, caster.y, if (aim) |u| u.x else target.x, if (aim) |u| u.y else target.y, target.guid, &ebuf);
                    for (effs) |e| self.applyEffect(c, ls, e);
                    return;
                }
            }
        }

        // Multiple Shot / Teeth (srvdofunc 8): fire calc1 projectiles fanned toward the target (recon
        // StrafeMissileSpread). Count = calc1 (min(24, 1+level)); Teeth carries magic damage, Multiple
        // Shot's arrows carry the srvmissilea flat damage. Exact fan spacing is engine geometry (approx).
        // Multiple Shot / Charged Bolt / Guided Arrow: resolve() emits a spawn_missiles(.spread) intent.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                if ((sdd.doFunc() == .multi_shot or sdd.doFunc() == .charged_bolt or sdd.doFunc() == .guided_arrow_launch) and self.missile_data != null) {
                    var ebuf: [4]sim.effect.Effect = undefined;
                    const aim = ls.units.getPtr(target.guid);
                    for (sim.skill.resolve(sk, c.skillBook(sk), skill_id, caster.x, caster.y, if (aim) |u| u.x else target.x, if (aim) |u| u.y else target.y, target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                    return;
                }
            }
        }

        // Each successful charge-up hit builds a stack with its own lifetime.
        // A normal attack or martial-arts finisher releases one charge per stack.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                if (sdd.doFunc() == .elemental_charge_release or sdd.doFunc() == .charge_up_stack_melee) {
                    var ebuf: [4]sim.effect.Effect = undefined;
                    for (sim.skill.resolve(sk, c.skillBook(sk), skill_id, caster.x, caster.y, target.x, target.y, target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                    return;
                }
            }
        }

        // Melee weapon-strike skills (Bash-family, throws, Jab/Charged Strike/... group, dual-wield
        // Frenzy/Double Swing, Charge/Dragon Flight, multi-hit Fend/Zeal, Sacrifice/Smite): resolve()
        // picks the ed%/hits/reposition/multi-hit and applyEffect lands the weapon attack. The 34/35
        // charge-ups above are handled separately (they accrue charges before striking).
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                switch (sdd.doFunc()) {
                    .generic_melee_hit, .multi_hit_attack, .strafe_continue, .sacrifice, .smite, .charge, .dragon_flight, .frenzy_melee_hit, .double_swing, .throw_weapon_left_hand, .throw_weapon_right_hand, .jab, .charged_strike, .lightning_strike, .dragon_talon, .dragon_claw, .dragon_tail_fire_explosion, .double_throw, .melee_attack_with_missile_wrapper, .feral_rage, .rabies, .hunger => {
                        var ebuf: [4]sim.effect.Effect = undefined;
                        for (sim.skill.resolve(sk, c.skillBook(sk), skill_id, caster.x, caster.y, target.x, target.y, target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                        return;
                    },
                    else => {},
                }
            }
        }

        // Whirlwind (srvdofunc 76): sweep from the caster to the target point, hitting every hostile
        // monster within melee reach of that path with a weapon attack boosted by calc1% enhanced
        // damage (recon SKILLBAR_WhirlwindHitCycle: weapon SrcDam x (1 + calc1% ED), one to-hit roll per
        // victim). The barb ends at the whirl endpoint. Reuses the AI melee reach (no separate hit
        // radius exists in the table — Whirlwind hits what it passes at melee range).
        // Whirlwind / Leap / Leap Attack: resolve() emits the sweep/area-strike + reposition.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                switch (sdd.doFunc()) {
                    .whirlwind, .leap, .leap_attack => {
                        var ebuf: [4]sim.effect.Effect = undefined;
                        for (sim.skill.resolve(sk, c.skillBook(sk), skill_id, caster.x, caster.y, target.x, target.y, target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                        return;
                    },
                    else => {},
                }
            }
        }

        // Static Field: an AREA cast whose radius is table-driven (aurarangecalc = 5+level). Every
        // alive monster within the ring around the caster loses calc1% of its CURRENT life as
        // lightning, floored per difficulty (Normal 0 / NM 33% / Hell 50%). Pure life mutation like
        // melee — the per-frame diff streams the new life to clients. No missile, no single target.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                if (sdd.doFunc() == .static) {
                    var ebuf: [4]sim.effect.Effect = undefined;
                    for (sim.skill.resolve(sk, c.skillBook(sk), skill_id, caster.x, caster.y, target.x, target.y, target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                    return;
                }
            }
        }

        const tgt_unit: ?*sim.Unit = if (target.guid != 0) ls.units.getPtr(target.guid) else null;
        const st = sim.skill.Target{ .x = target.x, .y = target.y, .unit = tgt_unit };

        // Poison Dagger (srvdofunc 32): a single-target poison stab. Resolve the poison hit vs the
        // target's poison resist and register it as a damage-over-time spread across the skill's ELen
        // (refresh, not stack) — ticked off each frame by tickPoison. Faithful DoT, no instant lump.
        if (tgt_unit) |_| {
            if (self.skills.?.byId(skill_id)) |sdd| {
                if (sdd.doFunc() == .apply_direct_damage and sdd.dmg.etype == .poison) {
                    self.applyEffect(c, ls, .{ .poison_dot = .{ .target_guid = target.guid, .skill_id = skill_id, .level = c.skillBook(&self.skills.?).get(skill_id) } });
                    return;
                }
            }
        }

        // Cold cast: route Ice Bolt through d2-game's elemental cast path. `sim.skill.cast` spawns the
        // skill's srvmissile with the sorc's Ice Bolt Cast (skill+synergies+cold-mastery pierce, built
        // from the client's SorcColdBuild) snapshotted on `elem_cast`; the missile is caster_derived so
        // stepMissiles resolves its on-hit per victim via missile.applyElementalHitVs (the VICTIM's
        // coldresist minus the pierce). No inline skill/missile logic here — the host only allocs a
        // guid + appends. A bolt still cannot reach a mob behind a wall (LoS enforced in stepMissiles).
        // ANY elemental missile skill (Ice Bolt, Fire Bolt, Charged Bolt, Frozen Orb, ...) now
        // resolves through the generic table-driven castElemental — element + synergies + the matching
        // mastery, built from the char's SkillBook — not just Ice Bolt. Non-elemental / non-missile
        // skills fall back to execute (flat missile / melee) as before.
        // Nova / Frost Nova / Poison Nova (srvdofunc 22): a radial missile spray, NOT an area sweep —
        // spawn the faithful 64-missile ring of the skill's srvmissilea outward from the caster, each
        // carrying the skill's elemental cast (resolved per victim on hit). One guid per missile.
        if (self.skills.?.byId(skill_id)) |sdd| {
            if (sdd.doFunc() == .nova_frost_nova and sdd.dmg.etype != .none) { // elemental Nova ring; Howl (no element) falls through to the fear branch
                const book = c.skillBook(&self.skills.?);
                _ = self.launchWave(ls, caster, null, skill_id, book.get(skill_id), book, 64);
                return;
            }
        }

        // Control skills may aim at a unit or at the ground.
        if (self.skills) |*sk| {
            if (sk.byId(skill_id)) |sdd| {
                switch (sdd.doFunc()) {
                    .cloak_of_shadows, .mind_blast, .attract, .confuse, .taunt, .conversion => {
                        var ebuf: [4]sim.effect.Effect = undefined;
                        const book = c.skillBook(sk);
                        const center = ls.units.getPtr(target.guid);
                        const x = if (center) |u| u.x else target.x;
                        const y = if (center) |u| u.y else target.y;
                        for (sim.skill.resolve(sk, book, skill_id, caster.x, caster.y, x, y, target.guid, &ebuf)) |e| self.applyEffect(c, ls, e);
                        return;
                    },
                    else => {},
                }
            }
        }

        // Generic damage fallback for any remaining skill with a hostile target and no bespoke branch:
        // a `.direct` (elemental, no missile) applies its element in a 1-tile burst on the target; a
        // physical `.other` lands a weapon strike. Ports the long tail of damage srvdofuncs (Inferno,
        // Shock Field, Blade Fury, …) — exact geometry / secondary effects are refinements.
        if (self.skills.?.byId(skill_id)) |sdd| {
            const k = sdd.kind();
            if ((k == .direct or k == .other) and target.guid != 0) {
                if (ls.units.getPtr(target.guid)) |tu| {
                    if (sim.select.isHostileMonster(tu)) {
                        const book = c.skillBook(&self.skills.?);
                        const lvl = book.get(skill_id);
                        if (sdd.dmg.etype != .none) {
                            var one = [_]*sim.Unit{tu};
                            _ = sim.skill.castDirectAreaElemental(&self.skills.?, book, skill_id, lvl, tu.x, tu.y, 1, &one, &self.combat_seed);
                        } else {
                            const r = sim.combat.resolveAttack(caster, tu, &self.combat_seed, .{ .defender_block_factor = 0 });
                            self.applyWeaponHit(ls, caster, tu, r, .{ .skill = skill_id, .slot = if (skill_id == 5) 5 else 4 });
                        }
                        return;
                    }
                }
            }
        }

        const sd = self.skills.?.byId(skill_id);
        const is_elem_missile = sd != null and sd.?.dmg.etype != .none and sd.?.kind() == .missile;
        var elem_cst: sim.spell.Cast = undefined;
        var have_cst = false;
        const outcome = if (is_elem_missile) blk: {
            var syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
            const book = c.skillBook(&self.skills.?);
            elem_cst = sim.skill.castElemental(&self.skills.?, book, skill_id, book.get(skill_id), &syn).seal(); // seal while syn is alive
            have_cst = true;
            break :blk sim.skill.cast(&self.skills.?, &self.missile_data.?, caster, skill_id, st, elem_cst);
        } else sim.skill.execute(&self.skills.?, &self.missile_data.?, caster, skill_id, st, &self.combat_seed);

        if (outcome == .melee) {
            if (tgt_unit) |victim| self.applyWeaponHit(ls, caster, victim, outcome.melee, .{ .skill = skill_id, .slot = if (skill_id == 5) 5 else 4 });
            return;
        }
        if (sim.skill.applyOutcome(outcome, tgt_unit)) |m| {
            var mm = m;
            mm.guid = self.allocGuid();
            mm.weapon = caster.weapon;
            if (have_cst) {
                if (skill_id == 53) {
                    const book = c.skillBook(&self.skills.?);
                    const hits = self.skills.?.evalCalc(book, caster.get(.level), skill_id, book.get(skill_id), "calc1");
                    mm.flight = .{ .spell_hostile = false };
                    mm.range_left = @max(1, @divTrunc(mm.range_left, sim.missile.RANGE_SCALE));
                    mm.collide_radius = 2;
                    mm.chain_jumps = @intCast(std.math.clamp(hits - 1, 0, 64));
                    mm.chain_radius = @intCast(std.math.clamp(self.skills.?.param(skill_id, 1), 0, 255));
                    mm.collide_kill = true;
                    mm.pierce = false;
                }
                if (self.missile_data.?.byName(sd.?.serverMissile())) |md| {
                    if (skill_id != 53 and md.srv_do_func == 1 and md.vel > 0 and md.collide_type != 0) {
                        if (!self.spellFlight(ls, &mm, md, false, skill_id, c.skillBook(&self.skills.?))) return;
                    }
                    if (md.srv_do_func == 15 and !self.configureOrb(&mm, md, skill_id, false)) return;
                }
            }
            ls.missiles.append(self.gpa, mm) catch {};
        }
    }

    /// The result of a teleport attempt (for tests + logging).
    pub const TeleportResult = enum { moved, blocked, out_of_range, no_mana };

    /// Apply a Teleport cast: reposition `caster` to (tx,ty) instantly IF the destination cell is
    /// passable, within TELEPORT_RANGE of the caster, and the caster has the mana. Walls/monsters
    /// between the caster and the destination are IGNORED (the real skill jumps over them) — only
    /// the DESTINATION must be a walkable subtile. On success the mana is deducted and the unit is
    /// flagged `moved` so the next diff streams a ReassignPlayer (the client sees the jump).
    /// Returns why the cast was rejected, or `.moved`.
    fn teleportPlayer(self: *GameInstance, c: *Client, ls: *LevelState, caster: *sim.Unit, tx: i32, ty: i32, charged: bool) bool {
        if (self.moveTeleport(ls, caster, c.player_guid, tx, ty, charged) != .moved) return false;
        c.pickup_target = 0;
        c.x = caster.x;
        c.y = caster.y;
        var scratch: [16]u8 = undefined;
        self.queueToClient(c, (sc.ReassignPlayer{
            .unit_type = @backingInt(caster.unit_type),
            .guid = c.player_guid,
            .x = clampU16(caster.x),
            .y = clampU16(caster.y),
            .move_flag = 1,
        }).encode(&scratch));
        return true;
    }

    fn tryTeleport(self: *GameInstance, ls: *LevelState, caster: *sim.Unit, guid: u32, tx: i32, ty: i32) TeleportResult {
        return self.moveTeleport(ls, caster, guid, tx, ty, false);
    }

    fn moveTeleport(self: *GameInstance, ls: *LevelState, caster: *sim.Unit, guid: u32, tx: i32, ty: i32, charged: bool) TeleportResult {
        // Range gate: Skills.txt Teleport range=none, so the cap is the client-side on-screen reach
        // (TELEPORT_RANGE). Chebyshev/straight-line distance in subtiles from the caster.
        const dx = tx - caster.x;
        const dy = ty - caster.y;
        if (dx * dx + dy * dy > TELEPORT_RANGE * TELEPORT_RANGE) return .out_of_range;

        // Resolve a passable LANDING near the requested cell. D2's teleport lands the unit on the
        // nearest walkable subtile to the clicked point (the client's landing validation + server
        // adjust); a click on a wall/corner snaps to the closest open cell rather than failing.
        // GetFreeCoordinates is exactly that search, and it reads the live map — so a cell another
        // unit is standing on is not a landing. Nothing free within the budget blocks the cast.
        if (ls.level == null) return .blocked;
        const landing = ls.freeNear(tx, ty, PLAYER_MASK, TELEPORT_LANDING_RADIUS) orelse return .blocked;

        // Mana gate: read the per-cast cost from the table-driven Skills.txt Teleport row.
        var rank: i32 = 1;
        for (self.clients.items) |c| {
            if (c.player_guid == guid) {
                if (c.learned) |book| rank = book.get(SKILL_TELEPORT);
                break;
            }
        }
        const cost = if (self.skills) |*sk| @max(1, (sk.byId(SKILL_TELEPORT) orelse return .no_mana).manaCostAt(rank)) else return .no_mana;
        if (!charged and !spendCastCost(ls, caster, cost)) return .no_mana;

        // Instant reposition — ignore intervening walls/monsters, snap straight to the landing.
        _ = ls.targets.remove(guid);
        caster.x = landing.x;
        caster.y = landing.y;
        ls.settle(guid, caster);
        ls.moved.put(self.gpa, guid, {}) catch {};
        return .moved;
    }

    /// Radius over which a teleport landing snaps to the nearest walkable subtile (world subtiles).
    const TELEPORT_LANDING_RADIUS: i32 = 8;

    pub fn adjustPassives(self: *GameInstance, u: *sim.Unit, book: sim.skill.SkillBook, sign: i32) void {
        self.ensureSkillTables() catch return;
        const ctx = if (self.buff_ctx) |*ctx| ctx else return;
        sim.skill.adjustPassives(&self.skills.?, u, book, &ctx.isc, sign);
    }

    fn ensureSkillTables(self: *GameInstance) !void {
        if (self.skills != null) return;
        var sk = try sim.Skills.load(self.gpa);
        errdefer sk.deinit();
        const md = try sim.Missiles.load(self.gpa);
        self.skills = sk;
        self.missile_data = md;
        self.buff_ctx = try sim.buff.BuffContext.load(self.gpa);
    }

    /// Load the MonLvl-scaled combat table once (AC/AR/attack damage per class+monlvl+diff).
    fn ensureMonCombat(self: *GameInstance) !void {
        if (self.mon_combat != null) return;
        self.mon_combat = try sim.MonCombatTables.load(self.gpa);
    }

    // --- missiles -----------------------------------------------------------

    /// Host-side missile policy for d2-game's missile.stepAll (which owns the advance/collision/
    /// retire lifecycle). The host owns unit storage AND the collision grid, so it answers three
    /// duck-typed hooks:
    ///   target(m)      — the first live monster within the missile's collision radius (owner-safe).
    ///   blockedAt(x,y) — wall LoS from the level's path grid; a units+walls bolt dies on a blocked
    ///                    subtile so it can never reach a monster behind a wall (no wall-cheese).
    ///   applyHit(m,v)  — caster-derived on-hit damage, delegated to d2-game's
    ///                    missile.applyElementalHitVs: it resolves the cast snapshotted on the
    ///                    missile (elem_cast) against the victim's resist (its resist for the cast's
    ///                    element minus the cast's Cold-Mastery pierce). No formula in the host.
    const HitCtx = struct {
        gi: *GameInstance,
        ls: *LevelState,

        children: ?*std.ArrayListUnmanaged(sim.Missile) = null,

        fn enemy(self: HitCtx, m: *const sim.Missile, u: *const sim.Unit) bool {
            if (u.unit_id == m.owner_id) return false;
            if (m.allegiance) |fx| return switch (fx.side) {
                .converted => sim.select.isHostileMonster(u),
                .confused => sim.select.isMonsterEnemy(u) or sim.select.isHostileMonster(u),
                .monster => sim.select.isMonsterEnemy(u) or (sim.select.isHostileMonster(u) and (u.attacksBothSides() or fx.target == u.unit_id)),
            };
            const monster_side = if (m.flight) |flight| flight.spell_hostile orelse (flight.attack != null) else if (self.ls.units.getPtr(m.owner_id)) |o| o.unit_type == .monster and !o.isPet() else false;
            return if (monster_side) sim.select.isMonsterEnemy(u) else sim.select.isHostileMonster(u);
        }

        pub fn target(self: HitCtx, m: *const sim.Missile) ?*sim.Unit {
            if (m.flight != null and m.flight.?.skill == 197) return null;
            const wave = if (m.wave_id != 0) self.ls.wave(m.wave_id) orelse return null else null;
            var it = self.ls.units.valueIterator();
            while (it.next()) |u| {
                if (!m.canHit(u) or !self.enemy(m, u)) continue;
                if (m.flight) |*f| {
                    if (std.mem.indexOfScalar(u32, f.victims[0..f.pierced], u.unit_id) != null) continue;
                }
                if (wave) |w| {
                    if (w.hits.contains(u.unit_id)) continue;
                    if (w.howl) |howl| if (u.level() >= howl.limit or !self.gi.canBlind(u) or attracted(u)) continue;
                }
                if (m.release_group != 0 and m.release_group == u.release_group and self.gi.tick_count < u.release_until) continue;
                if (!m.collidesWalls() or self.ls.hasLineOfSight(m.x, m.y, u.x, u.y)) return u;
            }
            return null;
        }

        pub fn waveHit(self: HitCtx, m: *sim.Missile, victim: *sim.Unit) bool {
            const wave = self.ls.wave(m.wave_id) orelse return false;
            wave.hits.put(self.gi.gpa, victim.unit_id, {}) catch return false;
            if (wave.howl) |howl| {
                if (liveCaster(self.ls, m.owner_id)) self.gi.timedInfluence(self.ls, victim, m.owner_id, 77, 1, howl.frames, howl.distance, .{ howl.x, howl.y });
            } else self.applyHit(m, victim);
            return true;
        }

        pub fn blockedAt(self: HitCtx, x: i32, y: i32) bool {
            return !self.ls.passable(x, y, MISSILE_MASK);
        }

        fn cloud(self: HitCtx, m: *const sim.Missile, radius: i32, duration: i32) void {
            const cast = m.elem_cast orelse return;
            self.ls.ground_effects.append(self.gi.gpa, .{
                .owner = m.owner_id,
                .skill_id = m.flight.?.skill,
                .level = cast.skill_level,
                .x = m.x,
                .y = m.y,
                .radius = radius,
                .cloud = cast,
                .end_frame = self.gi.tick_count + @as(u64, @intCast(@max(1, duration))),
            }) catch {};
        }

        pub fn travel(self: HitCtx, m: *const sim.Missile) void {
            const f = m.flight.?;
            if (f.skill == 15 and @mod(m.range_left, 2) == 1) self.cloud(m, 2, 60);
            if (f.skill == 197) {
                const cast = m.elem_cast orelse return;
                const rank = cast.skill_level;
                const lo: i32 = @intCast(cast.dmg.min256(rank));
                const hi: i32 = @intCast(cast.dmg.max256(rank));
                const fire = sim.combat.rollInclusive(&self.gi.combat_seed, lo, hi);
                const physical = sim.combat.rollInclusive(&self.gi.combat_seed, m.dmg_min, m.dmg_max);
                self.ls.ground_effects.append(self.gi.gpa, .{ .skill_id = 197, .level = rank, .fire256 = fire, .physical256 = physical, .owner = m.owner_id, .x = m.x, .y = m.y, .radius = 1, .end_frame = self.gi.tick_count + @as(u64, @intCast(cast.e_len)) }) catch {};
            }
        }

        fn child(self: HitCtx, parent: *const sim.Missile, id: u16, x: i32, y: i32, direction: ?usize) ?*sim.Missile {
            const queue = self.children orelse return null;
            const md = self.gi.missile_data.?.byId(id) orelse return null;
            const dir = if (direction) |idx| sim.skill.ringDir(idx) else [2]i32{ 0, 0 };
            var shot = sim.Missile.create(md, parent.owner_id, x, y, x + dir[0], y + dir[1], 0, 0);
            if (direction == null) {
                shot.vx = 0;
                shot.vy = 0;
                shot.vel = 0;
            }
            shot.guid = self.gi.allocGuid();
            shot.allegiance = parent.allegiance;
            shot.range_left = md.range;
            shot.collide_radius = @max(1, md.size);
            shot.elem_cast = parent.elem_cast;
            shot.caster_derived = true;
            shot.flight = .{ .skill = parent.flight.?.skill, .spell_hostile = parent.flight.?.spell_hostile };
            queue.append(self.gi.gpa, shot) catch return null;
            return &queue.items[queue.items.len - 1];
        }

        // Emission is timed from launch, independent of the global frame.
        // Children join after compaction and start moving on the next tick.
        pub fn emit(self: HitCtx, m: *sim.Missile) void {
            switch (m.flight.?.pattern) {
                .orb => |*orb| {
                    defer orb.age += 1;
                    if (@mod(orb.age, orb.interval) != 0) return;
                    const angle = @mod(@divTrunc(orb.age, orb.interval) * orb.rotate, 64);
                    _ = self.child(m, orb.child, m.x, m.y, @intCast(angle));
                },
                .storm => |*storm| {
                    defer storm.age += 1;
                    if (@mod(storm.age, storm.interval) != 0) return;
                    const span: u32 = @intCast(storm.radius * 2 + 1);
                    var dx: i32 = 0;
                    var dy: i32 = 0;
                    for (0..32) |_| {
                        dx = @as(i32, @intCast(self.gi.combat_seed.pick(span))) - storm.radius;
                        dy = @as(i32, @intCast(self.gi.combat_seed.pick(span))) - storm.radius;
                        if (dx * dx + dy * dy <= storm.radius * storm.radius) break;
                    } else return;
                    const x = m.x + dx;
                    const y = m.y + dy;
                    if (self.blockedAt(x, y) or !self.ls.hasLineOfSight(m.x, m.y, x, y)) return;
                    const shard = self.child(m, storm.child, x, y, null) orelse return;
                    shard.dmg_min = m.dmg_min;
                    shard.dmg_max = m.dmg_max;
                    shard.flight.?.pattern = .shard;
                    shard.flight.?.splash = shard.collide_radius;
                },
                .flames => |rate| self.impact(m, rate),
                else => {},
            }
        }

        fn impact(self: HitCtx, m: *sim.Missile, rate: ?i32) void {
            const radius: i64 = m.flight.?.splash;
            var units = self.ls.units.valueIterator();
            while (units.next()) |u| {
                if (!self.enemy(m, u) or sim.select.dist2(m.x, m.y, u.x, u.y) > radius * radius) continue;
                if (!self.ls.hasLineOfSight(m.x, m.y, u.x, u.y)) continue;
                if (rate) |fire| {
                    const damage = sim.spell.applyResist(sim.combat.redirect256(u, fire), u.get(.fireresist)) + u.fire_fraction;
                    u.fire_fraction = @intCast(damage & 255);
                    if (damage >= 256) {
                        u.last_attacker = m.credit();
                        sim.combat.applyToLife(u, damage >> 8);
                    }
                } else self.hitOne(m, u);
            }
        }

        pub fn burst(self: HitCtx, m: *sim.Missile) void {
            const f = m.flight.?;
            switch (f.pattern) {
                .orb => |orb| {
                    const md = self.gi.missile_data.?.byName(m.hit_sub[0]) orelse return;
                    var i: usize = 0;
                    while (i < 64) : (i += @intCast(orb.burst_step)) _ = self.child(m, md.id, m.x, m.y, i);
                    return;
                },
                .meteor => |meteor| {
                    self.impact(m, null);
                    if (meteor.frames <= 0 or meteor.fire256 <= 0) return;
                    const flames = self.child(m, meteor.child, m.x, m.y, null) orelse return;
                    flames.range_left = meteor.frames;
                    flames.flight.?.pattern = .{ .flames = meteor.fire256 };
                    flames.flight.?.splash = if (f.skill == 249) flames.collide_radius else f.splash;
                    return;
                },
                .shard => return self.impact(m, null),
                else => {},
            }
            if (f.skill == 25) return self.cloud(m, 9, 60);
            if (!f.potion) return;
            const cast = m.elem_cast orelse return;
            if (cast.dmg.etype == .poison) return self.cloud(m, 4, f.cloud_frames);
            var it = self.ls.units.valueIterator();
            while (it.next()) |u| {
                if (!sim.select.isHostileMonster(u)) continue;
                const dx: i64 = m.x - u.x;
                const dy: i64 = m.y - u.y;
                if (dx * dx + dy * dy > 16 or !self.ls.hasLineOfSight(m.x, m.y, u.x, u.y)) continue;
                const hit = sim.skill.resolveElementalVsUnit(cast, u, &self.gi.combat_seed);
                if (hit.applied > 0) u.last_attacker = m.owner_id;
                sim.skill.applyElementalHit(hit, u);
            }
        }

        // Defer child insertion until the parent slice is no longer being compacted.
        fn fury(self: HitCtx, m: *const sim.Missile, victim: *sim.Unit) void {
            const queue = self.children orelse return;
            const cast = m.elem_cast orelse return;
            const md = self.gi.missile_data.?.byName("furylightning") orelse return;
            const sk = &self.gi.skills.?;
            const radius = sk.param(35, 3);
            var book = sim.skill.SkillBook{};
            book.set(35, @intCast(cast.skill_level));
            var remaining = sim.skills_amazon.lightningFuryChains(sk, book, cast.skill_level);
            // The first bolt is aimed at the struck unit.
            const hit = sim.skill.resolveElementalVsUnit(cast, victim, &self.gi.combat_seed);
            if (hit.applied > 0) victim.last_attacker = m.owner_id;
            sim.skill.applyElementalHit(hit, victim);
            remaining -= 1;
            var it = self.ls.units.valueIterator();
            while (it.next()) |u| {
                if (remaining <= 0) break;
                if (u == victim or !sim.select.isHostileMonster(u)) continue;
                const dx: i64 = victim.x - u.x;
                const dy: i64 = victim.y - u.y;
                if (dx * dx + dy * dy > radius * radius or !self.ls.hasLineOfSight(victim.x, victim.y, u.x, u.y)) continue;
                var bolt = sim.Missile.launch(md, victim, u, .{ .spell_hostile = false, .fury_bolt = true, .pierced = 1 });
                bolt.flight.?.victims[0] = victim.unit_id;
                bolt.owner_id = m.owner_id;
                bolt.guid = self.gi.allocGuid();
                bolt.elem_cast = cast;
                queue.append(self.gi.gpa, bolt) catch return;
                remaining -= 1;
            }
        }

        fn arrowHit(self: HitCtx, m: *sim.Missile, victim: *sim.Unit) void {
            const owner = self.ls.units.getPtr(m.owner_id) orelse return;
            const f = m.flight.?;
            if (f.potion) return self.burst(m);
            if (f.skill == 25) self.burst(m);
            var hand = owner.*;
            if (m.weapon) |weapon| hand.weapon = weapon;
            f.launch_stats.restore(&hand);
            var params = f.params;
            if (f.skill != 20) params.defender_block_factor = self.gi.blockFactor(victim);
            if (f.skill == 15 or f.skill == 25) {
                if (m.elem_cast) |cast| {
                    params.poison_raw = cast.roll(&self.gi.combat_seed);
                    params.poison_frames = cast.e_len;
                }
            }
            const hit = sim.combat.resolveAttack(&hand, victim, &self.gi.combat_seed, params);
            if (hit.mastery_critical and f.throw_item != 0) self.gi.replenishCritical(m.owner_id, f.throw_item);
            const landed = hit.hit and !hit.blocked;
            if (landed and f.pierce_chance > 0) m.pierce = sim.combat.rollHit(&self.gi.combat_seed, f.pierce_chance);
            self.gi.applyWeaponHit(self.ls, owner, victim, hit, .{
                .ranged = true,
                .slot = f.attack_hand,
                .launch = &hand,
                .trigger_strike = f.trigger_strike,
                .life = hand.get(.lifedrainmindam) - owner.get(.lifedrainmindam),
                .mana = hand.get(.manadrainmindam) - owner.get(.manadrainmindam),
            });
            if (f.skill == 35) return self.fury(m, victim);
            const cast = m.elem_cast orelse return;
            if (f.skill == 15 or f.skill == 25) return;
            const radius: i32 = switch (f.skill) {
                16 => 3,
                27, 31 => self.gi.skills.?.param(f.skill, 1),
                else => 0,
            };
            if (radius == 0 and !landed) return;
            if (f.skill == 27) {
                for (self.gi.clients.items) |c| {
                    if (c.player_guid == m.owner_id) self.gi.releaseFire(self.ls, c, victim, 27, "immolationfire", radius);
                }
            }
            var it = self.ls.units.valueIterator();
            while (it.next()) |u| {
                if (!sim.select.isHostileMonster(u)) continue;
                if (u != victim) {
                    if (radius == 0) continue;
                    const dx: i64 = u.x - victim.x;
                    const dy: i64 = u.y - victim.y;
                    if (dx * dx + dy * dy > radius * radius or !self.ls.hasLineOfSight(victim.x, victim.y, u.x, u.y)) continue;
                }
                const elemental = sim.skill.resolveElementalVsUnit(cast, u, &self.gi.combat_seed);
                if (elemental.applied <= 0) continue;
                u.last_attacker = m.owner_id;
                sim.combat.applyToLife(u, elemental.applied);
                if ((f.skill == 11 or f.skill == 21 or f.skill == 31) and cast.e_len > 0 and u.isAlive() and !u.quest_unique) {
                    self.gi.applyColdTimer(self.ls, u, cast.e_len >> @intCast(@backingInt(self.gi.difficulty)), f.skill != 11);
                }
            }
        }

        pub fn applyHit(self: HitCtx, m: *sim.Missile, victim: *sim.Unit) void {
            if (m.flight) |*f| {
                if (f.splash > 0) {
                    const radius: i64 = f.splash;
                    var units = self.ls.units.valueIterator();
                    while (units.next()) |other| {
                        if (other == victim or !self.enemy(m, other)) continue;
                        if (sim.select.dist2(m.x, m.y, other.x, other.y) > radius * radius or !self.ls.hasLineOfSight(m.x, m.y, other.x, other.y)) continue;
                        self.hitOne(m, other);
                    }
                }
            }
            self.hitOne(m, victim);
        }

        fn hitOne(self: HitCtx, m: *sim.Missile, victim: *sim.Unit) void {
            if (self.gi.evades(self.ls, victim, true)) return;
            if (m.flight) |*f| {
                if ((f.pattern == .shard or (f.skill == 249 and f.pattern == .meteor)) and m.dmg_max > 0) {
                    const damage = sim.combat.incomingDamage(m.rollDamage(&self.gi.combat_seed), .none, victim);
                    if (damage > 0) {
                        victim.last_attacker = m.credit();
                        sim.combat.applyToLife(victim, damage);
                        if (!victim.isAlive()) return;
                    }
                }
            }
            if (m.release_group != 0) {
                victim.release_group = m.release_group;
                victim.release_until = self.gi.tick_count + @as(u64, @intCast(@max(1, m.next_delay)));
            }
            if (m.flight) |flight| {
                if (flight.attack == null and flight.spell_hostile == null) return self.arrowHit(m, victim);
                if (flight.attack) |attack| {
                    var damage: i32 = 0;
                    var critical = false;
                    if (flight.check_accuracy) {
                        const result = sim.combat.resolveMonsterAttack(attack, victim, &self.gi.combat_seed, self.gi.blockFactor(victim));
                        if (!result.hit or result.blocked) return;
                        critical = result.monster_critical;
                        if (attack.max_damage > 0) damage = sim.combat.incomingPhysical(result.raw_damage256, victim);
                    } else {
                        critical = attack.rollCritical(&self.gi.combat_seed);
                        if (attack.max_damage > 0) {
                            const roll = attack.min_damage + @as(i32, @intCast(self.gi.combat_seed.pick(@intCast(@max(0, attack.max_damage - attack.min_damage) + 1))));
                            damage = sim.combat.incomingDamage(if (critical) roll * 2 else roll, .none, victim);
                        }
                    }
                    if (self.ls.units.getPtr(m.owner_id)) |source| self.gi.trigger(self.ls, victim, source, .struck, 0);
                    var effects = self.gi.monsterElements(self.ls, victim, m.credit(), flight.element, flight.elem_damage, flight.duration, flight.ghostly_cold, critical);
                    const burn = self.gi.applyBonuses(self.ls, victim, m.credit(), flight.bonuses, critical, &effects);
                    damage += effects.damage;
                    damageToMana(victim, damage);
                    drainMana(self.ls.units.getPtr(m.owner_id), victim, burn);
                    if (damage > 0) {
                        victim.last_attacker = m.credit();
                        sim.combat.applyToLife(victim, damage);
                        if (effects.chill > 0) self.gi.applyColdTimer(self.ls, victim, effects.chill, false);
                        if (flight.knockback) self.gi.knockPlayerBack(self.ls, victim, m.vx, m.vy);
                    }
                    self.gi.curseOnHit(self.ls, victim, flight.bonuses);
                    return;
                }
            }
            const before = victim.life();
            defer if (victim.life() < before and m.elem_cast != null) {
                victim.last_attacker = m.credit();
            };
            // A POISON missile (Poison Nova's ring, poison bolts) does NOT deal its damage instantly:
            // it registers a damage-over-time spread across the skill's ELen, refreshing rather than
            // stacking, ticked off by tickPoison. Every other element applies instantly on hit.
            if (sim.missile.elementalHitVs(m, victim, &self.gi.combat_seed)) |h| {
                if (h.element == .poison and h.e_len > 1) {
                    self.ls.poisonSink(self.gi.gpa).apply(victim, m.credit(), h.applied, h.e_len, false);
                } else if (h.applied > 0) {
                    sim.combat.applyToLife(victim, h.applied);
                    if (m.flight) |*f| {
                        if (f.pattern == .shard and f.knockback) self.gi.knockPlayerBack(self.ls, victim, victim.x - m.x, victim.y - m.y);
                    }
                }
                if (m.flight != null and h.element == .cold and h.applied > 0 and h.e_len > 0 and victim.isAlive()) {
                    const skill = m.flight.?.skill;
                    const freeze = (skill == 45 or skill == 55 or skill == 280) and sim.select.isHostileMonster(victim) and !victim.quest_unique and !self.gi.isBoss(victim);
                    self.gi.applyColdTimer(self.ls, victim, h.e_len, freeze);
                }
                if (m.chain_jumps != 0) {
                    if (self.children) |queue| self.gi.chainLink(self.ls, queue, victim, m);
                }
            } else if (self.ls.units.getPtr(m.owner_id)) |owner| {
                // A PHYSICAL missile (Guided Arrow, Multiple Shot arrow, a physical monster bolt) carries
                // no elemental cast: resolve it as a weapon attack from the missile's owner against the
                // unit it struck (the arrow's impact IS the attack — the owner's AR + weapon damage).
                const previous = owner.weapon;
                defer owner.weapon = previous;
                if (m.weapon) |weapon| owner.weapon = weapon;
                const r = sim.combat.resolveAttack(owner, victim, &self.gi.combat_seed, .{ .defender_block_factor = self.gi.blockFactor(victim) });
                self.gi.applyWeaponHit(self.ls, owner, victim, r, .{ .ranged = true, .credit = m.credit() });
            }
        }
    };

    /// Retarget interval (frames) for a homing missile — Missiles_SrvDoFunc_007's Param1 (default 5).
    const HOMING_RETARGET_FRAMES: u64 = 5;

    fn configureOrb(self: *GameInstance, m: *sim.Missile, md: sim.missile.MissileData, skill: u16, hostile: bool) bool {
        const child = self.missile_data.?.byName(md.sub_missile1) orelse return false;
        m.range_left = md.range;
        m.flight = .{ .skill = skill, .spell_hostile = hostile, .pattern = .{ .orb = .{
            .child = child.id,
            .interval = @max(1, md.param1),
            .rotate = md.param2,
            .burst_step = @max(1, md.hit_param1),
        } } };
        return true;
    }

    fn fallingSpell(self: *GameInstance, ls: *LevelState, caster: *const sim.Unit, target: ?*const sim.Unit, x: i32, y: i32, id: u16, rank: i32, book: sim.skill.SkillBook) bool {
        const sk = &self.skills.?;
        const missiles = if (self.missile_data) |*tables| tables else return false;
        const sd = sk.byId(id) orelse return false;
        const md = missiles.byName(if (id == 280) "royalstrikemeteor" else sd.serverMissile()) orelse return false;
        var syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
        const base = if (id == 280) self.releaseCast(book, id, "royalstrikemeteor") orelse return false else sim.skill.castElemental(sk, book, id, rank, &syn).seal();
        const cast = if (caster.unit_type == .monster) monsterSpell(caster, base) else base;
        var marker = sim.Missile{
            .guid = self.allocGuid(),
            .id = md.id,
            .owner_id = if (caster.isPet()) caster.owner_id else caster.unit_id,
            .x = x,
            .y = y,
            .elem_cast = cast,
            .caster_derived = true,
            .range_left = md.range,
            .flight = .{ .skill = id, .spell_hostile = caster.unit_type == .monster and !caster.isPet() },
        };
        if (target) |t| marker.setAllegiance(caster, t);
        const f = &marker.flight.?;
        if (id == 205 or id == 213) {
            // These monster skills carry their damage on the missile row.
            const name = if (id == 205) md.sub_missile1 else sd.serverMissile();
            marker.elem_cast = monsterSpell(caster, .{
                .dmg = missiles.elementalDamage(name) orelse return false,
                .skill_level = rank,
                .e_len = missiles.effectLength(name, rank),
            });
            marker.range_left += @max(0, rank - 1) * md.lev_range;
            if (id == 213) {
                f.pattern = .shard;
                f.splash = md.hit_param1;
                f.knockback = true;
            } else {
                const shard = missiles.byName(name) orelse return false;
                const phys = missiles.physicalDamage(name) orelse return false;
                marker.dmg_min = phys.minAt(rank);
                marker.dmg_max = phys.maxAt(rank);
                const bonus = @divTrunc(rank, @max(1, md.param3));
                f.pattern = .{ .storm = .{ .child = shard.id, .interval = @max(1, md.param2 - bonus), .radius = md.param1 + bonus } };
            }
        } else if (md.srv_do_func == 10) {
            const shard = missiles.byName(md.sub_missile1) orelse return false;
            f.pattern = .{ .storm = .{
                .child = shard.id,
                .interval = @max(1, sk.evalCalc(book, 0, id, rank, "calc2")),
                .radius = @max(0, sk.evalCalc(book, 0, id, rank, "calc1")),
            } };
        } else if (md.hit_func == 14) {
            const name = md.hit_sub[0];
            const flame = missiles.byName(name) orelse return false;
            const fire = self.releaseCast(book, id, name) orelse return false;
            const lo: i32 = @intCast(fire.dmg.min256(rank));
            const hi: i32 = @intCast(fire.dmg.max256(rank));
            const rate = sim.combat.applyPercent(sim.combat.rollInclusive(&self.combat_seed, lo, hi), 100 + fire.mastery_percent, 100);
            f.splash = if (md.hit_param1 > 0) md.hit_param1 else sk.evalCalc(book, 0, id, rank, "aurarangecalc");
            f.pattern = .{ .meteor = .{
                .child = flame.id,
                .fire256 = if (id == 280) rate else sim.combat.applyPercent(rate, 100 + cast.mastery_percent, 100),
                .frames = sk.param(id, 3) + rank * sk.param(id, 4),
            } };
        } else return false;
        ls.missiles.append(self.gpa, marker) catch return false;
        return true;
    }

    fn stepMissiles(self: *GameInstance, ls: *LevelState) void {
        // Homing missiles (Guided Arrow / Bone Spirit): every HOMING_RETARGET_FRAMES, re-aim toward the
        // nearest hostile monster while it is 4..24 subtiles away (recon Missiles_SrvDoFunc_007: refresh
        // target, recalc path when GetCollisionDistance-4 < 0x15), before the standard advance.
        for (ls.missiles.items) |*m| {
            if (!m.homing) continue;
            m.retarget_age += 1;
            if (m.retarget_age < HOMING_RETARGET_FRAMES) continue;
            m.retarget_age = 0;
            var it = ls.units.valueIterator();
            const tgt = sim.select.nearestMatching(&it, m.x, m.y, sim.select.isHostileMonster) orelse continue;
            const dx: i64 = tgt.x - m.x;
            const dy: i64 = tgt.y - m.y;
            const d2 = dx * dx + dy * dy;
            if (d2 >= 4 * 4 and d2 <= 24 * 24) m.reaim(tgt.x, tgt.y);
        }
        var children: std.ArrayListUnmanaged(sim.Missile) = .empty;
        defer children.deinit(self.gpa);
        const surviving = sim.missile.stepAll(ls.missiles.items, &self.combat_seed, HitCtx{ .gi = self, .ls = ls, .children = &children });
        ls.missiles.shrinkRetainingCapacity(surviving);
        var index: usize = 0;
        while (index < ls.waves.items.len) {
            const w = &ls.waves.items[index];
            w.remaining -= 1;
            if (w.remaining <= 0 or surviving == 0) {
                w.hits.deinit(self.gpa);
                _ = ls.waves.swapRemove(index);
            } else index += 1;
        }
        ls.missiles.appendSlice(self.gpa, children.items) catch {};
    }

    // --- monster AI + combat ------------------------------------------------

    /// Instantly move a player to the nearest passable cell of (tx,ty) and stream it like a teleport —
    /// the reposition shared by Whirlwind / Leap / Leap Attack (the skill already paid its cost, so no
    /// range/mana gate). No-op without a grid or a passable landing.
    fn repositionPlayer(self: *GameInstance, ls: *LevelState, c: *Client, caster: *sim.Unit, tx: i32, ty: i32) void {
        const land = ls.freeNear(tx, ty, PLAYER_MASK, TELEPORT_LANDING_RADIUS) orelse return;
        c.pickup_target = 0;
        _ = ls.targets.remove(c.player_guid);
        caster.x = land.x;
        caster.y = land.y;
        c.x = land.x;
        c.y = land.y;
        ls.settle(c.player_guid, caster);
        ls.moved.put(self.gpa, c.player_guid, {}) catch {};
        var scratch: [16]u8 = undefined;
        self.queueToClient(c, (sc.ReassignPlayer{
            .unit_type = @backingInt(caster.unit_type),
            .guid = c.player_guid,
            .x = clampU16(caster.x),
            .y = clampU16(caster.y),
            .move_flag = 1,
        }).encode(&scratch));
    }

    fn liveCaster(ls: *LevelState, id: u32) bool {
        return sim.select.isLivePlayer(ls.units.getPtr(id) orelse return false);
    }

    fn attracted(u: *const sim.Unit) bool {
        return if (u.influence) |fx| fx.skill == 86 else false;
    }

    fn influence(self: *GameInstance, ls: *LevelState, target: *sim.Unit, caster: u32, skill: u16, rank: i32) void {
        const sk = &self.skills.?;
        const scale: i32 = switch (self.difficulty) {
            .normal => 1,
            .nightmare => 2,
            .hell => 4,
        };
        const duration = if (skill == 137) std.math.maxInt(i32) else @divTrunc(sim.buff.buffDuration(sk, .{}, skill, rank), scale);
        const distance = if (skill == 77) sk.param(skill, 5) + (rank - 1) * sk.param(skill, 6) else 0;
        self.timedInfluence(ls, target, caster, skill, rank, duration, distance, null);
    }

    fn timedInfluence(self: *GameInstance, ls: *LevelState, target: *sim.Unit, caster: u32, skill: u16, rank: i32, duration: i32, distance: i32, origin: ?[2]i32) void {
        if (duration <= 0 or !self.canBlind(target) or attracted(target)) return;
        const sk = &self.skills.?;
        const ctx = if (self.buff_ctx) |*b| b else return;
        const entry = ls.curses.getOrPut(self.gpa, target.unit_id) catch return;
        if (!entry.found_existing) entry.value_ptr.* = .{};
        const list = entry.value_ptr;
        if (skill == 81 and list.isActive(skill)) return;
        list.clearAll(target);
        list.apply(target, sk, &ctx.isc, skill, rank, duration);
        target.influence = .{ .skill = skill, .caster = caster, .retreat = distance, .origin = origin };
    }

    const conversion_stats = [_]sim.Stat{ .armorclass, .tohit, .mindamage, .maxdamage };

    fn restoreAllegiance(u: *sim.Unit) void {
        const fx = u.conversion orelse return;
        for (conversion_stats, fx.adjustment) |stat, delta| u.stats.add(stat, -delta);
        u.conversion = null;
    }

    fn convertMonster(self: *GameInstance, caster: *const sim.Unit, target: *sim.Unit, frames: i32) void {
        if (!self.canBlind(target) or frames <= 0) return;
        target.conversion = .{ .caster = caster.unit_id, .until = self.tick_count + @as(u64, @intCast(frames)) };
        // Use the lower combat level while converted. Preserve life, equipment,
        // other curses and any changes they undergo before allegiance returns.
        const level = @max(1, caster.level());
        if (level >= target.level()) return;
        const difficulty: sim.Difficulty = @fromBackingInt(@intCast(@backingInt(self.difficulty)));
        const tables = &self.mon_combat.?;
        const old = tables.scaled(@intCast(target.class_id), target.level(), difficulty) orelse return;
        const new = tables.scaled(@intCast(target.class_id), level, difficulty) orelse return;
        target.conversion.?.adjustment = .{ new.armor_class - old.armor_class, new.attack_rating_a1 - old.attack_rating_a1, new.a1_min - old.a1_min, new.a1_max - old.a1_max };
        for (conversion_stats, target.conversion.?.adjustment) |stat, delta| target.stats.add(stat, delta);
    }

    const hammer_reach: i32 = 40;

    fn psychicHammer(self: *GameInstance, ls: *LevelState, caster: *sim.Unit, victim: *sim.Unit, book: sim.skill.SkillBook) void {
        const sk = &self.skills.?;
        const rank = book.get(253);
        const row = sk.rowById(253) orelse return;
        const damage = physicalSkillDamage(sk, row);
        const lo = damage.minAt(rank);
        const hi = damage.maxAt(rank);
        const roll = lo + @as(i32, @intCast(self.combat_seed.pick(@intCast(hi - lo + 1))));
        const physical = sim.combat.applyDamageComponent(roll, .none, victim);
        const magic = sim.skill.castDirectElemental(sk, book, 253, rank, victim, &self.combat_seed);
        sim.combat.applyToLife(victim, physical.applied + magic.applied);
        if (!victim.isAlive()) return;

        const chance: i32 = if (self.isBoss(victim))
            @intCast(sim.calc.diminishing(rank, sk.param(253, 5), sk.param(253, 6)))
        else if (victim.quest_unique)
            @intCast(sim.calc.diminishing(rank, sk.param(253, 3), sk.param(253, 4)))
        else
            sk.param(253, 1);
        if (sim.combat.rollHit(&self.combat_seed, chance)) self.knockMonsterBack(ls, caster, victim);
    }

    // Forced movement cannot route around an obstacle or snap to a nearby goal.
    fn knockMonsterBack(self: *GameInstance, ls: *LevelState, caster: *const sim.Unit, victim: *sim.Unit) void {
        const dx = std.math.sign(victim.x - caster.x);
        const dy = std.math.sign(victim.y - caster.y);
        if (dx == 0 and dy == 0) return;
        const x = victim.x + dx;
        const y = victim.y + dy;
        const guid = victim.unit_id;
        defer ls.settle(guid, victim);
        if (ls.level) |lv| {
            if (lv.units.get(guid) != null) lv.units.lift(guid);
            const mask = victim.collision.path_mask;
            if (!ls.passable(x, y, mask)) return;
            if (dx != 0 and dy != 0 and (!ls.passable(x, victim.y, mask) or !ls.passable(victim.x, y, mask))) return;
        }
        victim.x = x;
        victim.y = y;
        ls.moved.put(self.gpa, guid, {}) catch {};
    }

    fn physicalSkillDamage(sk: *const sim.Skills, row: usize) sim.spell.ElementalDamage {
        var damage = sim.spell.ElementalDamage{ .hit_shift = sk.table.getInt(i32, row, "HitShift") orelse 8, .e_min = sk.table.getInt(i32, row, "MinDam") orelse 0, .e_max = sk.table.getInt(i32, row, "MaxDam") orelse 0 };
        inline for (0..5) |i| {
            damage.e_min_lev[i] = sk.table.getInt(i32, row, std.fmt.comptimePrint("MinLevDam{d}", .{i + 1})) orelse 0;
            damage.e_max_lev[i] = sk.table.getInt(i32, row, std.fmt.comptimePrint("MaxLevDam{d}", .{i + 1})) orelse 0;
        }
        return damage;
    }

    fn mindBlast(self: *GameInstance, ls: *LevelState, caster: *sim.Unit, x: i32, y: i32, rank: i32) void {
        const sk = &self.skills.?;
        const row = sk.rowById(273) orelse return;
        const radius: i64 = sk.param(273, 7);
        const chance: i32 = @intCast(sim.calc.diminishing(rank, sk.param(273, 5), sk.param(273, 6)));
        const stun: u64 = @intCast(@min(250, sk.param(273, 1) + (rank - 1) * sk.param(273, 2)));
        const damage = physicalSkillDamage(sk, row);
        const lo = damage.minAt(rank);
        const hi = damage.maxAt(rank);
        var units = ls.units.valueIterator();
        while (units.next()) |u| {
            if (!sim.select.isHostileMonster(u) or sim.select.dist2(x, y, u.x, u.y) > radius * radius) continue;
            const roll = lo + @as(i32, @intCast(self.combat_seed.pick(@intCast(hi - lo + 1))));
            const applied = sim.combat.applyDamageComponent(roll, .none, u).applied;
            if (applied > 0) {
                u.last_attacker = caster.unit_id;
                sim.combat.applyToLife(u, applied);
            }
            if (!u.isAlive() or self.isBoss(u)) continue;
            if (self.canBlind(u) and sim.combat.rollHit(&self.combat_seed, chance)) {
                const frames = sk.param(273, 3) + @as(i32, @intCast(self.combat_seed.pick(@intCast(sk.param(273, 4) + 1))));
                self.convertMonster(caster, u, frames);
            } else if (!u.quest_unique or self.combat_seed.pick(10) == 0) {
                u.stunned_until = @max(u.stunned_until, self.tick_count + stun);
            }
            self.knockMonsterBack(ls, caster, u);
        }
    }

    fn applyControl(self: *GameInstance, c: *Client, ls: *LevelState, action: @FieldType(sim.effect.Effect, "control")) void {
        const caster = ls.units.getPtr(c.player_guid) orelse return;
        if (!caster.isAlive() or isTownLevelId(ls.level_id)) return;
        const sk = &self.skills.?;
        const id = action.skill;
        const rank = action.rank;
        if (id == 273) return self.mindBlast(ls, caster, action.x, action.y, rank);
        if (id == 116) {
            const target = ls.units.getPtr(action.guid) orelse return;
            if (!canStrike(ls, caster, target, 14)) return;
            const hit = sim.combat.resolveAttack(caster, target, &self.combat_seed, .{ .defender_block_factor = self.blockFactor(target) });
            self.applyWeaponHit(ls, caster, target, hit, .{});
            if (hit.hit and !hit.blocked and self.canBlind(target) and sim.combat.rollHit(&self.combat_seed, sk.evalCalc(c.skillBook(sk), caster.level(), id, rank, "calc1")))
                self.convertMonster(caster, target, sim.buff.buffDuration(sk, c.skillBook(sk), id, rank));
            return;
        }
        // Confuse covers the area. Attract and Taunt select only one unit.
        // Taunt prefers the nearest to the caster inside the cursor radius.
        const radius: i64 = if (id == 137) 8 else sk.evalCalc(c.skillBook(sk), caster.level(), id, rank, "aurarangecalc");
        var best: ?*sim.Unit = null;
        var score: i64 = std.math.maxInt(i64);
        var units = ls.units.valueIterator();
        while (units.next()) |u| {
            if (!self.canBlind(u) or attracted(u)) continue;
            const cursor = sim.select.dist2(action.x, action.y, u.x, u.y);
            const distance = sim.select.dist2(caster.x, caster.y, u.x, u.y);
            if (id == 81) {
                if (cursor <= radius * radius) self.influence(ls, u, caster.unit_id, id, rank);
                continue;
            }
            if (u.unit_id == action.guid) {
                best = u;
                break;
            }
            const near = cursor <= radius * radius;
            if (!near and (id != 137 or distance > 400)) continue;
            const priority = if (id != 137) cursor else distance + @as(i64, if (near) 0 else 1 << 40);
            if (priority < score) {
                score = priority;
                best = u;
            }
        }
        if (best) |u| self.influence(ls, u, caster.unit_id, id, rank);
    }

    fn isBoss(self: *GameInstance, m: *const sim.Unit) bool {
        if (self.mon_combat) |*tables| {
            if (tables.combat(@intCast(m.class_id))) |r| return r.boss;
        }
        return false;
    }

    fn canBlind(self: *GameInstance, m: *const sim.Unit) bool {
        if (!sim.select.isHostileMonster(m) or m.quest_unique) return false;
        const tables = if (self.mon_combat) |*t| t else return false;
        const row = tables.combat(@intCast(m.class_id)) orelse return false;
        return row.switch_ai and !row.boss;
    }

    fn dimVision(self: *GameInstance, ls: *LevelState, target: *sim.Unit, rank: i32) void {
        if (!self.canBlind(target) or attracted(target) or rank <= 0) return;
        const sk = if (self.skills) |*s| s else return;
        const ctx = if (self.buff_ctx) |*b| b else return;
        const divisor: i32 = switch (self.difficulty) {
            .normal => 1,
            .nightmare => 2,
            .hell => 4,
        };
        const frames = @divTrunc(sim.buff.buffDuration(sk, .{}, 71, rank), divisor);
        if (frames <= 0) return;
        const entry = ls.curses.getOrPut(self.gpa, target.unit_id) catch return;
        if (!entry.found_existing) entry.value_ptr.* = .{};
        const list = entry.value_ptr;
        if (list.activeLevel(71) > rank) return;
        list.clearAll(target);
        list.apply(target, sk, &ctx.isc, 71, rank, frames);
    }

    fn propertyStat(code: []const u8) ?sim.Stat {
        const map = std.StaticStringMap(sim.Stat).initComptime(.{
            .{ "thorns", .item_attackertakesdamage },
            .{ "crush", .item_crushingblow },
            .{ "swing2", .item_fasterattackrate },
            .{ "cast2", .item_fastercastrate },
            .{ "extra-fire", .passive_fire_mastery },
            .{ "knock", .item_knockback },
            .{ "stupidity", .item_stupidity },
            .{ "fade", .fade },
        });
        return map.get(code);
    }

    fn grantMonsterProperties(self: *GameInstance, m: *sim.Unit) void {
        const tables = if (self.mon_combat) |*t| t else return;
        const row = tables.combat(@intCast(m.class_id)) orelse return;
        const key = std.mem.sliceTo(&row.property, 0);
        if (key.len == 0) return;
        var buf: sim.monster_monprop.Buffer = undefined;
        var seed = items.rng.Seed.fromValue(self.seed ^ (m.unit_id *% 0x9e3779b9));
        const diff: sim.Difficulty = @fromBackingInt(@intCast(@backingInt(self.difficulty)));
        for (sim.monster_monprop.propsFor(key, diff, &buf)) |p| {
            if (p.chance > 0 and seed.pick(100) >= p.chance) continue;
            const stat = propertyStat(p.code) orelse continue;
            const roll = p.min + @as(i32, @intCast(seed.pick(@intCast(@max(0, p.max - p.min) + 1))));
            m.set(stat, m.get(stat) + roll);
        }
    }

    /// Build a fully-statted monster unit (MonLvl-scaled HP + combat + resists + regen) for `class_id`
    /// at (x,y) in `level_id` — the shared init behind BOTH world-population spawns and summoned pets.
    /// Does not insert it or arm timers; the caller owns storage + AI arming (and sets owner_id for a
    /// pet). `unique` picks the boss HP fallback.
    fn buildMonsterUnit(self: *GameInstance, guid: u32, class_id: i32, x: i32, y: i32, level_id: u16, unique: bool) sim.Unit {
        var u = sim.Unit.init(.monster);
        u.unit_id = guid;
        u.class_id = @intCast(@max(0, class_id));
        u.x = x;
        u.y = y;
        u.set(.dexterity, 20);
        const world = &self.world.?;
        u.quest_unique = unique;
        u.collision = world.monCollision(class_id, false);
        // MonLvl-scaled HP (MONSTER_CalculateLevelScaledStats 0x6538a0): faithful HP for this
        // difficulty at the AREA monster level; fall back to the class' default when the area has none.
        const mon_level: i32 = @intCast(world.monLvl(level_id, self.difficulty));
        const scaled: ?[2]i32 = if (mon_level > 0) world.monScaledHp(class_id, mon_level) else world.monBaseScaledHp(class_id);
        const raw_hp: i32 = if (scaled) |s| s[1] else 0;
        const maxhp: i32 = if (raw_hp > 0) raw_hp else if (unique) 200 else 100;
        u.set(.maxhp, maxhp);
        u.setLife(u.get(.maxhp));
        // MonLvl-scaled COMBAT stats (same 0x6538a0 path): real AC / attack rating / A1 physical
        // damage for THIS monster at the area monster level; placeholder only when the lookup misses.
        const cdiff: sim.Difficulty = @fromBackingInt(@intCast(@backingInt(self.difficulty)));
        u.set(.level, @max(1, mon_level));
        var got_combat = false;
        if (self.mon_combat) |*mc| {
            if (mc.scaled(class_id, mon_level, cdiff)) |combat_stats| {
                sim.combat.initMonsterStats(&u, combat_stats);
                got_combat = true;
            }
        }
        if (!got_combat) {
            u.set(.armorclass, 10);
            u.set(.tohit, 100);
            u.set(.mindamage, 1);
            u.set(.maxdamage, 3);
        }
        self.grantMonsterProperties(&u);
        // The 6 MonStats elemental/physical resists (ResistProfile.fromUnit reads them for the
        // elemental damage path). 100 = immune, negatives amplify.
        if (world.monResist(class_id)) |r| {
            u.set(.damageresist, r.phys);
            u.set(.magicresist, r.magic);
            u.set(.fireresist, r.fire);
            u.set(.lightresist, r.light);
            u.set(.coldresist, r.cold);
            u.set(.poisonresist, r.poison);
        }
        // Life-regen (MONSTER_InitStats @0x573cb0): hpregen = maxhp * DamageRegen / 16.
        const regen = world.monDamageRegen(@intCast(u.class_id));
        if (regen > 0) u.set(.hpregen, @divTrunc(u.get(.maxhp) * regen, 16));
        return u;
    }

    /// Spawn a summoned PET of monster `class_id` at (x,y) in `ls`, owned by `owner_guid` (the
    /// summoner). Gets real MonLvl-scaled stats (buildMonsterUnit); owner_id marks it a pet so it is
    /// owner-safe from the summoner's own attacks and its AI hunts hostile monsters. AI + regen timers
    /// armed like any monster. Returns the new guid.
    fn spawnPet(self: *GameInstance, ls: *LevelState, level_id: u16, class_id: i32, x: i32, y: i32, owner_guid: u32) !u32 {
        const guid = self.allocGuid();
        var u = self.buildMonsterUnit(guid, class_id, x, y, level_id, false);
        u.owner_id = owner_guid;
        // A summon claims ground with `pet` rather than `nopath`, which is what keeps it from
        // blocking the summoner it follows around.
        u.collision = self.world.?.monCollision(class_id, true);
        try ls.units.put(self.gpa, guid, u);
        try ls.ai.put(self.gpa, guid, .{});
        ls.timers.trigger(self.gpa, guid, @backingInt(sim.UnitType.monster), .aithink) catch {};
        ls.timers.trigger(self.gpa, guid, @backingInt(sim.UnitType.monster), .statregen) catch {};
        return guid;
    }

    /// Enforce a summoner's pet cap for one summoned CLASS: if it already owns `cap` live pets of
    /// `class_id`, remove the OLDEST (lowest guid) so the new summon replaces it — faithful to D2's
    /// per-skill minion cap (skeletons roll off at the cap; a new golem replaces the old).
    fn enforcePetCap(ls: *LevelState, owner_guid: u32, class_id: u32, cap: i32) void {
        if (cap <= 0) return;
        var count: i32 = 0;
        var oldest: u32 = 0;
        var it = ls.units.iterator();
        while (it.next()) |e| {
            const u = e.value_ptr;
            if (u.owner_id == owner_guid and u.class_id == class_id and u.isAlive()) {
                count += 1;
                if (oldest == 0 or e.key_ptr.* < oldest) oldest = e.key_ptr.*;
            }
        }
        if (count >= cap and oldest != 0) removePet(ls, oldest);
    }

    fn removePet(ls: *LevelState, guid: u32) void {
        removeUnit(ls, guid);
        _ = ls.stationary.remove(guid);
        // A pet may return to this map before dispatch can reap the old timers.
        const timers = &ls.timers.immediate[@backingInt(sim.UnitType.monster)];
        var i: usize = 0;
        while (i < timers.items.len) {
            if (timers.items[i].unit_guid == guid) _ = timers.swapRemove(i) else i += 1;
        }
    }

    fn setupRaven(self: *GameInstance, c: *Client, ls: *LevelState, guid: u32) void {
        const bird = ls.units.getPtr(guid) orelse return;
        const owner = ls.units.getPtr(c.player_guid) orelse return;
        const sk = &self.skills.?;
        const book = c.skillBook(sk);
        const rank: i32 = @max(1, book.get(221));
        const lvl = @max(1, owner.level() + sk.param(221, 1) + rank);
        bird.set(.level, lvl);
        bird.raven_attacks = sk.param(221, 5) + (rank - 1) * sk.param(221, 6);
        bird.set(.dexterity, 0);
        const d: usize = @intCast(@backingInt(self.difficulty));
        const base = if (self.mon_combat) |*tables| (if (tables.lvlRow(lvl)) |row| row.th[d] else 0) else 0;
        bird.set(.tohit, base + 70 + 30 * rank);
        const min = rank + 1 + 3 * @max(0, rank - 8) + 4 * @max(0, rank - 16) + 6 * @max(0, rank - 22) + 6 * @max(0, rank - 28);
        bird.set(.mindamage, min);
        bird.set(.maxdamage, min + rank + 1);
        bird.set(.damagepercent, 12 * (book.get(227) + book.get(237) + book.get(247)));
        bird.set(.item_deadlystrike, 5);
        bird.set(.item_stupidity, -1);
    }

    fn expireSummons(self: *GameInstance, ls: *LevelState) void {
        var pets = ls.units.valueIterator();
        while (pets.next()) |pet| {
            if (pet.conversion) |fx| {
                if (self.tick_count >= fx.until or !liveCaster(ls, fx.caster)) restoreAllegiance(pet);
            }
            if (pet.influence) |fx| {
                if (!liveCaster(ls, fx.caster)) ls.clearCurse(pet);
            }
            if (pet.raven_attacks == 0) removePet(ls, pet.unit_id);
        }
        var it = ls.stationary.iterator();
        while (it.next()) |entry| {
            const end = entry.value_ptr.*;
            if (end != 0 and self.tick_count >= end) removePet(ls, entry.key_ptr.*);
        }
    }

    /// The MonStats.AI script for a monster class, mapped to the faithful per-monster AI ports in
    /// sim.monai (`.generic` when that AI has no bespoke port yet — the baseline loop handles it).
    fn aiScript(self: *GameInstance, class_id: i32) sim.monai.Script {
        const mc = self.mon_combat orelse return .generic;
        return sim.monai.Script.fromName(mc.aiName(@intCast(@max(0, class_id))));
    }

    /// A difficulty-resolved MonStats aip param (1-based, matching aip1..aip8) for a monster class.
    fn aip(self: *GameInstance, class_id: i32, n: u8) i32 {
        const mc = self.mon_combat orelse return 0;
        const combat = mc.combat(@intCast(@max(0, class_id))) orelse return 0;
        if (n < 1 or n > 8) return 0;
        return combat.ai_params[n - 1][@backingInt(self.difficulty)];
    }

    /// True when a fellow monster's corpse sits within `range` subtiles of `(x,y)` — the trigger for
    /// the Fallen's flee reaction (AI_Function1_Fallen scans for a nearby dead monster, dist < 0xF).
    fn monsterCorpseWithin(self: *GameInstance, ls: *LevelState, x: i32, y: i32, range: i32) bool {
        _ = self;
        const r2: i64 = @as(i64, range) * range;
        var it = ls.corpses.keyIterator();
        while (it.next()) |cg| {
            const cu = ls.units.getPtr(cg.*) orelse continue;
            if (cu.unit_type != .monster) continue;
            const dx: i64 = cu.x - x;
            const dy: i64 = cu.y - y;
            if (dx * dx + dy * dy <= r2) return true;
        }
        return false;
    }

    /// Spawn a hostile monster of `class_id` at (x,y) in `ls` (owner unset = hostile to the player), arming
    /// its AI + regen timers. Shared by the raise/spawn AIs. Returns the new guid (0 on alloc failure).
    /// NOTE: mutates ls.units — callers MUST re-fetch any held `*Unit` afterward.
    fn spawnHostileMonster(self: *GameInstance, ls: *LevelState, level_id: u16, class_id: i32, x: i32, y: i32) u32 {
        const guid = self.allocGuid();
        var u = self.buildMonsterUnit(guid, class_id, x, y, level_id, false);
        if (!placeMonster(ls, &u)) return 0;
        ls.units.put(self.gpa, guid, u) catch return 0;
        ls.settle(guid, &u);
        ls.ai.put(self.gpa, guid, .{}) catch {};
        ls.timers.trigger(self.gpa, guid, @backingInt(sim.UnitType.monster), .aithink) catch {};
        ls.timers.trigger(self.gpa, guid, @backingInt(sim.UnitType.monster), .statregen) catch {};
        return guid;
    }

    // Keep only the guid across the decision. Spawning the replacement
    // can relocate the unit and AI maps, including the caster.
    fn revivalTarget(self: *GameInstance, ls: *LevelState, caster_guid: u32, sx: i32, sy: i32, radius: i32, fallen_only: bool) ?u32 {
        if (radius <= 0) return null;
        const r2: i64 = @as(i64, radius) * radius;
        var best: u32 = 0;
        var best_d2: i64 = std.math.maxInt(i64);
        var it = ls.corpses.keyIterator();
        while (it.next()) |cg| {
            if (cg.* == caster_guid) continue;
            const cu = ls.units.getPtr(cg.*) orelse continue;
            if (cu.unit_type != .monster) continue;
            const tables = self.mon_combat orelse return null;
            const row = tables.combat(@intCast(cu.class_id)) orelse continue;
            if (row.boss) continue;
            if (fallen_only) {
                if (self.aiScript(@intCast(cu.class_id)) != .fallen) continue;
            } else if (!row.lesser_undead) continue;
            const dx: i64 = cu.x - sx;
            const dy: i64 = cu.y - sy;
            const d2 = dx * dx + dy * dy;
            if (d2 > r2 or d2 >= best_d2) continue;
            if (cu.isPet() or cu.quest_unique or !ls.hasLineOfSight(sx, sy, cu.x, cu.y)) continue;
            best = cg.*;
            best_d2 = d2;
        }
        return if (best == 0) null else best;
    }

    fn reviveNearbyCorpse(self: *GameInstance, ls: *LevelState, caster_guid: u32, sx: i32, sy: i32, level_id: u16, radius: i32, chance_pct: i32, fallen_only: bool) bool {
        const best = self.revivalTarget(ls, caster_guid, sx, sy, radius, fallen_only) orelse return false;
        if (self.combat_seed.pick(100) >= @as(u32, @intCast(@max(0, chance_pct)))) return false;
        return self.raiseMonster(ls, caster_guid, level_id, best, fallen_only);
    }

    fn raiseMonster(self: *GameInstance, ls: *LevelState, caster_guid: u32, level_id: u16, best: u32, fallen_only: bool) bool {
        const body = ls.units.getPtr(best) orelse return false;
        const id = self.spawnHostileMonster(ls, level_id, @intCast(body.class_id), body.x, body.y);
        if (id == 0) return false;
        ls.units.getPtr(id).?.raised_by_monster = true;
        // Spawning may have relocated both units. Announce the cast
        // against the old visible corpse before its removal in the diff.
        if (self.skills) |*skills| {
            if (ls.units.getPtr(caster_guid)) |caster| {
                const mc = self.monsterCaster(@intCast(caster.class_id));
                const raise = skills.idByName(if (fallen_only) "Resurrect" else "Resurrect2");
                for (mc.ids[0..mc.count], 0..) |skill_id, i| {
                    if (skill_id != raise) continue;
                    self.emitMonsterAction(ls, caster, ls.units.getPtr(best) orelse break, mc.actions[i]);
                    break;
                }
            }
        }
        _ = ls.corpses.remove(best);
        _ = ls.units.remove(best);
        _ = ls.ai.remove(best);
        return true;
    }

    /// Spawner step (SandMaggot / SandMaggotQueen): if the spawner owns fewer than `cap` live minions of
    /// its spawn class, emit one at its position. Returns the spawned guid, or 0 when at cap / no spawn
    /// class. The maggot keeps fighting afterward (the caller falls through to the generic loop).
    /// NOTE: on a non-zero return ls.units was mutated — re-fetch the spawner's `*Unit`.
    fn spawnerEmit(self: *GameInstance, ls: *LevelState, sx: i32, sy: i32, class_id: i32, level_id: u16) u32 {
        const mc = self.mon_combat orelse return 0;
        const combat = mc.combat(@intCast(@max(0, class_id))) orelse return 0;
        const minion_class: i32 = if (combat.spawn >= 0) combat.spawn else combat.minion[0];
        // A pack of the same class (e.g. Scarab) is not a summon.
        if (minion_class < 0 or minion_class == class_id) return 0;
        const cap = self.aip(class_id, 1); // aip1 = live-minion cap
        var count: i32 = 0;
        var it = ls.units.valueIterator();
        while (it.next()) |u| {
            if (u.unit_type == .monster and u.isAlive() and u.class_id == @as(u32, @intCast(minion_class))) count += 1;
        }
        if (!sim.monai.spawnerUnderCap(count, cap)) return 0;
        return self.spawnHostileMonster(ls, level_id, minion_class, sx, sy);
    }

    /// Baal (AI_Function1_BaalCrab, action 0xf) keeps ONE clone up: a hostile "baalclone" with a third
    /// of Baal's HP. Spawns when Baal has a target and no clone is currently alive. Returns true when a
    /// clone was spawned (ls.units mutated — do not touch `m` after). Only the true Baal clones (the
    /// BaalCrabClone AI does not recurse). Resolving the clone class uses the engine (Expansion-removed)
    /// id so it lines up with buildMonsterUnit.
    fn baalSpawnClone(self: *GameInstance, ls: *LevelState, m: *sim.Unit, guid: u32) bool {
        _ = guid;
        const mc = self.mon_combat orelse return false;
        if (!std.ascii.eqlIgnoreCase(mc.aiName(@intCast(@max(0, m.class_id))), "BaalCrab")) return false;
        if (self.baal_clone_class == -2) {
            self.baal_clone_class = if (sim.skill.monClassByName(self.gpa, "baalclone")) |c| @intCast(c) else -1;
        }
        const clone_class = self.baal_clone_class;
        if (clone_class < 0) return false;
        // One clone at a time — the cap is the throttle; a new one only after the old dies.
        var it = ls.units.valueIterator();
        while (it.next()) |u| {
            if (u.unit_type == .monster and u.isAlive() and u.class_id == @as(u32, @intCast(clone_class))) return false;
        }
        const clone_hp = @max(1, @divTrunc(m.get(.maxhp), 3));
        const cguid = self.spawnHostileMonster(ls, ls.level_id, clone_class, m.x + 2, m.y + 2);
        if (cguid == 0) return false;
        if (ls.units.getPtr(cguid)) |cu| {
            cu.set(.maxhp, clone_hp);
            cu.setLife(clone_hp);
        }
        return true;
    }

    /// True when this monster is the true Baal combat form (AI_Function1_BaalCrab). The clone
    /// (BaalCrabClone) is intentionally excluded so it does not recurse the weighted table.
    fn isBaalCrab(self: *GameInstance, m: *const sim.Unit) bool {
        const mc = self.mon_combat orelse return false;
        return std.ascii.eqlIgnoreCase(mc.aiName(@intCast(@max(0, m.class_id))), "BaalCrab");
    }

    /// One Baal think driven by the weighted action table (AI_Baal_SelectActionWeighted @0x5fc450):
    /// build the 16-weight array from the target's life / distance / clone count, roll it, and carry out
    /// the chosen action class — clone spawn, blink (repositions + casts, cooldown-gated), or a damaging
    /// cast. Returns true when the action consumed the turn; false lets Baal fall through to the generic
    /// approach/melee loop (the idle / conditional slots). NOTE: a clone spawn mutates ls.units — the
    /// caller must not touch `m` after a true return.
    /// The action->exact-skill mapping (nova/inferno/cold to specific Skill slots) is a documented
    /// refinement; the specific spell still comes from the existing rotation in tryMonsterCast.
    fn baalWeightedAct(self: *GameInstance, ls: *LevelState, m: *sim.Unit, guid: u32, t: *sim.Unit, dist2: i64) bool {
        const tmax = @max(1, t.get(.maxhp));
        var live_clones: i32 = 0;
        if (self.baal_clone_class >= 0) {
            var it = ls.units.valueIterator();
            while (it.next()) |u| {
                if (u.unit_type == .monster and u.isAlive() and u.class_id == @as(u32, @intCast(self.baal_clone_class))) live_clones += 1;
            }
        }
        const dist: i32 = @intFromFloat(@sqrt(@as(f64, @floatFromInt(dist2))));
        const ctx = sim.baal.Context{
            .target_life_pct = @intCast(@divTrunc(@as(i64, @max(0, t.life())) * 100, tmax)),
            .dist = dist,
            .clones_spawned = live_clones,
            .target_visible = true, // no server LOS model yet — treat the aggroed target as visible
            .normal_difficulty = self.difficulty == .normal,
        };
        switch (sim.baal.selectAction(ctx, &self.combat_seed)) {
            .clone => return self.baalSpawnClone(ls, m, guid), // one live clone at a time (cap in the helper)
            .teleport => {
                const ready = self.tick_count >= (ls.boss_teleport_cd.get(guid) orelse 0);
                if (!ready) return false;
                self.teleportMonsterNear(ls, m, guid, t.x, t.y);
                ls.boss_teleport_cd.put(self.gpa, guid, self.tick_count + BOSS_TELEPORT_CD) catch {};
                _ = self.tryMonsterCast(ls, m, t);
                return true;
            },
            .maul, .skill2, .skill3, .skill4, .ranged, .skill6, .skill7, .nova, .inferno, .cold => {
                return self.tryMonsterCast(ls, m, t); // false (out of range / melee-only) -> approach
            },
            .idle, .cond5, .cond7, .unused_a => return false, // fall through to the generic loop
        }
    }

    /// The Throne of Destruction (Levels.txt Id 131) — where Baal's 5 minion waves spawn.
    const THRONE_LEVEL: u16 = 131;
    /// The 5 Baal wave bosses' base monster classes (SuperUniques.txt "Baal Subject 1-5" = Colenzo /
    /// Achmel / Bartuc / Ventar / Lister). Wave sizes come from SuperUniques.
    /// Their fixed modifiers are separate from base leader and minion stats.
    const BAAL_WAVE_CLASSES = [sim.baal.NUM_WAVES][]const u8{
        "fallenshaman5", "unraveler5", "baalhighpriest", "venomlord", "baalminion1",
    };

    fn setSummitObjects(self: *GameInstance, ls: *LevelState, active: bool) void {
        for (ls.objects.items) |*o| {
            switch (o.class_id) {
                474...476, 546 => o.anim_mode = if (active) 2 else 0,
                547 => o.anim_mode = 2,
                else => continue,
            }
            self.broadcastObjectState(ls, o);
        }
    }

    fn removeUnit(ls: *LevelState, guid: u32) void {
        if (guid == 0) return;
        ls.unsettle(guid);
        _ = ls.units.remove(guid);
        inline for (.{ "ai", "targets", "moved", "corpses", "sleeping", "regen_acc", "poison_dots", "curses", "aura_debuffs", "frozen", "chilled", "hp_pct_sent", "cast_rotation", "boss_teleport_cd" }) |name| {
            _ = @field(ls, name).remove(guid);
        }
        var i: usize = 0;
        while (i < ls.missiles.items.len) {
            if (ls.missiles.items[i].owner_id == guid or ls.missiles.items[i].credit() == guid) _ = ls.missiles.swapRemove(i) else i += 1;
        }
    }

    fn resetSummit(self: *GameInstance, ls: *LevelState) void {
        for (ls.summit_guardians) |guid| removeUnit(ls, guid);
        ls.summit_guardians = @splat(0);
        self.setSummitObjects(ls, false);
    }

    fn startSummit(self: *GameInstance, ls: *LevelState, x: i32, y: i32) void {
        if (self.summit_cleared or ls.summitActive()) return;
        const offsets = [_][2]i32{ .{ -6, 3 }, .{ 0, -6 }, .{ 6, 3 } };
        for (offsets, 0..) |delta, i| {
            var sx = x + delta[0];
            var sy = y + delta[1];
            for (ls.objects.items) |obj| {
                if (obj.class_id == 474 + @as(i32, @intCast(i))) {
                    sx = obj.x;
                    sy = obj.y;
                    break;
                }
            }
            const id = self.spawnHostileMonster(ls, 120, 540 + @as(i32, @intCast(i)), sx, sy);
            if (id == 0) return self.resetSummit(ls);
            ls.summit_guardians[i] = id;
            ls.units.getPtr(id).?.quest_unique = true;
        }
        // Removing the portal can invalidate the original altar pointer.
        for (self.clients.items) |member| {
            if (member.tp_field_level != 120) continue;
            self.removePortalObject(member.tp_field_level, member.tp_field_guid);
            self.removePortalObject(member.tp_town_level, member.tp_town_guid);
            member.tp_field_level = 0;
            member.tp_field_guid = 0;
            member.tp_town_level = 0;
            member.tp_town_guid = 0;
        }
        self.setSummitObjects(ls, true);
    }

    /// Drive the Throne-of-Destruction wave sequence (AI_Function1_BaalThrone @0x5ef320): spawn the next
    /// wave boss once the room is clear of live hostile monsters, and after the fifth wave open the chamber.
    /// State lives on the LevelState (baal_wave / baal_spawned). A spawn mutates ls.units, so the room
    /// scan finishes before any spawn.
    fn driveBaalWaves(self: *GameInstance, ls: *LevelState) void {
        if (ls.level_id != THRONE_LEVEL or ls.baal_spawned) return;
        var alive = false;
        var it = ls.units.valueIterator();
        while (it.next()) |u| {
            if (u.isAlive() and sim.select.isHostileMonster(u)) {
                alive = true;
                break;
            }
        }
        switch (sim.baal.nextWaveAction(ls.baal_wave, alive, ls.baal_spawned)) {
            .wait, .done => {},
            .spawn_wave => |n| {
                const cls = sim.skill.monClassByName(self.gpa, BAAL_WAVE_CLASSES[n]) orelse return;
                const leader = self.spawnHostileMonster(ls, ls.level_id, @intCast(cls), ls.entry_x + 8, ls.entry_y);
                var seed = sim.Seed.fromValue(self.seed ^ leader);
                const row = self.mon_combat.?.combat(@intCast(cls)) orelse return;
                const mods = self.uniqueRoll(&seed, cls, row, online.waveMods[n]);
                if (ls.units.getPtr(leader)) |mob| {
                    self.promoteMonster(mob, .unique);
                    self.applyUniqueMods(mob, mods, cls);
                } else return;
                const minions = [_][]const u8{ "fallen5", "skeletonmage2", "baalhighpriest", "venomlord", "baalminion1" };
                const follower = sim.skill.monClassByName(self.gpa, minions[n]) orelse cls;
                for (0..online.waveSizes[n]) |i| {
                    const pt = objectivePoint(ls, i, MONSTER_MASK);
                    const member = self.spawnHostileMonster(ls, ls.level_id, @intCast(follower), pt.x, pt.y);
                    if (ls.units.getPtr(member)) |mob| {
                        self.promoteMonster(mob, .minion);
                        self.applyUniqueMods(mob, mods, follower);
                    }
                }
                ls.baal_wave = n + 1;
            },
            .spawn_baal => {
                // Open the Worldstone Chamber. Its own population owns Baal.
                const pt = objectivePoint(ls, 1, PLAYER_MASK);
                ls.objects.append(self.gpa, .{ .guid = self.allocGuid(), .class_id = 60, .x = pt.x, .y = pt.y, .portal_dest_level = 132 }) catch return;
                ls.baal_spawned = true;
            },
        }
    }

    /// Heal the nearest wounded fellow monster within ALLY_SUPPORT_RANGE of `(sx,sy)` by a slice of its
    /// max life — the server model of an ally-support caster's heal (Overseer/ZakarumPriest/Nihlathak).
    /// Only touches stat values, never ls.units membership, so callers' `*Unit`s stay valid.
    fn supportHealAlly(self: *GameInstance, ls: *LevelState, self_guid: u32, sx: i32, sy: i32) void {
        _ = self;
        const r2: i64 = @as(i64, ALLY_SUPPORT_RANGE) * ALLY_SUPPORT_RANGE;
        var best: ?*sim.Unit = null;
        var best_d2: i64 = std.math.maxInt(i64);
        var it = ls.units.iterator();
        while (it.next()) |e| {
            if (e.key_ptr.* == self_guid) continue;
            const u = e.value_ptr;
            if (!sim.select.isHostileMonster(u)) continue; // a fellow (un-owned, live) monster
            if (u.life() >= u.get(.maxhp)) continue; // already full
            const dx: i64 = u.x - sx;
            const dy: i64 = u.y - sy;
            const d2 = dx * dx + dy * dy;
            if (d2 > r2 or d2 >= best_d2) continue;
            best = u;
            best_d2 = d2;
        }
        if (best) |u| {
            const heal = @max(1, @divTrunc(u.get(.maxhp), ALLY_HEAL_DIV));
            u.setLife(@min(u.get(.maxhp), u.life() + heal));
        }
    }

    /// Nihlathak's corpse explosion (AI_Function1_Nihlathak @0x5ee5d0 -> Skill3, srvdofunc 127
    /// @0x5d16a0): consume the nearest monster corpse within reach and blast his enemies (players +
    /// their pets) around it. The damage is the engine's corpse-explosion model — a [calc1%, calc2%]
    /// roll of the CORPSE's max life, dealt half fire / half physical inside the CE skill's
    /// `aurarangecalc` — the same binary-faithful helper the player CE uses; the corpse is consumed.
    /// The aip3 roll gate is applied only after a corpse is found (matching the binary's order).
    /// NOTE: mutates ls.units (corpse removed) — callers must not touch `m` after a true return.
    /// MonStats Skill3 uses NihlathakCorpseExplosion (srvdofunc 55, skill level 1).
    fn nihlathakCorpseExplode(self: *GameInstance, ls: *LevelState, m: *sim.Unit) bool {
        const sk = if (self.skills) |*s| s else return false;
        const ce_id = sk.idByName("NihlathakCorpseExplosion") orelse return false;
        const corpse_guid = self.findCorpse(ls, m.x, m.y, NIH_CORPSE_RANGE) orelse return false;
        if (!sim.monai.nihlathakCorpseExplodes(true, &self.combat_seed, self.aip(@intCast(m.class_id), 3))) return false;
        const corpse = ls.units.getPtr(corpse_guid).?;
        const cx = corpse.x;
        const cy = corpse.y;
        const clvl = corpse.get(.level);
        const my_level = @max(1, m.get(.level));
        const hit = sim.skill.corpseExplosionFor(sk, ce_id, .{}, 1, corpse.get(.maxhp), my_level, clvl, &self.combat_seed);
        const radius = sk.evalCalc(.{}, 0, ce_id, 1, "aurarangecalc");
        const r2: i64 = @as(i64, radius) * radius;
        const half = @divTrunc(hit.rolled, 2);
        var it = ls.units.valueIterator();
        while (it.next()) |u| {
            if (!sim.select.isMonsterEnemy(u)) continue; // players + their pets are his enemies
            const dx: i64 = u.x - cx;
            const dy: i64 = u.y - cy;
            if (dx * dx + dy * dy > r2) continue;
            const fire = sim.combat.incomingDamage(half, .fire, u);
            const phys = sim.combat.incomingDamage(hit.rolled - half, .none, u);
            if (fire + phys > 0) u.last_attacker = m.unit_id;
            sim.combat.applyToLife(u, fire + phys);
        }
        _ = ls.units.remove(corpse_guid);
        _ = ls.corpses.remove(corpse_guid);
        return true;
    }

    /// Detonate a suicide rusher: deal its rolled A1 damage to every enemy within SUICIDE_BLAST_RADIUS of
    /// `(bx,by)`, then kill the rusher (it dies in its own blast; sweepDeaths turns it into a corpse).
    /// Only stat/life values change (no ls.units membership churn), so callers' `*Unit`s stay valid.
    fn suicideDetonate(self: *GameInstance, ls: *LevelState, m: *sim.Unit) void {
        const min = m.get(.mindamage);
        const max = @max(min, m.get(.maxdamage));
        const r2: i64 = @as(i64, SUICIDE_BLAST_RADIUS) * SUICIDE_BLAST_RADIUS;
        var it = ls.units.valueIterator();
        while (it.next()) |u| {
            if (!sim.select.isMonsterEnemy(u)) continue;
            const dx: i64 = u.x - m.x;
            const dy: i64 = u.y - m.y;
            if (dx * dx + dy * dy > r2) continue;
            const dmg = sim.combat.redirectWhole(u, sim.combat.rollInclusive(&self.combat_seed, min, max), .none);
            if (dmg > 0) u.last_attacker = m.unit_id;
            sim.combat.applyToLife(u, dmg);
        }
        m.setLife(0);
    }

    fn evades(self: *GameInstance, ls: *LevelState, victim: *const sim.Unit, missile: bool) bool {
        if (victim.unit_type != .player) return false;
        const moving = ls.targets.contains(victim.unit_id) or if (victim.analog_move_frame) |frame| frame >= self.tick_count else false;
        const claw_block = victim.get(.passive_weaponblock);
        if (!moving and claw_block > 0 and self.dualClaws(victim) and sim.combat.rollHit(&self.combat_seed, claw_block)) return true;
        const chance = victim.get(if (moving) .passive_evade else if (missile) .passive_avoid else .passive_dodge);
        return chance > 0 and sim.combat.rollHit(&self.combat_seed, chance);
    }

    fn dualClaws(self: *GameInstance, target: *const sim.Unit) bool {
        const tables = if (self.item_tables) |*t| t else return false;
        for (self.clients.items) |c| {
            if (c.player_guid != target.unit_id or c.corpse_id != 0) continue;
            for ([_]u8{ 4, 5 }) |slot| {
                const gear = c.equipped.getPtr(slot) orelse return false;
                if (self.brokenGear(gear)) return false;
                var types = items.itemtype.typesForItem(self.gpa, tables, std.mem.sliceTo(&gear.code, 0)) catch return false;
                defer types.deinit(self.gpa);
                if (!types.has("h2h")) return false;
            }
            return true;
        }
        return false;
    }

    fn blockFactor(self: *GameInstance, target: *const sim.Unit) ?i32 {
        if (target.unit_type != .player) return 0;
        if (target.class_id > 6) return null;
        const tables = if (self.item_tables) |*t| t else return null;
        for (self.clients.items) |c| {
            if (c.player_guid != target.unit_id or c.corpse_id != 0) continue;
            for ([_]u8{ 4, 5 }) |slot| {
                const gear = c.equipped.getPtr(slot) orelse continue;
                const ref = tables.itemRef(std.mem.sliceTo(&gear.code, 0)) orelse continue;
                if (ref.table != .armor) continue;
                if (self.brokenGear(gear)) continue;
                const base: i32 = @intCast(tables.itemTable(.armor).int(ref.row, "block"));
                return base + sim.derive.charStats(@fromBackingInt(@intCast(@as(u8, @intCast(target.class_id))))).block_factor;
            }
        }
        return null;
    }

    const ghostly_frames = 150;

    fn ghostlyCold(self: *GameInstance, m: *const sim.Unit) i32 {
        if (m.pack_rank != .ghostly) return 0;
        const tables = if (self.mon_combat) |*t| t else return 0;
        const d: u8 = @intCast(@backingInt(self.difficulty));
        const dm = (tables.lvlRow(m.level()) orelse return 0).dm[d];
        const lo = sim.combat.applyPercent(dm, modConstant(22 + d, 33), 100);
        const hi = sim.combat.applyPercent(dm, modConstant(25 + d, 50), 100);
        return sim.combat.rollInclusive(&self.combat_seed, lo, hi);
    }

    fn applyColdTimer(self: *GameInstance, ls: *LevelState, target: *const sim.Unit, frames: i32, freeze: bool) void {
        if (frames <= 0 or !target.isAlive() or target.get(.item_cannotbefrozen) > 0) return;
        const resist = sim.spell.ResistProfile.fromUnit(target, .cold).percent;
        var duration = sim.spell.applyResist(frames, resist);
        if (target.get(.item_halffreezeduration) > 0) duration = @divTrunc(duration, 2);
        if (duration <= 0) return;
        const timers = if (freeze) &ls.frozen else &ls.chilled;
        const until = self.tick_count + @as(u64, @intCast(duration));
        if (until > (timers.get(target.unit_id) orelse 0)) timers.put(self.gpa, target.unit_id, until) catch {};
    }

    fn rollMonsterElement(self: *GameInstance, m: *const sim.Unit, row: *const sim.montable.MonCombat) ?i32 {
        const d = @backingInt(self.difficulty);
        if (row.chance[d] <= 0 or self.combat_seed.pick(100) >= row.chance[d]) return null;
        const mult = if (row.no_ratio) 100 else (self.mon_combat.?.lvlRow(m.level()) orelse return null).dm[d];
        const lo = sim.combat.applyPercent(mult, row.elem_min[d], 100);
        const hi = sim.combat.applyPercent(mult, row.elem_max[d], 100);
        return sim.combat.rollInclusive(&self.combat_seed, lo, hi);
    }

    const MonsterElements = struct {
        damage: i32 = 0,
        chill: i32 = 0,
    };

    fn monsterElements(self: *GameInstance, ls: *LevelState, target: *sim.Unit, owner: u32, element: sim.spell.Element, amount: i32, frames: i32, ghost: i32, critical: bool) MonsterElements {
        var result = MonsterElements{};
        const scale: i32 = if (critical) 2 else 1;
        var raw_cold = ghost;
        var duration: i32 = if (ghost > 0) ghostly_frames else 0;
        if (element == .cold and amount > 0) {
            raw_cold += amount;
            duration += frames;
        } else if (amount > 0 and element != .none) {
            const extra = sim.combat.incomingDamage(amount * scale, element, target);
            if (element == .poison and frames > 1) {
                ls.poisonSink(self.gpa).apply(target, owner, extra, frames, false);
            } else result.damage = extra;
        }
        if (raw_cold > 0) {
            const cold = sim.combat.incomingDamage(raw_cold * scale, .cold, target);
            result.damage += cold;
            if (cold > 0) result.chill = duration;
        }
        return result;
    }

    const Bonuses = [3]sim.missile.MonsterBonus;

    fn rollBonuses(self: *GameInstance, m: *const sim.Unit) Bonuses {
        var result: Bonuses = @splat(.{});
        const d: u8 = @intCast(@backingInt(self.difficulty));
        const start: u8 = if (m.pack_rank == .minion) 16 else 28;
        for (m.unique_mods, 0..) |id, i| {
            const bonus = &result[i];
            switch (id) {
                Mod.cursed => {
                    bonus.curse_rank = 1 + @divTrunc(m.level(), 5);
                    continue;
                },
                Mod.fire => bonus.element = .fire,
                Mod.lightning => bonus.element = .lightning,
                Mod.cold => bonus.element = .cold,
                Mod.poison => bonus.element = .poison,
                Mod.mana => {},
                Mod.spectral => {
                    const elements = [_]sim.spell.Element{ .magic, .fire, .lightning, .cold, .poison };
                    bonus.element = elements[self.combat_seed.pick(elements.len)];
                },
                else => continue,
            }
            const tables = if (self.mon_combat) |*t| t else continue;
            const dm = (tables.lvlRow(m.level()) orelse continue).dm[d];
            const lo = sim.combat.applyPercent(dm, modConstant(start + d, 0), 100);
            const hi = sim.combat.applyPercent(dm, modConstant(start + 3 + d, 0), 100);
            const amount = sim.combat.rollInclusive(&self.combat_seed, lo, hi);
            if (id == Mod.mana) {
                bonus.mana = amount;
                continue;
            }
            bonus.frames = switch (bonus.element) {
                .cold => if (id == Mod.spectral) 40 else m.level() * 5 + 100,
                .poison => if (id == Mod.spectral) 40 else m.level() * 10 + 300,
                else => 0,
            };
            bonus.amount = if (bonus.element == .poison) sim.combat.applyPercent(amount, bonus.frames, 256) else amount;
        }
        return result;
    }

    fn applyBonuses(self: *GameInstance, ls: *LevelState, target: *sim.Unit, owner: u32, bonuses: Bonuses, critical: bool, effects: *MonsterElements) i32 {
        var mana: i32 = 0;
        for (bonuses) |bonus| {
            if (bonus.mana > 0) mana += self.resourceDamage(target, null, bonus.mana);
            if (bonus.amount == 0) continue;
            const hit = self.monsterElements(ls, target, owner, bonus.element, bonus.amount, bonus.frames, 0, critical);
            effects.damage += hit.damage;
            effects.chill += hit.chill;
        }
        return mana;
    }

    fn curseOnHit(self: *GameInstance, ls: *LevelState, target: *sim.Unit, bonuses: Bonuses) void {
        if (self.skills == null or !target.isAlive()) return;
        for (bonuses) |bonus| {
            if (bonus.curse_rank > 0 and self.combat_seed.pick(100) < 75) {
                _ = self.monsterCurse(ls, target, 66, bonus.curse_rank);
            }
        }
    }

    fn drainMana(m: ?*sim.Unit, t: *sim.Unit, amount: i32) void {
        if (amount <= 0) return;
        const loss = @min(amount, @max(0, t.get(.mana)));
        t.set(.mana, t.get(.mana) - loss);
        if (m) |source| {
            if (loss > 0 and source.isAlive()) source.setLife(@min(source.get(.maxhp), source.life() +| loss));
        }
    }

    fn damageToMana(target: *sim.Unit, damage: i32) void {
        const rate = target.get(.item_damagetomana);
        if (rate <= 0 or damage <= 0 or target.unit_type != .player) return;
        const gain = sim.combat.applyPercent(@min(damage, target.life()), rate, 100);
        target.set(.mana, @min(target.get(.maxmana), target.get(.mana) +| gain));
    }

    // Mana and stamina damage are separate from life damage. Critical
    // hits do not multiply them. Only mana actually lost heals the attacker.
    fn resourceDamage(self: *GameInstance, t: *sim.Unit, row: ?*const sim.montable.MonCombat, amount: i32) i32 {
        // A null row denotes Mana Burn, which is independent of party size.
        if ((row != null and row.?.resource == .none) or t.unit_type != .player or amount <= 0) return 0;
        for (self.clients.items) |owner| {
            if (owner.player_guid != t.unit_id) continue;
            const diff: sim.Difficulty = @fromBackingInt(@intCast(@backingInt(self.difficulty)));
            const penalty = sim.resistPenalty(diff);
            const extra = if (row != null and owner.ladder and self.difficulty != .normal) @min(7, self.clients.items.len - 1) else 0;
            const scaled = sim.combat.applyPercent(amount, 16 + @as(i32, @intCast(extra)), 16);
            if (row != null and row.?.resource != .mana) {
                if (owner.remedies[2].frames != 0) return 0;
                if (owner.shrine) |active| {
                    if (active.effect == .stamina) return 0;
                }
            }
            return sim.combat.applyPercent(sim.combat.redirectWhole(t, scaled, .none), 100 - (if (owner.expansion) penalty else @divTrunc(penalty, 2)), 100);
        }
        return 0;
    }

    fn monsterMelee(self: *GameInstance, ls: *LevelState, m: *sim.Unit, t: *sim.Unit, raw256: i32, critical: bool) bool {
        if (self.evades(ls, t, false)) return false;
        const damage = sim.combat.incomingPhysical(raw256, t);
        self.trigger(ls, t, m, .struck, 0);
        const crush = m.get(.item_crushingblow);
        var extra: i32 = 0;
        if (crush > 0 and self.combat_seed.pick(100) < crush) {
            var divisor: i32 = 4;
            if (t.unit_type == .player) divisor = 10;
            for (self.clients.items) |cl| {
                if (cl.merc_guid == t.unit_id) divisor = 10;
            }
            const resist = std.math.clamp(t.get(.damageresist), 0, 100);
            extra = sim.combat.applyPercent(@divTrunc(t.life(), divisor), 100 - resist, 100);
        }
        const row = if (self.mon_combat) |*tables| tables.combat(@intCast(m.class_id)) else null;
        const element = if (row) |r| r.melee_element else .none;
        const amount = if (row != null and (element != .none or row.?.resource != .none)) self.rollMonsterElement(m, row.?) orelse 0 else 0;
        const frames = if (row) |r| r.elem_len[@backingInt(self.difficulty)] else 0;
        const bonuses = self.rollBonuses(m);
        var effects = self.monsterElements(ls, t, m.attackOwner(), element, amount, frames, self.ghostlyCold(m), critical);
        const burn = self.applyBonuses(ls, t, m.attackOwner(), bonuses, critical, &effects);
        const drain = if (row) |r| self.resourceDamage(t, r, amount) else 0;
        damageToMana(t, damage + effects.damage);
        drainMana(m, t, burn);
        if (drain > 0) {
            if (row.?.resource == .mana) drainMana(m, t, drain) else t.set(.stamina, @max(0, t.get(.stamina) - drain));
        }
        extra += effects.damage;
        if (damage + extra > 0) t.last_attacker = m.attackOwner();
        sim.combat.applyToLife(t, damage + extra);
        if (effects.chill > 0) self.applyColdTimer(ls, t, effects.chill, false);
        self.curseOnHit(ls, t, bonuses);
        var reflected = sim.combat.thornsReturn(t, damage);
        if (ls.curses.getPtr(m.unit_id)) |curse| {
            const rank = curse.activeLevel(76);
            if (rank > 0) reflected += sim.combat.applyPercent(damage, sim.skills_necromancer.ironMaiden(&self.skills.?, rank).value, 100);
        }
        if (reflected > 0) {
            const dealt = sim.combat.applyDamageComponent(reflected, .none, m).applied;
            if (dealt > 0) {
                m.last_attacker = if (t.isPet()) t.owner_id else t.attackOwner();
                sim.combat.applyToLife(m, dealt);
            }
        }
        return true;
    }

    fn rangedAttackName(self: *GameInstance, m: *const sim.Unit) []const u8 {
        if (m.isPet() and m.class_id == 271) return "rogue1";
        const tables = if (self.mon_combat) |*t| t else return "";
        const row = tables.combat(@intCast(m.class_id)) orelse return "";
        if (m.isPet() or self.aiScript(@intCast(m.class_id)) == .passive) return "";
        return std.mem.sliceTo(&row.projectile, 0);
    }

    fn hasUniqueMod(m: *const sim.Unit, id: u8) bool {
        return m.pack_rank == .unique and sim.select.isHostileMonster(m) and std.mem.indexOfScalar(u8, &m.unique_mods, id) != null;
    }

    // One attack animation launches the whole volley. Keep each missile's
    // sealed damage, allegiance, collision rules and any shared hit delay.
    fn appendVolley(self: *GameInstance, ls: *LevelState, shooter: *const sim.Unit, data: sim.missile.MissileData, center: sim.Missile) bool {
        const triple = !data.no_multishot and data.vel > 0 and hasUniqueMod(shooter, Mod.multishot);
        ls.missiles.ensureUnusedCapacity(self.gpa, if (triple) 3 else 1) catch return false;
        var shot = center;
        if (triple and shot.next_delay > 0 and shot.release_group == 0) shot.release_group = self.allocGuid();
        shot.guid = self.allocGuid();
        ls.missiles.appendAssumeCapacity(shot);
        if (triple) {
            for ([_]i32{ -1, 1 }) |side| {
                var flank = shot;
                flank.guid = self.allocGuid();
                // Approximate a symmetric fan in velocity space so even
                // short-range and diagonal shots retain their speed.
                flank.reaim(shot.x + 4 * shot.vx - side * shot.vy, shot.y + 4 * shot.vy + side * shot.vx);
                ls.missiles.appendAssumeCapacity(flank);
            }
        }
        return true;
    }

    fn fireBasicShot(self: *GameInstance, ls: *LevelState, m: *sim.Unit, t: *sim.Unit) bool {
        const name = self.rangedAttackName(m);
        if (name.len == 0 or self.missile_data == null) return false;
        const data = self.missile_data.?.byName(name) orelse return false;
        if (data.vel <= 0 or data.collide_type == 0) return false;
        const reach = @min(MONSTER_CAST_RANGE, @divTrunc(data.vel * data.range, 16) + @max(1, data.size));
        const dx: i64 = m.x - t.x;
        const dy: i64 = m.y - t.y;
        if (dx * dx + dy * dy > reach * reach or !ls.hasLineOfSight(m.x, m.y, t.x, t.y)) return false;
        var flight = sim.missile.WeaponFlight{};
        if (!m.isPet()) {
            const tables = &self.mon_combat.?;
            const row = tables.combat(@intCast(m.class_id)) orelse return false;
            const diff: sim.Difficulty = @fromBackingInt(@intCast(@backingInt(self.difficulty)));
            const d = @backingInt(diff);
            var atk = sim.combat.monsterAttackFrom(m);
            if (row.secondary) {
                const scaled = tables.scaled(@intCast(m.class_id), m.level(), diff) orelse return false;
                atk.attack_rating = scaled.attack_rating_a2;
                atk.min_damage = scaled.a2_min;
                atk.max_damage = scaled.a2_max;
                atk = sim.combat.adjustMonsterAttack(m, atk);
            }
            atk.min_damage = @divTrunc(atk.min_damage * data.source_damage, 128) + data.min_damage;
            atk.max_damage = @divTrunc(atk.max_damage * data.source_damage, 128) + data.max_damage;
            atk.critical = row.critical;
            flight.attack = atk;
            flight.check_accuracy = data.to_hit;
            flight.knockback = m.get(.item_knockback) > 0 and self.combat_seed.pick(2) == 0;
            // A standalone bolt carries its own elemental base. Poison
            // stores a per-frame rate in 1/256 units, including fractions.
            if (self.missile_data.?.elementalDamage(name)) |elem| {
                if (elem.etype != .none and (elem.e_min > 0 or elem.e_max > 0)) {
                    const frames = if (elem.etype == .poison) @max(1, data.elem_len) else 1;
                    const low: i32 = @intCast((elem.min256(1) * frames) >> 8);
                    const high: i32 = @intCast((elem.max256(1) * frames) >> 8);
                    flight.element = elem.etype;
                    flight.duration = data.elem_len;
                    flight.elem_damage = low + @as(i32, @intCast(self.combat_seed.pick(@intCast(@max(0, high - low) + 1))));
                }
            }
            if (row.element != .none) {
                if (self.rollMonsterElement(m, row)) |amount| {
                    if (flight.element != row.element) flight.elem_damage = 0;
                    flight.element = row.element;
                    flight.elem_damage += amount;
                    flight.duration = row.elem_len[d];
                }
            }
        }
        if (flight.attack) |atk| {
            flight.ghostly_cold = self.ghostlyCold(m);
            flight.bonuses = self.rollBonuses(m);
            if (atk.max_damage <= 0 and flight.elem_damage <= 0 and flight.ghostly_cold <= 0) return false;
        }
        var shot = sim.Missile.launch(data, m, t, flight);
        shot.setAllegiance(m, t);
        return self.appendVolley(ls, m, data, shot);
    }

    fn knockPlayerBack(self: *GameInstance, ls: *LevelState, target: *sim.Unit, vx: i32, vy: i32) void {
        if (target.unit_type != .player or !target.isAlive() or (vx == 0 and vy == 0)) return;
        const x = target.x + std.math.sign(vx);
        const y = target.y + std.math.sign(vy);
        if (!ls.passable(x, y, PLAYER_MASK) or !ls.hasLineOfSight(target.x, target.y, x, y)) return;
        for (self.clients.items) |cl| {
            if (cl.player_guid == target.unit_id) {
                _ = ls.targets.remove(target.unit_id);
                self.repositionPlayer(ls, cl, target, x, y);
                return;
            }
        }
    }

    fn emitMonsterAttack(self: *GameInstance, ls: *LevelState, m: *sim.Unit, t: *sim.Unit, shot: bool) void {
        var action: u8 = 10;
        if (shot) {
            if (self.mon_combat) |*tables| {
                if (tables.combat(@intCast(m.class_id))) |row| {
                    if (row.secondary and row.projectile[0] != 0) action = 16;
                }
            }
        }
        self.emitMonsterAction(ls, m, t, action);
    }

    // 0x6C selects the animation, including its client-side cues.
    // 0x2C is an event dispatch, not a way to play a raw Sounds index.
    fn emitMonsterAction(self: *GameInstance, ls: *LevelState, m: *const sim.Unit, t: *const sim.Unit, action: u8) void {
        const guid = m.unit_id;
        var swing: [16]u8 = @splat(0);
        swing[0] = 0x6c;
        std.mem.writeInt(u32, swing[1..5], guid, .little);
        swing[5] = action;
        swing[6] = @backingInt(t.unit_type);
        std.mem.writeInt(u32, swing[7..11], t.unit_id, .little);
        std.mem.writeInt(u16, swing[12..14], clampU16(m.x), .little);
        std.mem.writeInt(u16, swing[14..16], clampU16(m.y), .little);
        for (self.clients.items) |viewer| {
            if (viewer.level_id == ls.level_id and viewer.known.contains(guid) and viewer.known.contains(t.unit_id)) {
                self.queueToClient(viewer, &swing);
            }
        }
    }

    // A blocked unit still matters to a pursuing monster, but cannot
    // monopolize the attention of a trap or be a second bolt target.
    fn visibleEnemy(ls: *LevelState, m: *const sim.Unit, exclude: ?*const sim.Unit, max_d2: i64) ?*sim.Unit {
        var units = ls.units.valueIterator();
        var best: ?*sim.Unit = null;
        var limit = max_d2;
        while (units.next()) |candidate| {
            if (candidate == exclude or !sim.select.isEnemyOfCaster(m, candidate)) continue;
            const d2 = sim.select.dist2(m.x, m.y, candidate.x, candidate.y);
            if (d2 > limit) continue;
            if (best) |prev| {
                if (d2 == limit and candidate.unit_id >= prev.unit_id) continue;
            }
            if (!ls.hasLineOfSight(m.x, m.y, candidate.x, candidate.y)) continue;
            limit = d2;
            best = candidate;
        }
        return best;
    }

    fn monsterTarget(ls: *LevelState, m: *const sim.Unit) ?*sim.Unit {
        var units = ls.units.valueIterator();
        var best: ?*sim.Unit = null;
        var range: i64 = std.math.maxInt(i64);
        while (units.next()) |target| {
            if (!sim.select.isEnemyOfCaster(m, target)) continue;
            const d = sim.select.dist2(m.x, m.y, target.x, target.y);
            if (d < range) {
                range = d;
                best = target;
            }
        }
        return best;
    }

    fn hireOwner(self: *GameInstance, m: *const sim.Unit) ?*Client {
        if (!m.isPet()) return null;
        for (self.clients.items) |c| {
            if (c.merc_alive and c.merc_guid == m.unit_id and c.player_guid == m.owner_id and c.merc_kind == m.class_id) return c;
        }
        return null;
    }

    fn hireBook(stats: online.HireStats) sim.skill.SkillBook {
        var book = sim.skill.SkillBook{};
        for (stats.skills) |ability| if (ability.id != 0) {
            book.set(ability.id, ability.rank);
        };
        return book;
    }

    fn nextJab(self: *GameInstance, c: *Client, ls: *LevelState) void {
        const jab = c.jab orelse return;
        const merc = ls.units.getPtr(c.merc_guid) orelse {
            c.jab = null;
            return;
        };
        const target = ls.units.getPtr(jab.target) orelse {
            c.jab = null;
            return;
        };
        if (!merc.isAlive() or self.hireOwner(merc) != c or self.tick_count < merc.stunned_until or
            self.tick_count < (ls.frozen.get(merc.unit_id) orelse 0) or !canStrike(ls, merc, target, AI_CONFIG.melee_range))
        {
            c.jab = null;
            return;
        }
        if (self.tick_count < jab.due) return;
        c.jab = null;
        const hit = sim.combat.resolveAttack(merc, target, &self.combat_seed, .{ .ed_percent = jab.ed, .bonus_ar = jab.ar });
        self.applyWeaponHit(ls, merc, target, hit, .{});
    }

    fn hireInterval(self: *GameInstance, ls: *LevelState, m: *const sim.Unit, base: u64, spell: bool) u64 {
        const bonus = std.math.clamp(m.get(if (spell) .item_fastercastrate else .item_fasterattackrate), 0, 1000);
        const rate: i64 = if (spell) 0 else m.get(.attackrate) + self.chillEffect(ls, m);
        const speed: u64 = @intCast(std.math.clamp(100 + rate + @divTrunc(120 * bonus, 120 + bonus), 15, 250));
        return @max(1, (base * 100 + speed - 1) / speed);
    }

    fn hireAction(self: *GameInstance, c: *Client, ls: *LevelState, m: *sim.Unit, t: *sim.Unit, close: bool) ?u16 {
        if (self.skills == null) return null;
        if (self.missile_data == null or !ls.hasLineOfSight(m.x, m.y, t.x, t.y)) return null;
        const stats = online.hireStats(c.hireProfile(), c.merc_level) orelse return null;
        var choices = stats.skills;
        var total: u32 = if (close or c.merc_kind == 271) stats.basic else 0;
        for (&choices) |*a| {
            switch (a.id) {
                10, 126, 139 => if (!close) {
                    a.weight = 0;
                },
                40, 8 => {
                    const target = if (a.id == 40) m else t;
                    if (ls.aura_debuffs.getPtr(target.unit_id)) |buffs| {
                        if (buffs.isActive(a.id)) a.weight = 0;
                    }
                },
                7, 11, 38, 41, 45, 47, 49, 55 => {},
                else => a.weight = 0,
            }
            total += a.weight;
        }
        if (total == 0) return null;
        var roll = self.combat_seed.pick(total);
        for (choices) |a| {
            if (roll < a.weight) return if (self.useHireSkill(c, ls, m, t, hireBook(stats), a.id)) a.id else null;
            roll -= a.weight;
        }
        return null;
    }

    fn useHireSkill(self: *GameInstance, c: *Client, ls: *LevelState, m: *sim.Unit, t: *sim.Unit, book: sim.skill.SkillBook, id: u16) bool {
        const sk = &self.skills.?;
        const rank = book.get(id);
        if (rank <= 0) return false;
        switch (id) {
            7, 11 => {
                const before = ls.missiles.items.len;
                self.launchBow(c, ls, m, t, .{ .ammo_slot = 0, .bolt = false }, id, .{}, false, book);
                return ls.missiles.items.len > before;
            },
            8, 40 => {
                const ctx = if (self.buff_ctx) |*ctx| ctx else return false;
                const radius = sk.evalCalc(book, 0, id, rank, "aurarangecalc");
                var units = ls.units.valueIterator();
                var applied = false;
                while (units.next()) |u| {
                    if (id == 40) {
                        if (u != m) continue;
                    } else if (!sim.select.isHostileMonster(u) or sim.select.dist2(m.x, m.y, u.x, u.y) > @as(i64, radius) * radius) continue;
                    const entry = ls.aura_debuffs.getOrPut(self.gpa, u.unit_id) catch continue;
                    if (!entry.found_existing) entry.value_ptr.* = .{};
                    entry.value_ptr.applySkill(u, sk, &ctx.isc, book, id, rank);
                    applied = applied or entry.value_ptr.isActive(id);
                }
                return applied;
            },
            10, 126, 139 => {
                const row = sk.rowById(id) orelse return false;
                const ar = (sk.table.getInt(i32, row, "ToHit") orelse 0) + (rank - 1) * (sk.table.getInt(i32, row, "LevToHit") orelse 0);
                const ed = sk.evalCalc(book, 0, id, rank, "calc1");
                const hit = sim.combat.resolveAttack(m, t, &self.combat_seed, .{ .ed_percent = ed, .bonus_ar = ar });
                self.applyWeaponHit(ls, m, t, hit, .{});
                if (!t.isAlive() or !m.isAlive()) return true;
                if (id == 10) {
                    c.jab = .{ .due = self.tick_count + self.strikeSpacing(ls, m), .target = t.unit_id, .ed = ed, .ar = ar };
                } else if (hit.hit and !hit.blocked and !t.quest_unique and !self.isBoss(t)) {
                    if (id == 139) {
                        const frames: u64 = @intCast(std.math.clamp(sk.param(id, 1) + (rank - 1) * sk.param(id, 2), 1, 250));
                        t.stunned_until = @max(t.stunned_until, self.tick_count + frames);
                    } else {
                        _ = self.advanceUnit(ls, t, t.unit_id, t.x + std.math.sign(t.x - m.x), t.y + std.math.sign(t.y - m.y), 1, false, 0);
                    }
                }
                return true;
            },
            else => return self.castMonsterSkill(ls, m, t, id, rank, book),
        }
    }

    // A chase stops short of its target. A retreat must actually increase
    // separation, even when the threat is already in melee range.
    fn retreatStep(self: *GameInstance, ls: *LevelState, m: *sim.Unit, from_x: i32, from_y: i32) bool {
        const x = m.x;
        const y = m.y;
        const mask = m.collision.path_mask;
        var best: i32 = -1;
        var goal: [2]i32 = undefined;
        ls.unsettle(m.unit_id);
        defer ls.settle(m.unit_id, m);
        // Rank by projection away from the threat. A perpendicular
        // sidestep also opens space when the direct exit is blocked.
        for ([_][2]i32{ .{ 1, 0 }, .{ -1, 0 }, .{ 0, 1 }, .{ 0, -1 }, .{ 1, 1 }, .{ 1, -1 }, .{ -1, 1 }, .{ -1, -1 } }) |dir| {
            const dx, const dy = dir;
            const diagonal = dx != 0 and dy != 0;
            const score = ((x - from_x) * dx + (y - from_y) * dy) * @as(i32, if (diagonal) 71 else 100);
            if (score <= best or !ls.passable(x + dx, y + dy, mask)) continue;
            if (diagonal and (!ls.passable(x + dx, y, mask) or !ls.passable(x, y + dy, mask))) continue;
            best = score;
            goal = .{ x + dx, y + dy };
        }
        if (best < 0) return false;
        m.x = goal[0];
        m.y = goal[1];
        self.recordStep(ls, m, m.unit_id, x, y, self.walkVelocity(m));
        return true;
    }

    fn aiThinkMonster(self: *GameInstance, ls: *LevelState, guid: u32) void {
        const m = ls.units.getPtr(guid) orelse return;
        if (m.unit_type != .monster or !m.isAlive()) return;
        const st = ls.ai.getPtr(guid) orelse return;
        if (ls.sleeping.contains(guid) or self.tick_count < st.walk_until) return;

        // A summoned PET (skeleton/golem/valkyrie) hunts the nearest HOSTILE monster; a hostile
        // monster goes after the nearest of {player, pet} — so it will engage minions between it and
        // the player rather than walk through them.
        // A FROZEN unit cannot act at all until it thaws.
        if (ls.frozen.get(guid)) |ff| {
            if (self.tick_count < ff) return;
            _ = ls.frozen.remove(guid);
        }

        const is_pet = m.isPet();
        if (m.raven_attacks == 0 or self.tick_count < m.stunned_until) return;
        const control = if (m.influence) |fx| fx.skill else 0;
        const taunted = control == 137 and m.conversion == null;
        if (control == 77 and m.conversion == null) {
            if (ls.units.getPtr(m.influence.?.caster)) |source| {
                const origin = m.influence.?.origin orelse [2]i32{ source.x, source.y };
                if (self.retreatStep(ls, m, origin[0], origin[1])) {
                    m.influence.?.retreat -= 1;
                    if (m.influence.?.retreat <= 0) ls.clearCurse(m);
                }
                return;
            }
        }
        const blind = if (ls.curses.getPtr(guid)) |list| (list.isActive(71) or list.isActive(264)) and self.canBlind(m) else false;
        var pace = AI_CONFIG;
        if (!is_pet) {
            if (self.mon_combat) |*tables| {
                if (tables.combat(@intCast(m.class_id))) |row| {
                    const delay = row.ai_delay[@intCast(@backingInt(self.difficulty))];
                    if (delay > 0) pace.attack_interval = @intCast(delay);
                    if (row.velocity > 0) pace.melee_range = 4;
                }
            }
        }

        const script = if (is_pet) sim.monai.Script.generic else self.aiScript(@intCast(m.class_id));
        const fixed = if (is_pet) ls.stationary.contains(guid) else script == .stationary;
        if (fixed and self.tick_count < st.next_attack_tick) return;
        const tgt = if (taunted)
            ls.units.getPtr(m.influence.?.caster)
        else if (fixed)
            visibleEnemy(ls, m, null, MONSTER_CAST_RANGE * MONSTER_CAST_RANGE)
        else
            monsterTarget(ls, m);
        const redirected = m.conversion != null or m.attacksBothSides() or (if (tgt) |t| t.attacksBothSides() and !is_pet else false);

        if (blind) {
            const enemy = tgt orelse return;
            const dx: i64 = m.x - enemy.x;
            const dy: i64 = m.y - enemy.y;
            if (dx * dx + dy * dy > pace.melee_range * pace.melee_range or !ls.hasLineOfSight(m.x, m.y, enemy.x, enemy.y)) return;
        }

        // A fixed attacker never falls through to pursuit or pet follow.
        if (fixed) {
            const t = tgt orelse return;
            if (blind) return;
            if (self.tryMonsterCast(ls, m, t)) {
                st.next_attack_tick = self.tick_count + pace.attack_interval;
            } else if (!is_pet and self.fireBasicShot(ls, m, t)) {
                st.next_attack_tick = self.tick_count + pace.attack_interval;
                self.emitMonsterAttack(ls, m, t, true);
            }
            return;
        }

        // A distant enemy must not prevent a mobile pet from following.
        if (is_pet) {
            const owner = ls.units.getPtr(m.owner_id) orelse return;
            if (!owner.isAlive()) return;
            if (!inRange(owner.x, owner.y, m.x, m.y)) {
                self.teleportMonsterNear(ls, m, guid, owner.x, owner.y);
                return;
            }
            const engaged = if (tgt) |t| blk: {
                const dx: i64 = t.x - m.x;
                const dy: i64 = t.y - m.y;
                break :blk dx * dx + dy * dy <= AI_CONFIG.aggro_radius * AI_CONFIG.aggro_radius;
            } else false;
            const dx = owner.x - m.x;
            const dy = owner.y - m.y;
            const leash = if (engaged) @divTrunc(VIEW_RADIUS, 2) else PET_FOLLOW_DIST;
            if (dx * dx + dy * dy > leash * leash) {
                _ = self.moveUnitToward(ls, m, guid, owner.x, owner.y, AI_CONFIG.monster_step, false);
                return;
            }
            if (!engaged) return;
        }

        if (!is_pet and !blind and !taunted and !redirected) {
            if (tgt) |enemy| {
                if (self.tryUniqueEscape(ls, m, enemy, st)) return;
            }
        }

        // Per-monster AI-script behavior (MonStats.AI) — faithful ports (sim.monai) layered ahead of
        // the generic loop. They add what the baseline lacks: the Fallen scatter, the shaman's revive.
        if (!is_pet and !blind and !taunted and !redirected) switch (script) {
            .fallen => {
                // AI_Function1_Fallen: flee from a fellow's corpse — run directly away from the player.
                if (sim.monai.fallenShouldFlee(self.monsterCorpseWithin(ls, m.x, m.y, sim.monai.FALLEN_CORPSE_FLEE_RANGE))) {
                    var pit = ls.units.valueIterator();
                    if (sim.select.nearestMatching(&pit, m.x, m.y, sim.select.isLivePlayer)) |p| {
                        if (self.retreatStep(ls, m, p.x, p.y)) return;
                    }
                }
            },
            .fallen_shaman => {
                if (self.tick_count < st.next_attack_tick) return;
                const cls: i32 = @intCast(m.class_id);
                const d2 = if (tgt) |t| sim.select.dist2(m.x, m.y, t.x, t.y) else std.math.maxInt(i64);
                const nearby = d2 <= pace.aggro_radius * pace.aggro_radius;
                const body = self.revivalTarget(ls, guid, m.x, m.y, self.aip(cls, 4), true);
                if (!nearby and body == null) return;
                const visible = nearby and ls.hasLineOfSight(m.x, m.y, tgt.?.x, tgt.?.y);
                const close = visible and d2 <= pace.melee_range * pace.melee_range;
                const reach = self.aip(cls, 5);
                const limit = @min(MONSTER_CAST_RANGE * MONSTER_CAST_RANGE, @as(i64, reach) * reach - 1);
                const alternate = if (reach > 0 and d2 <= limit) visibleEnemy(ls, m, tgt, limit) else null;
                const dist: i32 = if (visible) @intCast(std.math.sqrt(@as(u64, @intCast(d2)))) else 0;
                // Keep the summon roll in sequence. The pack comes from level
                // generation and a successful roll alone cannot create a new pack.
                const plan = sim.monai.decideFallenShaman(&self.combat_seed, close, visible, dist, self.aip(cls, 1), self.aip(cls, 2), self.aip(cls, 3), reach, body != null, body != null, alternate != null);
                if (plan.revive) {
                    // A successful raise can invalidate st, m and tgt.
                    st.next_attack_tick = self.tick_count + pace.attack_interval;
                    _ = self.raiseMonster(ls, guid, ls.level_id, body.?, true);
                    return;
                }
                if (!nearby) {
                    st.next_attack_tick = self.tick_count + pace.attack_interval;
                    return;
                }
                const t = tgt.?;
                if (plan.flee and self.retreatStep(ls, m, t.x, t.y)) return;
                const bolt_target = if (plan.use_alternate) alternate.? else t;
                if ((plan.cast_bolt or plan.flee) and self.tryMonsterCast(ls, m, bolt_target)) {
                    st.next_attack_tick = self.tick_count + pace.attack_interval;
                    return;
                }
                if (!visible or (plan.approach and !close)) {
                    _ = self.moveUnitToward(ls, m, guid, t.x, t.y, pace.monster_step, false);
                    return;
                }
                if (!close) {
                    st.next_attack_tick = self.tick_count + pace.attack_interval;
                    return;
                }
                // A cornered shaman with no usable spell can still fight.
            },
            .raiser => {
                // Greater Mummies can raise lesser undead. Reacquire the AI
                // state after spawning, since the map may have grown.
                const cls: i32 = @intCast(m.class_id);
                if (self.tick_count >= st.next_attack_tick and self.reviveNearbyCorpse(ls, guid, m.x, m.y, ls.level_id, self.aip(cls, 3), self.aip(cls, 3), false)) {
                    ls.ai.getPtr(guid).?.next_attack_tick = self.tick_count + pace.attack_interval;
                    return;
                }
            },
            .spawner => {
                // AI_Function1_SandMaggot(Queen): lay a larva/egg of its spawn class up to the aip1 cap.
                // A spawn reallocates ls.units (dangling m/tgt), so end the turn there; at cap it falls
                // through to the generic loop and keeps fighting.
                if (self.spawnerEmit(ls, m.x, m.y, @intCast(m.class_id), ls.level_id) != 0) return;
            },
            .ranged_kite => {
                // Skittish ranged (QuillRat family / SkeletonBow): once the target closes inside the
                // standoff it back-pedals to reopen the gap and looses a shot, rather than meleeing;
                // at range it falls through to the generic approach+cast loop. moveUnitToward/cast
                // don't reallocate ls.units, so `m` stays valid across the step.
                if (tgt) |t| {
                    const dx = t.x - m.x;
                    const dy = t.y - m.y;
                    if (!st.close_after_retreat and sim.monai.kiteBackpedals(dx * dx + dy * dy, RANGED_KITE_STANDOFF)) {
                        // A cornered archer with no available projectile
                        // must still reach the normal attack decision.
                        if (self.tick_count < st.next_attack_tick) return;
                        if (ls.hasLineOfSight(m.x, m.y, t.x, t.y)) {
                            _ = self.advanceUnit(ls, m, guid, m.x - dx, m.y - dy, AI_CONFIG.monster_step, false, 0);
                            if (st.walk_until > self.tick_count) {
                                st.close_after_retreat = true;
                                return;
                            }
                            if (self.rangedAttackName(m).len == 0 and self.tryMonsterCast(ls, m, t)) {
                                st.next_attack_tick = self.tick_count + pace.attack_interval;
                                return;
                            }
                            // Do not immediately undo a retreat. On the
                            // next decision, close for a normal attack.
                            if (self.rangedAttackName(m).len == 0 and ls.moved.contains(guid)) {
                                st.close_after_retreat = true;
                                st.next_attack_tick = self.tick_count + pace.attack_interval;
                                return;
                            }
                        }
                    }
                }
            },
            .stationary => unreachable, // handled before pursuit
            .passive => return, // town / neutral NPC — no combat AI
            .boss_teleport => {
                if (tgt) |t| {
                    const dx = t.x - m.x;
                    const dy = t.y - m.y;
                    // Baal drives every think off the binary's weighted action table (clone / blink /
                    // cast / idle); the other blink bosses (Mephisto + the Uber pair) keep the simple
                    // out-of-range blink. Either path that acts ends the turn.
                    if (self.isBaalCrab(m)) {
                        if (self.baalWeightedAct(ls, m, guid, t, dx * dx + dy * dy)) return;
                    } else {
                        const ready = self.tick_count >= (ls.boss_teleport_cd.get(guid) orelse 0);
                        if (sim.monai.bossBlinks(dx * dx + dy * dy, BOSS_TELEPORT_RANGE, ready)) {
                            self.teleportMonsterNear(ls, m, guid, t.x, t.y);
                            ls.boss_teleport_cd.put(self.gpa, guid, self.tick_count + BOSS_TELEPORT_CD) catch {};
                            _ = self.tryMonsterCast(ls, m, t);
                            return;
                        }
                    }
                }
            },
            .aura_chill => {
                // Duriel Holy Freeze: stamp a chill on every enemy within aura range this think, then
                // fight through the generic loop. Only the `chilled` map is touched, so m/tgt stay valid.
                var ait = ls.units.iterator();
                while (ait.next()) |e| {
                    if (!sim.select.isMonsterEnemy(e.value_ptr)) continue;
                    const dx: i64 = e.value_ptr.x - m.x;
                    const dy: i64 = e.value_ptr.y - m.y;
                    if (sim.monai.withinRadius(dx * dx + dy * dy, AURA_CHILL_RANGE)) {
                        const until = self.tick_count + AURA_CHILL_FRAMES;
                        if (until > (ls.chilled.get(e.key_ptr.*) orelse 0)) ls.chilled.put(self.gpa, e.key_ptr.*, until) catch {};
                    }
                }
            },
            .burrower => {
                // SandRaider emerge-ambush: submerged = invulnerable + untargetable and idle until the
                // dive timer lapses, then surface next to the target and strike; surfaced, it fights via
                // the generic loop and re-dives after BURROW_SURFACE_FRAMES.
                const phase_end = ls.burrow_until.get(guid) orelse 0;
                switch (sim.monai.burrowDecide(m.submerged, self.tick_count, phase_end, tgt != null)) {
                    .stay_submerged => return, // underground, invulnerable, no action
                    .surface_and_strike => {
                        m.submerged = false;
                        if (tgt) |t| {
                            self.teleportMonsterNear(ls, m, guid, t.x, t.y);
                            _ = self.tryMonsterCast(ls, m, t);
                        }
                        ls.burrow_until.put(self.gpa, guid, self.tick_count + BURROW_SURFACE_FRAMES) catch {};
                        return;
                    },
                    .dive => {
                        m.submerged = true;
                        const dur: u64 = @intCast(@max(20, self.aip(@intCast(m.class_id), 5))); // aip5 burrow duration
                        ls.burrow_until.put(self.gpa, guid, self.tick_count + dur) catch {};
                        return;
                    },
                    .fight => {}, // fall through to the generic loop while surfaced
                }
            },
            .coward => {
                // Vampire / Panther Woman: run from the target while badly wounded, else fight normally.
                if (sim.monai.cowardFlees(m.life(), m.get(.maxhp), tgt != null, COWARD_HP_PCT)) {
                    const t = tgt.?;
                    if (self.retreatStep(ls, m, t.x, t.y)) return;
                }
            },
            .ally_support => {
                // Overseer / ZakarumPriest / OblivionKnight / HighPriest: mend a wounded ally each
                // think, then fight through the generic loop. Only stat values change (m/tgt valid).
                self.supportHealAlly(ls, guid, m.x, m.y);
            },
            .nihlathak => {
                // AI_Function1_Nihlathak @0x5ee5d0 step 3: detonate a nearby monster corpse (Skill3 /
                // srvdofunc 127) at his enemies, gated by roll < aip3. A corpse-explode consumes the
                // corpse (ls.units mutated -> end the turn). Otherwise he mends a wounded ally like the
                // other supporters, then drops to the generic cast/melee loop.
                if (self.nihlathakCorpseExplode(ls, m)) return;
                self.supportHealAlly(ls, guid, m.x, m.y);
            },
            .suicide_rush => {
                // Charge the target; detonate on contact (damages the blast area, then dies).
                if (tgt) |t| {
                    const dx = t.x - m.x;
                    const dy = t.y - m.y;
                    if (ls.hasLineOfSight(m.x, m.y, t.x, t.y) and sim.monai.suicideDetonates(dx * dx + dy * dy, SUICIDE_DETONATE_RANGE)) {
                        self.suicideDetonate(ls, m);
                    } else {
                        _ = self.advanceUnit(ls, m, guid, t.x, t.y, AI_CONFIG.monster_step, false, SUICIDE_DETONATE_RANGE - 1);
                    }
                    return;
                }
            },
            .generic => {},
        };

        // At melee range on opposite sides of a wall, route to the
        // target before committing to an attack or spending its cooldown.
        if (tgt) |t| {
            if (@abs(t.x - m.x) <= pace.melee_range and @abs(t.y - m.y) <= pace.melee_range and !ls.hasLineOfSight(m.x, m.y, t.x, t.y)) {
                _ = self.moveUnitToward(ls, m, guid, t.x, t.y, AI_CONFIG.monster_step, false);
                return;
            }
        }
        const hire = self.hireOwner(m);
        var config = pace;
        if (tgt) |t| {
            const dx: i64 = t.x - m.x;
            const dy: i64 = t.y - m.y;
            const d2 = dx * dx + dy * dy;
            if (!taunted and d2 > pace.melee_range * pace.melee_range and d2 <= MONSTER_CAST_RANGE * MONSTER_CAST_RANGE and ls.hasLineOfSight(m.x, m.y, t.x, t.y)) {
                if ((hire != null and hire.?.merc_kind == 359) or self.rangedAttackName(m).len != 0 or (self.skills != null and self.monsterCaster(@intCast(m.class_id)).nextCastSlot(&self.skills.?, 0) != null)) config.melee_range = MONSTER_CAST_RANGE;
            }
        }
        switch (sim.ai.decideMonster(m, tgt, config, self.tick_count, st)) {
            .idle => {},
            .approach => |a| _ = self.moveUnitToward(ls, m, guid, a.tx, a.ty, AI_CONFIG.monster_step, false),
            .attack => if (tgt) |t| {
                st.close_after_retreat = false;
                if (hire) |c| {
                    const skill = if (blind) null else self.hireAction(c, ls, m, t, sim.select.dist2(m.x, m.y, t.x, t.y) <= pace.melee_range * pace.melee_range);
                    if (skill) |id| {
                        const spell = id == 8 or c.merc_kind == 359;
                        st.next_attack_tick = self.tick_count + self.hireInterval(ls, m, pace.attack_interval, spell);
                        if (c.jab) |jab| st.next_attack_tick = @max(st.next_attack_tick, jab.due + 1);
                        self.emitMonsterAttack(ls, m, t, m.class_id == 271);
                        return;
                    }
                }
                const shot = !blind and !taunted and self.fireBasicShot(ls, m, t);
                const launched = shot or (!blind and !taunted and self.tryMonsterCast(ls, m, t));
                const casting = launched and !shot;
                const chill = if (casting) 0 else self.chillEffect(ls, m);
                const speed = if (casting) m.get(.item_fastercastrate) else m.get(.item_fasterattackrate) + m.get(.attackrate) + chill;
                if (hire != null) {
                    st.next_attack_tick = self.tick_count + self.hireInterval(ls, m, pace.attack_interval, launched and !shot);
                } else if (speed != 0 and (!is_pet or chill != 0)) {
                    const scale: u64 = @intCast(std.math.clamp(100 + speed, 15, 1000));
                    st.next_attack_tick = self.tick_count + @max(1, (pace.attack_interval * 100 + scale / 2) / scale);
                }
                if (!launched and config.melee_range > pace.melee_range) {
                    _ = self.moveUnitToward(ls, m, guid, t.x, t.y, AI_CONFIG.monster_step, false);
                    return;
                }
                if (shot or !launched) self.emitMonsterAttack(ls, m, t, shot);
                if (launched) return;
                if (is_pet) {
                    if (m.raven_attacks) |*remaining| {
                        if (remaining.* <= 0) return;
                        remaining.* -= 1;
                    }
                    const r = sim.combat.resolveAttack(m, t, &self.combat_seed, .{});
                    self.applyWeaponHit(ls, m, t, r, .{});
                } else {
                    var atk = sim.combat.monsterAttackFrom(m);
                    if (self.mon_combat) |*tables| {
                        if (tables.combat(@intCast(m.class_id))) |row| atk.critical = row.critical;
                    }
                    const res = sim.combat.resolveMonsterAttack(atk, t, &self.combat_seed, self.blockFactor(t));
                    if (res.hit and !res.blocked and self.monsterMelee(ls, m, t, res.raw_damage256, res.monster_critical)) {
                        if (t.unit_type == .player and self.combat_seed.pick(10) == 0) {
                            for (self.clients.items) |victim| {
                                if (victim.player_guid != t.unit_id) continue;
                                self.wearArmor(victim, t);
                                break;
                            }
                        }
                    }
                }
            },
        }
    }

    /// Attack range for a visible ranged target in world subtiles.
    const MONSTER_CAST_RANGE: i32 = 24;

    /// Splash radius (subtiles) for a monster's direct-AoE cast (its direct spell) — it hits
    /// every player + pet within this of the target, not only the primary target. Documented footprint.
    const MONSTER_AOE_RADIUS: i32 = 6;

    /// A pet farther than this (subtiles) from its owner, with no enemy to fight, walks back toward it.
    const PET_FOLLOW_DIST: i32 = 6;

    /// Standoff distance (subtiles) a skittish-ranged monster (QuillRat family / SkeletonBow) tries to
    /// keep: inside this it back-pedals and shoots instead of meleeing. The binary uses per-AI hardcoded
    /// gates (SkeletonBow's 20-tile check, QuillRat's aip1 range) — this is a documented single footprint
    /// standing in for those; the ranged SHOT itself routes through the monster's real MonStats skill.
    const RANGED_KITE_STANDOFF: i32 = 10;

    /// A teleporting boss (Mephisto / Baal) blinks to the target when it is farther than this (subtiles).
    /// Mephisto's gate is dist>30 or target-behind-wall; Baal blinks ~25 units — this single reach stands
    /// in for those (the exact per-boss trigger + Skill6/Skill5 teleport-skill is documented in monai).
    const BOSS_TELEPORT_RANGE: i32 = 26;
    /// Frames between boss teleports so the blink is periodic, not every think.
    const BOSS_TELEPORT_CD: u64 = 40;
    /// Where a blinking boss lands relative to the target — this many subtiles off, on the boss's side.
    const BOSS_TELEPORT_LANDING: i32 = 4;

    /// Reach (subtiles) of Duriel's Holy-Freeze chilling aura and how long (frames) a chill lingers once
    /// out of range. The exact Holy Freeze radius lives in Skills.txt aurarange; this is a documented
    /// footprint. A chilled unit moves at half step (the graded slow the host models for the aura).
    const AURA_CHILL_RANGE: i32 = 12;
    const AURA_CHILL_FRAMES: u64 = 25;

    /// SandRaider burrow cadence (frames): how long it stays SURFACED and fighting before diving again.
    /// The submerged duration itself is the monster's aip5 (RE'd burrow duration); this is the surface
    /// window between dives (a documented footprint — the DT1 burrow/emerge animation timing isn't a
    /// clean table value on the server).
    const BURROW_SURFACE_FRAMES: u64 = 60;

    /// A `coward` monster (Vampire / Panther Woman) flees while its life is under this percent.
    const COWARD_HP_PCT: i32 = 33;
    /// Reach (subtiles) of an `ally_support` monster's heal, and how much of a wounded ally's max life it
    /// restores per think (a gradual heal aura — the exact per-skill heal lives in Skills.txt hpadd).
    const ALLY_SUPPORT_RANGE: i32 = 16;
    const ALLY_HEAL_DIV: i32 = 32;
    /// Reach (subtiles) within which Nihlathak looks for a corpse to detonate. Mirrors the codebase's
    /// player-CE corpse-search distance (SKILLS_FindNearbyCorpse uses the skill's own range on the
    /// engine; 16 is the established host value used for player Corpse Explosion / Revive).
    const NIH_CORPSE_RANGE: i32 = 16;

    /// A `suicide_rush` monster detonates when the target is within this many subtiles, dealing its melee
    /// damage to everything inside SUICIDE_BLAST_RADIUS and dying. Documented footprints (the real blast
    /// is the death-burst skill 0's radius); the damage itself is the monster's own A1 range.
    const SUICIDE_DETONATE_RANGE: i32 = 3;
    const SUICIDE_BLAST_RADIUS: i32 = 5;

    fn relocateMonster(self: *GameInstance, ls: *LevelState, m: *sim.Unit, x: i32, y: i32) void {
        const guid = m.unit_id;
        _ = ls.targets.remove(guid);
        m.x = x;
        m.y = y;
        ls.settle(guid, m);
        if (ls.ai.getPtr(guid)) |state| state.last_teleport = self.tick_count;
        ls.moved.put(self.gpa, guid, {}) catch {};
    }

    // A close ranged attacker can escape even at full life. A wounded
    // leader can escape regardless of attack type. Test once per second
    // at most, without delaying its normal attacks on a failed attempt.
    fn tryUniqueEscape(self: *GameInstance, ls: *LevelState, m: *sim.Unit, enemy: *const sim.Unit, state: *MonsterAI) bool {
        if (!hasUniqueMod(m, Mod.teleport) or self.tick_count < state.next_escape_check or self.tick_count < state.next_attack_tick) return false;
        const lv = ls.level orelse return false;
        const tables = if (self.mon_combat) |*t| t else return false;
        const row = tables.combat(@intCast(m.class_id)) orelse return false;
        if (!row.can_teleport or row.velocity <= 0) return false;
        const hurt = @as(i64, m.life()) * 10 < @as(i64, m.get(.maxhp)) * 3;
        const distance = sim.select.dist2(m.x, m.y, enemy.x, enemy.y);
        if (!hurt and !(row.ranged and distance <= 16)) return false;
        if (distance > MONSTER_CAST_RANGE * MONSTER_CAST_RANGE or !ls.hasLineOfSight(m.x, m.y, enemy.x, enemy.y)) return false;
        state.next_escape_check = self.tick_count + 25;
        if (self.combat_seed.pick(100) >= 50) return false;
        const mask = MONSTER_MASK | pf.Colbit.monster | pf.Colbit.player | m.collision.path_mask;
        const size = switch (m.collision.stamp) {
            .shape => |shape| shape.footprint(),
            .width => |width| width,
            .box => return false,
        };
        const start = self.combat_seed.pick(64);
        for (0..16) |i| {
            const direction = sim.skill.ringDir(start + 4 * i);
            const x = m.x + @divTrunc(direction[0], 4);
            const y = m.y + @divTrunc(direction[1], 4);
            const after = sim.select.dist2(x, y, enemy.x, enemy.y);
            if (after <= distance or after > MONSTER_CAST_RANGE * MONSTER_CAST_RANGE) continue;
            const at = lv.fromWorld(.{ .x = x, .y = y });
            if (lv.blockedAt(at, if (size == .none) .point else size, mask) != 0 or !ls.hasLineOfSight(m.x, m.y, x, y)) continue;
            self.relocateMonster(ls, m, x, y);
            state.walk_until = self.tick_count + 8;
            state.next_attack_tick = state.walk_until;
            if (hurt and self.tick_count >= m.heal_blocked_until and m.wound == null and !ls.poison_dots.contains(m.unit_id) and self.combat_seed.pick(2) == 0) {
                m.setLife(m.life() + @max(1, @divTrunc(m.get(.maxhp), 10)));
            }
            return true;
        }
        return false;
    }

    /// Blink `u` next to (tx,ty): an instant reposition landing BOSS_TELEPORT_LANDING subtiles from the
    /// target on the boss's current side, snapped to a walkable cell when the path grid knows one. Marks
    /// the unit moved so the new position is broadcast. No ls.units realloc — `u` stays valid.
    fn teleportMonsterNear(self: *GameInstance, ls: *LevelState, u: *sim.Unit, guid: u32, tx: i32, ty: i32) void {
        var dx = u.x - tx;
        const dy = u.y - ty;
        if (dx == 0 and dy == 0) dx = 1;
        const mag: f32 = @sqrt(@as(f32, @floatFromInt(dx * dx + dy * dy)));
        const scale: f32 = @as(f32, @floatFromInt(BOSS_TELEPORT_LANDING)) / @max(1.0, mag);
        var lx = tx + @as(i32, @intFromFloat(@as(f32, @floatFromInt(dx)) * scale));
        var ly = ty + @as(i32, @intFromFloat(@as(f32, @floatFromInt(dy)) * scale));
        // Never overlap the target when every landing cell is blocked.
        if (ls.level != null and !ls.passable(lx, ly, MONSTER_MASK)) {
            if (ls.freeNear(lx, ly, MONSTER_MASK, BOSS_TELEPORT_LANDING)) |free| {
                lx = free.x;
                ly = free.y;
            } else {
                return;
            }
        }
        std.debug.assert(guid == u.unit_id);
        self.relocateMonster(ls, u, lx, ly);
    }

    /// Footprint radius (subtiles) of a persistent ground effect (Fire Wall / Blaze). The
    /// exact per-effect collision width isn't a clean table value (it emerges from the segment/shard
    /// collision registration); this is a documented modest footprint — the ONLY estimated value in the
    /// ground-effect port (its damage, duration and per-frame cadence are all RE'd from the recon/data).
    const GROUND_EFFECT_RADIUS: i32 = 8;

    /// Perpendicular step (subtiles) between adjacent arrows of a missile fan (Multiple Shot / Teeth).
    /// The exact engine spread lives in SKILLS_NormalizeDirectionPerp geometry, not a column — this is a
    /// documented approximation; the projectile COUNT (calc1) is faithful.
    // Keep the inner pair of an even fan within one collision cell of the aim point.
    const MISSILE_FAN_SPACING: i32 = 2;

    /// If monster `m` has a castable damaging skill (from its MonStats Skill1..8) and `t` is within
    /// cast range, cast it through the generic lib path and apply the outcome — spawn its missile
    /// (Vampire fireball, shaman bolt) or apply its direct-elemental hit (Will-o-Wisp Chain Lightning).
    /// Returns true when a cast happened so the caller skips the melee swing.
    fn monsterSpell(m: *const sim.Unit, cast: sim.spell.Cast) sim.spell.Cast {
        var result = cast;
        if (cast.dmg.etype == .fire) result.mastery_percent += m.get(.passive_fire_mastery);
        return result;
    }

    fn monsterCurse(self: *GameInstance, ls: *LevelState, target: *const sim.Unit, id: u16, rank: i32) bool {
        const sk = &self.skills.?;
        const ctx = if (self.buff_ctx) |*b| b else return false;
        const radius: i64 = sk.evalCalc(.{}, 0, id, rank, "aurarangecalc");
        const frames = sim.buff.buffDuration(sk, .{}, id, rank);
        if (frames <= 0) return false;
        var victims = ls.units.valueIterator();
        var applied = false;
        while (victims.next()) |u| {
            if (!sim.select.isMonsterEnemy(u)) continue;
            const blood = u.unit_type == .player and u.get(.maxmana) > 0 and u.get(.maxmana) >= u.get(.maxhp);
            if ((id == 310 and !blood) or (id == 309 and blood)) continue;
            const dx: i64 = u.x - target.x;
            const dy: i64 = u.y - target.y;
            if (dx * dx + dy * dy > radius * radius) continue;
            const duration = sim.combat.applyPercent(frames, 100 - std.math.clamp(u.get(.curse_resistance), 0, 100), 100);
            if (duration <= 0) continue;
            const entry = ls.curses.getOrPut(self.gpa, u.unit_id) catch continue;
            if (!entry.found_existing) entry.value_ptr.* = .{};
            if (entry.value_ptr.isActive(id)) continue;
            for (self.clients.items) |owner| {
                if (owner.player_guid == u.unit_id) self.clearShrine(owner, u);
            }
            entry.value_ptr.clearAll(u);
            entry.value_ptr.apply(u, sk, &ctx.isc, id, rank, duration);
            applied = true;
        }
        return applied;
    }

    fn tryMonsterCast(self: *GameInstance, ls: *LevelState, m: *sim.Unit, t: *sim.Unit) bool {
        if (self.skills == null or self.missile_data == null) return false;
        const mc = self.monsterCaster(@intCast(@max(0, m.class_id)));
        // Rotate through the monster's damaging skills: multi-skill casters (act bosses, Succubus, ...)
        // cycle Skill1..N across casts instead of spamming the first. Single-skill monsters are unaffected.
        const rot = ls.cast_rotation.get(m.unit_id) orelse 0;
        const slot = mc.nextCastSlot(&self.skills.?, rot) orelse return false;
        const cast_id = mc.ids[slot];
        const lvl = mc.levels[slot];
        const dx = t.x - m.x;
        const dy = t.y - m.y;
        if (dx * dx + dy * dy > MONSTER_CAST_RANGE * MONSTER_CAST_RANGE or !ls.hasLineOfSight(m.x, m.y, t.x, t.y)) return false;
        // Committed to a cast this tick — advance the rotation so the next cast picks the next skill.
        ls.cast_rotation.put(self.gpa, m.unit_id, (slot + 1) % mc.count) catch {};

        if (!self.castMonsterSkill(ls, m, t, cast_id, lvl, mc.book)) return false;
        self.emitMonsterAction(ls, m, t, mc.actions[slot]);
        return true;
    }

    fn launchFan(self: *GameInstance, ls: *LevelState, shooter: *const sim.Unit, target: ?*const sim.Unit, sm: @FieldType(sim.effect.Effect, "spawn_missiles"), book: sim.skill.SkillBook, cast: sim.spell.Cast) bool {
        const sk = &self.skills.?;
        const md = &self.missile_data.?;
        const data = md.byName(sk.byId(sm.skill_id).?.serverMissile()) orelse return false;
        const hostile = shooter.unit_type == .monster and !shooter.isPet();
        var fan: [24]sim.Missile = undefined;
        const n = sim.skill.castSpreadMissiles(sk, md, shooter.unit_id, sm.skill_id, sm.x, sm.y, sm.tx, sm.ty, @min(sm.count, fan.len), MISSILE_FAN_SPACING, cast, &fan);
        const group = if (data.next_delay > 0) self.allocGuid() else 0;
        const before = ls.missiles.items.len;
        for (fan[0..n]) |*bolt| {
            if (bolt.elem_cast != null) {
                if (!self.spellFlight(ls, bolt, data, hostile, sm.skill_id, book)) continue;
                bolt.release_group = group;
            }
            if (target) |t| bolt.setAllegiance(shooter, t);
            if (sm.homing) bolt.homing = true;
            bolt.weapon = shooter.weapon;
            if (!self.appendVolley(ls, shooter, data, bolt.*)) break;
        }
        return ls.missiles.items.len != before;
    }

    fn castMonsterSkill(self: *GameInstance, ls: *LevelState, m: *sim.Unit, t: *sim.Unit, cast_id: u16, lvl: i32, book: sim.skill.SkillBook) bool {
        // A monster's DIRECT-AoE cast (direct spell — EType, no missile) splashes onto every
        // player + pet within MONSTER_AOE_RADIUS of the target, re-resolving the element per victim — not
        // just the primary target. (Missile / single-hit casts fall through to cast below.)
        if (self.skills.?.byId(cast_id)) |csd| {
            if (csd.doFunc() == .charged_bolt) {
                const sk = &self.skills.?;
                var effects: [4]sim.effect.Effect = undefined;
                for (sim.skill.resolve(sk, book, cast_id, m.x, m.y, t.x, t.y, t.unit_id, &effects)) |effect| {
                    if (effect != .spawn_missiles or effect.spawn_missiles.kind != .spread) continue;
                    var storage: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
                    const damage = monsterSpell(m, sim.skill.castElemental(sk, book, cast_id, lvl, &storage));
                    return self.launchFan(ls, m, t, effect.spawn_missiles, book, damage);
                }
                return false;
            }
            if (cast_id == 56 or cast_id == 59 or cast_id == 171 or cast_id == 205 or cast_id == 213)
                return self.fallingSpell(ls, m, t, t.x, t.y, cast_id, lvl, book);
            if (csd.doFunc() == .cast_curse_aoe) {
                if (m.isPet() or !sim.select.isMonsterEnemy(t)) return false;
                return self.monsterCurse(ls, t, cast_id, @max(1, lvl));
            }
            if (csd.doFunc() == .nova_frost_nova and csd.dmg.etype != .none)
                return self.launchWave(ls, m, t, cast_id, lvl, book, 64) != null;
            if (csd.doFunc() == .fire_missile_ring_on_target)
                return self.launchWave(ls, m, t, cast_id, lvl, book, 8) != null;
            // Stationary poison clouds retain their timed overlap behavior.
            if (csd.doFunc() == .fire_missile_ring8_dir) {
                var syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
                const cst = monsterSpell(m, sim.skill.castElemental(&self.skills.?, book, cast_id, lvl, &syn));
                var ring: [8]sim.Missile = undefined;
                const n = sim.skill.castRadialMissiles(&self.skills.?, &self.missile_data.?, if (m.isPet()) m.owner_id else m.unit_id, cast_id, m.x, m.y, 8, cst, &ring);
                for (ring[0..n]) |rm| {
                    var x = rm;
                    x.setAllegiance(m, t);
                    x.guid = self.allocGuid();
                    ls.missiles.append(self.gpa, x) catch {};
                }
                return n != 0;
            }
            if (csd.kind() == .direct) {
                var tgts: std.ArrayListUnmanaged(*sim.Unit) = .empty;
                defer tgts.deinit(self.gpa);
                var it = ls.units.valueIterator();
                while (it.next()) |u| {
                    if (sim.select.isEnemyOfCaster(m, u)) tgts.append(self.gpa, u) catch {};
                }
                var area_syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
                const area = monsterSpell(m, sim.skill.castElemental(&self.skills.?, book, cast_id, lvl, &area_syn));
                _ = sim.skill.applyAreaOwned(area, t.x, t.y, MONSTER_AOE_RADIUS, tgts.items, &self.combat_seed, if (m.isPet()) m.owner_id else m.attackOwner(), .{ .gpa = self.gpa, .dots = &ls.poison_dots });
                return true;
            }
        }

        var syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
        const cast = monsterSpell(m, sim.skill.castElemental(&self.skills.?, book, cast_id, lvl, &syn));
        const out = sim.skill.cast(&self.skills.?, &self.missile_data.?, m, cast_id, .{ .unit = t }, cast);
        if (out != .missile) return false;
        var bolt = out.missile;
        bolt.setAllegiance(m, t);
        if (m.isPet() and self.hireOwner(m) == null) bolt.owner_id = m.owner_id;
        if (self.missile_data.?.byId(bolt.id)) |md| {
            if (md.srv_do_func == 15 and !self.configureOrb(&bolt, md, cast_id, !m.isPet())) return false;
            if (md.vel > 1 and md.collide_type != 0 and (md.srv_do_func == 1 or (md.collide_kill and !md.pierce))) {
                if (!self.spellFlight(ls, &bolt, md, !m.isPet(), cast_id, book)) return false;
            }
            return self.appendVolley(ls, m, md, bolt);
        }
        return false;
    }

    /// Tick every active poison DoT one frame across all levels: deal its `per_frame` to the poisoned
    /// unit's life and count it down; drop the entry when it runs out (or its unit is gone/dead). A
    /// monster CAN die from poison here (life floored at 0 → normal death cleanup collects it).
    fn tickPoison(self: *GameInstance) void {
        var lit = self.levels.valueIterator();
        while (lit.next()) |lp| lp.*.tickPoison();
    }

    /// Bit in Skills.txt `aurafilter` marking an aura that targets the caster's OWN side (self / party
    /// / pets) rather than enemies. Empirically set on every ally paladin aura (Might / Concentration /
    /// Fanaticism / Defiance / Blessed Aim / Prayer / Thorns / Vigor, all `aurafilter`=73731) and clear
    /// on the enemy auras (Conviction / Holy Fire / Holy Freeze / Sanctuary). Ally auras apply to nearby living party members.
    const AURA_TARGETS_OWN_SIDE: i32 = 0x10000;

    /// Pulse every active ground effect one frame: deal its skill's staged elemental damage to hostile
    /// monsters within radius of its centre (castDirectAreaElemental, replicating the engine's per-frame
    /// hit) and reap it once past end_frame. Use the caster's skill ranks at cast time.
    fn tickGroundEffects(self: *GameInstance) void {
        if (self.skills == null) return;
        const sk = &self.skills.?;
        var lit = self.levels.valueIterator();
        while (lit.next()) |lp| {
            self.tickWards(lp.*);
            lp.*.tickGroundEffects(sk, &self.combat_seed, self.tick_count, self.gpa);
        }
    }

    fn samePartyArea(c: *const Client, ally: *const Client) bool {
        return ally.level_id == c.level_id and (ally == c or (c.party != 0xffff and c.party == ally.party));
    }

    fn healAuraTarget(caster: *sim.Unit, target: *sim.Unit, gain: i32, cost: i32, spent: *bool) void {
        if (gain <= 0 or target.life() >= target.get(.maxhp)) return;
        if (!spent.* and cost > 0) {
            if (caster.get(.mana) < cost) return;
            caster.set(.mana, caster.get(.mana) - cost);
            spent.* = true;
        }
        target.setLife(@min(target.get(.maxhp), target.life() + gain));
    }

    /// Refresh ally buffs and enemy debuffs in range, then apply periodic damage or healing.
    fn tickAuras(self: *GameInstance) void {
        if (self.buff_ctx == null or self.skills == null) return;
        const sk = &self.skills.?;
        const isc = &self.buff_ctx.?.isc;
        for (self.clients.items) |c| {
            const ls = self.levels.get(c.level_id) orelse continue;
            for ([_]bool{ false, true }) |guard| {
                var aura = c.active_aura;
                var book: sim.skill.SkillBook = undefined;
                if (guard) {
                    if (!c.merc_alive or c.merc_kind != 338) continue;
                    const stats = online.hireStats(c.hireProfile(), c.merc_level) orelse continue;
                    aura = stats.skills[1].id;
                    book = hireBook(stats);
                } else {
                    if (aura == 0) continue;
                    book = c.skillBook(sk);
                }
                if (aura == 0) continue;
                const row = sk.rowById(aura) orelse continue;
                const filter = sk.table.getInt(i32, row, "aurafilter") orelse 0;

                const lvl = book.get(aura);
                const caster = ls.units.getPtr(if (guard) c.merc_guid else c.player_guid) orelse continue;
                if (!caster.isAlive() or lvl <= 0) continue;
                const radius = sk.evalCalc(book, 0, aura, lvl, "aurarangecalc");
                const pulse = self.tick_count % 50 == 0;
                if (aura == 124) {
                    if (!pulse) continue;
                    const chance: u32 = @intCast(std.math.clamp(sk.evalCalc(book, 0, 124, lvl, "calc1"), 0, 100));
                    const gain = sk.evalCalc(book, 0, 124, lvl, "calc2");
                    while (self.findCorpse(ls, caster.x, caster.y, radius)) |guid| {
                        if (self.combat_seed.pick(100) >= chance) break;
                        _ = ls.corpses.remove(guid);
                        _ = ls.units.remove(guid);
                        _ = ls.stationary.remove(guid);
                        caster.setLife(@min(caster.get(.maxhp), caster.life() + gain));
                        caster.set(.mana, @min(caster.get(.maxmana), caster.get(.mana) + gain));
                    }
                    continue;
                }
                if (filter & AURA_TARGETS_OWN_SIDE != 0) {
                    const heals = pulse and (aura == 99 or aura == 109 or aura == 120) and book.get(99) > 0;
                    const gain = if (heals) sk.byId(99).?.dmg.minAt(book.get(99)) else 0;
                    const cost = if (heals and !guard and aura == 99) sk.byId(99).?.manaCostAt(lvl) else 0;
                    var spent = false;
                    const r2 = @as(i64, radius) * radius;
                    for (self.clients.items) |ally| {
                        if (!samePartyArea(c, ally)) continue;
                        const u = ls.units.getPtr(ally.player_guid) orelse continue;
                        if (!u.isAlive() or sim.select.dist2(u.x, u.y, caster.x, caster.y) > r2) continue;
                        ally.buffs.apply(u, sk, isc, aura, lvl, 2);
                        healAuraTarget(caster, u, gain, cost, &spent);
                    }
                    // Skills.txt bit 1 includes monsters. Meditation only targets players.
                    if (filter & 2 == 0) continue;
                    var pets = ls.units.valueIterator();
                    while (pets.next()) |pet| {
                        if (!pet.isPet() or !pet.isAlive() or sim.select.dist2(pet.x, pet.y, caster.x, caster.y) > r2) continue;
                        for (self.clients.items) |owner| {
                            if (owner.player_guid == pet.owner_id and samePartyArea(c, owner)) break;
                        } else continue;
                        const entry = ls.aura_debuffs.getOrPut(self.gpa, pet.unit_id) catch continue;
                        if (!entry.found_existing) entry.value_ptr.* = .{};
                        entry.value_ptr.apply(pet, sk, isc, aura, lvl, 2);
                        healAuraTarget(caster, pet, gain, cost, &spent);
                    }
                } else {
                    // (a) STAT penalty (Conviction resist/def, Holy Freeze slow): refresh on foes in range.
                    if (sk.table.get(row, "aurastat1").len != 0) {
                        const r2: i64 = @as(i64, radius) * radius;
                        var it = ls.units.valueIterator();
                        while (it.next()) |u| {
                            if (!sim.select.isHostileMonster(u)) continue;
                            const dx: i64 = u.x - caster.x;
                            const dy: i64 = u.y - caster.y;
                            if (dx * dx + dy * dy > r2) continue;
                            const gop = ls.aura_debuffs.getOrPut(self.gpa, u.unit_id) catch continue;
                            if (!gop.found_existing) gop.value_ptr.* = .{};
                            gop.value_ptr.apply(u, sk, isc, aura, lvl, 2);
                        }
                    }
                    // (b) periodic elemental DAMAGE (Holy Fire/Freeze/Shock/Sanctuary). Skills_SrvDoFunc_066
                    // pulses the aura's staged E* damage to every foe within aurarangecalc every `perdelay`
                    // frames (SKILLS_CalcPerDelayInterval = D2GetSkillCalc(perdelay), floored at 5).
                    if (sk.byId(aura)) |sd| {
                        if (sd.dmg.etype != .none) {
                            var interval = sk.evalCalc(book, 0, aura, lvl, "perdelay");
                            if (interval < 6) interval = 5;
                            if (@mod(@as(i64, @intCast(self.tick_count)), @as(i64, interval)) == 0) {
                                var tgts: std.ArrayListUnmanaged(*sim.Unit) = .empty;
                                defer tgts.deinit(self.gpa);
                                var it2 = ls.units.valueIterator();
                                while (it2.next()) |u| {
                                    if (sim.select.isHostileMonster(u)) tgts.append(self.gpa, u) catch {};
                                }
                                _ = sim.skill.castAreaOwned(sk, book, aura, lvl, caster.x, caster.y, radius, tgts.items, &self.combat_seed, c.player_guid, .{ .gpa = self.gpa, .dots = &ls.poison_dots });
                            }
                        }
                    }
                }
            }
        }
        // Tick + reap enemy-aura debuffs: a monster that left every aura's range (or whose aura stopped)
        // is no longer refreshed and its penalty lapses within ~2 frames; a dead/gone unit is dropped.
        var lit = self.levels.valueIterator();
        while (lit.next()) |lp| {
            const ls = lp.*;
            var expired: [128]u32 = undefined;
            var ne: usize = 0;
            var it = ls.aura_debuffs.iterator();
            while (it.next()) |e| {
                if (ls.units.getPtr(e.key_ptr.*)) |u| {
                    e.value_ptr.tick(u, 1);
                    if (!e.value_ptr.anyActive() and ne < expired.len) {
                        expired[ne] = e.key_ptr.*;
                        ne += 1;
                    }
                } else if (ne < expired.len) {
                    expired[ne] = e.key_ptr.*;
                    ne += 1;
                }
            }
            for (expired[0..ne]) |g| _ = ls.aura_debuffs.remove(g);
        }
    }

    /// Tick every active curse one frame across all levels: count its debuff down and, on expiry (or
    /// if the cursed unit is gone/dead), lift the debuff stats and drop the entry.
    fn tickCurses(self: *GameInstance) void {
        var lit = self.levels.valueIterator();
        while (lit.next()) |lp| lp.*.tickCurses();
    }

    // These timed skills stay with the caster. Already falling rocks and
    // their fires remain on the level where the rock was launched.
    fn startStorm(self: *GameInstance, c: *Client, id: u16) void {
        const sk = &self.skills.?;
        const book = c.skillBook(sk);
        const rank = if (c.learned == null) @max(1, book.get(id)) else book.get(id);
        if (rank <= 0) return;
        var syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
        var cast = sim.skill.castElemental(sk, book, id, rank, &syn).seal();
        const duration = if (id == 57) 3600 + (rank - 1) * 600 else sim.buff.buffDuration(sk, book, id, rank);
        const interval = switch (id) {
            57 => sk.evalCalc(book, 0, id, rank, "perdelay"),
            249 => 6,
            else => sk.param(id, 4),
        };
        if (duration <= 0 or interval <= 0) return;
        const radius = sk.param(id, if (id == 57) 7 else 3);
        // Resurrected adds Static Field and moves Volcano to physical.
        const fire_levels = book.base(225) + book.base(229);
        if (id == 57 or id == 249) {
            cast.syn_count = 1;
            cast.syn_store[0] = if (id == 57)
                .{ .permille = 70, .skill_level = book.base(42) }
            else
                .{ .permille = 140, .skill_level = fire_levels };
        }
        const slot: usize = if (id == 57) 0 else id - 248;
        c.storms[slot] = .{
            .id = id,
            .cast = cast,
            .radius = radius,
            .end = self.tick_count + @as(u64, @intCast(duration)),
            .next = self.tick_count + @as(u64, @intCast(interval)),
            .interval = @intCast(interval),
            .physical_bonus = 18 * book.base(244),
            .fire_bonus = 7 * fire_levels,
            .requires_gear = id == 57 and book.base(id) == 0 and book.equipment[id] > 0,
        };
    }

    fn tickStorms(self: *GameInstance, c: *Client, ls: *LevelState, caster: *const sim.Unit) void {
        if (!caster.isAlive()) {
            c.storms = @splat(null);
            return;
        }
        const ctx = HitCtx{ .gi = self, .ls = ls };
        for (&c.storms) |*slot| {
            const storm = if (slot.*) |*s| s else continue;
            if (self.tick_count >= storm.end) {
                slot.* = null;
                continue;
            }
            if (self.tick_count < storm.next) continue;
            storm.next += storm.interval;
            if (isTownLevelId(ls.level_id)) continue;
            var pulse = sim.Missile{
                .owner_id = caster.unit_id,
                .x = caster.x,
                .y = caster.y,
                .elem_cast = storm.cast,
                .caster_derived = true,
                .flight = .{ .skill = storm.id, .spell_hostile = false, .splash = storm.radius },
            };
            switch (storm.id) {
                250 => ctx.impact(&pulse, null),
                249 => self.dropRock(ls, storm, &pulse),
                57 => {
                    // Cycle deterministically regardless of hash table order.
                    var first: ?*sim.Unit = null;
                    var next: ?*sim.Unit = null;
                    var units = ls.units.valueIterator();
                    while (units.next()) |u| {
                        if (!sim.select.isHostileMonster(u) or sim.select.dist2(caster.x, caster.y, u.x, u.y) > storm.radius * storm.radius or !ls.hasLineOfSight(caster.x, caster.y, u.x, u.y)) continue;
                        if (first == null or u.unit_id < first.?.unit_id) first = u;
                        if (u.unit_id > storm.previous and (next == null or u.unit_id < next.?.unit_id)) next = u;
                    }
                    const victim = next orelse first orelse continue;
                    storm.previous = victim.unit_id;
                    ctx.hitOne(&pulse, victim);
                    // The strike resolves once at the victim. The stationary
                    // lightning marker lives for the missile row's range.
                    if (self.missile_data) |*tables| {
                        const sd = self.skills.?.byId(57) orelse continue;
                        const bolt = tables.byName(sd.serverMissile()) orelse continue;
                        pulse.id = bolt.id;
                        pulse.guid = self.allocGuid();
                        pulse.x = victim.x;
                        pulse.y = victim.y;
                        pulse.range_left = bolt.range;
                        ls.missiles.append(self.gpa, pulse) catch {};
                    }
                },
                else => unreachable,
            }
        }
    }

    fn dropRock(self: *GameInstance, ls: *LevelState, storm: *const Storm, rock: *sim.Missile) void {
        const tables = if (self.missile_data) |*t| t else return;
        const control = tables.byName("armageddoncontrol") orelse return;
        const fire = tables.byName(control.hit_sub[0]) orelse return;
        const burn = tables.elementalDamage(control.hit_sub[0]) orelse return;
        rock.x += sim.combat.rollInclusive(&self.combat_seed, -storm.radius, storm.radius);
        rock.y += sim.combat.rollInclusive(&self.combat_seed, -storm.radius, storm.radius);
        const ctx = HitCtx{ .gi = self, .ls = ls };
        if (ctx.blockedAt(rock.x, rock.y)) return;
        const rank = storm.cast.skill_level;
        const physical = sim.spell.ElementalDamage{
            .hit_shift = 8,
            .e_min = 18,
            .e_max = 26,
            .e_min_lev = .{ 10, 12, 15, 18, 22 },
            .e_max_lev = .{ 11, 13, 16, 19, 23 },
        };
        rock.dmg_min = sim.combat.applyPercent(physical.minAt(rank), 100 + storm.physical_bonus, 100);
        rock.dmg_max = sim.combat.applyPercent(physical.maxAt(rank), 100 + storm.physical_bonus, 100);
        rock.id = control.id;
        rock.guid = self.allocGuid();
        rock.range_left = control.range;
        rock.flight.?.splash = 4;
        const rate = sim.combat.rollInclusive(&self.combat_seed, @intCast(burn.min256(rank)), @intCast(burn.max256(rank)));
        rock.flight.?.pattern = .{ .meteor = .{
            .child = fire.id,
            .frames = fire.range,
            .fire256 = sim.combat.applyPercent(rate, 100 + storm.fire_bonus, 100),
        } };
        ls.missiles.append(self.gpa, rock.*) catch {};
    }

    /// Tick every player's timed buffs one frame: count each down and, at 0, remove its stat
    /// contributions so the buff disappears. Buffs live on the Client and modify its player unit.
    fn tickBuffs(self: *GameInstance) void {
        for (self.clients.items) |c| {
            const ls = self.levels.get(c.level_id) orelse continue;
            const u = ls.units.getPtr(c.player_guid) orelse continue;
            self.tickStorms(c, ls, u);
            if (u.energy_shield) |*shield| {
                shield.frames -= 1;
                if (shield.frames <= 0) u.energy_shield = null;
            }
            c.buffs.tick(u, 1);
            if (c.merc_guid != 0) if (ls.units.getPtr(c.merc_guid)) |merc| c.merc_buffs.tick(merc, 1);
        }
    }

    /// The MonsterCaster for a monster class, built lazily off its MonStats row and cached per class.
    fn monsterCaster(self: *GameInstance, class_id: u16) sim.skill.MonsterCaster {
        if (self.monster_casters.get(class_id)) |mc| return mc;
        const mc = sim.skill.casterForClass(self.gpa, &self.skills.?, class_id);
        self.monster_casters.put(self.gpa, class_id, mc) catch {};
        return mc;
    }

    /// Where `u` should stand after moving `step` subtiles along the route to (tx,ty), in WORLD
    /// subtiles — A* over the level's live map, so the route bends around whoever is standing in the
    /// way and not just around walls. Null when there is no map, no route, or the target is out of a
    /// monster's reach.
    ///
    /// The route is returned uncompressed and the unit is put on the cell `step` positions along it,
    /// rather than stepped in a straight line toward a distant waypoint: every cell of the path was
    /// checked, the straight line between two of them was not, and a unit that cuts the corner ends
    /// up inside the wall the search just went around.
    fn pathStep(self: *GameInstance, ls: *LevelState, u: *sim.Unit, guid: u32, tx: i32, ty: i32, is_player: bool, step: i32) ?pf.Point {
        const lv = ls.level orelse return null;
        const nv = ls.navigator(self.gpa) orelse return null;

        // PATH_BuildDirectPathToTarget (0x6492f0) refuses a target further than 99 subtiles on
        // either axis. A player still gets there: clamp an intermediate goal inside the gate and
        // re-path next frame from the new position, which is the engine's own incremental
        // navigation. A monster past the gate does not path at all — there are many of them and
        // the target is too far away to matter yet.
        var gx = tx;
        var gy = ty;
        const dx = tx - u.x;
        const dy = ty - u.y;
        if (@abs(dx) >= PATH_GATE or @abs(dy) >= PATH_GATE) {
            if (!is_player) return null;
            const denom: i32 = @intCast(@max(@abs(dx), @abs(dy)));
            gx = u.x + @divTrunc(dx * (PATH_GATE - 1), denom);
            gy = u.y + @divTrunc(dy * (PATH_GATE - 1), denom);
        }

        // Off the map for the duration of the search. A unit must not collide with the cells it is
        // itself standing on — the same reason `RemoveGetCollision_Width` lifts before it looks —
        // and here it would otherwise fail the search outright on a blocked start.
        const lifted = lv.units.get(guid) != null;
        if (lifted) lv.units.lift(guid);
        defer if (lifted) ls.settle(guid, u);

        const mask = u.collision.path_mask;
        const pm = nv.passMapFor(mask, .point) catch return null;
        const from = lv.fromWorld(.{ .x = u.x, .y = u.y });
        const to = lv.fromWorld(.{ .x = gx, .y = gy });
        self.path_buf.clearRetainingCapacity();
        self.pather.find(pm, from.x, from.y, to.x, to.y, .{
            // Only step off an overlapping spawn into an adjacent free cell.
            .snap_radius = 1,
            .goal_snap_radius = 8,
            .max_nodes = if (is_player) PLAYER_PATH_NODES else MONSTER_PATH_NODES,
            .compress = false,
            .max_step = null,
        }, &self.path_buf) catch return null;
        // find() always emits the (possibly snapped) start first, so index `step` is `step` cells
        // along, clamped to the end of the route.
        if (self.path_buf.items.len == 0) return null;
        const start = self.path_buf.items[0];
        const overlap = start.x != from.x or start.y != from.y;
        const ahead: usize = @intCast(@max(1, step) - @as(i32, @intFromBool(overlap)));
        return lv.toWorld(self.path_buf.items[@min(ahead, self.path_buf.items.len - 1)]);
    }

    /// A* expansion budget per query. A player is one unit and gets a real search; a monster is one
    /// of dozens on the level every frame and gets a cheap one.
    const PLAYER_PATH_NODES: u32 = 20_000;
    const MONSTER_PATH_NODES: u32 = 2_000;

    /// Step a unit one tick toward (tx,ty), routing around the level's collision when it has a map.
    /// Returns true when the move completes or is blocked. `is_player` selects the engine's
    /// player path shape (PATH_ExtendPathEndpoint), matching how D2 routes players vs. monsters.
    fn moveUnitToward(self: *GameInstance, ls: *LevelState, u: *sim.Unit, guid: u32, tx: i32, ty: i32, step_in: i32, is_player: bool) bool {
        return self.advanceUnit(ls, u, guid, tx, ty, step_in, is_player, 4);
    }

    fn advanceUnit(self: *GameInstance, ls: *LevelState, u: *sim.Unit, guid: u32, tx: i32, ty: i32, step_in: i32, is_player: bool, standoff: i32) bool {
        // Walking monsters use the same modifier in recordStep instead.
        var step = step_in;
        if (ls.chilled.get(guid)) |end| {
            if (self.tick_count < end) step = @max(1, sim.combat.applyPercent(step_in, @max(25, 100 + self.chillEffect(ls, u)), 100)) else _ = ls.chilled.remove(guid);
        }
        // Keep chasing monsters at their attack distance instead of snapping onto the
        // target's exact subtile, which traps the client inside the monster's COLLIDE_MONSTER box.
        var goal_x = tx;
        var goal_y = ty;
        if (!is_player and standoff > 0 and ls.hasLineOfSight(u.x, u.y, tx, ty)) {
            const ddx = tx - u.x;
            const ddy = ty - u.y;
            const d2 = ddx * ddx + ddy * ddy;
            if (d2 <= standoff * standoff) return true;
            // Round up outside the reach circle. Rounding down makes
            // offsets such as (4,1) select the current cell indefinitely.
            const dist: i32 = 1 + @as(i32, @intCast(std.math.sqrt(@as(u32, @intCast(d2 - 1)))));
            if (dist >= standoff) {
                goal_x = tx - @divTrunc(ddx * standoff, dist);
                goal_y = ty - @divTrunc(ddy * standoff, dist);
            }
        }
        // A walking monster advances one cell, then waits for that move to
        // finish before choosing another action. Never bank time while idle.
        const velocity = if (is_player) 0 else self.walkVelocity(u);
        const old_x = u.x;
        const old_y = u.y;
        if (velocity > 0) step = 1;
        const reached = if (ls.level != null) checked: {
            // A failed search is a blocked move. Monsters retry on their
            // next decision. Never extend the checked path into a wall,
            // occupied destination or second step in the same frame.
            const dest = self.pathStep(ls, u, guid, goal_x, goal_y, is_player, step) orelse return true;
            if (dest.x == u.x and dest.y == u.y) return true;
            u.x = dest.x;
            u.y = dest.y;
            break :checked u.x == goal_x and u.y == goal_y;
        } else u.stepToward(goal_x, goal_y, step);
        if (old_x != u.x or old_y != u.y) {
            self.recordStep(ls, u, guid, old_x, old_y, velocity);
            ls.settle(guid, u);
        }
        return reached;
    }

    fn walkVelocity(self: *GameInstance, u: *const sim.Unit) i32 {
        if (u.isPet()) return 0;
        const tables = if (self.mon_combat) |*t| t else return 0;
        const row = tables.combat(@intCast(u.class_id)) orelse return 0;
        return row.velocity;
    }

    fn recordStep(self: *GameInstance, ls: *LevelState, u: *sim.Unit, guid: u32, old_x: i32, old_y: i32, velocity: i32) void {
        if (ls.chilled.get(guid)) |end| {
            if (self.tick_count >= end) _ = ls.chilled.remove(guid);
        }
        if (velocity > 0) {
            if (ls.ai.getPtr(guid)) |state| {
                // At 25 Hz a diagonal subtile costs one yard, an axial
                // subtile about 0.707 yards. Sum movement modifiers before capping.
                const dist: u64 = if (old_x != u.x and old_y != u.y) 2500 else 1768;
                const rate: u64 = @as(u64, @intCast(velocity)) * @as(u64, @intCast(std.math.clamp(100 + u.get(.velocitypercent) + self.chillEffect(ls, u), 25, 300)));
                state.walk_until = self.tick_count + @max(1, (dist + rate / 2) / rate);
            }
        }
        ls.moved.put(self.gpa, guid, {}) catch {};
    }

    // --- death + loot -------------------------------------------------------

    /// How long a corpse lingers before it decays (frames; ~20s at 25fps) — long enough for a
    /// Necromancer to Corpse-Explode / Revive it, matching D2's generous corpse lifetime.
    const CORPSE_TTL: i32 = 500;

    fn sweepDeaths(self: *GameInstance, ls: *LevelState) void {
        var newly: std.ArrayListUnmanaged(u32) = .empty;
        defer newly.deinit(self.gpa);
        var it = ls.units.iterator();
        while (it.next()) |e| {
            const u = e.value_ptr;
            // A newly dead monster (not yet a tracked corpse) rolls its drops once, then becomes a corpse.
            if (u.unit_type == .monster and !u.isAlive() and !ls.corpses.contains(e.key_ptr.*)) {
                newly.append(self.gpa, e.key_ptr.*) catch {};
            }
        }
        for (newly.items) |guid| {
            var was_merc = false;
            for (self.clients.items) |cl| {
                if (cl.merc_guid == guid) {
                    if (ls.units.getPtr(guid)) |merc| self.trigger(ls, merc, ls.units.getPtr(merc.last_attacker) orelse merc, .death, 0);
                    cl.merc_alive = false;
                    cl.jab = null;
                    cl.merc_guid = 0;
                    was_merc = true;
                    var rb: [sc.MercReviveCost.SIZE]u8 = undefined;
                    const cost: u32 = online.reviveCost(cl.merc_level);
                    self.queueToClient(cl, (sc.MercReviveCost{
                        .name_id = cl.merc_name_id,
                        .cost = cost,
                    }).encode(&rb));
                    break;
                }
            }
            if (ls.units.getPtr(guid)) |u| {
                if (!was_merc and !u.isPet()) {
                    if (u.killing_hand != 0) if (ls.units.getPtr(u.last_attacker)) |killer| self.trigger(ls, killer, u, .kill, u.killing_hand);
                    if (ls.level_id == 120 and u.class_id >= 540 and u.class_id <= 542 and ls.summit_guardians[u.class_id - 540] == guid) {
                        ls.summit_guardians[u.class_id - 540] = 0;
                        if (!ls.summitActive()) {
                            self.summit_cleared = true;
                            if (self.on_monster_death) |cb| cb(self.event_ctx, 120, @bitCast(u.class_id), u.get(.level), u.x, u.y, u.last_attacker, true, 0);
                            self.setSummitObjects(ls, false);
                        }
                        removeUnit(ls, guid);
                        continue;
                    }
                    if (ls.level_id == 8) ls.den_started = true;
                    const credit = if (attracted(u) and !liveCaster(ls, u.last_attacker)) u.influence.?.caster else u.last_attacker;
                    if (!u.raised_by_monster) self.rollMonsterDrops(ls, u.*, credit);
                    if (ls.level_id == 136 and !self.torch_dropped and (u.class_id == 704 or u.class_id == 705 or u.class_id == 709)) {
                        var bosses = ls.units.valueIterator();
                        while (bosses.next()) |boss| {
                            if (boss.isAlive() and (boss.class_id == 704 or boss.class_id == 705 or boss.class_id == 709)) break;
                        } else if (self.item_tables) |*tables| {
                            if (tables.unique_items.findByStr("index", "Hellfire Torch")) |row| {
                                self.spawnItemDrop(ls, u.x, u.y, .{ .kind = .item, .quality = .unique, .item_code = "cm2".* ++ [_]u8{0}, .item_level = 99, .unique_id = @intCast(row + 1), .item_seed = self.game_seed.pick(0xffffffff) });
                                self.torch_dropped = true;
                            }
                        }
                    }
                    const confused = if (u.influence) |fx| fx.skill == 81 else false;
                    if (!u.raised_by_monster and u.conversion == null and !confused) {
                        if (self.on_monster_death) |cb| {
                            cb(self.event_ctx, ls.level_id, @bitCast(u.class_id), u.get(.level), u.x, u.y, credit, u.quest_unique, self.killExperience(u));
                        }
                    }
                }
                // A corpse still marks where it lies so Corpse Explosion / Revive can find it, but
                // it stops claiming the ground — the living walk over the dead.
                u.collision = u.collision.dead();
                ls.settle(guid, u);
            }
            ls.corpses.put(self.gpa, guid, CORPSE_TTL) catch {
                // out of memory for the corpse table: fall back to the old reap-immediately behaviour
                _ = ls.units.remove(guid);
            };
            _ = ls.ai.remove(guid); // a corpse does not think
            _ = ls.targets.remove(guid);
        }

        // Age corpses; reap the ones that decayed (or whose body was already consumed/removed).
        var expired: std.ArrayListUnmanaged(u32) = .empty;
        defer expired.deinit(self.gpa);
        var cit = ls.corpses.iterator();
        while (cit.next()) |e| {
            e.value_ptr.* -= 1;
            if (e.value_ptr.* <= 0 or ls.units.getPtr(e.key_ptr.*) == null) expired.append(self.gpa, e.key_ptr.*) catch {};
        }
        for (expired.items) |guid| {
            _ = ls.units.remove(guid);
            _ = ls.corpses.remove(guid);
            _ = ls.stationary.remove(guid);
        }
    }

    /// The nearest CORPSE (a tracked dead monster) within `max_dist` subtiles of (x,y), for a
    /// corpse-consuming skill. Null if none in range.
    fn findCorpse(self: *GameInstance, ls: *LevelState, x: i32, y: i32, max_dist: i32) ?u32 {
        _ = self;
        var best: ?u32 = null;
        var best_d2: i64 = @as(i64, max_dist) * max_dist;
        var it = ls.corpses.iterator();
        while (it.next()) |e| {
            const u = ls.units.getPtr(e.key_ptr.*) orelse continue;
            const dx: i64 = u.x - x;
            const dy: i64 = u.y - y;
            const d2 = dx * dx + dy * dy;
            if (d2 <= best_d2) {
                best_d2 = d2;
                best = e.key_ptr.*;
            }
        }
        return best;
    }

    fn rollMonsterDrops(self: *GameInstance, ls: *LevelState, m: sim.Unit, credit: u32) void {
        var mf: i32 = 0;
        var gf: i32 = 0;
        if (ls.units.getPtr(credit)) |killer| {
            const owner = if (killer.isPet()) ls.units.getPtr(killer.owner_id) else killer;
            if (owner) |unit| {
                mf = unit.get(.item_magicbonus);
                gf = unit.get(.item_goldbonus);
            }
            if (self.hireOwner(killer) != null) {
                mf +|= killer.get(.item_magicbonus);
                gf +|= killer.get(.item_goldbonus);
            }
        }
        self.ensureItemTables() catch return;
        const mlvl = @max(1, m.get(.level));
        const tc = online.treasureClass(ls.level_id, m.class_id, @intCast(@backingInt(self.difficulty)), if (m.pack_rank.isChampion()) .champion else if (m.quest_unique) .unique else .normal);
        if (tc.len == 0) return;
        if (self.item_tables != null and self.tc_set != null) {
            if (items.rollDrop(self.gpa, &self.drop_seed, &self.game_seed, &self.item_tables.?, &self.tc_set.?, tc, mlvl, .{ .magic_find = mf })) |drops| {
                defer self.gpa.free(drops);
                for (drops) |d| {
                    switch (d.kind) {
                        .gold => self.spawnGold(ls, m.x, m.y, @intCast(@min(0x7fffffff, online.scaleReward(@intCast(@max(1, d.quantity)), gf)))),
                        .item, .quiver => self.spawnItemDrop(ls, m.x, m.y, d),
                        else => continue,
                    }
                }
            } else |_| {}
        }
    }

    fn spawnGold(self: *GameInstance, ls: *LevelState, x: i32, y: i32, amount: i32) void {
        ls.ground_items.append(self.gpa, .{ .guid = self.allocGuid(), .x = x, .y = y, .code = .{ 'g', 'l', 'd', 0 }, .is_gold = true, .expire_frame = self.tick_count + 15000, .quantity = @max(1, amount) }) catch {};
    }
    fn spawnItem(self: *GameInstance, ls: *LevelState, x: i32, y: i32, code: [4]u8) void {
        ls.ground_items.append(self.gpa, .{ .guid = self.allocGuid(), .x = x, .y = y, .code = code }) catch {};
    }

    /// Spawn a ground item from a rolled Drop, preserving its identity (quality + affix/unique/set ids +
    /// mod seed) so a picked-up item keeps its stats through to equip. Used by the loot rolls.
    fn spawnItemDrop(self: *GameInstance, ls: *LevelState, x: i32, y: i32, d: items.Drop) void {
        var code: [4]u8 = .{ 0, 0, 0, 0 };
        @memcpy(code[0..], &d.item_code);
        ls.ground_items.append(self.gpa, .{
            .guid = self.allocGuid(),
            .x = x,
            .y = y,
            .code = code,
            .expire_frame = self.tick_count + 45000,
            .quantity = @max(1, d.quantity),
            .drop = d,
        }) catch {};
    }

    fn ensureItemTables(self: *GameInstance) !void {
        if (self.item_tables != null) return;
        var t = try items.Tables.load(self.gpa);
        errdefer t.deinit();
        const set = try items.treasure.build(self.gpa, &t);
        self.item_tables = t;
        self.tc_set = set;
    }

    fn ensureShrineTables(self: *GameInstance) !void {
        if (self.shrine_tables != null) return;
        self.shrine_tables = try sim.shrines.Table.load(self.gpa);
    }

    /// Roll an item's mod stats (items.properties.rollDropStats) into `out` using its stored generation
    /// seed + Drop identity. Requires the item tables; a no-provenance item yields nothing.
    fn rolledItemStats(self: *GameInstance, out: *std.ArrayListUnmanaged(items.properties.RolledStat), si: *const StoredItem) void {
        const start = out.items.len;
        _ = self.rollBaseStats(out, si, .full);
        if (si.drop.filled() != 0) self.socketStats(out, si) catch {};
        applyChargeUses(si, out.items[start..]);
    }

    // Consume each stat independently, after all seeded rolls (including runewords).
    fn applyChargeUses(si: *const StoredItem, stats: []items.properties.RolledStat) void {
        var index: usize = 0;
        for (stats) |*rs| {
            if (rs.stat != 204) continue;
            const max = rs.value >> 8;
            const initial = if (si.drop.recharged) max else @min(max, rs.value & 255);
            const used = if (index < si.drop.charge_uses.len) si.drop.charge_uses[index] else 0;
            rs.value = max * 256 + @max(0, initial - used);
            index += 1;
        }
    }
    fn rollBaseStats(self: *GameInstance, out: *std.ArrayListUnmanaged(items.properties.RolledStat), si: *const StoredItem, mode: enum { full, modifiers }) i32 {
        self.ensureItemTables() catch return 0;
        const t = if (self.item_tables) |*tt| tt else return 0;
        var seed = items.rng.Seed.fromValue(si.item_seed);
        const start = out.items.len;
        items.properties.rollDropStats(self.gpa, out, &seed, t, &si.drop) catch {};
        countPoisonSource(self.gpa, out, start) catch return 0;

        // Base-type fixed stats: armor rolls its defense in [minac,maxac] (ISC id 31) and carries its
        // base durability (73 max / 72 current); weapons carry durability (attackWeapon reads their base
        // damage separately). Rolled off the SAME item seed so display + equip agree.
        const code = std.mem.sliceTo(&si.code, 0);
        if (t.itemRef(code)) |ref| {
            const tbl = t.itemTable(ref.table);
            switch (ref.table) {
                .armor => {
                    const lo: i32 = @intCast(tbl.int(ref.row, "minac"));
                    const hi: i32 = @intCast(tbl.int(ref.row, "maxac"));
                    const ac: i32 = if (hi > lo) lo + @as(i32, @intCast(seed.pick(@intCast(hi - lo + 1)))) else lo;
                    if (mode == .modifiers) return ac;
                    out.append(self.gpa, .{ .stat = 31, .value = ac, .base = true }) catch {};
                    self.appendDurability(out, tbl, ref.row, si, start);
                    return ac;
                },
                .weapons => if (mode == .full) self.appendDurability(out, tbl, ref.row, si, start),
                .misc => {},
            }
        }
        return 0;
    }

    // A prefix and suffix together form one source. Each socket is separate.
    fn countPoisonSource(gpa: std.mem.Allocator, out: *std.ArrayListUnmanaged(items.properties.RolledStat), start: usize) !void {
        for (out.items[start..]) |rs| {
            if (rs.stat == 59 and rs.value > 0) {
                try out.append(gpa, .{ .stat = 326, .value = 1, .list = rs.list });
                return;
            }
        }
    }

    fn socketStats(self: *GameInstance, out: *std.ArrayListUnmanaged(items.properties.RolledStat), si: *const StoredItem) !void {
        const t = &self.item_tables.?;
        const host = si.drop.code();
        const ref = t.itemRef(host) orelse return;
        var types = try items.itemtype.typesForItem(self.gpa, t, host);
        defer types.deinit(self.gpa);
        const target: items.properties.SocketTarget = if (ref.table == .weapons) .weapon else if (types.has("shld")) .shield else .helm;
        const ctx = items.properties.PropContext{ .code = host, .item_level = si.drop.item_level };
        for (si.drop.fillers[0..si.drop.filled()]) |*f| {
            const start = out.items.len;
            const part = f.drop();
            var seed = items.rng.Seed.fromValue(part.item_seed);
            if (std.mem.eql(u8, part.code(), "jew")) {
                try items.properties.rollDropStats(self.gpa, out, &seed, t, &part);
            } else try items.properties.rollSocketFillerStats(self.gpa, out, &seed, t, part.code(), target, ctx);
            try countPoisonSource(self.gpa, out, start);
        }
        if (si.drop.runeword != 0) {
            var seed = items.rng.Seed.fromValue(si.item_seed);
            const start = out.items.len;
            try items.properties.rollRunewordStats(self.gpa, out, &seed, t, si.drop.runeword, ctx);
            try countPoisonSource(self.gpa, out, start);
        }
    }

    fn appendDurability(self: *GameInstance, out: *std.ArrayListUnmanaged(items.properties.RolledStat), tbl: *const items.txt.Table, row: usize, si: *const StoredItem, start: usize) void {
        const base: i32 = @intCast(tbl.int(row, "durability"));
        if (base <= 0 or tbl.int(row, "nodurability") != 0) return;
        const dur = if (si.drop.ethereal) @divTrunc(base, 2) + 1 else base;
        var percent: i32 = 0;
        for (out.items[start..]) |stat| {
            if (stat.stat == 75 and stat.list == 0) percent += stat.value;
        }
        const maximum = std.math.clamp(dur + @divTrunc(dur * percent, 100), 1, 255);
        out.append(self.gpa, .{ .stat = 73, .value = dur }) catch {};
        out.append(self.gpa, .{ .stat = 72, .value = @max(0, maximum - si.wear) }) catch {};
    }

    // Remaining life is derived from the same seeded stats as the item
    // stream. Stacks consume quantity instead of becoming broken gear.
    fn durabilityLeft(self: *GameInstance, si: *const StoredItem) ?i32 {
        self.ensureItemTables() catch return null;
        const tables = &self.item_tables.?;
        const ref = tables.itemRef(std.mem.sliceTo(&si.code, 0)) orelse return null;
        if (ref.table == .misc or tables.itemTable(ref.table).int(ref.row, "stackable") != 0) return null;
        var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
        defer stats.deinit(self.gpa);
        self.rolledItemStats(&stats, si);
        var life: ?i32 = null;
        for (stats.items) |stat| {
            if (stat.list != 0) continue;
            if (stat.stat == 152 and stat.value > 0) return null;
            if (stat.stat == 72) life = stat.value;
        }
        return life;
    }

    fn brokenGear(self: *GameInstance, si: *const StoredItem) bool {
        return si.wear != 0 and self.durabilityLeft(si) == 0;
    }

    // Called after the successful melee hit's one-in-ten wear roll.
    fn wearArmor(self: *GameInstance, c: *Client, player: *sim.Unit) void {
        if (c.corpse_id != 0) return;
        const slots = [_]u8{ 1, 3, 4, 5, 8, 9, 10 };
        const weights = [_]u8{ 2, 3, 2, 2, 1, 1, 1 };
        var remaining: [slots.len]i32 = @splat(0);
        var total: u32 = 0;
        for (slots, weights, 0..) |slot, weight, i| {
            const si = c.equipped.getPtr(slot) orelse continue;
            if (slot == 4 or slot == 5) {
                const tables = if (self.item_tables) |*t| t else continue;
                const ref = tables.itemRef(std.mem.sliceTo(&si.code, 0)) orelse continue;
                if (ref.table != .armor) continue;
            }
            remaining[i] = self.durabilityLeft(si) orelse continue;
            if (remaining[i] > 0) total += weight;
        }
        if (total == 0) return;
        var roll = self.combat_seed.pick(total);
        for (slots, weights, remaining) |slot, weight, life| {
            if (life == 0) continue;
            if (roll >= weight) {
                roll -= weight;
                continue;
            }
            const si = c.equipped.getPtr(slot).?;
            self.loseDurability(c, player, si, slot, life);
            return;
        }
    }

    fn loseDurability(self: *GameInstance, c: *Client, player: *sim.Unit, si: *StoredItem, slot: u8, life: i32) void {
        if (life == 1) self.applyItemMods(player, si, false);
        si.wear += 1;
        if (life == 1) self.refreshEquipmentSkills(c, player);
        self.emitOwnedItem(c, 6, si, 1, slot, 0);
    }

    const ActiveGear = [11]?*const StoredItem;

    fn activeGear(c: *Client, merc: bool) ActiveGear {
        var gear: ActiveGear = @splat(null);
        if (merc) {
            for (&c.merc_gear, 0..) |*entry, i| if (entry.*) |*it| {
                gear[i] = it;
            };
        } else if (c.corpse_id == 0) {
            var worn = c.equipped.iterator();
            while (worn.next()) |entry| if (entry.key_ptr.* <= 10) {
                gear[entry.key_ptr.*] = entry.value_ptr;
            };
        }
        return gear;
    }

    // Only the derived contribution is cached. Removing it never rerolls the
    // old equipment and the cache is never serialized into the character.
    const SetEffects = struct {
        weapons: [2]bool = @splat(false),
        wound: [2]i32 = @splat(0),
        prevent: [2]i32 = @splat(0),
        weapon_ed: i32 = 0,
        chances: Chances = .{},
        values: [512]i32 = @splat(0),
        states: u32 = 0,
        masks: [11]u8 = @splat(0),
        repair_rate: [11]i32 = @splat(0),

        fn add(self: *SetEffects, rs: items.properties.RolledStat, level: i32, conditional: bool) void {
            if (rs.stat < 0 or rs.stat >= 512 or rs.stat == 204) return;
            if (rs.stat == 98) {
                if (rs.layer == 175) self.states |= 1 << 26;
                if (rs.layer == 176) self.states |= 1 << 27;
                return;
            }
            if (conditional) self.values[@intCast(rs.stat)] += rs.value;
            switch (rs.stat) {
                214 => self.values[31] += @divTrunc(rs.value * level, 8),
                218 => self.values[22] += @divTrunc(rs.value * level, 8),
                248 => self.values[135] += @divTrunc(rs.value * level, 8),
                224 => self.values[19] += @divTrunc(rs.value * level, 2),
                else => {},
            }
        }

        fn apply(self: *const SetEffects, player: *sim.Unit, sign: i32) void {
            for (&self.values, 0..) |value, i| {
                if (value != 0) player.stats.add(@fromBackingInt(@as(u16, @intCast(i))), sign * value);
            }
        }
    };

    // Membership is by SetItems row, not item GUID. A duplicate ring can
    // receive its own active bonus but cannot advance the set threshold.
    fn gearEffects(self: *GameInstance, equipped: ActiveGear, player: *const sim.Unit, skills: ?*online.EquipmentSkills) SetEffects {
        var gear = equipped;
        for (&gear) |*slot| {
            if (slot.*) |it| if (self.brokenGear(it)) {
                slot.* = null;
            };
        }
        var result = SetEffects{};
        const tables = if (self.item_tables) |*t| t else return result;
        const st = &tables.set_items;
        const level = player.get(.level);
        var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
        defer stats.deinit(self.gpa);
        var seen: [11]bool = @splat(false);
        for (gear, 0..) |slot, index| {
            const it = slot orelse continue;
            const id = it.drop.set_id;
            if (seen[index] or it.drop.quality != .set or id == 0 or id > st.rowCount()) continue;
            const name = st.str(id - 1, "set");
            if (name.len == 0) continue;
            const set_row = tables.sets.findByStr("index", name) orelse continue;
            var parts: [6]u16 = @splat(0);
            var size: usize = 0;
            var mask: u8 = 0;
            for (0..st.rowCount()) |row| {
                if (!std.ascii.eqlIgnoreCase(st.str(row, "set"), name)) continue;
                if (size >= parts.len) break;
                parts[size] = @intCast(row + 1);
                for (gear) |candidate| {
                    const piece = candidate orelse continue;
                    if (piece.drop.quality == .set and piece.drop.set_id == row + 1) mask |= @as(u8, 1) << @intCast(size);
                }
                size += 1;
            }
            const count = @popCount(mask);
            if (count < 2) continue;
            for (gear, 0..) |candidate, i| {
                const piece = candidate orelse continue;
                if (piece.drop.quality != .set) continue;
                const pos = std.mem.indexOfScalar(u16, parts[0..size], piece.drop.set_id) orelse continue;
                seen[i] = true;
                // add func 1 indexes specific companions, skipping the item itself.
                if (st.int(parts[pos] - 1, "add func") == 1) {
                    const low = (@as(u8, 1) << @intCast(pos)) - 1;
                    result.masks[i] = (mask & low) | ((mask >> 1) & ~low);
                } else result.masks[i] = (@as(u8, 1) << @intCast(count - 1)) - 1;
            }
            stats.clearRetainingCapacity();
            items.properties.rollSetBonuses(self.gpa, &stats, tables, set_row, count, count == size) catch continue;
            countPoisonSource(self.gpa, &stats, 0) catch continue;
            for (stats.items) |rs| {
                result.add(rs, level, true);
                result.chances.include(rs, 0);
                if (skills) |book| book.add(player.class_id, rs.stat, rs.layer, rs.value);
            }
        }
        for (gear, 0..) |slot, index| {
            const it = slot orelse continue;
            const hand: u8 = if ((index == 4 or index == 5) and (if (tables.itemRef(it.drop.code())) |ref| ref.table == .weapons else false)) @intCast(index) else 0;
            if (hand != 0) result.weapons[hand - 4] = true;
            stats.clearRetainingCapacity();
            self.rolledItemStats(&stats, it);
            for (stats.items) |rs| {
                if (!listActive(result.masks[index], rs.list)) continue;
                result.add(rs, level, rs.list != 0);
                result.chances.include(rs, hand);
                if (rs.stat == 252 and self.throwBase(std.mem.sliceTo(&it.code, 0)) == null) result.repair_rate[index] += rs.value;
                if (hand != 0) switch (rs.stat) {
                    17 => result.weapon_ed += rs.value,
                    117 => result.prevent[hand - 4] += rs.value,
                    135 => result.wound[hand - 4] += rs.value,
                    248 => result.wound[hand - 4] += @divTrunc(rs.value * level, 8),
                    else => {},
                };
                if (skills) |book| book.add(player.class_id, rs.stat, rs.layer, rs.value);
            }
        }
        return result;
    }

    fn listActive(mask: u8, list: u8) bool {
        return list == 0 or (list <= 5 and mask & (@as(u8, 1) << @intCast(list - 1)) != 0);
    }

    fn refreshMercSets(self: *GameInstance, c: *Client, merc: *sim.Unit) void {
        c.merc_sets.apply(merc, -1);
        c.merc_sets = self.gearEffects(activeGear(c, true), merc, null);
        c.merc_sets.apply(merc, 1);
    }

    fn duplicateCharm(c: *Client, drop: *const items.Drop) bool {
        if (!drop.isCharm() or drop.unique_id == 0) return false;
        for ([_][]const StoredItem{ c.inventory.items, c.cube.items, c.stash.items }) |grid| {
            for (grid) |it| if (it.drop.unique_id == drop.unique_id) return true;
        }
        return false;
    }

    fn activeCharm(self: *GameInstance, c: *Client, index: usize, level: i32) bool {
        const it = &c.inventory.items[index];
        const d = &it.drop;
        if (!d.isCharm() or it.guid == c.cursor) return false;
        const t = if (self.item_tables) |*tables| tables else return false;
        if (d.quality == .unique) {
            if (d.unique_id == 0 or d.unique_id > t.unique_items.rowCount() or !std.mem.eql(u8, t.unique_items.str(d.unique_id - 1, "code"), d.code())) return false;
            // Keep legacy duplicates in the save, but count only one.
            for (c.inventory.items[0..index]) |prev| if (prev.guid != c.cursor and prev.drop.unique_id == d.unique_id) return false;
        } else if (d.quality != .magic) return false;
        return level >= requiredItemLevel(t, d);
    }

    pub fn refreshEquipmentSkills(self: *GameInstance, c: *Client, player: *sim.Unit) void {
        var bonuses = online.EquipmentSkills{};
        c.set_effects.apply(player, -1);
        c.set_effects = self.gearEffects(activeGear(c, false), player, &bonuses);
        c.set_effects.apply(player, 1);
        c.charm_effects.apply(player, -1);
        c.charm_effects = .{};
        var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
        defer stats.deinit(self.gpa);
        for (c.inventory.items, 0..) |*it, i| {
            if (!self.activeCharm(c, i, player.get(.level))) continue;
            stats.clearRetainingCapacity();
            self.rolledItemStats(&stats, it);
            for (stats.items) |rs| {
                c.charm_effects.add(rs, player.get(.level), true);
                c.charm_effects.chances.include(rs, 0);
                bonuses.add(player.class_id, rs.stat, rs.layer, rs.value);
            }
        }
        c.charm_effects.apply(player, 1);
        const book = if (c.learned) |*b| b else return;
        if (c.shrine) |row| {
            if (row.effect == .skills) bonuses.all +|= @intCast(row.arg0);
        }
        const ranks = bonuses.ranks(player.class_id, &book.levels);
        if (std.mem.eql(i16, &ranks, &book.equipment)) return;
        self.adjustPassives(player, book.*, -1);
        book.equipment = ranks;
        self.adjustPassives(player, book.*, 1);
        if (c.storms[0]) |storm| {
            if (storm.requires_gear and book.get(57) == 0) c.storms[0] = null;
        }
        if (c.active_aura != 0 and book.get(c.active_aura) == 0) c.active_aura = 0;
    }

    /// Add (`add`) or remove an item's rolled mod stats on a player unit — the equip/unequip stat effect.
    /// Deterministic: the same item_seed reproduces the same stats, so an unequip exactly reverses the
    /// equip. Stat ids are ItemStatCost ids applied straight into the unit's StatList (bounds-checked).
    fn applyItemMods(self: *GameInstance, player: *sim.Unit, si: *const StoredItem, add: bool) void {
        if (self.brokenGear(si)) return;
        var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
        defer stats.deinit(self.gpa);
        self.rolledItemStats(&stats, si);
        const sign: i32 = if (add) 1 else -1;
        for (stats.items) |rs| {
            if (rs.list != 0 or rs.stat == 72 or rs.stat == 73 or rs.stat == 204 or rs.stat < 0 or rs.stat >= 512) continue; // ISC ids fit the 512-slot StatList
            player.stats.add(@fromBackingInt(@as(u16, @intCast(rs.stat))), rs.value * sign);
        }
    }

    /// Save base attributes. Equipped gear is reapplied separately on the next join.
    pub fn withoutEquipment(self: *GameInstance, c: *Client, unit: *const sim.Unit) sim.Unit {
        var base = unit.*;
        if (c.shrine) |row| adjustShrine(&base, row, -1);
        var temporary = c.buffs;
        temporary.clearAll(&base);
        if (self.levels.get(c.level_id)) |ls| {
            if (ls.curses.get(unit.unit_id)) |active| {
                var curse = active;
                curse.clearAll(&base);
            }
        }
        if (c.learned) |book| self.adjustPassives(&base, book, -1);
        c.set_effects.apply(&base, -1);
        c.charm_effects.apply(&base, -1);
        if (c.corpse_id != 0) return base;
        var gear = c.equipped.iterator();
        while (gear.next()) |entry| if (entry.key_ptr.* <= 10) self.applyItemMods(&base, entry.value_ptr, false);
        return base;
    }

    // A one-slot request cannot silently leave incompatible gear in the
    // other hand. A two-slot exchange checks both displaced items instead.
    fn handsCompatible(self: *GameInstance, class: u32, first: *const StoredItem, second: *const StoredItem) bool {
        const tables = &self.item_tables.?;
        var weapons: u8 = 0;
        var claws: u8 = 0;
        var ammo_present = false;
        for ([_]*const StoredItem{ first, second }, [_]*const StoredItem{ second, first }) |item, other| {
            const ref = tables.itemRef(std.mem.sliceTo(&item.code, 0)) orelse return false;
            const tbl = tables.itemTable(ref.table);
            const kind = tbl.str(ref.row, "type");
            const row = tables.itype_by_code.get(kind) orelse return false;
            const shoots = tables.item_types.str(row, "Shoots");
            if (shoots.len > 0) {
                const ammo = tables.itemRef(std.mem.sliceTo(&other.code, 0)) orelse return false;
                return std.mem.eql(u8, shoots, tables.itemTable(ammo.table).str(ammo.row, "type"));
            }
            if (ref.table == .misc) ammo_present = true;
            if (ref.table != .weapons) continue;
            if (tbl.int(ref.row, "2handed") != 0 and (class != 4 or tbl.int(ref.row, "1or2handed") == 0)) return false;
            if (std.mem.eql(u8, kind, "h2h") or std.mem.eql(u8, kind, "h2h2")) claws += 1;
            weapons += 1;
        }
        if (weapons == 2) return class == 4 or (class == 6 and claws == 2);
        // Ammunition requires a matching launcher when the other hand is occupied.
        return weapons == 1 and !ammo_present;
    }

    fn meetsAttributes(self: *GameInstance, wearer: *const sim.Unit, si: StoredItem, tbl: *const items.txt.Table, row: usize) bool {
        var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
        defer stats.deinit(self.gpa);
        self.rolledItemStats(&stats, &si);
        var percent: i64 = 0;
        for (stats.items) |stat| {
            if (stat.stat == 91) percent += stat.value;
        }
        for ([_][]const u8{ "reqstr", "reqdex" }, [_]sim.Stat{ .strength, .dexterity }) |column, stat| {
            const base = tbl.int(row, column);
            const reduction: i64 = if (si.drop.ethereal) 10 else 0;
            if (wearer.get(stat) < @max(0, base + @divTrunc(base * percent, 100) - reduction)) return false;
        }
        return true;
    }

    fn canWear(self: *GameInstance, c: *Client, player: *const sim.Unit, si: StoredItem, slot: u8, both: bool) bool {
        if (self.brokenGear(&si)) return false;
        if (std.mem.eql(u8, si.code[0..3], "box")) return false;
        if (c.learned != null) {
            self.ensureItemTables() catch return false;
            const tables = &self.item_tables.?;
            const ref = tables.itemRef(std.mem.sliceTo(&si.code, 0)) orelse return false;
            const tbl = tables.itemTable(ref.table);
            const opposite: u8 = switch (slot) {
                4, 5 => 9 - slot,
                11, 12 => 23 - slot,
                else => 0,
            };
            if (!both and opposite != 0) {
                if (c.equipped.getPtr(opposite)) |other| {
                    if (!self.handsCompatible(player.class_id, &si, other)) return false;
                }
            }
            var wearer = player.*;
            // The outgoing item cannot supply attributes for its replacement.
            if (slot <= 10) {
                if (c.equipped.getPtr(slot)) |prev| self.applyItemMods(&wearer, prev, false);
                if (both) if (c.equipped.getPtr(9 - slot)) |other| self.applyItemMods(&wearer, other, false);
            } else {
                for ([_]u8{ 4, 5 }) |hand| if (c.equipped.getPtr(hand)) |weapon| self.applyItemMods(&wearer, weapon, false);
                if (c.equipped.getPtr(if (slot == 11) 12 else 11)) |other| self.applyItemMods(&wearer, other, true);
            }
            var remaining = activeGear(c, false);
            if (slot <= 10) {
                remaining[slot] = null;
                if (both) remaining[9 - slot] = null;
            } else {
                remaining[4] = null;
                remaining[5] = null;
                if (c.equipped.getPtr(if (slot == 11) 12 else 11)) |other| remaining[if (slot == 11) @as(usize, 5) else 4] = other;
            }
            c.set_effects.apply(&wearer, -1);
            const prospective = self.gearEffects(remaining, &wearer, null);
            prospective.apply(&wearer, 1);
            if (!self.meetsAttributes(&wearer, si, tbl, ref.row)) return false;
            const row = tables.itype_by_code.get(tbl.str(ref.row, "type")) orelse return false;
            const types = &tables.item_types;
            const locs = [_][]const u8{ "", "head", "neck", "tors", "rarm", "larm", "rrin", "lrin", "belt", "feet", "glov", "rarm", "larm" };
            if (types.int(row, "Body") == 0 or (!std.mem.eql(u8, types.str(row, "BodyLoc1"), locs[slot]) and !std.mem.eql(u8, types.str(row, "BodyLoc2"), locs[slot]))) return false;
            const required = types.str(row, "Class");
            if (required.len != 0) {
                const classes = [_][]const u8{ "ama", "sor", "nec", "pal", "bar", "dru", "ass" };
                if (player.class_id >= classes.len or !std.mem.eql(u8, classes[player.class_id], required)) return false;
            }
        }
        const drop = &si.drop;
        if (drop.quality != .invalid) {
            self.ensureItemTables() catch return false;
            if (player.get(.level) < requiredItemLevel(&self.item_tables.?, drop)) return false;
        }
        return true;
    }

    /// Equip inventory item `guid` into BodyLocs `slot`: pull it from the grid and add its mods to the
    /// player. An occupied slot is unequipped back to the inventory first. Returns false when the item
    /// isn't carried or a needed swap can't be placed. The InteractWithBody wire command is a follow-up;
    /// this is the mechanic + stat effect that command will drive.
    fn equipItem(self: *GameInstance, c: *Client, ls: *LevelState, guid: u32, slot: u8) bool {
        return self.equipReplacing(c, ls, guid, slot, slot, null);
    }

    fn equipReplacing(self: *GameInstance, c: *Client, ls: *LevelState, guid: u32, slot: u8, old_slot: u8, destination: ?[2]u8) bool {
        if (slot == 0 or slot > 12) return false;
        const player = ls.units.getPtr(c.player_guid) orelse return false;
        const source = c.gridSource(ls, guid) orelse return false;
        const page = source.page;
        const grid = source.grid;
        const i = source.index;
        const si = grid.items[i];
        const opposite = slot != old_slot;
        if (opposite and ((slot != 4 and slot != 5) or old_slot != 9 - slot or c.equipped.contains(slot))) return false;
        if (!self.canWear(c, player, si, slot, opposite)) return false;
        const old = c.equipped.get(old_slot);
        if (opposite and self.handsCompatible(player.class_id, &si, &(old orelse return false))) return false;
        const held = c.cursor == guid;
        c.pending.ensureUnusedCapacity(self.gpa, 6 * 255) catch return false;
        // A selected storage item can leave its reserved cells after walking
        // away, but displaced gear must never be deposited remotely.
        c.equipped.ensureUnusedCapacity(self.gpa, 1) catch return false;
        _ = grid.orderedRemove(i);
        var committed = false;
        defer if (!committed) grid.insertAssumeCapacity(i, si);
        var dest: u8 = 0;
        var displaced = old;
        if (displaced) |*prev| {
            const spot = place: {
                if (destination) |pos| {
                    if (!c.canAccessGrid(ls, page)) return false;
                    if (page == 0) {
                        if (!c.invFitsAt(pos[0], pos[1], prev.w, prev.h)) return false;
                    } else {
                        const found = c.storageSlot(page, prev.*, pos[0], pos[1]) orelse return false;
                        if (!std.mem.eql(u8, &found, &pos)) return false;
                    }
                    dest = page;
                    break :place pos;
                }
                if (page != 0 and c.canAccessGrid(ls, page)) {
                    if (c.storageSlot(page, prev.*, si.x, si.y)) |pos| {
                        dest = page;
                        break :place pos;
                    }
                }
                c.inventory.ensureUnusedCapacity(self.gpa, 1) catch return false;
                break :place c.invFindSlot(prev.w, prev.h) orelse return false;
            };
            prev.x = spot[0];
            prev.y = spot[1];
        }
        const capacity = if (slot == 8) self.beltSize(si) else 16;
        if (slot == 8 and !self.reserveOverflow(c, capacity, if (dest == 0) displaced else null)) return false;
        committed = true;
        if (c.cursor == guid) c.cursor = null else self.emitOwnedItemPage(c, 5, &si, 0, si.x, si.y, page + 1);
        if (displaced) |prev| {
            if (slot <= 10) self.applyItemMods(player, &prev, false);
            self.emitOwnedItem(c, 8, &prev, 1, old_slot, 0);
            if (opposite) _ = c.equipped.remove(old_slot);
            if (dest == 0) c.inventory.appendAssumeCapacity(prev) else grid.appendAssumeCapacity(prev);
            self.emitOwnedItemPage(c, 4, &prev, 0, prev.x, prev.y, dest + 1);
            if (held) {
                c.cursor = prev.guid;
                self.emitOwnedItemPage(c, 5, &prev, 4, 0, 0, dest + 1);
            }
        }
        c.equipped.putAssumeCapacity(slot, si);
        if (slot <= 10) self.applyItemMods(player, &si, true);
        self.refreshEquipmentSkills(c, player);
        self.emitOwnedItem(c, 6, &si, 1, slot, 0);
        if (slot == 8) self.unloadOverflow(c, capacity);
        return true;
    }

    fn requiredItemLevel(t: *const items.Tables, drop: *const items.Drop) i64 {
        const ref = t.itemRef(drop.code()) orelse return 1;
        var level = t.itemTable(ref.table).int(ref.row, "levelreq");
        if (drop.unique_id != 0) level = @max(level, t.unique_items.int(drop.unique_id - 1, "lvl req"));
        if (drop.set_id != 0) level = @max(level, t.set_items.int(drop.set_id - 1, "lvl req"));
        if (drop.auto_prefix_id != 0 and drop.auto_prefix_id <= t.auto_magic.rowCount()) level = @max(level, t.auto_magic.int(drop.auto_prefix_id - 1, "levelreq"));
        var affixes: i64 = 0;
        for ([_]u16{drop.prefix_id} ++ drop.rare_prefix_ids) |id| {
            if (id == 0) continue;
            affixes += 1;
            level = @max(level, t.magic_prefix.int(id - 1, "levelreq"));
        }
        for ([_]u16{drop.suffix_id} ++ drop.rare_suffix_ids) |id| {
            if (id == 0) continue;
            affixes += 1;
            level = @max(level, t.magic_suffix.int(id - 1, "levelreq"));
        }
        if (drop.quality == .crafted) level += 10 + 3 * affixes;
        level += drop.level_penalty;
        for (drop.fillers[0..drop.filled()]) |*f| {
            const part = f.drop();
            level = @max(level, requiredItemLevel(t, &part));
        }
        return @min(99, level);
    }

    fn emitOwnedItem(self: *GameInstance, c: *Client, action: u8, si: *const StoredItem, dest: u8, a: u16, b: u16) void {
        self.emitOwnedItemPage(c, action, si, dest, a, b, 1);
    }

    fn emitOwnedItemPage(self: *GameInstance, c: *Client, action: u8, si: *const StoredItem, dest: u8, a: u16, b: u16, page_raw: u8) void {
        self.emitForOwner(c, false, action, si, dest, a, b, page_raw);
    }

    fn emitForOwner(self: *GameInstance, c: *Client, hireling: bool, action: u8, si: *const StoredItem, dest: u8, a: u16, b: u16, page_raw: u8) void {
        self.emitForGuid(c, if (hireling) c.merc_guid else c.player_guid, hireling, action, si, dest, a, b, page_raw);
    }

    fn emitForGuid(self: *GameInstance, c: *Client, owner: u32, hireling: bool, action: u8, si: *const StoredItem, dest: u8, a: u16, b: u16, page_raw: u8) void {
        var body: [239]u8 = @splat(0);
        var n: usize = 0;
        if (si.drop.quality != .invalid) {
            n = self.serializeItemPage(&body, si, dest, a, b, page_raw);
        } else {
            var it = items.wire.Item{
                .flags = items.wire.flag.COMPACT,
                .version = 0x60,
                .dest = dest,
                .code = si.code,
                .compact = true,
                .quantity = @intCast(@min(65535, self.stackQuantity(std.mem.sliceTo(&si.code, 0), si.quantity))),
                .d2r_v105 = true,
            };
            if (dest == 0 or dest == 2) {
                it.x = a;
                it.y = b;
                it.page_raw = page_raw;
            } else if (dest == 1) {
                it.body_loc = @intCast(a);
            }
            var cl: u8 = 0;
            while (cl < 4 and si.code[cl] != 0 and si.code[cl] != ' ') cl += 1;
            it.code_len = cl;
            n = items.wire.writeItemInto(&body, &it);
        }
        var abuf: [255]u8 = undefined;
        self.queueToClient(c, (sc.ItemActionOwned{
            .action = action,
            .guid = si.guid,
            .owner_type = @intFromBool(hireling),
            .owner_guid = owner,
            .body = body[0..n],
        }).encode(&abuf));
        if (action == 4 or action == 6) self.emitSocketContents(c, si);
    }

    fn emitSocketContents(self: *GameInstance, c: *Client, si: *const StoredItem) void {
        var body: [239]u8 = @splat(0);
        var abuf: [252]u8 = undefined;
        // The socket attachment uses the host item as its owner. Keep child
        // GUIDs stable when the same host is moved or refreshed.
        for (si.drop.fillers[0..si.drop.filled()], 0..) |*part, i| {
            const drop = part.drop();
            const child = StoredItem{ .guid = part.guid, .code = drop.item_code, .drop = drop, .item_seed = drop.item_seed, .x = @intCast(i), .y = 0, .w = 1, .h = 1 };
            const size = self.serializeItemPage(&body, &child, items.wire.Mode.socketed, child.x, 0, 0);
            self.queueToClient(c, (sc.ItemActionOwned{
                .action = 0x13,
                .guid = child.guid,
                .owner_type = 4,
                .owner_guid = si.guid,
                .body = body[0..size],
            }).encode(&abuf));
        }
    }

    fn serializeItem(self: *GameInstance, out: []u8, si: *const StoredItem, dest: u8, a: u16, b: u16) usize {
        return self.serializeItemPage(out, si, dest, a, b, 1);
    }

    /// Serialize a stored/equipped item to the S->C wire bit-stream (items.wire.writeItem) into `out`,
    /// returning the byte length. Builds the wire Item from the StoredItem's Drop identity + its rolled
    /// mod stats, so the client renders it with its real affixes. `dest` is eItemLoc (3 ground / 1
    /// equipped / 0 stored); `a`,`b` are x,y for a ground/stored item or (body_loc, 0) equipped.
    fn serializeItemPage(self: *GameInstance, out: []u8, si: *const StoredItem, dest: u8, a: u16, b: u16, page_raw: u8) usize {
        return self.serializeItemView(out, si, dest, a, b, page_raw, true);
    }

    // Persisted IDs are one-based raw rows. Item packets use zero-based
    // indexes with the Expansion separator omitted.
    fn wireRow(table: *const items.txt.Table, id: u16) u16 {
        if (id == 0 or id > table.rowCount()) return 0;
        var index = id - 1;
        if (table.findByStr("index", "Expansion")) |split| {
            if (index > split) index -= 1;
        }
        return index;
    }

    fn serializeItemView(self: *GameInstance, out: []u8, si: *const StoredItem, dest: u8, a: u16, b: u16, page_raw: u8, identified: bool) usize {
        var it = items.wire.Item{ .flags = if (identified) items.wire.flag.IDENTIFIED else 0, .version = 0x60, .dest = dest, .d2r_v105 = true };
        it.code = si.code;
        var cl: u8 = 0;
        while (cl < 4 and si.code[cl] != 0 and si.code[cl] != ' ') cl += 1;
        it.code_len = cl;
        it.ilvl = @intCast(std.math.clamp(si.drop.item_level, 0, 127));
        it.quantity = @intCast(@min(65535, self.stackQuantity(std.mem.sliceTo(&si.code, 0), si.quantity)));
        it.quality = @fromBackingInt(@backingInt(si.drop.quality));
        if (si.drop.personalized[0] != 0) {
            it.flags |= items.wire.flag.PLAYERNAME;
            it.owner = si.drop.personalized;
        }
        if (si.drop.ethereal) it.flags |= items.wire.flag.ETHEREAL;
        if (self.brokenGear(si)) it.flags |= items.wire.flag.BROKEN;
        if (si.drop.sockets > 0) {
            it.flags |= items.wire.flag.SOCKETED;
            it.sockets = si.drop.sockets;
            it.socketed_count = @intCast(si.drop.filled());
        }
        it.automagic = si.drop.auto_prefix_id;
        const subtype = if (it.quality == .low) si.drop.low_quality_id else si.drop.quality_id;
        it.file_index = @truncate((subtype -| 1) & 7);
        it.prefix = si.drop.prefix_id;
        it.suffix = si.drop.suffix_id;
        if (si.drop.unique_id != 0 or si.drop.set_id != 0) {
            self.ensureItemTables() catch return 0;
            it.unique_id = wireRow(&self.item_tables.?.unique_items, si.drop.unique_id);
            it.set_id = wireRow(&self.item_tables.?.set_items, si.drop.set_id);
        }
        if (it.quality == .rare or it.quality == .crafted) {
            it.rare_prefixes = si.drop.rare_prefix_ids;
            it.rare_suffixes = si.drop.rare_suffix_ids;
            it.rare_name1 = if (si.drop.rare_prefix_name > 0) @intCast(@min(255, 155 + @as(u32, si.drop.rare_prefix_name))) else @intCast(156 + (si.item_seed % 46));
            it.rare_name2 = if (si.drop.rare_suffix_name > 0) @intCast(@min(255, si.drop.rare_suffix_name)) else @intCast(1 + ((si.item_seed >> 8) % 155));
        }
        if (dest == 3 or dest == 5) {
            it.on_ground = true;
            it.x = a;
            it.y = b;
        } else if (dest == 0 or dest == 2 or dest == items.wire.Mode.socketed) {
            it.x = a;
            it.y = b;
            it.page_raw = page_raw; // 1 = Inventory, 5 = Personal Stash
        } else {
            it.body_loc = @intCast(a);
        }
        var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
        defer stats.deinit(self.gpa);
        // Owned items get their gem and jewel effects from the attached
        // children. Ground views have only the host record.
        var base = si.*;
        if (!it.on_ground) base.drop.fillers = @splat(.{});
        if (it.on_ground) self.rolledItemStats(&stats, &base) else _ = self.rollBaseStats(&stats, &base, .full);
        if (!it.on_ground and si.drop.runeword != 0) {
            if (self.item_tables) |*t| {
                var seed = items.rng.Seed.fromValue(si.item_seed);
                items.properties.rollRunewordStats(self.gpa, &stats, &seed, t, si.drop.runeword, .{ .code = si.drop.code(), .item_level = si.drop.item_level }) catch {};
            }
        }
        if (!it.on_ground) applyChargeUses(si, stats.items);
        stat: for (stats.items) |rs| {
            const list: u8 = if (rs.base) 7 else rs.list;
            const wire_value = switch (rs.stat) {
                6...11, 216, 217 => rs.value * 256,
                else => rs.value,
            };
            if (si.drop.filled() != 0 and rs.stat != 204) {
                for (it.stats[0..it.n_stats]) |*prev| {
                    if (prev.list == list and prev.id == rs.stat and prev.param == rs.layer) {
                        prev.value +|= wire_value;
                        continue :stat;
                    }
                }
            }
            if (it.n_stats >= items.wire.MAX_STATS or rs.stat < 0) continue;
            it.stats[it.n_stats] = .{
                .id = @intCast(rs.stat),
                .param = @intCast(std.math.clamp(rs.layer, 0, 65535)),
                .value = wire_value,
                .list = list,
            };
            it.n_stats += 1;
        }
        // The owned item header leaves at most 239 bytes for its bitstream.
        while (true) {
            @memset(out, 0);
            const written = items.wire.writeItemInto(out, &it);
            if (written <= out.len) return written;
            if (it.n_stats == 0) return 0;
            it.n_stats -= 1;
        }
    }

    /// Move an owned item between inventory (0), Cube (3) and personal stash
    /// (`container=4`, `page_raw=5`), or reposition it inside the same grid (C2S 0x18 / 0x54).
    pub fn moveItemToBuffer(self: *GameInstance, c: *Client, ls: *LevelState, guid: u32, req_x: u8, req_y: u8, container: u32) bool {
        if (c.cursor != null and c.cursor != guid) return false;
        if (c.cursor == guid and c.shared_ids[0] != 0) {
            if (cursorSource(c, ls, guid)) |src| {
                if (src.page >= 6) {
                    if (container != 0 and container != 3 and container != 4) return false;
                    const player = ls.units.getPtr(c.player_guid) orelse return false;
                    return self.placeSharedCursor(c, ls, player, src, container, req_x, req_y);
                }
            }
        }
        if (!c.canAccessGrid(ls, container)) return false;
        if (container == 3) {
            c.cube.ensureUnusedCapacity(self.gpa, 1) catch return false;
        } else if (container == 4) {
            c.stash.ensureUnusedCapacity(self.gpa, 1) catch return false;
        } else {
            c.inventory.ensureUnusedCapacity(self.gpa, 1) catch return false;
        }
        var found: ?StoredItem = null;
        var src_kind: u8 = 0; // 0=inv, 1=equipped, 2=belt, 3=cube, 4=stash
        var src_slot: u8 = 0;
        var src_page: u8 = 1;

        for (c.inventory.items, 0..) |it, i| {
            if (it.guid == guid) {
                if (container == 3 and std.mem.eql(u8, it.code[0..3], "box")) return false;
                found = c.inventory.orderedRemove(i);
                src_kind = 0;
                src_page = 1;
                break;
            }
        }
        if (found == null) {
            for (c.stash.items, 0..) |it, i| {
                if (it.guid == guid) {
                    if (container == 3 and std.mem.eql(u8, it.code[0..3], "box")) return false;
                    if (c.cursor != guid and !c.canAccessGrid(ls, 4)) return false;
                    found = c.stash.orderedRemove(i);
                    src_kind = 4;
                    src_page = 5;
                    break;
                }
            }
        }
        if (found == null) {
            for (c.belt.items, 0..) |it, i| {
                if (it.guid == guid) {
                    found = c.belt.orderedRemove(i);
                    src_kind = 2;
                    break;
                }
            }
        }
        if (found == null) {
            for (c.cube.items, 0..) |it, i| {
                if (it.guid != guid) continue;
                if (c.cursor != guid and !c.canAccessGrid(ls, 3)) return false;
                found = c.cube.orderedRemove(i);
                src_kind = 3;
                src_page = 4;
                break;
            }
        }
        if (found == null and c.corpse_id == 0) {
            var eq_it = c.equipped.iterator();
            while (eq_it.next()) |e| {
                if (e.value_ptr.guid == guid) {
                    found = e.value_ptr.*;
                    src_slot = e.key_ptr.*;
                    src_kind = 1;
                    break;
                }
            }
        }
        var si = found orelse return false;
        const orig_x = si.x;
        const orig_y = si.y;

        const placed: ?[2]u8 = if (container != 0) c.storageSlot(container, si, req_x, req_y) else blk: {
            if (c.invFitsAt(req_x, req_y, si.w, si.h)) break :blk .{ req_x, req_y };
            break :blk c.invFindSlot(si.w, si.h);
        };

        if (placed) |pos| {
            if (src_kind == 1) {
                if (src_slot == 8) {
                    var removed = si;
                    removed.x = pos[0];
                    removed.y = pos[1];
                    if (!self.reserveOverflow(c, 4, if (container == 0) removed else null)) return false;
                }
                _ = c.equipped.remove(src_slot);
                if (src_slot <= 10) if (ls.units.getPtr(c.player_guid)) |p| {
                    self.applyItemMods(p, &si, false);
                    self.refreshEquipmentSkills(c, p);
                };
            }
            if (c.cursor == guid) {
                c.cursor = null;
            } else if (src_kind == 2) {
                self.emitOwnedItemPage(c, 0x0f, &si, 2, orig_x, 0, 0);
                self.shiftBelt(c, orig_x);
            } else if (src_kind == 1) {
                self.emitOwnedItem(c, 0x08, &si, 1, src_slot, 0);
            } else {
                self.emitOwnedItemPage(c, 0x05, &si, 0, orig_x, orig_y, src_page);
            }
            si.x = pos[0];
            si.y = pos[1];
            if (container == 3) {
                c.cube.appendAssumeCapacity(si);
                self.emitOwnedItemPage(c, 0x04, &si, 0, si.x, si.y, 4);
            } else if (container == 4) {
                c.stash.append(self.gpa, si) catch return false;
                self.emitOwnedItemPage(c, 0x04, &si, 0, si.x, si.y, 5);
            } else {
                c.inventory.append(self.gpa, si) catch return false;
                self.emitOwnedItemPage(c, 0x04, &si, 0, si.x, si.y, 1);
            }
            if (src_slot == 8) self.unloadOverflow(c, 4);
            if (si.drop.isCharm()) {
                if (ls.units.getPtr(c.player_guid)) |unit| self.refreshEquipmentSkills(c, unit);
            }
            return true;
        }

        // Destination full: restore item to its source container.
        if (src_kind == 2) {
            c.belt.appendAssumeCapacity(si);
        } else if (src_kind == 3) {
            c.cube.appendAssumeCapacity(si);
        } else if (src_kind == 4) {
            c.stash.append(self.gpa, si) catch {};
        } else if (src_kind == 0) {
            c.inventory.appendAssumeCapacity(si);
        }
        return false;
    }

    pub const RestoreSlot = struct {
        container: u8,
        body_loc: u8,
        x: u8,
        y: u8,
        code: [4]u8,
        w: u8 = 0,
        h: u8 = 0,
    };

    // Use the live placement rules including first-fit repair of legacy
    // coordinates. Temporary footprints reserve list capacity and are
    // discarded on every exit. No equipment, stats, GUIDs or packets change.
    pub fn prepareRestore(self: *GameInstance, c: *Client, slots: []RestoreSlot, has_merc: bool, tab_count: usize) !void {
        if (tab_count != 0 and tab_count != 3 and tab_count != 6) return error.InvalidContainer;
        const shared = tab_count != 0;
        try self.ensureItemTables();
        const bag = c.inventory.items.len;
        const belt = c.belt.items.len;
        const cube = c.cube.items.len;
        const stash = c.stash.items.len;
        if (shared and c.shared_ids[0] != 0) return error.InvalidContainer;
        defer if (shared) {
            for (&c.shared) |*tab| tab.clearRetainingCapacity();
        };
        defer {
            c.inventory.shrinkRetainingCapacity(bag);
            c.belt.shrinkRetainingCapacity(belt);
            c.cube.shrinkRetainingCapacity(cube);
            c.stash.shrinkRetainingCapacity(stash);
        }
        var equipped: [13]bool = @splat(false);
        var hire: [6]bool = @splat(false);
        var worn: u32 = 0;
        for (slots) |*slot| {
            const dims = self.item_tables.?.itemDims(std.mem.sliceTo(&slot.code, 0)) orelse return error.UnknownItem;
            slot.w = dims[0];
            slot.h = dims[1];
            var si = StoredItem{ .guid = 0, .code = slot.code, .x = slot.x, .y = slot.y, .w = slot.w, .h = slot.h };
            const loc = slot.body_loc;
            switch (slot.container) {
                0 => {
                    if (!c.invFitsAt(si.x, si.y, si.w, si.h)) {
                        const xy = c.invFindSlot(si.w, si.h) orelse return error.NoSpace;
                        si.x = xy[0];
                        si.y = xy[1];
                    }
                    try c.inventory.append(self.gpa, si);
                },
                1 => {
                    if (loc == 0 or loc >= equipped.len or equipped[loc] or c.equipped.contains(loc)) return error.InvalidEquipment;
                    equipped[loc] = true;
                    worn += 1;
                },
                2 => {
                    if (si.x >= 16) return error.InvalidBelt;
                    for (c.belt.items) |item| if (item.x == si.x) return error.InvalidBelt;
                    try c.belt.append(self.gpa, si);
                },
                3, 4 => {
                    const xy = c.storageSlot(slot.container, si, si.x, si.y) orelse return error.NoSpace;
                    si.x = xy[0];
                    si.y = xy[1];
                    const grid = if (slot.container == 3) &c.cube else &c.stash;
                    try grid.append(self.gpa, si);
                },
                5 => {
                    if (!has_merc or !validHireSlot(loc) or hire[loc] or c.merc_gear[loc] != null) return error.InvalidHireSlot;
                    hire[loc] = true;
                },
                6...11 => {
                    if (slot.container - 6 >= tab_count or !self.shareable(&si)) return error.InvalidContainer;
                    const xy = c.storageSlot(slot.container, si, si.x, si.y) orelse return error.NoSpace;
                    if (xy[0] != si.x or xy[1] != si.y) return error.NoSpace;
                    try c.shared[slot.container - 6].append(self.gpa, si);
                },
                else => return error.InvalidContainer,
            }
            slot.x = si.x;
            slot.y = si.y;
        }
        try c.equipped.ensureUnusedCapacity(self.gpa, worn);
        if (shared) {
            for (c.shared_ids[0..tab_count]) |*id| id.* = self.allocGuid();
        }
    }

    /// Install a slot reserved by prepareRestore. Placement cannot fail
    /// after the hireling or earlier items have already been installed.
    pub fn loadPersistedItem(
        self: *GameInstance,
        c: *Client,
        slot: RestoreSlot,
        quantity: i32,
        quality_raw: u8,
        ilvl: u8,
        prefix_id: u16,
        suffix_id: u16,
        unique_id: u16,
        set_id: u16,
        item_seed: u32,
        wear: u8,
        traits: u8,
        recipe: u16,
        level_penalty: u8,
        mods: [11]u16,
        personalized: [16]u8,
        charge_uses: [8]u8,
        fillers: [6]Filler,
        runeword: u16,
    ) void {
        const code = slot.code;
        const code_slice = std.mem.sliceTo(&code, 0);
        const container = slot.container;
        const body_loc = slot.body_loc;
        const q: items.Quality = if (quality_raw <= 8) @fromBackingInt(quality_raw) else .invalid;
        var drop = items.Drop{};
        if (q != .invalid) {
            drop = .{
                .kind = .item,
                .item_code = code,
                .item_level = ilvl,
                .quality = q,
                .sockets = traits & 7,
                .ethereal = traits & 8 != 0,
                .recharged = traits & 16 != 0,
                .craft_recipe = recipe,
                .personalized = personalized,
                .charge_uses = charge_uses,
                .fillers = fillers,
                .runeword = runeword,
                .level_penalty = level_penalty,
                .rare_prefix_ids = mods[0..3].*,
                .rare_suffix_ids = mods[3..6].*,
                .rare_prefix_name = mods[6],
                .rare_suffix_name = mods[7],
                .auto_prefix_id = mods[8],
                .quality_id = mods[9],
                .low_quality_id = mods[10],
                .prefix_id = prefix_id,
                .suffix_id = suffix_id,
                .unique_id = unique_id,
                .set_id = set_id,
                .quantity = self.stackQuantity(code_slice, quantity),
                .item_seed = item_seed,
            };
        }
        var si = StoredItem{
            .wear = wear,
            .guid = self.allocGuid(),
            .code = code,
            .quantity = self.stackQuantity(code_slice, quantity),
            .x = slot.x,
            .y = slot.y,
            .w = slot.w,
            .h = slot.h,
            .drop = drop,
            .item_seed = item_seed,
        };
        for (si.drop.fillers[0..si.drop.filled()]) |*part| part.guid = self.allocGuid();
        if (container >= 6) {
            c.shared[container - 6].appendAssumeCapacity(si);
            self.emitForGuid(c, c.shared_ids[container - 6], false, 4, &si, 0, si.x, si.y, 5);
        } else if (container == 5) {
            c.merc_gear[body_loc] = si;
            if (self.levels.get(c.level_id)) |ls| {
                if (ls.units.getPtr(c.merc_guid)) |merc| {
                    self.hireItemMods(merc, &si, true);
                    self.refreshMercSets(c, merc);
                }
            }
        } else if (container == 1) {
            c.equipped.putAssumeCapacity(body_loc, si);
            if (self.levels.get(c.level_id)) |ls| {
                if (body_loc <= 10) if (ls.units.getPtr(c.player_guid)) |p| self.applyItemMods(p, &si, true);
            }
            self.emitOwnedItem(c, 0x06, &si, 1, body_loc, 0);
        } else if (container == 2) {
            c.belt.appendAssumeCapacity(si);
            self.emitOwnedItemPage(c, 0x0e, &si, 2, si.x, 0, 0);
        } else {
            const grid = switch (container) {
                0 => &c.inventory,
                3 => &c.cube,
                4 => &c.stash,
                else => unreachable,
            };
            grid.appendAssumeCapacity(si);
            self.emitOwnedItemPage(c, 0x04, &si, 0, si.x, si.y, container + 1);
        }
    }

    /// Ensure every joining player carries a Tome of Town Portal (`tbk`, 20 scrolls) if they
    /// don't already have a tome or scroll in inventory or stash.
    pub fn ensureStarterPortalTome(self: *GameInstance, c: *Client) void {
        for (c.inventory.items) |it| {
            const s = std.mem.sliceTo(&it.code, 0);
            if (std.mem.eql(u8, s, "tbk") or std.mem.eql(u8, s, "tsc")) return;
        }
        for (c.stash.items) |it| {
            const s = std.mem.sliceTo(&it.code, 0);
            if (std.mem.eql(u8, s, "tbk") or std.mem.eql(u8, s, "tsc")) return;
        }
        var slots = [_]RestoreSlot{.{ .container = 0, .body_loc = 0, .x = 0, .y = 0, .code = .{ 't', 'b', 'k', 0 } }};
        self.prepareRestore(c, &slots, false, 0) catch return;
        self.loadPersistedItem(c, slots[0], 20, 2, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, @splat(0), @splat(0), @splat(0), @splat(.{}), 0);
    }

    fn shareable(self: *GameInstance, item: *const StoredItem) bool {
        const code = std.mem.sliceTo(&item.code, 0);
        if (std.mem.eql(u8, code, "box")) return false;
        const tables = &self.item_tables.?;
        const ref = tables.itemRef(code) orelse return false;
        return tables.itemTable(ref.table).int(ref.row, "quest") == 0;
    }

    // Keep a selected shared item in its original cells until placement, just
    // like a backpack cursor. A checkpoint or disconnect cannot lose the item.
    fn sharedCursor(self: *GameInstance, c: *Client, ls: *LevelState, player: *sim.Unit, cmd: []const u8) void {
        if (cmd.len != 13 or !nearStash(ls, player)) return;
        const id = std.mem.readInt(u32, cmd[1..5], .little);
        const owner = std.mem.readInt(u32, cmd[5..9], .little);
        if (owner == 0 or owner == 0xffffffff) return;
        const tab = std.mem.indexOfScalar(u32, &c.shared_ids, owner) orelse return;
        const x = std.math.cast(u8, std.mem.readInt(u16, cmd[9..11], .little)) orelse return;
        const y = std.math.cast(u8, std.mem.readInt(u16, cmd[11..13], .little)) orelse return;
        if (cmd[0] == 0x46) {
            if (c.cursor != null) return;
            for (c.shared[tab].items) |it| {
                if (it.guid != id or it.x != x or it.y != y) continue;
                c.pending.ensureUnusedCapacity(self.gpa, 8 * 255) catch return;
                // Action 5 picks up for its owner. A stash owner has no
                // controller, so explicitly give the local player the cursor.
                var body: [239]u8 = undefined;
                const n = self.serializeItem(&body, &it, 4, 0, 0);
                if (n == 0) return;
                var buf: [255]u8 = undefined;
                self.retireOwnedItem(c, id);
                c.cursor = id;
                self.queueToClient(c, (sc.ItemAction{ .action = 1, .guid = id, .body = body[0..n] }).encode(&buf));
                self.emitSocketContents(c, &it);
                return;
            }
        } else if (c.cursor == id) {
            const src = cursorSource(c, ls, id) orelse return;
            _ = self.placeSharedCursor(c, ls, player, src, @intCast(tab + 6), x, y);
        }
    }

    fn cursorSource(c: *Client, ls: *LevelState, id: u32) ?Client.GridSource {
        if (c.cursor != id) return null;
        for (&c.shared, 6..) |*grid, page| {
            for (grid.items, 0..) |it, i| {
                if (it.guid == id) return .{ .grid = grid, .page = @intCast(page), .index = i };
            }
        }
        return c.gridSource(ls, id);
    }

    fn placeSharedCursor(self: *GameInstance, c: *Client, ls: *LevelState, player: *sim.Unit, src: Client.GridSource, page: u32, x: u8, y: u8) bool {
        if (!player.isAlive() or !nearStash(ls, player)) return false;
        const original = src.grid.items[src.index];
        // Returning a previous-season item to its original cell cancels pickup.
        if (page >= 9 and (src.page != page or original.x != x or original.y != y)) return false;
        if (page < 6 and (!c.canAccessGrid(ls, page) or duplicateCharm(c, &original.drop))) return false;
        if (!self.shareable(&original)) return false;
        const dst = switch (page) {
            0 => &c.inventory,
            3 => &c.cube,
            4 => &c.stash,
            6...11 => &c.shared[page - 6],
            else => return false,
        };
        dst.ensureUnusedCapacity(self.gpa, 1) catch return false;
        c.pending.ensureUnusedCapacity(self.gpa, 15 * 255) catch return false;
        var moved = src.grid.orderedRemove(src.index);
        var committed = false;
        defer if (!committed) src.grid.insertAssumeCapacity(src.index, original);
        if (page == 0) {
            if (!c.invFitsAt(x, y, moved.w, moved.h)) return false;
        } else {
            const xy = c.storageSlot(page, moved, x, y) orelse return false;
            if (xy[0] != x or xy[1] != y) return false;
        }
        moved.x = x;
        moved.y = y;
        dst.appendAssumeCapacity(moved);
        committed = true;
        c.cursor = null;
        if (page >= 6) {
            self.closeLocalCursor(c, &original, src.page);
            self.retireOwnedItem(c, moved.guid);
        }
        self.emitForGuid(c, if (page >= 6) c.shared_ids[page - 6] else c.player_guid, false, 4, &moved, 0, x, y, if (page >= 6) 5 else @intCast(page + 1));
        if (moved.drop.isCharm()) self.refreshEquipmentSkills(c, player);
        return true;
    }

    // A remove or a new owner's insert cannot clear the local cursor
    // graphic. Finish the selection before retiring the item. These
    // messages never add a second item to the saved inventory.
    fn closeLocalCursor(self: *GameInstance, c: *Client, it: *const StoredItem, source: u8) void {
        if (source < 6) {
            self.emitOwnedItemPage(c, 4, it, 0, it.x, it.y, source + 1);
        } else if (c.invFindSlot(it.w, it.h)) |slot| {
            self.emitOwnedItemPage(c, 4, it, 0, slot[0], slot[1], 1);
        } else if (c.storageSlot(4, it.*, 255, 255)) |slot| {
            self.emitOwnedItemPage(c, 4, it, 0, slot[0], slot[1], 5);
        } else if (c.hasCube()) {
            if (c.storageSlot(3, it.*, 255, 255)) |slot| {
                self.emitOwnedItemPage(c, 4, it, 0, slot[0], slot[1], 4);
            }
        }
    }

    fn sharedMove(self: *GameInstance, c: *Client, ls: *LevelState, player: *sim.Unit, cmd: []const u8) void {
        if (cmd.len != 29 or c.shared_ids[0] == 0 or !nearStash(ls, player)) return;
        const id = std.mem.readInt(u32, cmd[1..5], .little);
        const owner = std.mem.readInt(u32, cmd[5..9], .little);
        if (owner == 0 or owner == 0xffffffff) return;
        const tab = std.mem.indexOfScalar(u32, &c.shared_ids, owner) orelse return;
        const from = std.mem.readInt(u32, cmd[9..13], .little);
        const to = std.mem.readInt(u32, cmd[17..21], .little);
        const withdraw = from == 4;
        if (tab >= 3 and !withdraw) return; // Previous Ladder tabs are withdrawal only.
        if ((to == 4) == withdraw or std.mem.readInt(u32, cmd[25..29], .little) != @intFromBool(withdraw)) return;
        const page = if (withdraw) to else from;
        if ((page != 0 and page != 3) or !c.canAccessGrid(ls, page)) return;
        const personal = if (page == 0) &c.inventory else &c.cube;
        const src = if (withdraw) &c.shared[tab] else personal;
        const dst = if (withdraw) personal else &c.shared[tab];
        const x = std.math.cast(u8, std.mem.readInt(u16, cmd[21..23], .little)) orelse return;
        const y = std.math.cast(u8, std.mem.readInt(u16, cmd[23..25], .little)) orelse return;
        for (src.items, 0..) |it, index| {
            if (it.guid != id) continue;
            if (it.x != std.mem.readInt(u16, cmd[13..15], .little) or it.y != std.mem.readInt(u16, cmd[15..17], .little)) return;
            if (!self.shareable(&it) or (withdraw and duplicateCharm(c, &it.drop))) return;
            if (to == 0) {
                if (!c.invFitsAt(x, y, it.w, it.h)) return;
            } else {
                const xy = c.storageSlot(if (withdraw) 3 else @intCast(tab + 6), it, x, y) orelse return;
                if (xy[0] != x or xy[1] != y) return;
            }
            dst.ensureUnusedCapacity(self.gpa, 1) catch return;
            c.pending.ensureUnusedCapacity(self.gpa, 8 * 255) catch return;
            var moved = src.orderedRemove(index);
            if (withdraw) {
                self.emitForGuid(c, owner, false, 5, &moved, 0, it.x, it.y, @intCast(from + 1));
            } else {
                // Action 5 puts the item on the local cursor. An insert for a
                // different owner cannot clear it. Retire the backpack or cube
                // instance before creating the shared owner's copy.
                self.retireOwnedItem(c, id);
            }
            moved.x = x;
            moved.y = y;
            dst.appendAssumeCapacity(moved);
            self.emitForGuid(c, if (withdraw) c.player_guid else owner, false, 4, &moved, 0, x, y, @intCast(to + 1));
            if (moved.drop.isCharm()) self.refreshEquipmentSkills(c, player);
            return;
        }
    }

    pub fn controllerBatch(self: *GameInstance, c: *Client, cmd: []const u8) void {
        if (cmd.len < 2 or (c.cursor != null and cmd[0] != 0x1e and cmd[0] != 0x1b and cmd[0] != 0x45)) return;
        const ls = self.levels.get(c.level_id) orelse return;
        const player = ls.units.getPtr(c.player_guid) orelse return;
        if (!player.isAlive()) return;
        switch (cmd[0]) {
            0x45, 0x46 => self.sharedCursor(c, ls, player, cmd),
            0x55 => self.sharedMove(c, ls, player, cmd),
            0x19 => {
                if (cmd.len != 17) return;
                const src = c.gridSource(ls, std.mem.readInt(u32, cmd[1..5], .little)) orelse return;
                const it = src.grid.items[src.index];
                if (std.mem.readInt(u32, cmd[5..9], .little) != it.x or
                    std.mem.readInt(u32, cmd[9..13], .little) != it.y or
                    std.mem.readInt(u32, cmd[13..17], .little) != src.page) return;
                _ = self.handleCommand(c, cmd[0..5]);
            },
            0x1b => {
                if (cmd.len != 13 or c.corpse_id != 0) return;
                const id = std.mem.readInt(u32, cmd[1..5], .little);
                const slot = std.math.cast(u8, std.mem.readInt(u32, cmd[5..9], .little)) orelse return;
                if (c.cursor != id or (slot != 4 and slot != 5)) return;
                const other = c.equipped.get(9 - slot) orelse return;
                if (other.guid != std.mem.readInt(u32, cmd[9..13], .little)) return;
                _ = self.equipReplacing(c, ls, id, slot, 9 - slot, null);
            },
            0x1e, 0x5a => self.exchangeHands(c, ls, player, cmd),
            0x50 => self.switchWeapons(c, player, cmd),
            0x4e => self.arrangeGrid(c, ls, cmd),
            0x5d => self.fillBelt(c, ls, cmd),
            0x24, 0x5e => self.takeFromBelt(c, ls, player, cmd),
            0x53 => {
                if (cmd.len != 21) return;
                const id = std.mem.readInt(u32, cmd[1..5], .little);
                const src = c.gridSource(ls, id) orelse return;
                if (src.page != std.mem.readInt(u32, cmd[9..13], .little)) return;
                if (!personalGridOwner(c, src.page, std.mem.readInt(u32, cmd[5..9], .little))) return;
                const item = src.grid.items[src.index];
                if (item.x != std.mem.readInt(u16, cmd[13..15], .little) or item.y != std.mem.readInt(u16, cmd[15..17], .little)) return;
                self.placeBelt(c, ls, id, 0, std.mem.readInt(u32, cmd[17..21], .little));
            },
            else => {},
        }
    }

    // The client labels the sets I and II. The simulation and saves always
    // use 4/5 for the active pair, and 11/12 for the inactive pair.
    fn switchWeapons(self: *GameInstance, c: *Client, player: *sim.Unit, cmd: []const u8) void {
        if (cmd.len != 30 or cmd[29] != @intFromBool(c.alternate_set) or c.corpse_id != 0) return;
        const slots = [_]u8{ 5, 4, 12, 11 };
        var hands: [4]?StoredItem = undefined;
        for (slots, 0..) |slot, i| {
            const item = c.equipped.get(slot);
            const expected = if (item) |it| it.guid else 0xffffffff;
            if (std.mem.readInt(u32, cmd[1 + 4 * i ..][0..4], .little) != expected) return;
            if (slot > 10) {
                if (item) |it| {
                    if (!self.canWear(c, player, it, slot, false)) return;
                }
            }
            hands[i] = item;
        }
        // Do not grant skills from the request's client-side skill snapshot.
        self.ensureSkillTables() catch return;
        c.pending.ensureUnusedCapacity(self.gpa, 8 * 255 + 27) catch return;
        for (slots, hands) |slot, item| {
            if (item) |it| {
                if (slot <= 10) self.applyItemMods(player, &it, false);
                self.emitOwnedItem(c, 8, &it, 1, slot, 0);
                _ = c.equipped.remove(slot);
            }
        }
        for (slots, 0..) |slot, i| {
            if (hands[i ^ 2]) |it| {
                c.equipped.putAssumeCapacity(slot, it);
                if (slot <= 10) self.applyItemMods(player, &it, true);
                self.emitOwnedItem(c, 6, &it, 1, slot, 0);
            }
        }
        player.weapon = self.attackWeapon(c, DEFAULT_SKILL);
        c.sequence = null;
        c.alternate_set = !c.alternate_set;
        self.refreshEquipmentSkills(c, player);
        self.queueToClient(c, &.{0x97});
        for (0..2) |i| std.mem.swap(u32, &c.skill_sources[i], &c.skill_sources[i + 2]);
        std.mem.swap(u16, &c.left_skill, &c.alternate_left);
        std.mem.swap(u16, &c.right_skill, &c.alternate_right);
        self.syncWeaponSkills(c);
    }

    pub fn restoreWeaponSets(self: *GameInstance, c: *Client, state: *const [9]u8) void {
        const book = c.learned orelse return;
        self.ensureSkillTables() catch return;
        c.alternate_set = state[0] == 1;
        c.skill_sources = @splat(0xffffffff);
        for ([_]*u16{ &c.left_skill, &c.right_skill, &c.alternate_left, &c.alternate_right }, 0..) |selected, i| {
            const id = std.mem.readInt(u16, state[1 + 2 * i ..][0..2], .little);
            selected.* = if (id < 6 or book.get(id) > 0) id else DEFAULT_SKILL;
        }
        if (c.alternate_set) self.queueToClient(c, &.{0x97});
        self.syncWeaponSkills(c);
    }

    fn syncWeaponSkills(self: *GameInstance, c: *Client) void {
        c.active_aura = 0;
        if (self.skills.?.byId(c.right_skill)) |sd| {
            if (sd.is_aura) c.active_aura = c.right_skill;
        }
        self.sendSelectedSkill(c, true);
        self.sendSelectedSkill(c, false);
    }

    fn sendSelectedSkill(self: *GameInstance, c: *Client, left: bool) void {
        var pkt: [13]u8 = @splat(0xff);
        pkt[0] = 0x23;
        pkt[1] = 0;
        std.mem.writeInt(u32, pkt[2..6], c.player_guid, .little);
        pkt[6] = if (left) 0x80 else 0;
        std.mem.writeInt(u16, pkt[7..9], if (left) c.left_skill else c.right_skill, .little);
        std.mem.writeInt(u32, pkt[9..13], c.skill_sources[@intFromBool(!left)], .little);
        self.queueToClient(c, &pkt);
    }

    // 0x5a returns both worn items to the source grid. 0x1e carries
    // only the other hand's cell and leaves the target item on the cursor.
    fn exchangeHands(self: *GameInstance, c: *Client, ls: *LevelState, player: *sim.Unit, cmd: []const u8) void {
        const quick = cmd[0] == 0x5a;
        if (cmd.len != @as(usize, if (quick) 37 else 21) or c.corpse_id != 0) return;
        const guid = std.mem.readInt(u32, cmd[1..5], .little);
        const src = c.gridSource(ls, guid) orelse return;
        if (!c.canAccessGrid(ls, src.page)) return;
        const incoming = src.grid.items[src.index];
        const tail = if (quick) cmd[25..] else cmd[13..];
        const raw_slot = std.mem.readInt(u32, tail[0..4], .little);
        if (raw_slot != 4 and raw_slot != 5) return;
        const slot: u8 = @intCast(raw_slot);
        var target = c.equipped.get(slot) orelse return;
        var other = c.equipped.get(9 - slot) orelse return;
        if (target.guid != std.mem.readInt(u32, cmd[5..9], .little) or other.guid != std.mem.readInt(u32, cmd[9..13], .little)) return;
        if (quick) {
            const owner = std.mem.readInt(u32, cmd[13..17], .little);
            if (owner != c.player_guid and owner != 0xffffffff) return;
            if (std.mem.readInt(u32, cmd[17..21], .little) != src.page or std.mem.readInt(u16, cmd[21..23], .little) != incoming.x or std.mem.readInt(u16, cmd[23..25], .little) != incoming.y) return;
        } else if (c.cursor != guid) return;
        self.ensureItemTables() catch return;
        const tables = &self.item_tables.?;
        const ref = tables.itemRef(std.mem.sliceTo(&incoming.code, 0)) orelse return;
        if (ref.table != .weapons or tables.weapons.int(ref.row, "2handed") == 0 or !self.canWear(c, player, incoming, slot, true)) return;

        // Reserve both destinations before updating equipment or queueing packets.
        src.grid.ensureUnusedCapacity(self.gpa, 1) catch return;
        c.pending.ensureUnusedCapacity(self.gpa, 6 * 255) catch return;
        _ = src.grid.orderedRemove(src.index);
        const before = src.grid.items.len;
        var committed = false;
        defer if (!committed) {
            src.grid.items.len = before;
            src.grid.insertAssumeCapacity(src.index, incoming);
        };
        for ([_]*StoredItem{ &other, &target }, 0..) |item, i| {
            const requested = quick or i == 0;
            const x: u8 = if (requested) std.math.cast(u8, std.mem.readInt(u16, tail[4 + 4 * i ..][0..2], .little)) orelse return else incoming.x;
            const y: u8 = if (requested) std.math.cast(u8, std.mem.readInt(u16, tail[6 + 4 * i ..][0..2], .little)) orelse return else incoming.y;
            const pos = place: {
                if (src.page != 0) break :place c.storageSlot(src.page, item.*, x, y) orelse return;
                if (c.invFitsAt(x, y, item.w, item.h)) break :place [2]u8{ x, y };
                if (requested) return;
                break :place c.invFindSlot(item.w, item.h) orelse return;
            };
            if (requested and (x != pos[0] or y != pos[1])) return;
            item.x = pos[0];
            item.y = pos[1];
            src.grid.appendAssumeCapacity(item.*);
        }
        committed = true;
        if (quick) self.emitOwnedItemPage(c, 5, &incoming, 0, incoming.x, incoming.y, src.page + 1);
        self.applyItemMods(player, &other, false);
        self.applyItemMods(player, &target, false);
        _ = c.equipped.remove(9 - slot);
        c.equipped.getPtr(slot).?.* = incoming;
        self.applyItemMods(player, &incoming, true);
        self.refreshEquipmentSkills(c, player);
        self.emitOwnedItem(c, 8, &other, 1, 9 - slot, 0);
        self.emitOwnedItem(c, 8, &target, 1, slot, 0);
        self.emitOwnedItemPage(c, 4, &other, 0, other.x, other.y, src.page + 1);
        self.emitOwnedItemPage(c, 4, &target, 0, target.x, target.y, src.page + 1);
        self.emitOwnedItem(c, 6, &incoming, 1, slot, 0);
        if (!quick) {
            c.cursor = target.guid;
            self.emitOwnedItemPage(c, 5, &target, 4, 0, 0, src.page + 1);
        }
    }

    // Sort packets can exchange the positions of two items in a full grid.
    // Validate the final layout, including stationary items, before emitting
    // any removals. Only the player's own grids are supported here.
    fn arrangeGrid(self: *GameInstance, c: *Client, ls: *LevelState, cmd: []const u8) void {
        if (cmd.len < 7 or std.mem.readInt(u32, cmd[2..6], .little) != c.player_guid) return;
        const count = @as(usize, cmd[6]) + 1;
        if (cmd.len != 7 + 5 * count) return;
        const page = cmd[1];
        const grid = switch (page) {
            0 => c.inventory.items,
            3 => c.cube.items,
            4 => c.stash.items,
            else => return,
        };
        const width: usize = if (page == 3) 3 else if (page == 4) STASH_W else INV_W;
        const height: usize = if (page == 3) 4 else if (page == 4) STASH_H else INV_H;
        if (count > grid.len or grid.len > width * height or !c.canAccessGrid(ls, page)) return;
        const max_cells = STASH_W * STASH_H;
        var destinations: [max_cells]?u8 = @splat(null);
        for (0..count) |i| {
            const row = cmd[7 + i * 5 ..];
            const guid = std.mem.readInt(u32, row[0..4], .little);
            const index = for (grid, 0..) |item, index| {
                if (item.guid == guid) break index;
            } else return;
            if (destinations[index] != null) return;
            destinations[index] = row[4];
        }
        var occupied: [max_cells]bool = @splat(false);
        var changes: usize = 0;
        for (grid, 0..) |item, i| {
            const x: usize = if (destinations[i]) |d| d & 15 else item.x;
            const y: usize = if (destinations[i]) |d| d >> 4 else item.y;
            if (item.w == 0 or item.h == 0 or x + item.w > width or y + item.h > height) return;
            for (y..y + item.h) |r| {
                for (x..x + item.w) |col| {
                    const cell = r * width + col;
                    if (occupied[cell]) return;
                    occupied[cell] = true;
                }
            }
            if (x == item.x and y == item.y) destinations[i] = null else changes += 1;
        }
        if (changes == 0) return;
        c.pending.ensureUnusedCapacity(self.gpa, changes * 2 * 255) catch return;
        for (grid, 0..) |*item, i| {
            if (destinations[i] != null) self.emitOwnedItemPage(c, 5, item, 0, item.x, item.y, page + 1);
        }
        for (grid, 0..) |*item, i| {
            const d = destinations[i] orelse continue;
            item.x = d & 15;
            item.y = d >> 4;
            self.emitOwnedItemPage(c, 4, item, 0, item.x, item.y, page + 1);
        }
    }

    // Each refill row identifies the original backpack cell and belt slot.
    fn fillBelt(self: *GameInstance, c: *Client, ls: *LevelState, cmd: []const u8) void {
        const count: usize = cmd[1];
        if (cmd.len != 98 or count == 0 or count > 16) return;
        self.ensureItemTables() catch return;
        const cap = self.beltCapacity(c);
        var used: [16]bool = @splat(false);
        for (c.belt.items) |it| {
            if (it.x >= used.len) return;
            used[it.x] = true;
        }
        var ids: [16]u32 = undefined;
        for (0..count) |i| {
            const row = cmd[2 + i * 6 ..];
            const guid = std.mem.readInt(u32, row[0..4], .little);
            if (row[5] >= cap or used[row[5]] or std.mem.indexOfScalar(u32, ids[0..i], guid) != null) return;
            const src = c.gridSource(ls, guid) orelse return;
            if (src.page != 0) return;
            const it = src.grid.items[src.index];
            if (it.x != row[4] & 15 or it.y != row[4] >> 4 or !self.beltEligible(it)) return;
            used[row[5]] = true;
            ids[i] = guid;
        }
        c.belt.ensureUnusedCapacity(self.gpa, count) catch return;
        c.pending.ensureUnusedCapacity(self.gpa, count * 2 * 255) catch return;
        for (ids[0..count], 0..) |id, i| self.placeBelt(c, ls, id, 0, cmd[7 + i * 6]);
    }

    /// Controller packets carry both ends of a move. Do not resolve a
    /// delayed request using only the item's current GUID.
    pub fn controllerGear(self: *GameInstance, c: *Client, cmd: []const u8) void {
        if (cmd.len == 0 or cmd.len != @as(usize, if (cmd[0] == 0x57) 29 else 21)) return;
        const ls = self.levels.get(c.level_id) orelse return;
        const player = ls.units.getPtr(c.player_guid) orelse return;
        if (!player.isAlive()) return;
        const guid = std.mem.readInt(u32, cmd[1..5], .little);
        if (guid == 0 or guid == 0xffffffff) return;
        if (cmd[0] == 0x58) {
            if (c.corpse_id != 0) return;
            var worn = c.equipped.valueIterator();
            while (worn.next()) |item| {
                if (item.guid == guid) break;
            } else return;
        } else {
            const offset: usize = switch (cmd[0]) {
                0x54 => 5,
                0x56 => 9,
                0x57 => 13,
                else => return,
            };
            const source = c.gridSource(ls, guid) orelse return;
            const item = source.grid.items[source.index];
            const page = std.mem.readInt(u32, cmd[offset..][0..4], .little);
            const xy = std.mem.readInt(u32, cmd[offset + 4 ..][0..4], .little);
            if (page != source.page or xy != (@as(u32, item.x) | (@as(u32, item.y) << 16))) return;
            if (cmd[0] != 0x54) {
                if (c.corpse_id != 0) return;
                const slot = std.math.cast(u8, std.mem.readInt(u32, cmd[offset + 8 ..][0..4], .little)) orelse return;
                if (cmd[0] == 0x57) {
                    const displaced = std.mem.readInt(u32, cmd[5..9], .little);
                    if (c.equipped.get(slot)) |old| {
                        if (old.guid != displaced) return;
                    } else {
                        if (slot != 4 and slot != 5) return;
                        const other = c.equipped.get(9 - slot) orelse return;
                        if (other.guid != displaced or c.cursor != null) return;
                        const x = std.math.cast(u8, std.mem.readInt(u16, cmd[25..27], .little)) orelse return;
                        const y = std.math.cast(u8, std.mem.readInt(u16, cmd[27..29], .little)) orelse return;
                        _ = self.equipReplacing(c, ls, guid, slot, 9 - slot, .{ x, y });
                        return;
                    }
                }
                _ = self.equipItem(c, ls, guid, slot);
                return;
            }
        }
        const dest = if (cmd[0] == 0x58) std.mem.readInt(u32, cmd[9..13], .little) else std.mem.readInt(u32, cmd[13..17], .little);
        const x = bufferCoord(std.mem.readInt(u16, cmd[17..19], .little)) orelse return;
        const y = bufferCoord(std.mem.readInt(u16, cmd[19..21], .little)) orelse return;
        _ = self.moveItemToBuffer(c, ls, guid, x, y, if (dest == 5 and cmd[0] == 0x54) 4 else dest);
    }

    fn bufferCoord(raw: u32) ?u8 {
        // Retain both controller and legacy auto-placement sentinels.
        return switch (raw) {
            0xffff, 0xffffffff => 255,
            else => std.math.cast(u8, raw),
        };
    }

    fn beltCapacity(self: *GameInstance, c: *Client) u32 {
        if (c.corpse_id != 0) return 4;
        return self.beltSize(c.equipped.get(8) orelse return 4);
    }

    fn beltSize(self: *GameInstance, waist: StoredItem) u32 {
        self.ensureItemTables() catch return 4;
        const tables = &self.item_tables.?;
        const ref = tables.itemRef(std.mem.sliceTo(&waist.code, 0)) orelse return 4;
        const tbl = tables.itemTable(ref.table);
        const row = tbl.int(ref.row, "belt");
        if (row < 0 or row >= online.beltSlots.len) return 4;
        return online.beltSlots[@intCast(row)];
    }

    // Extra rows contain one-cell items. Account for the removed belt's
    // rectangle before emitting anything, including a ground drop.
    fn reserveOverflow(self: *GameInstance, c: *Client, capacity: u32, removed: ?StoredItem) bool {
        var count: usize = 0;
        for (c.belt.items) |it| {
            if (it.x < capacity) continue;
            if (it.w != 1 or it.h != 1) return false;
            count += 1;
        }
        c.inventory.ensureUnusedCapacity(self.gpa, count + @as(usize, @intFromBool(removed != null))) catch return false;
        if (count == 0) return true;
        const len = c.inventory.items.len;
        defer c.inventory.items.len = len;
        if (removed) |item| c.inventory.appendAssumeCapacity(item);
        for (0..INV_H) |y| for (0..INV_W) |x| {
            if (c.invCellOccupied(@intCast(x), @intCast(y))) continue;
            count -= 1;
            if (count == 0) return true;
        };
        return false;
    }

    fn unloadOverflow(self: *GameInstance, c: *Client, capacity: u32) void {
        var i: usize = 0;
        while (i < c.belt.items.len) {
            if (c.belt.items[i].x < capacity) {
                i += 1;
                continue;
            }
            var it = c.belt.orderedRemove(i);
            const pos = c.invFindSlot(1, 1) orelse unreachable;
            self.emitOwnedItemPage(c, 0x0f, &it, 2, it.x, 0, 0);
            it.x = pos[0];
            it.y = pos[1];
            c.inventory.appendAssumeCapacity(it);
            self.emitOwnedItemPage(c, 4, &it, 0, it.x, it.y, 1);
        }
    }

    fn beltEligible(self: *GameInstance, si: StoredItem) bool {
        const tables = &self.item_tables.?;
        const ref = tables.itemRef(std.mem.sliceTo(&si.code, 0)) orelse return false;
        return si.w == 1 and si.h == 1 and tables.itemTable(ref.table).int(ref.row, "belt") == 1;
    }

    fn placeBelt(self: *GameInstance, c: *Client, ls: *LevelState, guid: u32, old: u32, slot: u32) void {
        self.ensureItemTables() catch return;
        if (slot >= self.beltCapacity(c)) return;
        const source = c.gridSource(ls, guid) orelse return;
        const si = source.grid.items[source.index];
        if (!self.beltEligible(si)) return;
        var incoming = si;
        incoming.x = @intCast(slot);
        incoming.y = 0;
        const displaced = for (c.belt.items) |*other| {
            if (other.x == slot) break other;
        } else null;
        if (old != if (displaced) |other| other.guid else @as(u32, 0)) return;
        if (displaced == null) c.belt.ensureUnusedCapacity(self.gpa, 1) catch return;
        const remote = displaced != null and !c.canAccessGrid(ls, source.page);
        var pos = [2]u8{ si.x, si.y };
        if (remote) {
            pos = c.invFindSlot(1, 1) orelse return;
            c.inventory.ensureUnusedCapacity(self.gpa, 1) catch return;
        }
        if (c.cursor == guid) c.cursor = null else self.emitOwnedItemPage(c, 0x05, &si, 0, si.x, si.y, source.page + 1);
        if (displaced) |other| {
            self.emitOwnedItemPage(c, 0x0f, other, 2, other.x, 0, 0);
            other.x = pos[0];
            other.y = pos[1];
            if (remote) {
                _ = source.grid.orderedRemove(source.index);
                c.inventory.appendAssumeCapacity(other.*);
            } else source.grid.items[source.index] = other.*;
            self.emitOwnedItemPage(c, 0x04, other, 0, other.x, other.y, if (remote) 1 else source.page + 1);
            other.* = incoming;
        } else {
            _ = source.grid.orderedRemove(source.index);
            c.belt.appendAssumeCapacity(incoming);
        }
        self.emitOwnedItemPage(c, 0x0e, &incoming, 2, incoming.x, 0, 0);
    }

    // The client describes up to three survivors above the first gap
    // in the selected column, including gaps that predate the removal.
    fn beltShifts(c: *const Client, slot: u8) [18]u8 {
        var result: [18]u8 = @splat(0);
        for (0..3) |i| @memset(result[i * 6 ..][0..4], 0xff);
        var dest = slot % 4;
        var src = dest;
        var offset: usize = 0;
        while (src < 16) : (src += 4) {
            if (src == slot) continue;
            for (c.belt.items) |item| {
                if (item.x != src) continue;
                if (src != dest) {
                    const row = result[offset..];
                    std.mem.writeInt(u32, row[0..4], item.guid, .little);
                    row[4] = src;
                    row[5] = dest;
                    offset += 6;
                }
                dest += 4;
                break;
            }
        }
        return result;
    }

    fn personalGridOwner(c: *const Client, page: u8, owner: u32) bool {
        return owner == 0xffffffff or (page == 4 and owner == c.player_guid);
    }

    fn takeFromBelt(self: *GameInstance, c: *Client, ls: *LevelState, player: *sim.Unit, cmd: []const u8) void {
        const quick = cmd[0] == 0x5e;
        if (cmd.len != @as(usize, if (quick) 33 else 24)) return;
        const id = std.mem.readInt(u32, cmd[1..5], .little);
        const slot = cmd[cmd.len - 19];
        if (slot >= 16) return;
        const index = for (c.belt.items, 0..) |item, i| {
            if (item.guid == id and item.x == slot) break i;
        } else return;
        if (!std.mem.eql(u8, cmd[cmd.len - 18 ..], &beltShifts(c, slot))) return;
        c.pending.ensureUnusedCapacity(self.gpa, 8 * 255) catch return;
        if (!quick) {
            _ = self.moveItemToBuffer(c, ls, id, 255, 255, 0);
            return;
        }
        const owner = std.mem.readInt(u32, cmd[5..9], .little);
        const x = std.math.cast(u8, std.mem.readInt(u16, cmd[9..11], .little)) orelse return;
        const y = std.math.cast(u8, std.mem.readInt(u16, cmd[11..13], .little)) orelse return;
        const page = cmd[13];
        if (!personalGridOwner(c, page, owner)) return;
        const item = c.belt.items[index];
        if (page == 255) {
            if (x != 0 or y != 0 or !self.publishDrop(c, ls, player, item)) return;
            self.consumeOwned(c, true, index);
            return;
        }
        if (!c.canAccessGrid(ls, page)) return;
        if (page == 0) {
            if (!c.invFitsAt(x, y, item.w, item.h)) return;
        } else {
            const cell = c.storageSlot(page, item, x, y) orelse return;
            if (cell[0] != x or cell[1] != y) return;
        }
        _ = self.moveItemToBuffer(c, ls, id, x, y, page);
    }

    fn shiftBelt(self: *GameInstance, c: *Client, slot: u8) void {
        const shifts = beltShifts(c, slot);
        for (0..3) |i| {
            const row = shifts[i * 6 ..];
            if (row[4] == row[5]) break;
            for (c.belt.items) |*next| {
                if (next.x != row[4]) continue;
                self.emitOwnedItemPage(c, 0x0f, next, 2, next.x, 0, 0);
                next.x = row[5];
                self.emitOwnedItemPage(c, 0x0e, next, 2, next.x, 0, 0);
                break;
            }
        }
    }

    fn bookForScroll(code: []const u8) ?*const [3]u8 {
        if (std.mem.eql(u8, code, "tsc")) return "tbk";
        if (std.mem.eql(u8, code, "isc")) return "ibk";
        return null;
    }

    fn stackQuantity(self: *GameInstance, code: []const u8, qty: i32) i32 {
        if (std.mem.eql(u8, code, "tbk") or std.mem.eql(u8, code, "ibk")) return std.math.clamp(qty, 0, 20);
        if (qty <= 0 and self.throwBase(code) != null) return 0;
        return @max(1, qty);
    }

    fn throwBase(self: *GameInstance, code: []const u8) ?usize {
        const tables = if (self.item_tables) |*t| t else return null;
        const ref = tables.itemRef(code) orelse return null;
        if (ref.table != .weapons) return null;
        const weapons = tables.itemTable(.weapons);
        if (weapons.int(ref.row, "stackable") == 0 or weapons.int(ref.row, "missiletype") <= 0) return null;
        return ref.row;
    }

    fn throwStats(self: *GameInstance, si: *StoredItem) ThrowStats {
        if (si.throw_stats) |cached| return cached;
        const row = self.throwBase(std.mem.sliceTo(&si.code, 0)) orelse return .{};
        const weapons = self.item_tables.?.itemTable(.weapons);
        if (std.mem.eql(u8, weapons.str(row, "type"), "tpot")) return .{};
        var info = ThrowStats{ .capacity = @intCast(weapons.int(row, "maxstack")) };
        var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
        defer stats.deinit(self.gpa);
        self.rolledItemStats(&stats, si);
        for (stats.items) |stat| switch (stat.stat) {
            253 => info.replenish += stat.value,
            254 => info.capacity += stat.value,
            else => {},
        };
        info.capacity = std.math.clamp(info.capacity, 0, 511);
        si.throw_stats = info;
        return info;
    }

    // Each point takes 100/rate seconds at 25 Hz. Breaking the item
    // removes its rate from active gear, including on a later join.
    fn repairGearOverTime(self: *GameInstance, c: *Client) void {
        if (c.corpse_id != 0) return;
        for (c.set_effects.repair_rate, 0..) |rate, slot| {
            if (rate <= 0) continue;
            const si = c.equipped.getPtr(@intCast(slot)) orelse continue;
            if (si.wear == 0) continue;
            si.refill_progress += rate;
            if (si.refill_progress < 2500) continue;
            si.wear -= 1;
            si.refill_progress = if (si.wear == 0) 0 else si.refill_progress - 2500;
            self.emitOwnedItem(c, 6, si, 1, @intCast(slot), 0);
        }
    }

    fn replenishThrows(self: *GameInstance, c: *Client) void {
        if (c.corpse_id != 0 or self.item_tables == null) return;
        for ([_]u8{ 4, 5, 11, 12 }) |slot| {
            const si = c.equipped.getPtr(slot) orelse continue;
            const info = self.throwStats(si);
            if (info.replenish <= 0 or si.quantity >= info.capacity) continue;
            // Properties.txt specifies one unit per 100/rate seconds at 25 Hz.
            si.refill_progress += info.replenish;
            if (si.refill_progress < 2500) continue;
            si.refill_progress -= 2500;
            si.quantity += 1;
            si.drop.quantity = si.quantity;
            self.emitOwnedItem(c, 6, si, 1, slot, 0);
        }
    }

    fn refillBook(self: *GameInstance, c: *Client, code: []const u8, expected: ?[]const u8) bool {
        const book = bookForScroll(code) orelse return false;
        for (c.inventory.items) |*it| {
            if (!std.mem.eql(u8, it.code[0..3], book) or it.quantity >= 20 or c.cursor == it.guid) continue;
            if (expected) |packet| {
                if (it.guid != std.mem.readInt(u32, packet[5..9], .little) or
                    std.mem.readInt(u32, packet[9..13], .little) != 0 or
                    it.x != std.mem.readInt(u32, packet[13..17], .little) or
                    it.y != std.mem.readInt(u32, packet[17..21], .little)) continue;
            }
            it.quantity += 1;
            it.drop.quantity = it.quantity;
            self.emitOwnedItemPage(c, 0x04, it, 0, it.x, it.y, 1);
            return true;
        }
        return false;
    }

    fn dropOwned(self: *GameInstance, c: *Client, ls: *LevelState, player: *sim.Unit, packet: []const u8) void {
        if (packet.len != 5 and packet.len != 17) return;
        const id = std.mem.readInt(u32, packet[1..5], .little);
        if (c.cursor != null and c.cursor != id) return;
        // The controller sends the source page and packed position. The
        // short command may use storage only for the reserved cursor item.
        var page = if (packet.len == 17) std.mem.readInt(u32, packet[9..13], .little) else 0;
        if (packet.len == 5 and c.cursor == id) {
            for (c.cube.items) |it| {
                if (it.guid == id) page = 3;
            }
            for (c.stash.items) |it| {
                if (it.guid == id) page = 4;
            }
        }
        // A shared item remains in its owner's grid while the player
        // holds it. Never interpret a private grid or equipment slot as
        // a tab, and keep the original reservation on rejected drops.
        if (c.shared_ids[0] != 0 and (page == 4 or c.cursor == id)) {
            for (&c.shared, c.shared_ids, 6..) |*tab, owner, container| {
                if (owner == 0) continue;
                for (tab.items, 0..) |si, i| {
                    if (si.guid != id) continue;
                    if (!nearStash(ls, player)) return;
                    if (packet.len == 17) {
                        const source = std.mem.readInt(u32, packet[5..9], .little);
                        const cell = std.mem.readInt(u32, packet[13..17], .little);
                        if (source != owner and source != 0xffffffff and source != 0) return;
                        if (page == 4) {
                            if (cell != (@as(u32, si.x) | (@as(u32, si.y) << 16))) return;
                        } else if (page != 255 or c.cursor != id or cell != 0) return;
                    }
                    if (!self.publishDrop(c, ls, player, si)) return;
                    _ = tab.orderedRemove(i);
                    if (c.cursor == id) self.closeLocalCursor(c, &si, @intCast(container));
                    self.retireOwnedItem(c, id);
                    return;
                }
            }
        }
        if (page != 255 and c.cursor != id and !c.canAccessGrid(ls, page)) return;
        const pos = if (packet.len == 17) std.mem.readInt(u32, packet[13..17], .little) else 0;
        const grid = switch (page) {
            0 => &c.inventory,
            3 => &c.cube,
            4 => &c.stash,
            255 => {
                if (pos == 0 or pos > 12 or c.corpse_id != 0) return;
                const slot: u8 = @intCast(pos);
                const si = c.equipped.get(slot) orelse return;
                if (si.guid != id) return;
                if (slot == 8 and !self.reserveOverflow(c, 4, null)) return;
                if (!self.publishDrop(c, ls, player, si)) return;
                if (slot == 8) self.unloadOverflow(c, 4);
                _ = c.equipped.remove(slot);
                if (slot <= 10) self.applyItemMods(player, &si, false);
                self.refreshEquipmentSkills(c, player);
                self.retireOwnedItem(c, id);
                return;
            },
            else => return,
        };
        for (grid.items, 0..) |si, i| {
            if (si.guid != id) continue;
            if (packet.len == 17 and pos != (@as(u32, si.x) | (@as(u32, si.y) << 16))) return;
            if (c.cube.items.len != 0 and std.mem.eql(u8, si.code[0..3], "box")) return;
            if (!self.publishDrop(c, ls, player, si)) return;
            _ = grid.orderedRemove(i);
            if (c.cursor == id) self.closeLocalCursor(c, &si, @intCast(page));
            self.retireOwnedItem(c, id);
            if (si.drop.isCharm()) self.refreshEquipmentSkills(c, player);
            return;
        }
    }

    fn publishDrop(self: *GameInstance, c: *Client, ls: *LevelState, player: *const sim.Unit, si: StoredItem) bool {
        // Reserve both outputs before relinquishing ownership.
        c.pending.ensureUnusedCapacity(self.gpa, if (c.cursor == si.guid) 8 * 255 else 252) catch return false;
        ls.ground_items.append(self.gpa, .{ .guid = si.guid, .code = si.code, .quantity = si.quantity, .wear = si.wear, .drop = si.drop, .x = player.x, .y = player.y }) catch return false;
        return true;
    }

    fn itemToCube(self: *GameInstance, c: *Client, ls: *LevelState, packet: []const u8) void {
        if (packet.len != 21 or c.corpse_id != 0) return;
        const id = std.mem.readInt(u32, packet[1..5], .little);
        const box = std.mem.readInt(u32, packet[5..9], .little);
        if (id == box or (c.cursor != null and c.cursor != id)) return;
        const grid = switch (std.mem.readInt(u32, packet[9..13], .little)) {
            0 => c.inventory.items,
            4 => c.stash.items,
            else => return,
        };
        const x = std.mem.readInt(u16, packet[17..19], .little);
        const y = std.mem.readInt(u16, packet[19..21], .little);
        if (x >= 3 or y >= 4) return;
        for (grid) |it| {
            if (it.guid == box and std.mem.eql(u8, it.code[0..3], "box") and
                it.x == std.mem.readInt(u16, packet[13..15], .little) and it.y == std.mem.readInt(u16, packet[15..17], .little)) break;
        } else return;
        for (c.cube.items) |it| if (it.guid == id) return;
        _ = self.moveItemToBuffer(c, ls, id, @intCast(x), @intCast(y), 3);
    }

    fn mergeStacks(self: *GameInstance, c: *Client, ls: *LevelState, packet: []const u8) void {
        if (packet.len != 21 or c.corpse_id != 0) return;
        const id = std.mem.readInt(u32, packet[1..5], .little);
        const dst = std.mem.readInt(u32, packet[5..9], .little);
        if (id == dst or (c.cursor != null and c.cursor != id)) return;
        const index = for (c.inventory.items, 0..) |it, i| {
            if (it.guid == id) break i;
        } else return;
        const src = &c.inventory.items[index];
        const slot = std.mem.readInt(u32, packet[9..13], .little);
        const page = std.mem.readInt(u32, packet[13..17], .little);
        const target = c.socketOrStackTarget(ls, packet, dst, slot, page) orelse return;
        if (target.guid != dst or !std.mem.eql(u8, &src.code, &target.code) or src.quantity <= 0 or target.quantity < 0) return;
        // Never discard modifiers by combining distinct rolled gear.
        for ([_]*StoredItem{ src, target }) |it| {
            if (it.drop.personalized[0] != 0 or (it.drop.quality != .normal and it.drop.quality != .invalid) or it.drop.sockets != 0 or it.drop.ethereal != src.drop.ethereal or it.drop.auto_prefix_id != src.drop.auto_prefix_id) return;
        }
        self.ensureItemTables() catch return;
        const t = &self.item_tables.?;
        const ref = t.itemRef(std.mem.sliceTo(&src.code, 0)) orelse return;
        const tbl = t.itemTable(ref.table);
        if (tbl.int(ref.row, "stackable") != 1) return;
        const limit = tbl.int(ref.row, "maxstack");
        if (limit <= target.quantity or limit > 511) return;
        const amount: i32 = @intCast(@min(src.quantity, limit - target.quantity));
        c.pending.ensureUnusedCapacity(self.gpa, 504) catch return;
        target.quantity += amount;
        target.drop.quantity = target.quantity;
        src.quantity -= amount;
        src.drop.quantity = src.quantity;
        if (slot != 0) self.emitOwnedItem(c, 6, target, 1, @intCast(slot), 0) else self.emitOwnedItemPage(c, 4, target, 0, target.x, target.y, @intCast(page + 1));
        c.cursor = null;
        if (src.quantity == 0) self.consumeOwned(c, false, index) else self.emitOwnedItem(c, 4, src, 0, src.x, src.y);
    }

    fn socketItem(self: *GameInstance, c: *Client, ls: *LevelState, packet: []const u8) void {
        if (packet.len != 21 or c.corpse_id != 0) return;
        const id = std.mem.readInt(u32, packet[1..5], .little);
        const dst = std.mem.readInt(u32, packet[5..9], .little);
        const slot = std.mem.readInt(u32, packet[9..13], .little);
        const page = std.mem.readInt(u32, packet[13..17], .little);
        if (id == dst or (c.cursor != null and c.cursor != id)) return;
        const index = for (c.inventory.items, 0..) |it, i| {
            if (it.guid == id) break i;
        } else return;
        const src = c.inventory.items[index];
        self.ensureItemTables() catch return;
        const t = &self.item_tables.?;
        var types = items.itemtype.typesForItem(self.gpa, t, src.code[0..3]) catch return;
        defer types.deinit(self.gpa);
        if (!types.has("sock")) return;
        const target = c.socketOrStackTarget(ls, packet, dst, slot, page) orelse return;
        if (target.guid != dst or target.drop.quality == .invalid or target.drop.sockets > 6) return;
        const filled = target.drop.filled();
        if (filled >= target.drop.sockets) return;
        const ref = t.itemRef(target.drop.code()) orelse return;
        if (ref.table == .misc or t.itemTable(ref.table).int(ref.row, "gemsockets") < target.drop.sockets) return;
        var updated = target.*;
        var filler = src.drop;
        filler.item_code = src.code;
        updated.drop.fillers[filled] = Filler.fromDrop(filler);
        updated.drop.fillers[filled].guid = src.guid;
        if (filled + 1 == updated.drop.sockets and @backingInt(updated.drop.quality) <= 3) {
            var codes: [6][]const u8 = undefined;
            for (updated.drop.fillers[0 .. filled + 1], 0..) |*f, i| codes[i] = f.bytes[0..3];
            var host = items.itemtype.typesForItem(self.gpa, t, updated.drop.code()) catch return;
            defer host.deinit(self.gpa);
            if (items.affix.detectRuneword(self.gpa, t, &host, codes[0 .. filled + 1]) catch return) |row| {
                if (c.ladder or t.runes.int(row - 1, "server") == 0) updated.drop.runeword = row;
            }
        }
        const player = ls.units.getPtr(c.player_guid) orelse return;
        if (slot != 0 and player.get(.level) < requiredItemLevel(t, &updated.drop)) return;
        c.pending.ensureUnusedCapacity(self.gpa, 8 * 252) catch return;
        if (slot != 0 and slot <= 10) self.applyItemMods(player, target, false);
        target.* = updated;
        if (slot != 0 and slot <= 10) self.applyItemMods(player, target, true);
        self.refreshEquipmentSkills(c, player);
        c.cursor = null;
        self.consumeOwned(c, false, index);
        if (slot != 0) self.emitOwnedItem(c, 0x06, &updated, 1, @intCast(slot), 0) else self.emitOwnedItemPage(c, 0x04, &updated, 0, updated.x, updated.y, @intCast(page + 1));
    }

    fn scrollToBook(self: *GameInstance, c: *Client, packet: []const u8) void {
        if (packet.len != 21) return;
        const id = std.mem.readInt(u32, packet[1..5], .little);
        if (c.cursor != null and c.cursor != id) return;
        for (c.inventory.items, 0..) |it, i| {
            if (it.guid != id) continue;
            c.pending.ensureUnusedCapacity(self.gpa, 320) catch return;
            if (!self.refillBook(c, it.code[0..3], packet)) return;
            c.cursor = null;
            self.consumeOwned(c, false, i);
            return;
        }
    }

    // Action 5 reserves a grid item on the cursor. When ownership ends
    // there is no subsequent local insert to clear that cursor. Remove the
    // client's item instance before the next visibility pass reuses its ID.
    fn retireOwnedItem(self: *GameInstance, c: *Client, id: u32) void {
        if (c.cursor == id) c.cursor = null;
        var buf: [16]u8 = undefined;
        self.queueToClient(c, (sc.RemoveObject{ .unit_type = @backingInt(sim.UnitType.item), .guid = id }).encode(&buf));
    }

    fn consumeOwned(self: *GameInstance, c: *Client, from_belt: bool, i: usize) void {
        if (from_belt) {
            const removed = c.belt.orderedRemove(i);
            self.retireOwnedItem(c, removed.guid);
            self.shiftBelt(c, removed.x);
        } else {
            const removed = c.inventory.orderedRemove(i);
            self.retireOwnedItem(c, removed.guid);
        }
    }

    // A red portal and its return endpoint share one tile. Prefer a
    // walkable landing outside immediate melee reach in the entry room.
    // Keep the normal entry if the room offers no such tile.
    fn cubeArrival(dest: *LevelState) ?drlg.Point {
        const entry = dest.freeNear(dest.entry_x, dest.entry_y, PLAYER_MASK, 12) orelse return null;
        const search = struct {
            ls: *LevelState,
            origin: drlg.Point,

            fn accept(ctx: @This(), x: i32, y: i32) bool {
                if (!ctx.ls.passable(x, y, PLAYER_MASK) or !ctx.ls.hasLineOfSight(ctx.origin.x, ctx.origin.y, x, y)) return false;
                var it = ctx.ls.units.valueIterator();
                while (it.next()) |u| {
                    if (!sim.select.isHostileMonster(u)) continue;
                    if (sim.select.dist2(x, y, u.x, u.y) <= AI_CONFIG.melee_range * AI_CONFIG.melee_range and ctx.ls.hasLineOfSight(x, y, u.x, u.y)) return false;
                }
                return true;
            }
        };
        const query = search{ .ls = dest, .origin = entry };
        return @import("d2-world").ringSearch(query, entry.x, entry.y, 12, search.accept) orelse entry;
    }

    fn openCubePortal(self: *GameInstance, c: *Client, actor: *sim.Unit, kind: @import("cube.zig").Portal) bool {
        const ls = self.levels.get(c.level_id) orelse return false;
        if (kind == .cow) {
            if (c.level_id != 1 or !c.quests.isDone(if (c.expansion) 40 else 26)) return false;
        } else if (c.level_id != 109 or !c.expansion or @backingInt(self.difficulty) != 2) return false;
        const target: u16 = choose: for (0..3) |i| {
            const id: u16 = switch (kind) {
                .cow => 39,
                .keys => 133 + @as(u16, @intCast((self.seed % 3 + i) % 3)),
                .organs => 136,
            };
            for (ls.objects.items) |o| {
                if (o.portal_dest_level == id) continue :choose;
            }
            break id;
        } else return false;
        const source = place: for (0..12) |i| {
            const x = actor.x + @as(i32, @intCast(i % 4)) * 4 - 6;
            const y = actor.y + @as(i32, @intCast(i / 4)) * 4 - 4;
            const pt = ls.freeNear(x, y, PLAYER_MASK, 3) orelse continue;
            for (ls.objects.items) |o| {
                if (@abs(o.x - pt.x) < 3 and @abs(o.y - pt.y) < 3) continue :place;
            }
            break pt;
        } else return false;
        const dest = self.ensureLevel(target) catch return false;
        const arrival = cubeArrival(dest) orelse return false;
        ls.objects.ensureUnusedCapacity(self.gpa, 1) catch return false;
        dest.objects.ensureUnusedCapacity(self.gpa, 1) catch return false;
        ls.objects.appendAssumeCapacity(.{ .guid = self.allocGuid(), .class_id = 60, .x = source.x, .y = source.y, .portal_dest_level = target, .portal_dest_x = arrival.x, .portal_dest_y = arrival.y });
        dest.objects.appendAssumeCapacity(.{ .guid = self.allocGuid(), .class_id = 60, .x = arrival.x, .y = arrival.y, .portal_dest_level = c.level_id, .portal_dest_x = source.x, .portal_dest_y = source.y });
        ls.cube_portal = true;
        dest.cube_portal = true;
        return true;
    }

    fn tryCube(self: *GameInstance, c: *Client, actor: *sim.Unit, guid: u32, packet: []const u8) bool {
        const cube = @import("cube.zig");
        const page = packet[5];
        const grid = switch (page) {
            0 => c.inventory.items,
            4 => c.stash.items,
            else => return false,
        };
        const box = for (grid) |it| {
            if (it.guid == guid and std.mem.eql(u8, it.code[0..3], "box")) break it;
        } else return false;
        const ls = self.levels.get(c.level_id) orelse return true;
        if (c.cursor != null or !c.canAccessGrid(ls, page) or !cube.matchesGrid(packet, c.cube.items) or packet[6] != (box.x | (box.y << 4))) return true;
        self.ensureItemTables() catch return true;
        var result = (cube.recipe(self.gpa, &self.item_tables.?, c.cube.items, actor.get(.level), @intCast(@backingInt(self.difficulty)), c.ladder) catch return true) orelse return true;
        const output = &result.item;
        if (result.roll) {
            const quality = output.drop.quality;
            if (!self.rollMerchandise(&output.drop) or output.drop.quality != quality) return true;
            if (result.prefix != 0) output.drop.prefix_id = result.prefix;
            if (result.suffix != 0) output.drop.suffix_id = result.suffix;
            output.item_seed = output.drop.item_seed;
        }
        if (result.sockets != 0) {
            const sides: u32 = if (result.roll) 2 else 6;
            output.drop.sockets = @intCast(@min(result.sockets, 1 + self.drop_seed.pick(sides)));
        }
        output.guid = self.allocGuid();
        // Keep ownership unchanged until every check and allocation succeeds.
        c.pending.ensureUnusedCapacity(self.gpa, (c.cube.items.len + 1) * 160) catch return true;
        if (result.portal) |kind| {
            if (!self.openCubePortal(c, actor, kind)) return true;
        }
        for (c.cube.items) |*it| self.retireOwnedItem(c, it.guid);
        c.cube.clearRetainingCapacity();
        if (result.portal != null) return true;
        c.cube.appendAssumeCapacity(output.*);
        self.emitOwnedItemPage(c, 0x04, output, 0, 0, 0, 4);
        return true;
    }

    fn useItem(self: *GameInstance, c: *Client, ls: *LevelState, guid: u32) void {
        var idx: ?usize = null;
        for (c.inventory.items, 0..) |it, i| {
            if (it.guid == guid) {
                idx = i;
                break;
            }
        }
        const from_belt = idx == null;
        if (from_belt) {
            for (c.belt.items, 0..) |it, j| {
                if (it.guid == guid) {
                    idx = j;
                    break;
                }
            }
        }
        const i = idx orelse return;
        const si = if (from_belt) c.belt.items[i] else c.inventory.items[i];
        if (from_belt and si.x >= self.beltCapacity(c)) return;
        if (c.cursor == guid) return;
        const code = std.mem.sliceTo(&si.code, 0);
        if (std.mem.eql(u8, code, "tbk") or std.mem.eql(u8, code, "tsc")) {
            if (isTownLevelId(ls.level_id) or si.quantity <= 0) return;
            const old = c.tp_field_guid;
            self.openTownPortal(c, ls);
            if (old == c.tp_field_guid or c.tp_field_guid == 0) return;
            if (std.mem.eql(u8, code, "tbk") and !from_belt) {
                const tome = &c.inventory.items[i];
                tome.quantity -= 1;
                tome.drop.quantity = tome.quantity;
                self.emitOwnedItemPage(c, 0x04, tome, 0, tome.x, tome.y, 1);
            } else {
                self.consumeOwned(c, from_belt, i);
            }
            return;
        }
        for ([_][]const u8{ "yps", "wms", "vps" }, 0..) |key, slot| {
            if (!std.mem.eql(u8, code, key)) continue;
            const player = ls.units.getPtr(c.player_guid) orelse return;
            if (!player.isAlive()) return;
            self.ensureItemTables() catch return;
            const tables = &self.item_tables.?;
            const ref = tables.itemRef(code) orelse return;
            const table = tables.itemTable(ref.table);
            const frames = table.int(ref.row, "len");
            const amount = table.int(ref.row, "calc1");
            if (frames <= 0 or amount <= 0) return;
            switch (slot) {
                0 => _ = ls.poison_dots.remove(c.player_guid),
                1 => {
                    _ = ls.chilled.remove(c.player_guid);
                    _ = ls.frozen.remove(c.player_guid);
                },
                2 => player.set(.stamina, player.get(.maxstamina)),
                else => unreachable,
            }
            const remedy = &c.remedies[slot];
            if (remedy.frames == 0) {
                remedy.bonus = @intCast(amount);
                remedy.cap = @intCast(table.int(ref.row, "calc2"));
                remedy.adjust(player, slot, 1);
            }
            remedy.frames +|= @intCast(frames);
            self.consumeOwned(c, from_belt, i);
            return;
        }
        // Potions: hp1..hp5, mp1..mp5, rvs/rvl.
        if (code.len >= 3) {
            if (ls.units.getPtr(c.player_guid)) |p| {
                const hp = p.get(.maxhp);
                const mp = p.get(.maxmana);
                if (code.len != 3) return;
                if (std.mem.eql(u8, code, "rvs") or std.mem.eql(u8, code, "rvl")) {
                    const percent: i32 = if (code[2] == 's') 35 else 100;
                    p.setLife(@min(hp, p.life() + @divTrunc(hp * percent, 100)));
                    p.set(.mana, @min(mp, p.get(.mana) + @divTrunc(mp * percent, 100)));
                } else {
                    if (code[2] < '1' or code[2] > '5') return;
                    self.ensureItemTables() catch return;
                    const tbls = &self.item_tables.?;
                    const ref = tbls.itemRef(code) orelse return;
                    const table = tbls.itemTable(ref.table);
                    const amount = table.int(ref.row, "calc1");
                    const duration = table.int(ref.row, "len");
                    if (amount <= 0 or duration <= 0) return;
                    if (std.mem.startsWith(u8, code, "hp")) {
                        if (p.life() >= hp) return;
                        c.life_potion.add(@intCast(amount), @intCast(duration));
                    } else if (std.mem.startsWith(u8, code, "mp")) {
                        if (p.get(.mana) >= mp) return;
                        c.mana_potion.add(@intCast(amount), @intCast(duration));
                    } else return;
                }
                {
                    self.consumeOwned(c, from_belt, i);
                }
            }
        }
    }

    fn emitPortalPackets(self: *GameInstance, pw: *sc.PacketWriter, o: *const WorldObject) void {
        pw.add(sc.CreateObject{
            .unit_type = @backingInt(sim.UnitType.object),
            .guid = o.guid,
            .class_id = 59,
            .x = clampU16(o.x),
            .y = clampU16(o.y),
            .state = 2, // OBJMODE_OPENED
            .interaction = @truncate(o.portal_dest_level),
        });
        pw.add(sc.TownPortalState{
            .state = 0,
            .area = @truncate(o.portal_dest_level),
            .portal_guid = o.guid,
        });
        var own = sc.PortalOwnership{
            .owner_guid = o.portal_owner_guid,
            .local_id = o.guid,
            .remote_id = if (o.portal_link_guid != 0) o.portal_link_guid else 0xFFFFFFFF,
        };
        var pname: []const u8 = "Player";
        for (self.clients.items) |cl| {
            if (cl.player_guid == o.portal_owner_guid and cl.charname_len > 0) {
                pname = cl.charname();
                break;
            }
        }
        own.setOwnerName(pname);
        pw.add(own);
    }

    fn removePortalObject(self: *GameInstance, level_id: u16, guid: u32) void {
        if (level_id == 0 or guid == 0) return;
        const ls = self.levels.get(level_id) orelse return;
        for (ls.objects.items, 0..) |o, i| {
            if (o.guid == guid) {
                _ = ls.objects.swapRemove(i);
                break;
            }
        }
    }

    /// Spawn a linked Blue Town Portal pair between `c`'s current field location and the Act's town.
    pub fn openTownPortal(self: *GameInstance, c: *Client, ls: *LevelState) void {
        if (isTownLevelId(ls.level_id)) return;
        const player = ls.units.getPtr(c.player_guid) orelse return;
        const town_lvl = townLevelForAct(actForLevelId(ls.level_id));
        const town_ls = self.ensureLevel(town_lvl) catch return;

        // Replace any previous portal pair owned by this player.
        self.removePortalObject(c.tp_field_level, c.tp_field_guid);
        self.removePortalObject(c.tp_town_level, c.tp_town_guid);

        var fx = player.x + 3;
        var fy = player.y + 2;
        if (ls.freeNear(fx, fy, PLAYER_MASK, 8)) |free| {
            fx = free.x;
            fy = free.y;
        } else {
            fx = player.x;
            fy = player.y;
        }
        var tx = town_ls.entry_x + 5;
        var ty = town_ls.entry_y + 2;
        if (town_ls.freeNear(tx, ty, PLAYER_MASK, 12)) |free| {
            tx = free.x;
            ty = free.y;
        } else {
            tx = town_ls.entry_x;
            ty = town_ls.entry_y;
        }

        const field_guid = self.allocGuid();
        const town_guid = self.allocGuid();

        ls.objects.append(self.gpa, .{
            .guid = field_guid,
            .class_id = 59,
            .x = fx,
            .y = fy,
            .operate_fn = 24,
            .anim_mode = 2,
            .portal_dest_level = town_lvl,
            .portal_owner_guid = c.player_guid,
            .portal_dest_x = tx,
            .portal_dest_y = ty,
            .portal_link_guid = town_guid,
        }) catch return;

        town_ls.objects.append(self.gpa, .{
            .guid = town_guid,
            .class_id = 59,
            .x = tx,
            .y = ty,
            .operate_fn = 24,
            .anim_mode = 2,
            .portal_dest_level = ls.level_id,
            .portal_owner_guid = c.player_guid,
            .portal_dest_x = fx,
            .portal_dest_y = fy,
            .portal_link_guid = field_guid,
        }) catch {
            self.removePortalObject(ls.level_id, field_guid);
            return;
        };

        c.tp_field_level = ls.level_id;
        c.tp_field_guid = field_guid;
        c.tp_town_level = town_lvl;
        c.tp_town_guid = town_guid;
        if (ls.summitActive()) self.resetSummit(ls);
    }

    fn sendHireProgress(self: *GameInstance, c: *Client) void {
        var msg: [17]u8 = undefined;
        msg[0] = 0x9e;
        msg[1] = 12;
        std.mem.writeInt(u32, msg[2..6], c.merc_guid, .little);
        msg[6] = c.merc_level;
        msg[7] = 0xa0;
        msg[8] = 13;
        std.mem.writeInt(u32, msg[9..13], c.merc_guid, .little);
        std.mem.writeInt(u32, msg[13..17], c.merc_xp, .little);
        self.queueToClient(c, &msg);
    }

    pub fn hireKillCredit(self: *GameInstance, c: *Client, ls: *LevelState, master_level: i32, attacker: u32, monster: i32, base: u64) void {
        if (!c.merc_alive or c.merc_level >= master_level or c.merc_level >= 99) return;
        const mu = ls.units.getPtr(c.merc_guid) orelse return;
        if (!mu.isAlive() or mu.owner_id != c.player_guid) return;
        const gain = online.hireGain(c.hireProfile(), c.merc_level, monster, base, attacker == c.merc_guid);
        if (gain == 0) return;
        c.merc_xp +|= gain;
        if (c.merc_xp >= online.hireThreshold(c.hireProfile(), c.merc_level + 1)) {
            const prev = online.hireStats(c.hireProfile(), c.merc_level) orelse return;
            const next = online.hireStats(c.hireProfile(), c.merc_level + 1) orelse return;
            c.merc_level += 1;
            mu.set(.level, c.merc_level);
            // Change only the base stats. Keep equipped modifiers and active effects.
            inline for (.{ sim.Stat.strength, sim.Stat.dexterity, sim.Stat.maxhp, sim.Stat.armorclass, sim.Stat.tohit, sim.Stat.mindamage, sim.Stat.maxdamage }, .{ "strength", "dexterity", "hp", "defense", "ar", "min", "max" }) |stat, field| {
                mu.set(stat, mu.get(stat) + @field(next, field) - @field(prev, field));
            }
            const penalty = sim.resistPenalty(@fromBackingInt(@intCast(@backingInt(self.difficulty))));
            for ([_]sim.Stat{ .fireresist, .coldresist, .lightresist, .poisonresist }) |stat| mu.set(stat, mu.get(stat) + @min(75, next.resist + penalty) - @min(75, prev.resist + penalty));
            self.refreshMercSets(c, mu);
            mu.setLife(mu.get(.maxhp));
            mu.set(.hpregen, @max(16, @divTrunc(mu.life(), 8)));
        }
        if (c.known.contains(c.merc_guid)) self.sendHireProgress(c);
    }

    fn hireItemMods(self: *GameInstance, merc: *sim.Unit, it: *const StoredItem, add: bool) void {
        self.applyItemMods(merc, it, add);
        const t = if (self.item_tables) |*tables| tables else return;
        const ref = t.itemRef(std.mem.sliceTo(&it.code, 0)) orelse return;
        if (ref.table != .weapons) return;
        if (!add or self.brokenGear(it)) {
            merc.weapon = .{};
            return;
        }
        const tbl = t.itemTable(.weapons);
        const two = tbl.int(ref.row, "2handed") != 0;
        var weapon: sim.Weapon = .{
            .min_damage = @intCast(tbl.int(ref.row, if (two) "2handmindam" else "mindam")),
            .max_damage = @intCast(tbl.int(ref.row, if (two) "2handmaxdam" else "maxdam")),
            .str_bonus = @intCast(tbl.int(ref.row, "StrBonus")),
            .dex_bonus = @intCast(tbl.int(ref.row, "DexBonus")),
        };
        if (it.drop.ethereal) {
            weapon.min_damage += @divTrunc(weapon.min_damage, 2);
            weapon.max_damage += @divTrunc(weapon.max_damage, 2);
        }
        merc.weapon = weapon;
    }

    fn hireCanWear(self: *GameInstance, c: *Client, merc: *const sim.Unit, slot: u8, it: StoredItem) bool {
        if (self.brokenGear(&it)) return false;
        const t = &self.item_tables.?;
        const code = std.mem.sliceTo(&it.code, 0);
        const ref = t.itemRef(code) orelse return false;
        const tbl = t.itemTable(ref.table);
        const kind = tbl.str(ref.row, "type");
        const row = t.itype_by_code.get(kind) orelse return false;
        const class = t.item_types.str(row, "Class");
        if (class.len != 0 and !(c.merc_kind == 271 and std.mem.eql(u8, kind, "abow")) and
            !(c.merc_kind == 561 and std.mem.eql(u8, kind, "phlm"))) return false;
        var types = items.itemtype.typesForItem(self.gpa, t, code) catch return false;
        defer types.deinit(self.gpa);
        const allowed = switch (slot) {
            1 => types.has("helm"),
            3 => types.has("tors"),
            4, 5 => switch (c.merc_kind) {
                271 => types.has("bow"),
                338 => types.has("pole") or types.has("spea"),
                359 => types.has("shie") or (types.has("swor") and tbl.int(ref.row, "2handed") == 0),
                561 => types.has("swor"),
                else => false,
            },
            else => false,
        };
        if (!allowed or merc.get(.level) < requiredItemLevel(t, &it.drop)) return false;
        if (slot >= 4) {
            if (c.merc_gear[9 - slot]) |other| {
                if (c.merc_kind != 359 or !self.handsCompatible(merc.class_id, &it, &other)) return false;
            }
        }
        var wearer = merc.*;
        if (c.merc_gear[slot]) |old| self.applyItemMods(&wearer, &old, false);
        var remaining = activeGear(c, true);
        remaining[slot] = null;
        c.merc_sets.apply(&wearer, -1);
        const prospective = self.gearEffects(remaining, &wearer, null);
        prospective.apply(&wearer, 1);
        return self.meetsAttributes(&wearer, it, tbl, ref.row);
    }

    pub fn hirelingGear(self: *GameInstance, c: *Client, cmd: []const u8) void {
        if (cmd.len == 0 or !c.merc_alive or c.merc_guid == 0) return;
        const quick = cmd[0] == 0x5b;
        if ((!quick and cmd[0] != 0x51) or cmd.len != @as(usize, if (quick) 25 else 17)) return;
        const ls = self.levels.get(c.level_id) orelse return;
        const player = ls.units.getPtr(c.player_guid) orelse return;
        const merc = ls.units.getPtr(c.merc_guid) orelse return;
        if (!player.isAlive() or !merc.isAlive() or merc.owner_id != c.player_guid) return;
        if (std.mem.readInt(u32, cmd[5..9], .little) != c.merc_guid) return;
        const slot = std.math.cast(u8, std.mem.readInt(u32, cmd[13..17], .little)) orelse return;
        if (!validHireSlot(slot)) return;
        const id = std.mem.readInt(u32, cmd[1..5], .little);
        const empty = 0xffffffff;
        const old = c.merc_gear[slot];
        if (std.mem.readInt(u32, cmd[9..13], .little) != (if (old) |it| it.guid else empty)) return;
        if (id == empty and old == null) return;
        if (quick or id == empty) {
            if (c.cursor != null) return;
        } else if (c.cursor != id) return;
        self.ensureItemTables() catch return;
        c.pending.ensureUnusedCapacity(self.gpa, 32 * 255) catch return;
        c.inventory.ensureUnusedCapacity(self.gpa, 1) catch return;
        const src = if (id != empty) c.gridSource(ls, id) orelse return else null;
        var incoming: ?StoredItem = null;
        if (src) |source| {
            const it = source.grid.items[source.index];
            if (quick and (source.page != 0 or std.mem.readInt(u16, cmd[17..19], .little) != it.x or
                std.mem.readInt(u16, cmd[19..21], .little) != it.y)) return;
            if (!self.hireCanWear(c, merc, slot, it)) return;
            incoming = source.grid.orderedRemove(source.index);
        }
        var committed = false;
        defer if (!committed) {
            if (src) |source| source.grid.insertAssumeCapacity(source.index, incoming.?);
        };
        var outgoing = old;
        if (outgoing) |*item| {
            const pos = if (quick) place: {
                const x = std.math.cast(u8, std.mem.readInt(u16, cmd[21..23], .little)) orelse return;
                const y = std.math.cast(u8, std.mem.readInt(u16, cmd[23..25], .little)) orelse return;
                if (!c.invFitsAt(x, y, item.w, item.h)) return;
                break :place [2]u8{ x, y };
            } else c.invFindSlot(item.w, item.h) orelse return;
            item.x = pos[0];
            item.y = pos[1];
        }
        committed = true;
        c.cursor = null;
        if (incoming) |it| {
            if (quick) self.emitOwnedItem(c, 5, &it, 0, it.x, it.y);
        }
        if (outgoing) |it| {
            self.hireItemMods(merc, &it, false);
            self.emitForOwner(c, true, 8, &it, 1, slot, 0, 1);
            c.inventory.appendAssumeCapacity(it);
            self.emitOwnedItem(c, 4, &it, 0, it.x, it.y);
            if (!quick) {
                c.cursor = it.guid;
                self.emitOwnedItem(c, 5, &it, 4, 0, 0);
            }
        }
        c.merc_gear[slot] = incoming;
        if (incoming) |it| {
            self.hireItemMods(merc, &it, true);
            self.emitForOwner(c, true, 6, &it, 1, slot, 0, 1);
        }
        self.refreshMercSets(c, merc);
        merc.setLife(@min(merc.life(), merc.get(.maxhp)));
    }

    // Reserve room for every item before charging for a replacement hire.
    fn returnHireGear(self: *GameInstance, c: *Client) bool {
        const start = c.inventory.items.len;
        c.inventory.ensureUnusedCapacity(self.gpa, 4) catch return false;
        c.pending.ensureUnusedCapacity(self.gpa, 64 * 255) catch return false;
        for (c.merc_gear) |gear| {
            var it = gear orelse continue;
            const pos = c.invFindSlot(it.w, it.h) orelse {
                c.inventory.items.len = start;
                return false;
            };
            it.x = pos[0];
            it.y = pos[1];
            c.inventory.appendAssumeCapacity(it);
        }
        for (&c.merc_gear, 0..) |*gear, slot| {
            if (gear.*) |*it| {
                if (c.merc_alive) self.emitForOwner(c, true, 8, it, 1, @intCast(slot), 0, 1);
                gear.* = null;
            }
        }
        for (c.inventory.items[start..]) |*it| self.emitOwnedItem(c, 4, it, 0, it.x, it.y);
        return true;
    }

    fn despawnMerc(self: *GameInstance, c: *Client) void {
        if (c.merc_guid == 0) return;
        c.jab = null;
        const old_guid = c.merc_guid;
        var lit = self.levels.valueIterator();
        while (lit.next()) |lp| {
            const ls = lp.*;
            if (ls.units.contains(old_guid)) removePet(ls, old_guid);
        }
        c.merc_guid = 0;
    }

    /// Spawn `c`'s active mercenary unit in `ls` beside the player and bind it via S2C 0x81.
    pub fn spawnMercUnit(self: *GameInstance, c: *Client, ls: *LevelState) void {
        if (c.merc_kind == 0) return;
        self.despawnMerc(c);
        const player = ls.units.getPtr(c.player_guid) orelse return;
        var mx = player.x + 2;
        var my = player.y + 2;
        if (ls.freeNear(mx, my, PLAYER_MASK, 10)) |free| {
            mx = free.x;
            my = free.y;
        } else {
            mx = player.x;
            my = player.y;
        }
        const guid = self.spawnPet(ls, ls.level_id, @intCast(c.merc_kind), mx, my, c.player_guid) catch return;
        c.merc_buffs = .{};
        if (ls.units.getPtr(guid)) |mu| {
            const mlvl: i32 = @max(1, @as(i32, c.merc_level));
            mu.set(.level, mlvl);
            if (online.hireStats(c.hireProfile(), c.merc_level)) |base| {
                mu.set(.strength, base.strength);
                mu.set(.dexterity, base.dexterity);
                mu.set(.armorclass, base.defense);
                mu.set(.maxhp, base.hp);
                mu.set(.mindamage, base.min);
                mu.set(.maxdamage, base.max);
                mu.set(.tohit, base.ar);
                const penalty = sim.resistPenalty(@fromBackingInt(@intCast(@backingInt(self.difficulty))));
                for ([_]sim.Stat{ .fireresist, .coldresist, .lightresist, .poisonresist }) |stat| mu.set(stat, @min(75, base.resist + penalty));
            }
            for (&c.merc_gear) |*gear| {
                if (gear.*) |*it| self.hireItemMods(mu, it, true);
            }
            c.merc_sets = .{};
            self.refreshMercSets(c, mu);
            mu.setLife(mu.get(.maxhp));
            mu.set(.hpregen, @max(16, @divTrunc(mu.life(), 8)));
            ls.settle(guid, mu);
        }
        c.merc_guid = guid;
        c.merc_alive = true;
    }

    fn withinConversation(p: *const sim.Unit, npc: *const sim.Unit) bool {
        return p.isAlive() and @abs(p.x - npc.x) <= 24 and @abs(p.y - npc.y) <= 24;
    }

    fn townMerchant(c: *Client, ls: *LevelState, id: u32) ?*sim.Unit {
        if (id == 0 or id != c.active_npc or !isTownLevelId(ls.level_id) or !ls.npcs.contains(id)) return null;
        const npc = ls.units.getPtr(id) orelse return null;
        const p = ls.units.getPtr(c.player_guid) orelse return null;
        if (!c.visibleInTown(npc) or !withinConversation(p, npc)) {
            c.active_npc = 0;
            c.shop = @splat(0);
            return null;
        }
        return npc;
    }

    fn indestructible(self: *GameInstance, si: *const StoredItem) bool {
        var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
        defer stats.deinit(self.gpa);
        self.rolledItemStats(&stats, si);
        for (stats.items) |stat| if (stat.stat == 0x98 and stat.value > 0) return true;
        return false;
    }

    // Mode 3 adds the missing fraction of each skill's full recharge
    // cost after merchant scaling. Preserve the fixed-point rounding order.
    fn rechargeCost(self: *GameInstance, si: *const StoredItem) ?i64 {
        var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
        defer stats.deinit(self.gpa);
        self.rolledItemStats(&stats, si);
        const sk = &self.item_tables.?.skills;
        var total: ?i64 = null;
        for (stats.items) |rs| {
            if (rs.stat != 204 or rs.layer < 0) continue;
            const max = rs.value >> 8;
            const missing = max - (rs.value & 255);
            const id: usize = @intCast(rs.layer >> 6);
            if (missing <= 0 or id >= sk.rowCount()) continue;
            const rank: i64 = rs.layer & 63;
            const units = rank + 2 * (1 + @divTrunc(sk.int(id, "reqlevel"), 6));
            const full = npcScale(10000 * units, sk.int(id, "cost mult")) + sk.int(id, "cost add");
            total = (total orelse 0) + @divTrunc(full * missing, max);
        }
        return total;
    }

    fn repairGear(self: *GameInstance, c: *Client, ls: *LevelState, p: *sim.Unit, npc_id: u32, id: u32) bool {
        const smith = townMerchant(c, ls, npc_id) orelse return false;
        switch (smith.class_id) {
            154, 178, 253, 257, 511 => {},
            else => return false,
        }
        self.ensureItemTables() catch return false;
        const tables = &self.item_tables.?;
        // Collect the exact targets before spending. Repair all covers body slots only.
        const Target = struct { item: *StoredItem, slot: ?u8, refill: i32 = 0, recharge: bool = false };
        var targets: std.ArrayListUnmanaged(Target) = .empty;
        defer targets.deinit(self.gpa);
        var gear = c.equipped.iterator();
        while (gear.next()) |entry| {
            const si = entry.value_ptr;
            if (id == 0xffffffff or si.guid == id)
                targets.append(self.gpa, .{ .item = si, .slot = entry.key_ptr.* }) catch return false;
        }
        if (id != 0xffffffff and targets.items.len == 0) {
            for (c.inventory.items) |*si| {
                if (si.guid != id) continue;
                targets.append(self.gpa, .{ .item = si, .slot = null }) catch return false;
                break;
            }
        }
        var total: i64 = 0;
        var count: usize = 0;
        for (targets.items) |target| {
            const si = target.item;
            if (si.drop.ethereal) continue;
            const ref = tables.itemRef(std.mem.sliceTo(&si.code, 0)) orelse return false;
            const capacity = self.throwStats(si).capacity;
            const refill = capacity > si.quantity and capacity > 0;
            const tbl = tables.itemTable(ref.table);
            const worn = si.wear > 0 and tbl.int(ref.row, "durability") > 0 and tbl.int(ref.row, "nodurability") == 0 and !self.indestructible(si);
            const cost = self.rechargeCost(si);
            if (!worn and !refill and cost == null) continue;
            const prices = self.merchantPrices(c, p, smith.class_id, si, ref);
            total += discountedPrice(p, @max(1, prices.base_repair + (cost orelse 0)));
            targets.items[count] = target;
            targets.items[count].recharge = cost != null;
            if (refill) targets.items[count].refill = capacity;
            count += 1;
        }
        if (count == 0 or total > std.math.maxInt(i32) or !self.spendGold(c, ls, @intCast(total))) return false;
        for (targets.items[0..count]) |target| {
            const si = target.item;
            const restored = self.brokenGear(si);
            si.wear = 0;
            si.refill_progress = 0;
            if (restored and (target.slot orelse 255) <= 10) self.applyItemMods(p, si, true);
            if (target.recharge) {
                si.drop.recharged = true;
                si.drop.charge_uses = @splat(0);
            }
            if (target.refill > 0) {
                si.quantity = target.refill;
                si.drop.quantity = si.quantity;
            }
            if (target.slot) |slot| {
                self.emitOwnedItem(c, 0x06, si, 1, slot, 0);
            } else {
                self.emitOwnedItemPage(c, 0x04, si, 0, si.x, si.y, 1);
            }
        }
        self.refreshEquipmentSkills(c, p);
        if (self.skills != null) p.weapon = self.attackWeapon(c, DEFAULT_SKILL);
        return true;
    }

    fn canHire(c: *const Client, ls: *const LevelState, npc: i32) bool {
        if (npc != 150 or c.quests.isDone(2)) return true;
        const p = ls.units.get(c.player_guid) orelse return false;
        return p.get(.level) >= 9;
    }

    /// C2S 0x36 HireMerc: hire a new mercenary from an Act captain NPC.
    fn hireMerc(self: *GameInstance, c: *Client, ls: *LevelState, npc_guid: u32, hire_id: u32) void {
        const npc = townMerchant(c, ls, npc_guid) orelse return;
        const kind = mercKindForNpc(@intCast(npc.class_id)) orelse return;
        const base = mercHireBaseForNpc(@intCast(npc.class_id)) orelse return;
        if (hire_id < base or hire_id >= base + 6) return;
        if (!canHire(c, ls, @intCast(npc.class_id))) return;
        const player = ls.units.getPtr(c.player_guid) orelse return;
        const offer = online.hireOffer(kind, c.expansion, @backingInt(self.difficulty), player.get(.level), self.hireSeed(c, hire_id)) orelse return;
        if (!canPay(c, player, offer.cost) or !self.returnHireGear(c)) return;
        self.pay(c, player, offer.cost);
        self.recruit(c, ls, kind, hire_id, offer);
    }

    fn hireSeed(self: *GameInstance, c: *const Client, hire_id: u32) u32 {
        return self.seed ^ (hire_id *% 2654435761) ^ c.player_guid;
    }

    fn recruit(self: *GameInstance, c: *Client, ls: *LevelState, kind: u16, hire_id: u32, offer: online.HireOffer) void {
        c.merc_kind = kind;
        c.merc_profile = offer.profile;
        c.merc_hire_id = @truncate(hire_id);
        c.merc_name_id = @truncate(hire_id);
        c.merc_seed = self.hireSeed(c, hire_id);
        c.merc_level = offer.level;
        c.merc_xp = online.hireThreshold(offer.profile, offer.level);
        c.merc_alive = true;
        self.spawnMercUnit(c, ls);
    }

    const ShopGrid = struct {
        rows: [10]u16 = @splat(0),
        count: usize = 0,

        fn place(grid: *ShopGrid, w: u8, h: u8) ?[2]u8 {
            if (w == 0 or h == 0 or w > 10 or h > 10 or grid.count >= Client.stock_limit) return null;
            for (0..11 - h) |y| {
                var occupied: u16 = 0;
                for (grid.rows[y .. y + h]) |bits| occupied |= bits;
                for (0..11 - w) |x| {
                    const mask = ((@as(u16, 1) << @intCast(w)) - 1) << @intCast(x);
                    if (occupied & mask != 0) continue;
                    for (grid.rows[y .. y + h]) |*bits| bits.* |= mask;
                    grid.count += 1;
                    return .{ @intCast(x), @intCast(y) };
                }
            }
            return null;
        }
    };

    fn stockEntry(self: *GameInstance, c: *Client, grid: *ShopGrid, si: *StoredItem) void {
        const index = grid.count;
        const pos = grid.place(si.w, si.h) orelse return;
        si.x = pos[0];
        si.y = pos[1];
        si.guid = self.allocGuid();
        si.drop.quantity = si.quantity;
        c.stock[index] = si.*;
        c.shop[index] = si.guid;
        self.shopEntry(c, si, 0x0b);
    }

    fn stockRow(self: *GameInstance, tbl: *const items.txt.Table, row: usize) usize {
        const column = switch (self.difficulty) {
            .normal => return row,
            .nightmare => "NightmareUpgrade",
            .hell => "HellUpgrade",
        };
        const code = tbl.str(row, column);
        if (code.len != 3 or std.mem.eql(u8, code, "xxx")) return row;
        const tables = &self.item_tables.?;
        const ref = tables.itemRef(code) orelse return row;
        if (tables.itemTable(ref.table) != tbl or tbl.int(ref.row, "spawnable") == 0 or tbl.int(ref.row, "quest") != 0 or tbl.int(ref.row, "cost") <= 0) return row;
        return ref.row;
    }

    fn stockSupplies(self: *GameInstance, c: *Client, grid: *ShopGrid, maxcol: []const u8) void {
        const tables = &self.item_tables.?;
        const tbl = &tables.misc;
        // Put the strongest available potions and common travel supplies first.
        // Several source rows can upgrade to the same permanent offer.
        const order = [_][]const u8{ "hp5", "hp4", "hp3", "hp2", "hp1", "mp5", "mp4", "mp3", "mp2", "mp1", "tsc", "isc", "tbk", "ibk", "vps", "yps", "wms", "key", "aqv", "cqv" };
        for (order) |source| {
            const ref = tables.itemRef(source) orelse continue;
            if (ref.table != .misc or tbl.int(ref.row, maxcol) <= 0) continue;
            const row = self.stockRow(tbl, ref.row);
            if (tbl.int(row, "PermStoreItem") == 0 or tbl.int(row, "spawnable") == 0 or tbl.int(row, "cost") <= 0) continue;
            const name = tbl.str(row, "code");
            if (name.len != 3) continue;
            const code = name[0..3].* ++ [_]u8{0};
            for (c.stock[0..grid.count]) |offer| {
                if (std.mem.eql(u8, &offer.code, &code)) break;
            } else {
                const dims = tables.itemDims(name) orelse continue;
                const qty = if (tbl.int(row, "multibuy") != 0) 1 else @max(1, tbl.int(row, "spawnstack"));
                var si = StoredItem{ .guid = 0, .code = code, .quantity = @intCast(qty), .x = 0, .y = 0, .w = dims[0], .h = dims[1], .drop = .{ .kind = .item, .quality = .normal, .item_code = code, .item_level = 1 } };
                self.stockEntry(c, grid, &si);
            }
        }
    }

    fn stockCount(self: *GameInstance, tbl: *const items.txt.Table, row: usize, mincol: []const u8, maxcol: []const u8) usize {
        const hi = std.math.clamp(tbl.int(row, maxcol), 0, Client.stock_limit);
        const lo = std.math.clamp(tbl.int(row, mincol), 0, hi);
        if (hi == lo) return @intCast(lo);
        return @as(usize, @intCast(lo)) + self.drop_seed.pick(@intCast(hi - lo + 1));
    }

    // Current item versions use a level-dependent quote except for jewelry.
    // The price weights are independent of the actual tier roll on purchase.
    fn gamblePrice(tables: *const items.Tables, player: *const sim.Unit, ref: items.Tables.ItemRef) i32 {
        const tbl = tables.itemTable(ref.table);
        if (ref.table == .misc) return discountedPrice(player, tbl.int(ref.row, "gamble cost"));
        const level: i64 = std.math.clamp(player.get(.level), 1, 99);
        const qlvl = tbl.int(ref.row, "level");
        const stack = @max(1, @divTrunc(tbl.int(ref.row, "minstack") + tbl.int(ref.row, "maxstack"), 2));
        const base = tbl.int(ref.row, "cost") * stack;
        var weighted = base * 10000;
        for ([_][]const u8{ "ubercode", "ultracode" }, [_]i64{ 50, 25 }) |column, rate| {
            const code = tbl.str(ref.row, column);
            if (code.len != 3) continue;
            const tier = tables.itemRef(code) orelse continue;
            if (tier.table != ref.table) continue;
            const weight = @max(0, 1 + (level - tbl.int(tier.row, "level")) * rate);
            weighted += weight * (tbl.int(tier.row, "cost") - base);
        }
        const clvl = @max(5, level);
        const premium = @divTrunc((clvl - @divTrunc(qlvl, 2) + @max(45, qlvl)) * 250 - 11250, 3);
        const factor = 20 + @divTrunc(2 * clvl + 1, 3);
        return discountedPrice(player, @divTrunc((@divTrunc(weighted, 10000) + premium) * factor, 15));
    }

    fn gambleLevel(self: *GameInstance, level: i32, minimum: i32) i32 {
        const roll: i32 = @intCast(self.drop_seed.pick(10));
        return std.math.clamp(level + roll - 5, @max(5, minimum), 99);
    }

    fn gambleStock(self: *GameInstance, c: *Client, level: i32) void {
        const tables = &self.item_tables.?;
        var grid = ShopGrid{};
        const jewelry = [_][4]u8{ "rin".* ++ [_]u8{0}, "amu".* ++ [_]u8{0} };
        for (0..14) |i| {
            const ilvl = self.gambleLevel(level, 1);
            // Each eligible data row has the same chance. Check placement on a
            // copy so a large weapon cannot overlap an earlier offer.
            var eligible: [online.gambleCodes.len][4]u8 = undefined;
            var count: usize = 0;
            const pool: []const [4]u8 = if (i < jewelry.len) jewelry[i .. i + 1] else online.gambleCodes[0..online.gambleCount];
            for (pool) |code| {
                const name = std.mem.sliceTo(&code, 0);
                const ref = tables.itemRef(name) orelse continue;
                const tbl = tables.itemTable(ref.table);
                if (tbl.int(ref.row, "level") > ilvl or tbl.int(ref.row, "spawnable") == 0) continue;
                if (!c.expansion and tbl.int(ref.row, "version") >= 100) continue;
                const dims = tables.itemDims(name) orelse continue;
                var trial = grid;
                if (trial.place(dims[0], dims[1]) == null) continue;
                eligible[count] = code;
                count += 1;
            }
            if (count == 0) continue;
            const code = eligible[if (count == 1) 0 else self.drop_seed.pick(@intCast(count))];
            const name = std.mem.sliceTo(&code, 0);
            const dims = tables.itemDims(name) orelse continue;
            var si = StoredItem{ .guid = 0, .code = code, .w = dims[0], .h = dims[1], .x = 0, .y = 0, .drop = .{ .kind = .item, .quality = .normal, .item_code = code, .item_level = ilvl } };
            self.stockEntry(c, &grid, &si);
        }
    }

    fn openShop(self: *GameInstance, c: *Client, ls: *LevelState, gamble: bool) void {
        const npc = ls.units.getPtr(c.active_npc) orelse return;
        if (!isTownLevelId(ls.level_id)) return;
        switch (npc.class_id) {
            147, 199, 254, 405, 512 => {},
            148, 154, 177, 178, 202, 252, 253, 255, 257, 511, 513 => if (gamble) return,
            else => return,
        }
        self.ensureItemTables() catch return;
        const tables = &self.item_tables.?;
        c.gambling = gamble;
        c.shop = @splat(0);
        const p = ls.units.getPtr(c.player_guid) orelse return;
        if (gamble) return self.gambleStock(c, p.get(.level));
        const column: []const u8 = switch (npc.class_id) {
            147 => "Gheed",
            148 => "Akara",
            154 => "Charsi",
            177 => "Drognan",
            178 => "Fara",
            199 => "Elzix",
            202 => "Lysander",
            252 => "Asheara",
            253 => "Hralti",
            254 => "Alkor",
            255 => "Ormus",
            257 => "Halbu",
            405 => "Jamella",
            511 => "Larzuk",
            512 => "Drehya",
            513 => "Malah",
            else => return,
        };
        var buf: [32]u8 = undefined;
        const maxcol = std.mem.print(&buf, "{s}Max", .{column}) catch return;
        var mbuf: [32]u8 = undefined;
        const magiccol = std.mem.print(&mbuf, "{s}MagicMax", .{column}) catch return;
        var lbuf: [32]u8 = undefined;
        const levelcol = std.mem.print(&lbuf, "{s}MagicLvl", .{if (npc.class_id == 253) "Hratli" else column}) catch return;
        const normal_caps = [_]i32{ 12, 20, 28, 36, 45 };
        const cap: i32 = if (self.difficulty == .normal) normal_caps[actForLevelId(ls.level_id)] else 99;
        const ilvl = std.math.clamp(p.get(.level) + 5, 1, cap);
        var grid = ShopGrid{};
        self.stockSupplies(c, &grid, maxcol);
        var minbuf: [32]u8 = undefined;
        const mincol = std.mem.print(&minbuf, "{s}Min", .{column}) catch return;
        var magicbuf: [32]u8 = undefined;
        const magicmin = std.mem.print(&magicbuf, "{s}MagicMin", .{column}) catch return;
        // Interleave weapons and armor so a large weapon pool cannot fill
        // every cell before the first armor roll.
        const sources = [_]*const items.txt.Table{ &tables.weapons, &tables.armor };
        var starts: [2]usize = @splat(0);
        for (sources, 0..) |tbl, i| {
            if (tbl.rowCount() > 0) starts[i] = self.drop_seed.pick(@intCast(tbl.rowCount()));
        }
        for (0..@max(sources[0].rowCount(), sources[1].rowCount())) |step| {
            for (sources, starts) |tbl, start| {
                if (step >= tbl.rowCount()) continue;
                const source = (start + step) % tbl.rowCount();
                if (tbl.int(source, maxcol) <= 0 and tbl.int(source, magiccol) <= 0) continue;
                const row = self.stockRow(tbl, source);
                if (tbl.int(row, "level") > ilvl or tbl.int(row, "spawnable") == 0 or tbl.int(row, "quest") != 0 or tbl.int(row, "cost") <= 0) continue;
                const name = tbl.str(row, "code");
                if (name.len != 3) continue;
                const dims = tables.itemDims(name) orelse continue;
                const code = name[0..3].* ++ [_]u8{0};
                const plain = self.stockCount(tbl, source, mincol, maxcol);
                const magic = if (tbl.int(source, levelcol) <= ilvl) self.stockCount(tbl, source, magicmin, magiccol) else 0;
                for (0..plain + magic) |n| {
                    if (grid.count == c.shop.len) return;
                    var si = StoredItem{ .guid = 0, .code = code, .w = dims[0], .h = dims[1], .x = 0, .y = 0, .drop = .{ .kind = .item, .quality = .normal, .item_code = code, .item_level = ilvl } };
                    if (tbl.int(row, "stackable") != 0) si.quantity = @intCast(@max(1, tbl.int(row, "spawnstack")));
                    if (n >= plain) {
                        si.drop.quality = .magic;
                        if (!self.rollMerchandise(&si.drop)) continue;
                        si.item_seed = si.drop.item_seed;
                    }
                    self.stockEntry(c, &grid, &si);
                }
            }
        }
    }

    const ItemValue = struct {
        purchase: i64,
        resale: i64,

        fn increase(self: *ItemValue, amount: i64) void {
            self.purchase += amount;
            self.resale += amount;
        }
    };

    // Keep the shift on the same side of the multiply as the price routine.
    // The threshold is based on the purchase subtotal even for resale.
    fn modScale(amount: i64, factor: i64, divisor: i64, large: bool) i64 {
        return if (large) @divTrunc(amount, divisor) * factor else @divTrunc(amount * factor, divisor);
    }

    fn merchandiseValue(tables: *const items.Tables, base: i64, d: items.Drop, quantity: i64, stats: []const items.properties.RolledStat) ItemValue {
        var fixed: i64 = if (d.quality == .low) -@divTrunc(base, 2) else 0;
        for ([_]*const items.txt.Table{ &tables.magic_prefix, &tables.magic_suffix, &tables.auto_magic }, [_][4]u16{ d.rare_prefix_ids ++ [_]u16{d.prefix_id}, d.rare_suffix_ids ++ [_]u16{d.suffix_id}, .{ d.auto_prefix_id, 0, 0, 0 } }) |tbl, ids| {
            for (ids) |id| {
                if (id == 0 or id > tbl.rowCount()) continue;
                const row = id - 1;
                fixed += npcScale(base, tbl.int(row, "multiply")) + tbl.int(row, "add");
            }
        }
        for ([_]*const items.txt.Table{ &tables.unique_items, &tables.set_items }, [_]u16{ d.unique_id, d.set_id }) |tbl, id| {
            if (id == 0 or id > tbl.rowCount()) continue;
            fixed += npcScale(base, tbl.int(id - 1, "cost mult")) + tbl.int(id - 1, "cost add");
        }
        var result = ItemValue{ .purchase = base, .resale = base };
        var extra = ItemValue{ .purchase = 0, .resale = 0 };
        const isc = &tables.item_stat_cost;
        const sk = &tables.skills;
        // A stat list contains one entry per (stat, layer). Combine duplicate
        // rolls before rounding and charging the flat component once.
        if (switch (d.quality) {
            .superior, .magic, .rare, .crafted, .tempered => true,
            else => false,
        }) {
            entries: for (stats, 0..) |rs, i| {
                if (rs.list != 0 or rs.stat < 0 or rs.stat >= isc.rowCount()) continue;
                const row: usize = @intCast(rs.stat);
                const encoding = isc.int(row, "Encode");
                var units: i64 = rs.value;
                if (encoding != 3) {
                    for (stats[0..i]) |earlier| {
                        if (earlier.list == 0 and earlier.stat == rs.stat and earlier.layer == rs.layer) continue :entries;
                    }
                    for (stats[i + 1 ..]) |other| {
                        if (other.list == 0 and other.stat == rs.stat and other.layer == rs.layer) units += other.value;
                    }
                    if (units == 0) continue;
                }
                const cost = statValue(sk, isc, row, rs.layer, units, encoding, base);
                extra.purchase += cost.purchase;
                extra.resale += cost.resale;
            }
        }
        result.increase(@divTrunc(fixed, quantity));
        result.purchase += @divTrunc(extra.purchase, quantity);
        result.resale += @divTrunc(extra.resale, quantity);
        if (tables.itemRef(d.code())) |ref| {
            const kind = tables.itemTable(ref.table).str(ref.row, "type");
            if (tables.itypeRow(kind)) |row| {
                if (tables.item_types.str(row, "StaffMods").len != 0) {
                    var bonus = ItemValue{ .purchase = 0, .resale = 0 };
                    for (stats) |rs| {
                        if (rs.stat != 107 or rs.list != 0 or rs.layer < 0 or rs.layer >= sk.rowCount() or rs.value <= 0) continue;
                        const skill: usize = @intCast(rs.layer);
                        const mult = sk.int(skill, "cost mult");
                        const add = sk.int(skill, "cost add");
                        const weight = 2 * @as(i64, rs.value) - 1;
                        const large = result.purchase >= 65536;
                        bonus.purchase += weight * (add + if (large) result.purchase * @divTrunc(mult, 1024) else @divTrunc(result.purchase * mult, 1024));
                        bonus.resale += weight * (add + if (large) result.resale * @divTrunc(mult, 4096) else @divTrunc(result.resale * mult, 4096));
                    }
                    result.purchase += @divTrunc(bonus.purchase, quantity);
                    result.resale += @divTrunc(bonus.resale, quantity);
                }
            }
        }
        result.purchase = std.math.clamp(result.purchase, 0, 100000000);
        result.resale = std.math.clamp(result.resale, 0, 100000000);
        return result;
    }

    fn statValue(sk: *const items.txt.Table, isc: *const items.txt.Table, row: usize, layer: i32, units: i64, encoding: i64, base: i64) ItemValue {
        // RolledStat already holds whole units, including life and mana.
        var amount = units;
        var mult = isc.int(row, "Multiply");
        var add = isc.int(row, "Add");
        const skill = encoding >= 1 and encoding <= 3;
        if (skill) {
            const id = if (encoding == 1) layer else layer >> 6;
            if (id < 0 or id >= sk.rowCount()) return .{ .purchase = 0, .resale = 0 };
            mult = sk.int(@intCast(id), "cost mult");
            add = sk.int(@intCast(id), "cost add");
            if (encoding != 1) amount = layer & 63;
        } else if (encoding == 4) {
            amount = @divTrunc(((units >> 2) & 1023) + ((units >> 12) & 1023) - 512, 2);
        }
        const subtotal = base * amount;
        const large = subtotal >= 65536;
        return .{ .purchase = modScale(subtotal, mult, 1024, large) + add, .resale = modScale(subtotal, mult, if (skill) 4096 else 1024, large) + add };
    }

    fn shopEntry(self: *GameInstance, c: *Client, si: *const StoredItem, action: u8) void {
        var body: [239]u8 = @splat(0);
        const n = self.serializeItemView(&body, si, 0, si.x, si.y, 1, !c.gambling);
        var buf: [255]u8 = undefined;
        self.queueToClient(c, (sc.ItemAction{ .action = action, .guid = si.guid, .body = body[0..n] }).encode(&buf));
    }

    /// Switch 0x37 follows 0x30. Match the closed dialog once and treat
    /// the supplied destination as a check against the NPC's own route.
    pub fn npcTravel(self: *GameInstance, c: *Client, cmd: []const u8) void {
        const guid = c.travel_npc;
        c.travel_npc = 0;
        if (guid == 0 or self.tick_count > c.travel_until or c.cursor != null) return;
        if (cmd.len != 9 or cmd[0] != 0x37 or std.mem.readInt(u32, cmd[1..5], .little) != guid) return;
        const ls = self.levels.get(c.level_id) orelse return;
        if (!ls.npcs.contains(guid)) return;
        const npc = ls.units.getPtr(guid) orelse return;
        const p = ls.units.getPtr(c.player_guid) orelse return;
        if (!p.isAlive() or @abs(p.x - npc.x) > 24 or @abs(p.y - npc.y) > 24) return;
        const dest: u16 = switch (npc.class_id) {
            155 => if (c.level_id == 1 and c.quests.isDone(6)) 40 else return,
            175 => if (c.level_id == 40) 1 else return,
            210 => if (c.level_id == 40 and c.quests.isDone(14)) 75 else return,
            264 => if (c.level_id == 75) 40 else return,
            367 => if (c.level_id == 103 and c.expansion and c.quests.isDone(26)) 109 else return,
            else => return,
        };
        if (std.mem.readInt(u32, cmd[5..9], .little) == dest) self.warpClient(c, dest);
    }

    /// Switch 0x2e. The cursor item still owns its inventory rectangle until
    /// placement, so even a full bag can receive the modified item in place.
    pub fn questService(self: *GameInstance, c: *Client, cmd: []const u8) void {
        if (cmd.len != 21 or cmd[0] != 0x2e or !isTownLevelId(c.level_id)) return;
        const service = std.mem.readInt(u32, cmd[1..5], .little);
        const npc_id = std.mem.readInt(u32, cmd[5..9], .little);
        const guid = std.mem.readInt(u32, cmd[9..13], .little);
        const place = std.mem.readInt(u32, cmd[13..17], .little);
        if (place > 1 or npc_id == 0 or npc_id != c.active_npc or (c.cursor != null and c.cursor != guid)) return;
        const ls = self.levels.get(c.level_id) orelse return;
        if (!ls.npcs.contains(npc_id)) return;
        const npc = ls.units.getPtr(npc_id) orelse return;
        const p = ls.units.getPtr(c.player_guid) orelse return;
        if (!c.visibleInTown(npc) or !p.isAlive() or @abs(p.x - npc.x) > 24 or @abs(p.y - npc.y) > 24) return;
        const slot: u6 = switch (npc.class_id) {
            154 => if (service == 1 and p.get(.level) >= 8) 3 else return,
            511 => if (service == 2 and c.expansion) 35 else return,
            512 => if (service == 3 and c.expansion) 38 else return,
            else => return,
        };
        if (!c.quests.isDone(slot) or c.stages[slot] & 128 != 0) return;
        const it = for (c.inventory.items) |*item| {
            if (item.guid == guid) break item;
        } else return;
        self.ensureItemTables() catch return;
        const tables = &self.item_tables.?;
        const code = std.mem.sliceTo(&it.code, 0);
        const ref = tables.itemRef(code) orelse return;
        if (ref.table == .misc or items.item.itemFlags(tables, code).is_quest or it.drop.quality == .invalid) return;
        var result = it.*;
        if (place == 1) {
            const x = std.mem.readInt(u16, cmd[17..19], .little);
            const y = std.mem.readInt(u16, cmd[19..21], .little);
            if (x >= INV_W or y >= INV_H) return;
            if (c.invFitsAt(@intCast(x), @intCast(y), it.w, it.h)) {
                result.x = @intCast(x);
                result.y = @intCast(y);
            }
        }
        switch (service) {
            1 => {
                if (it.drop.sockets != 0 or it.drop.personalized[0] != 0 or @backingInt(it.drop.quality) > 3) return;
                result.drop = .{ .kind = .item, .item_code = it.code, .quality = .rare, .item_level = @min(99, p.get(.level) + 4), .ethereal = it.drop.ethereal };
                if (!self.rollMerchandise(&result.drop) or result.drop.quality != .rare) return;
                result.item_seed = result.drop.item_seed;
                result.wear = 0;
            },
            2 => {
                if (it.drop.sockets != 0 or it.drop.filled() != 0) return;
                const cap = items.sockets.maxSockForItem(tables, code, it.drop.item_level);
                if (cap <= 0) return;
                result.drop.sockets = switch (it.drop.quality) {
                    .low, .normal, .superior => @intCast(cap),
                    .magic => @intCast(@min(@as(u32, @intCast(cap)), 1 + self.drop_seed.pick(2))),
                    else => 1,
                };
            },
            3 => {
                const name = c.charname();
                if (it.drop.personalized[0] != 0 or name.len == 0 or name.len >= result.drop.personalized.len or std.mem.indexOfScalar(u8, name, 0) != null) return;
                @memcpy(result.drop.personalized[0..name.len], name);
            },
            else => return,
        }
        c.pending.ensureUnusedCapacity(self.gpa, 16 * 255) catch return;
        if (c.cursor == guid) c.cursor = null else self.emitOwnedItemPage(c, 5, it, 0, it.x, it.y, 1);
        it.* = result;
        self.emitOwnedItemPage(c, 4, it, 0, it.x, it.y, 1);
        c.claimReward(slot);
    }

    fn townReward(self: *GameInstance, c: *Client, ls: *LevelState, npc: u32, p: *sim.Unit) void {
        if (ls.level_id == 103 and (npc == 246 or npc == 265) and c.stages[27] & 4 == 0 and (c.stages[27] & 2 != 0 or c.quests.isDone(22))) {
            _ = self.questIngredient(c, 27, "mss");
            return;
        }
        if (npc == 150 and ls.level_id == 1 and c.quests.isDone(2) and c.stages[2] & 128 == 0) {
            // A dead hireling is still owned and can be revived.
            if (c.merc_kind == 0) {
                const id = @as(u32, mercHireBaseForNpc(150).?) + self.drop_seed.pick(6);
                const kind = mercKindForNpc(150).?;
                const offer = online.hireOffer(kind, c.expansion, @backingInt(self.difficulty), p.get(.level), self.hireSeed(c, id)) orelse return;
                self.recruit(c, ls, kind, id, offer);
            }
            c.claimReward(2);
            return;
        }
        if (npc != 512 or ls.level_id != 109 or !c.quests.isDone(37) or c.stages[37] & 128 != 0) return;
        self.ensureItemTables() catch return;
        const tables = &self.item_tables.?;
        const types = [_][]const u8{ "abow aspe ajav", "orb", "head", "ashd", "phlm", "pelt", "h2h h2h2" };
        if (p.class_id >= types.len) return;
        const tbl = if (p.class_id >= 2 and p.class_id <= 5) &tables.armor else &tables.weapons;
        const ilvl = std.math.clamp(p.get(.level), 1, 99);
        var selected: [4]u8 = @splat(0);
        var count: u32 = 0;
        for (0..tbl.rowCount()) |row| {
            const key = tbl.str(row, "code");
            if (key.len != 3 or tbl.int(row, "spawnable") == 0 or tbl.int(row, "level") > ilvl or tbl.int(row, "quest") != 0) continue;
            var valid = std.mem.tokenizeScalar(u8, types[p.class_id], ' ');
            while (valid.next()) |kind| {
                if (!std.mem.eql(u8, kind, tbl.str(row, "type"))) continue;
                count += 1;
                if (self.drop_seed.pick(count) == 0) @memcpy(selected[0..3], key);
                break;
            }
        }
        if (count == 0) return;
        var drop = items.Drop{ .kind = .item, .item_code = selected, .quality = .rare, .item_level = ilvl };
        if (!self.rollMerchandise(&drop) or drop.quality != .rare) return;
        if (self.giveReward(c, ls, p, drop)) c.claimReward(37);
    }

    pub fn questReward(self: *GameInstance, c: *Client, slot: u16) bool {
        const ls = self.levels.get(c.level_id) orelse return false;
        const p = ls.units.getPtr(c.player_guid) orelse return false;
        const diff: usize = @backingInt(self.difficulty);
        // Reserve both destinations before starting a multi-item reward.
        if (slot == 27 or slot == 36) {
            self.ensureItemTables() catch return false;
            const count: usize = if (slot == 27) 5 else 3;
            c.inventory.ensureUnusedCapacity(self.gpa, count) catch return false;
            ls.ground_items.ensureUnusedCapacity(self.gpa, count) catch return false;
        }
        switch (slot) {
            10 => self.consumeQuestItems(c, ls, &.{ "msf", "vip", "hst" }),
            18 => self.consumeQuestItems(c, ls, &.{ "qey", "qbr", "qhr", "qf1", "qf2" }),
            4, 19 => {
                var ring = items.Drop{ .kind = .item, .item_code = .{ 'r', 'i', 'n', 0 }, .quality = if (slot == 4 and diff == 0) .magic else .rare, .item_level = @min(99, p.get(.level) + 5) };
                self.ensureItemTables() catch return false;
                if (!self.rollMerchandise(&ring)) return false;
                return self.giveReward(c, ls, p, ring);
            },
            27 => {
                self.consumeQuestItems(c, ls, &.{ "hfh", "mss" });
                const first = [_]u32{ 1, 12, 15 };
                const rune = first[diff] + self.drop_seed.pick(11);
                _ = self.giveReward(c, ls, p, .{ .kind = .item, .item_code = .{ 'r', @intCast('0' + rune / 10), @intCast('0' + rune % 10), 0 }, .quality = .normal, .item_level = 1 });
                for ("plls", "zllu") |grade, skull| {
                    const colors = "ybgrwv";
                    const pick = self.drop_seed.pick(colors.len + 1);
                    const code: [4]u8 = if (pick == colors.len) .{ 's', 'k', skull, 0 } else .{ 'g', if (grade == 'l' and colors[pick] == 'v') 'z' else grade, colors[pick], 0 };
                    _ = self.giveReward(c, ls, p, .{ .kind = .item, .item_code = code, .quality = .normal, .item_level = 1 });
                }
            },
            36 => for ("798") |digit| {
                _ = self.giveReward(c, ls, p, .{ .kind = .item, .item_code = .{ 'r', '0', digit, 0 }, .quality = .normal, .item_level = 1 });
            },
            else => {},
        }
        return true;
    }

    fn giveReward(self: *GameInstance, c: *Client, ls: *LevelState, p: *sim.Unit, drop: items.Drop) bool {
        self.ensureItemTables() catch return false;
        const dims = self.item_tables.?.itemDims(drop.code()) orelse return false;
        const slot = c.invFindSlot(dims[0], dims[1]) orelse {
            const before = ls.ground_items.items.len;
            self.spawnItemDrop(ls, p.x, p.y, drop);
            return ls.ground_items.items.len > before;
        };
        const si = StoredItem{ .guid = self.allocGuid(), .code = drop.item_code, .x = slot[0], .y = slot[1], .w = dims[0], .h = dims[1], .item_seed = drop.item_seed, .drop = drop };
        if (duplicateCharm(c, &si.drop)) return false;
        c.inventory.append(self.gpa, si) catch return false;
        if (si.drop.isCharm()) self.refreshEquipmentSkills(c, p);
        self.emitOwnedItemPage(c, 0x04, &si, 0, si.x, si.y, 1);
        return true;
    }

    fn rollMerchandise(self: *GameInstance, drop: *items.Drop) bool {
        const tables = &self.item_tables.?;
        const ratio = items.quality.Ratio{ .v = tables.ratioRow(1, 0, 0) orelse return false };
        const flags = items.item.itemFlags(tables, drop.code());
        // A magic roll can miss both affixes and downgrade to a plain item.
        const original = drop.*;
        const attempts: usize = if (original.quality == .magic or original.quality == .rare or original.quality == .crafted) 32 else 1;
        for (0..attempts) |_| {
            var candidate = original;
            var seeds = items.item.createItemSeeds(&self.drop_seed);
            candidate.item_seed = seeds.item.low;
            items.item.applyQualityAndAffixes(self.gpa, &seeds, tables, &ratio, &candidate, flags, .{}, 0) catch return false;
            switch (candidate.quality) {
                .rare, .unique, .set, .magic, .crafted => {
                    drop.* = candidate;
                    return true;
                },
                else => {},
            }
        }
        return false;
    }

    // NPC.txt uses fixed-point factors. The client shifts first for large values.
    fn npcScale(value: i64, mult: i64) i64 {
        return if (value >= 65536) @divTrunc(value, 1024) * mult else @divTrunc(value * mult, 1024);
    }

    const Prices = struct { purchase: i32, resale: i32, base_repair: i64 };

    fn merchantPrices(self: *GameInstance, c: *Client, player: *const sim.Unit, npc: u32, si: *StoredItem, ref: items.Tables.ItemRef) Prices {
        const tables = &self.item_tables.?;
        const tbl = tables.itemTable(ref.table);
        const vendor = online.merchants[@intCast(npc)];
        const kind = tbl.str(ref.row, "type");
        const type_row = tables.itypeRow(kind);
        const quiver = if (type_row) |row| tables.item_types.str(row, "Quiver").len != 0 and ref.table == .misc else false;
        const book = std.mem.eql(u8, kind, "book");
        const quantity: i64 = std.math.clamp(si.quantity, 1, 511);
        var base = tbl.int(ref.row, "cost");
        var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
        defer stats.deinit(self.gpa);
        const defense = self.rollBaseStats(&stats, si, .modifiers);
        if (book) {
            base += quantity * online.bookCharge(std.mem.sliceTo(&si.code, 0));
        } else if (quiver) {
            base = @divTrunc(base * quantity, 1024);
        } else if (ref.table == .armor and tbl.int(ref.row, "maxac") > 0 and defense > 0) {
            base = @divTrunc(base * defense, tbl.int(ref.row, "maxac"));
        }
        var value = merchandiseValue(tables, base, si.drop, quantity, stats.items);
        for (si.drop.fillers[0..si.drop.filled()]) |*part| {
            const filler = tables.itemRef(part.bytes[0..3]) orelse continue;
            value.increase(@divTrunc(tables.itemTable(filler.table).int(filler.row, "cost"), 2));
        }
        var resale = value.resale;
        if (si.drop.ethereal) resale = @divTrunc(resale, 4);
        if (type_row) |row| {
            if (tables.item_types.str(row, "Class").len != 0) resale = @divTrunc(resale, 4);
        }
        const stack = if (ref.table == .weapons) self.throwStats(si) else ThrowStats{};
        var repair = value.purchase;
        if (stack.capacity == 0) {
            const dur = if (self.durabilityLeft(si)) |life| @as(i64, life) + si.wear else tbl.int(ref.row, "durability");
            repair = if (dur > 0) @divTrunc(value.purchase * @min(dur, si.wear), dur) else 0;
        }
        var purchase = npcScale(value.purchase, vendor.sell);
        resale = npcScale(resale, vendor.buy);
        repair = npcScale(repair, vendor.repair);
        for (vendor.quests, 0..) |q, i| {
            if (q == 0 or !c.quests.isDone(q)) continue;
            purchase = npcScale(purchase, vendor.discounts[i]);
            resale = npcScale(resale, vendor.buy_factors[i]);
            repair = npcScale(repair, vendor.repair_factors[i]);
        }
        if (!book and !quiver and tbl.int(ref.row, "stackable") != 0) {
            purchase *= quantity;
            if (stack.capacity > 0 and !si.drop.ethereal) {
                repair = if (stack.replenish > 0) 0 else repair * @max(0, stack.capacity - quantity);
                resale = resale * stack.capacity - repair;
            } else resale *= quantity;
        }
        return .{
            .purchase = discountedPrice(player, @max(1, purchase)),
            .resale = if (si.drop.ethereal and self.brokenGear(si)) 1 else @intCast(std.math.clamp(resale, 1, vendor.cap[@backingInt(self.difficulty)])),
            .base_repair = repair,
        };
    }

    fn discountedPrice(player: *const sim.Unit, amount: i64) i32 {
        if (amount <= 0) return 0;
        const percent = std.math.clamp(player.get(.item_reducedprices), 0, 99);
        const discount = if (amount > 1048576) @divTrunc(amount, 100) * percent else @divTrunc(amount * percent, 100);
        return @intCast(std.math.clamp(amount - discount, 1, std.math.maxInt(i32)));
    }

    // One roll in basis points. Resolve the new base before rolling
    // affixes so eligibility, stats and the saved item all use that base.
    fn gambleTier(tables: *const items.Tables, si: *StoredItem, rates: [2]i32, roll: u32) void {
        const name = std.mem.sliceTo(&si.code, 0);
        const ref = tables.itemRef(name) orelse return;
        if (ref.table == .misc) return;
        const tbl = tables.itemTable(ref.table);
        var threshold: i64 = 0;
        for ([_][]const u8{ "ubercode", "ultracode" }, rates) |column, rate| {
            const code = tbl.str(ref.row, column);
            if (code.len != 3 or std.mem.eql(u8, name, code)) continue;
            const candidate = tables.itemRef(code) orelse continue;
            if (candidate.table != ref.table or tbl.int(candidate.row, "spawnable") == 0) continue;
            const qlvl = tbl.int(candidate.row, "level");
            threshold += @max(0, 100 + (@as(i64, si.drop.item_level) - qlvl) * rate);
            if (roll >= threshold) continue;
            const dims = tables.itemDims(code) orelse return;
            si.w = dims[0];
            si.h = dims[1];
            si.code = code[0..3].* ++ [_]u8{0};
            si.drop.item_code = si.code;
            return;
        }
    }

    fn trade(self: *GameInstance, c: *Client, ls: *LevelState, p: *sim.Unit, guid: u32, sell: bool) u8 {
        if (!isTownLevelId(ls.level_id) or guid == 0) return 0x0c;
        const npc = ls.units.getPtr(c.active_npc) orelse return 0x0c;
        if (npc.class_id >= online.merchants.len or std.mem.allEqual(u32, &c.shop, 0)) return 0x0c;
        const tables = &self.item_tables.?;
        if (sell) {
            for (c.inventory.items, 0..) |*si, index| {
                if (si.guid != guid) continue;
                const ref = tables.itemRef(std.mem.sliceTo(&si.code, 0)) orelse return 0x0c;
                const tbl = tables.itemTable(ref.table);
                if (tbl.int(ref.row, "quest") != 0 or tbl.int(ref.row, "cost") <= 0) return 0x0c;
                const price = self.merchantPrices(c, p, npc.class_id, si, ref).resale;
                if (@as(i64, p.get(.gold)) + price > 10000 * p.get(.level)) return 0x0c;
                const sold = c.inventory.orderedRemove(index);
                if (sold.drop.isCharm()) self.refreshEquipmentSkills(c, p);
                self.retireOwnedItem(c, guid);
                self.setGold(c, p, p.get(.gold) + price);
                return 1;
            }
            return 0x0c;
        }
        for (c.shop, 0..) |offer, index| {
            if (offer != guid) continue;
            const offer_item = c.stock[index];
            const code = offer_item.code;
            const name = std.mem.sliceTo(&code, 0);
            const ref = tables.itemRef(name) orelse return 0x0c;
            const tbl = tables.itemTable(ref.table);
            const price = if (c.gambling) gamblePrice(tables, p, ref) else self.merchantPrices(c, p, npc.class_id, &c.stock[index], ref).purchase;
            if (!canPay(c, p, price)) return 0x0c;
            if (!c.gambling and self.refillBook(c, name, null)) {
                self.pay(c, p, price);
                return 0;
            }
            if (!c.gambling and std.mem.eql(u8, name, "key")) {
                const limit = tbl.int(ref.row, "maxstack");
                for (c.inventory.items) |*existing| {
                    if (existing.guid == c.cursor or existing.quantity >= limit or !std.mem.eql(u8, &existing.code, &code)) continue;
                    existing.quantity += 1;
                    existing.drop.quantity = existing.quantity;
                    self.pay(c, p, price);
                    self.emitOwnedItemPage(c, 0x04, existing, 0, existing.x, existing.y, 1);
                    return 0;
                }
            }
            const ilvl = @max(1, p.get(.level));
            var si = offer_item;
            if (c.invFindSlot(si.w, si.h) == null) return 0x0c;
            if (c.gambling) {
                const odds = online.gambleOdds[@backingInt(self.difficulty)];
                const roll = self.drop_seed.pick(100000);
                if (c.expansion and ref.table != .misc) gambleTier(tables, &si, online.gambleTierRates[@backingInt(self.difficulty)], self.drop_seed.pick(10000));
                si.drop.quality = if (roll < odds[0]) .unique else if (roll < odds[0] + odds[1]) .set else if (roll < odds[0] + odds[1] + odds[2]) .rare else .magic;
                const final = tables.itemRef(std.mem.sliceTo(&si.code, 0)) orelse return 0x0c;
                const base = tables.itemTable(final.table);
                if (base.int(final.row, "stackable") != 0) si.quantity = @intCast(std.math.clamp(base.int(final.row, "spawnstack"), 1, 511));
                if (!self.rollMerchandise(&si.drop)) return 0x0c;
                si.item_seed = si.drop.item_seed;
            }
            si.drop.quantity = si.quantity;
            const slot = c.invFindSlot(si.w, si.h) orelse return 0x0c;
            si.guid = self.allocGuid();
            si.x = slot[0];
            si.y = slot[1];
            if (duplicateCharm(c, &si.drop)) return 0x0c;
            c.inventory.append(self.gpa, si) catch return 0x0c;
            if (si.drop.isCharm()) self.refreshEquipmentSkills(c, p);
            if (c.gambling or tbl.int(ref.row, "PermStoreItem") == 0) {
                c.shop[index] = 0;
                self.shopEntry(c, &offer_item, 0x0c);
                if (c.gambling) {
                    // A fresh offer at the same cell can be bought again.
                    // Never let a delayed purchase spend gold a second time.
                    c.stock[index].drop.item_level = self.gambleLevel(ilvl, @intCast(tbl.int(ref.row, "level")));
                    c.stock[index].guid = self.allocGuid();
                    c.shop[index] = c.stock[index].guid;
                    self.shopEntry(c, &c.stock[index], 0x0b);
                }
            }
            self.pay(c, p, price);
            self.emitOwnedItemPage(c, 0x04, &si, 0, si.x, si.y, 1);
            return 0;
        }
        return 0x0c;
    }

    fn spendGold(self: *GameInstance, c: *Client, ls: *LevelState, cost: i32) bool {
        const p = ls.units.getPtr(c.player_guid) orelse return false;
        if (!canPay(c, p, cost)) return false;
        self.pay(c, p, cost);
        return true;
    }

    fn canPay(c: *Client, p: *sim.Unit, cost: i32) bool {
        return cost > 0 and @as(i64, p.get(.gold)) + c.stash_gold >= cost;
    }

    fn setBank(self: *GameInstance, c: *Client, total: u32) void {
        c.stash_gold = total;
        var buf: [sc.SetDWordAttr.SIZE]u8 = undefined;
        self.queueToClient(c, (sc.SetDWordAttr{ .attr = @intCast(@backingInt(sim.Stat.goldbank)), .value = total }).encode(&buf));
    }

    // Spend carried gold before debiting the personal stash.
    fn pay(self: *GameInstance, c: *Client, p: *sim.Unit, cost: i32) void {
        const carried = p.get(.gold);
        if (cost > carried) self.setBank(c, c.stash_gold - @as(u32, @intCast(cost - carried)));
        self.setGold(c, p, @max(0, carried - cost));
    }

    fn nearStash(ls: *LevelState, p: *const sim.Unit) bool {
        if (!isTownLevelId(ls.level_id)) return false;
        for (ls.objects.items) |o| {
            if (o.class_id != 267) continue;
            const dx: i64 = p.x - o.x;
            const dy: i64 = p.y - o.y;
            if (dx * dx + dy * dy <= OBJECT_INTERACT_RANGE * OBJECT_INTERACT_RANGE and ls.hasLineOfSight(p.x, p.y, o.x, o.y)) return true;
        }
        return false;
    }

    pub fn goldCommand(self: *GameInstance, c: *Client, cmd: []const u8) void {
        const ls = self.levels.get(c.level_id) orelse return;
        const p = ls.units.getPtr(c.player_guid) orelse return;
        if (!p.isAlive()) return;
        const carried: u32 = @intCast(@max(0, p.get(.gold)));
        if (cmd.len == 9 and cmd[0] == 0x47) {
            const amount = std.mem.readInt(u32, cmd[5..9], .little);
            if (std.mem.readInt(u32, cmd[1..5], .little) != carried or amount == 0 or amount > carried) return;
            ls.ground_items.ensureUnusedCapacity(self.gpa, 1) catch return;
            self.spawnGold(ls, p.x, p.y, @intCast(amount));
            self.setGold(c, p, @intCast(carried - amount));
            return;
        }
        if (cmd.len != 17 or cmd[0] != 0x27 or !isTownLevelId(c.level_id)) return;
        const owner = std.mem.readInt(u32, cmd[1..5], .little);
        const tab: ?usize = if (owner == c.player_guid) null else blk: {
            if (owner == 0 or owner == 0xffffffff) return;
            break :blk std.mem.indexOfScalar(u32, &c.shared_ids, owner) orelse return;
        };
        const before = if (tab) |i| c.shared_gold[i] else c.stash_gold;
        if (std.mem.readInt(u32, cmd[5..9], .little) != before or
            std.mem.readInt(u32, cmd[9..13], .little) != carried) return;
        if (!nearStash(ls, p)) return;
        const encoded: i64 = std.mem.readInt(i32, cmd[13..17], .little);
        if (tab) |i| {
            if (i >= 3 and encoded < 0) return;
        }
        const delta = if (encoded < 0) encoded else encoded + 1;
        const next_gold = @as(i64, carried) + delta;
        const bank = @as(i64, before) - delta;
        if (next_gold < 0 or bank < 0 or (delta > 0 and next_gold > 10000 * p.get(.level)) or (delta < 0 and bank > 2500000)) return;
        c.pending.ensureUnusedCapacity(self.gpa, 10 + sc.SetDWordAttr.SIZE) catch return;
        if (tab) |i| {
            c.shared_gold[i] = @intCast(bank);
            self.sendSharedGold(c, i);
        } else self.setBank(c, @intCast(bank));
        self.setGold(c, p, @intCast(next_gold));
    }

    // Only the owning client has these stash units. A local stat 15 update
    // would overwrite the personal stash balance instead.
    pub fn sendSharedGold(self: *GameInstance, c: *Client, i: usize) void {
        var msg: [10]u8 = undefined;
        msg[0] = 0x20;
        std.mem.writeInt(u32, msg[1..5], c.shared_ids[i], .little);
        msg[5] = @intCast(@backingInt(sim.Stat.goldbank));
        std.mem.writeInt(u32, msg[6..10], c.shared_gold[i], .little);
        self.queueToClient(c, &msg);
    }

    fn setGold(self: *GameInstance, c: *Client, p: *sim.Unit, total: i32) void {
        p.set(.gold, total);
        var sb: [sc.SetDWordAttr.SIZE]u8 = undefined;
        self.queueToClient(c, (sc.SetDWordAttr{ .attr = @intCast(@backingInt(sim.Stat.gold)), .value = @intCast(total) }).encode(&sb));
    }

    /// C2S 0x62 ResurrectMerc: revive a dead mercenary at any mercenary captain.
    pub fn resurrectMerc(self: *GameInstance, c: *Client, ls: *LevelState) void {
        if (c.merc_kind == 0 or c.merc_alive) return;
        const cost: i32 = @intCast(online.reviveCost(c.merc_level));
        if (!self.spendGold(c, ls, cost)) return;
        c.merc_alive = true;
        self.spawnMercUnit(c, ls);
    }

    /// Restore a persisted mercenary on client join; spawns immediately if alive.
    pub fn loadPersistedMerc(
        self: *GameInstance,
        c: *Client,
        kind: u16,
        profile: u8,
        hire_id: u16,
        name_id: u16,
        seed: u32,
        level: u8,
        xp: u32,
        alive: bool,
    ) void {
        c.merc_kind = kind;
        c.merc_profile = profile;
        c.merc_hire_id = hire_id;
        c.merc_name_id = name_id;
        c.merc_seed = seed;
        c.merc_level = std.math.clamp(level, 1, 99);
        const floor = online.hireThreshold(c.hireProfile(), c.merc_level);
        c.merc_xp = if (floor == 0) xp else std.math.clamp(xp, floor, online.hireThreshold(c.hireProfile(), c.merc_level + 1) - 1);
        c.merc_alive = alive;
        if (kind != 0 and alive) {
            if (self.levels.get(c.level_id)) |ls| {
                self.spawnMercUnit(c, ls);
            }
        }
    }

    /// Unequip the item in BodyLocs `slot` back into the inventory grid, removing its mods. Returns false
    /// when the slot is empty or the inventory has no room for the item's footprint (item stays worn).
    fn unequipItem(self: *GameInstance, c: *Client, ls: *LevelState, slot: u8) bool {
        const si = c.equipped.get(slot) orelse return false;
        return self.moveItemToBuffer(c, ls, si.guid, 255, 255, 0);
    }
};

// --- helpers ----------------------------------------------------------------

const GroundEffect = sim.GroundEffect;

/// Squared distance from point (px,py) to the segment [(ax,ay),(bx,by)] — for swept-path skills like
/// Whirlwind (a monster is hit if it lies within melee reach of the whirl line).
fn segDist2(ax: i32, ay: i32, bx: i32, by: i32, px: i32, py: i32) i64 {
    const dx: i64 = bx - ax;
    const dy: i64 = by - ay;
    const len2 = dx * dx + dy * dy;
    if (len2 == 0) {
        const ex = @as(i64, px - ax);
        const ey = @as(i64, py - ay);
        return ex * ex + ey * ey;
    }
    var t = @as(i64, px - ax) * dx + @as(i64, py - ay) * dy;
    if (t < 0) t = 0 else if (t > len2) t = len2;
    const cx = @as(i64, ax) + @divTrunc(t * dx, len2);
    const cy = @as(i64, ay) + @divTrunc(t * dy, len2);
    const ex = @as(i64, px) - cx;
    const ey = @as(i64, py) - cy;
    return ex * ex + ey * ey;
}

/// The town level id for an act (0-based act) — Town Portal's destination.
fn townLevelForAct(act: u8) u16 {
    return switch (act) {
        0 => 1, // Rogue Encampment
        1 => 40, // Lut Gholein
        2 => 75, // Kurast Docks
        3 => 103, // Pandemonium Fortress
        else => 109, // Harrogath
    };
}

fn isTownLevelId(level_id: u16) bool {
    return level_id == 1 or level_id == 40 or level_id == 75 or level_id == 103 or level_id == 109;
}

fn actForLevelId(level_id: u16) u8 {
    if (level_id <= 39) return 0;
    if (level_id <= 74) return 1;
    if (level_id <= 102) return 2;
    if (level_id <= 108) return 3;
    return 4;
}

fn isMercCaptain(class_id: i32) bool {
    return class_id == 150 or class_id == 198 or class_id == 252 or class_id == 367 or class_id == 515;
}

pub fn validHireSlot(slot: u32) bool {
    return slot == 1 or slot == 3 or slot == 4 or slot == 5;
}

fn mercKindForNpc(class_id: i32) ?u16 {
    return switch (class_id) {
        150 => 271, // Kashya -> Rogue Scout
        198 => 338, // Greiz -> Desert Guard
        252 => 359, // Asheara -> Iron Wolf
        515 => 561, // Qual-Kehk -> Barbarian
        else => null,
    };
}

fn mercHireBaseForNpc(class_id: i32) ?u16 {
    return switch (class_id) {
        150 => 3411, // Act 1 Rogue Scout NameFirst ("merc01" = Aliza)
        198 => 1019, // Act 2 Desert Guard NameFirst ("merca201" = Hazade)
        252 => 1040, // Act 3 Iron Wolf NameFirst ("merca222" = Jelani)
        515 => 22751, // Act 5 Barbarian NameFirst ("MercX101" = Vardhaka)
        else => null,
    };
}

fn mercKindForAct(act: u8) u16 {
    return switch (act) {
        0 => 271,
        1 => 338,
        2 => 359,
        else => 561,
    };
}

fn clampU16(v: i32) u16 {
    if (v < 0) return 0;
    if (v > 0xFFFF) return 0xFFFF;
    return @intCast(v);
}

fn inRange(ax: i32, ay: i32, bx: i32, by: i32) bool {
    const dx = ax - bx;
    const dy = ay - by;
    return dx * dx + dy * dy <= VIEW_RADIUS * VIEW_RADIUS;
}

/// Size a C->S packet by opcode. Thin wrapper over `cs.sizeOf`, which mirrors the 1.14d engine's
/// authoritative incoming size table (`NET_D2GS_CLIENT_OUTGOING_SIZE`) byte-exact — every opcode the
/// real client can send in the 0x00..0x70 range (plus the 0xFF control packet) is sized, including
/// the variable-length ones (0x14/0x15 chat, 0x66, 0x6C). Returns null if the full packet isn't
/// present yet, 0 for a genuinely unknown/unframeable opcode (desync).
pub fn csPacketSize(buf: []const u8) ?usize {
    return cs.sizeOf(buf);
}

fn actStartLevel(act: u8) u16 {
    return switch (act) {
        0 => 1, // Rogue Encampment
        1 => 40, // Lut Gholein
        2 => 75, // Kurast Docks
        3 => 103, // Pandemonium Fortress
        4 => 109, // Harrogath
        else => 1,
    };
}

// --- tests ------------------------------------------------------------------

test "load act encodes the seed byte-exact" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0xDEADBEEF, 0, .normal);
    defer gi.deinit();
    var buf: [sc.LoadAct.SIZE]u8 = undefined;
    const bytes = gi.encodeLoadAct(&buf);
    try std.testing.expectEqual(@as(usize, 12), bytes.len);
    try std.testing.expectEqual(@as(u8, 0x03), bytes[0]);
    const rt = try sc.LoadAct.decode(bytes);
    try std.testing.expectEqual(@as(u32, 0xDEADBEEF), rt.map_seed);
    try std.testing.expectEqual(@as(u16, 1), rt.area);
}

test "integration: the composed loop over the wire (join->see->damage->0xAB->death->drop->pickup)" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8); // Den of Evil — monster-bearing interior
    defer gi.deinit();
    _ = try gi.generateLevel();

    try online.init(gpa);
    // A capturing S->C sink + a frame-walker that records which opcodes actually appear
    // as PROPERLY FRAMED packets (byte-scanning would false-positive on payload bytes).
    const Cap = struct {
        var buf: [256 * 1024]u8 = undefined;
        var len: usize = 0;
        fn sink(_: i32, bytes: []const u8) isize {
            const n = @min(bytes.len, buf.len - len);
            @memcpy(buf[len..][0..n], bytes[0..n]);
            len += n;
            return @intCast(bytes.len);
        }
        fn feed(bytes: []const u8) void {
            _ = sink(0, bytes);
        }
        fn reset() void {
            len = 0;
        }
        /// Walk the captured RAW stream (AF00 = compression off) by the per-opcode size table
        /// (sc.packetSize), the same way the real client demuxes; return the set of opcodes seen.
        fn seen() [256]bool {
            var s: [256]bool = @splat(false);
            var off: usize = 0;
            while (off < len) {
                const n = sc.packetSize(buf[off..len]) orelse break;
                if (n == 0 or off + n > len) break;
                s[buf[off]] = true;
                off += n;
            }
            return s;
        }
    };
    Cap.reset();

    // Join burst (LoadAct + CreatePlayer), then a tick so the client learns its monsters. The
    // join burst goes out RAW on the wire (AF00), so feed it unframed.
    const c = try gi.addClient(-1, "", "");
    var jbuf: [1024]u8 = undefined;
    Cap.feed(gi.buildJoinPackets(c, &jbuf));
    gi.tick(&Cap.sink);
    {
        const s = Cap.seen();
        try std.testing.expect(s[sc.LoadAct.OPCODE]); // 0x03
        try std.testing.expect(s[sc.CreatePlayer.OPCODE]); // 0x59
        try std.testing.expect(s[sc.AssignMonster.OPCODE]); // 0xAC — a monster was assigned
    }

    // Pick a monster the client now knows and damage it to half — expect a 0xAB health bar.
    var mguid: u32 = 0;
    var kit = c.known.keyIterator();
    const ls = gi.levels.get(gi.level_id).?;
    while (kit.next()) |kp| {
        if (ls.units.getPtr(kp.*)) |u| if (u.unit_type == .monster) {
            mguid = kp.*;
            break;
        };
    }
    try std.testing.expect(mguid != 0);
    Cap.reset();
    {
        const m = ls.units.getPtr(mguid).?;
        m.set(.maxhp, 100);
        m.setLife(40);
    }
    gi.tick(&Cap.sink); // processUnitUpdateFlags queues 0xAB...
    gi.tick(&Cap.sink); // ...flushed at the next UpdateClients
    try std.testing.expect(Cap.seen()[sc.UnitHpPercent.OPCODE]); // 0xAB

    // A kill starts the death animation. The unit stays until corpse removal.
    Cap.reset();
    const items_before = ls.ground_items.items.len;
    ls.units.getPtr(mguid).?.setLife(0);
    gi.tick(&Cap.sink);
    try std.testing.expect(Cap.seen()[0x69]);
    try std.testing.expectEqual(@as(u16, 0xffff), c.known.get(mguid).?[0]);
    try std.testing.expect(ls.corpses.contains(mguid)); // held server-side as a corpse (for Corpse Explosion / Revive)
    try std.testing.expect(!ls.units.getPtr(mguid).?.isAlive()); // ...as a dead body, not a live target
    try std.testing.expect(ls.ground_items.items.len > items_before); // dropped loot (rolled once, on death)

    // Move the freshest drop onto the player and pick it up — it leaves the world.
    const player = ls.units.getPtr(c.player_guid).?;
    const gi_last = &ls.ground_items.items[ls.ground_items.items.len - 1];
    gi_last.x = player.x;
    gi_last.y = player.y;
    const pick_guid = gi_last.guid;
    const count_before = ls.ground_items.items.len;
    var pbuf: [16]u8 = undefined;
    _ = gi.handleCommand(c, (cs.PickUpItem{ .unit_type = 4, .guid = pick_guid }).encode(&pbuf));
    try std.testing.expectEqual(count_before - 1, ls.ground_items.items.len); // picked up
    Cap.reset();
    gi.tick(&Cap.sink);
    try std.testing.expect(!Cap.seen()[0x69]);
    try std.testing.expect(c.known.contains(mguid));
    GameInstance.removeUnit(ls, mguid);
    Cap.reset();
    gi.tick(&Cap.sink);
    try std.testing.expect(Cap.seen()[sc.RemoveObject.OPCODE]);
    try std.testing.expect(!c.known.contains(mguid));
}

test "Act-1 town spawns interactable NPCs; interacting queues NpcInteract 0x28" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal); // level 1 = Rogue Encampment
    defer gi.deinit();
    const ls = try gi.generateLevel();

    // Town NPCs come from the level's DS1 presets (real positions), tracked as interactable NPCs with
    // no AI armed. The core Act-1 vendors must be among them.
    try std.testing.expect(ls.npcs.count() > 0);
    var seen_class = std.AutoHashMap(u16, void).init(gpa);
    defer seen_class.deinit();
    var it = ls.npcs.keyIterator();
    while (it.next()) |gp| {
        const u = ls.units.getPtr(gp.*).?;
        try std.testing.expect(u.unit_type == .monster);
        try std.testing.expect(!ls.ai.contains(gp.*)); // NPCs don't think
        try seen_class.put(@intCast(u.class_id), {});
    }
    const core_vendors = [_]u16{ 148, 154, 147 }; // akara, charsi, gheed
    for (core_vendors) |cid| try std.testing.expect(seen_class.contains(cid));

    // Interacting with an NPC (0x13, unit_type=monster) queues the S->C 0x28 open-menu packet.
    const c = try gi.addClient(-1, "", "");
    c.pending.clearRetainingCapacity();
    var npc_it = ls.npcs.keyIterator();
    const npc_guid = npc_it.next().?.*;
    const npc = ls.units.getPtr(npc_guid).?;
    const player = ls.units.getPtr(c.player_guid).?;
    player.x = npc.x;
    player.y = npc.y;
    var ibuf: [16]u8 = undefined;
    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 1, .guid = npc_guid }).encode(&ibuf));
    // The sequence is 0x27 NpcInfo (opens the dialog) then 0x28 PlayerQuestInfo, both carrying the guid.
    try std.testing.expectEqual(@as(usize, sc.NpcInfo.SIZE + sc.NpcInteract.SIZE), c.pending.items.len);
    try std.testing.expectEqual(sc.NpcInfo.OPCODE, c.pending.items[0]); // 0x27 first
    try std.testing.expectEqual(npc_guid, std.mem.readInt(u32, c.pending.items[2..6], .little));
    try std.testing.expectEqual(sc.NpcInteract.OPCODE, c.pending.items[sc.NpcInfo.SIZE]); // 0x28 follows
    try std.testing.expectEqual(npc_guid, std.mem.readInt(u32, c.pending.items[sc.NpcInfo.SIZE + 2 ..][0..4], .little));
}

test "traversal: interacting with the town warp generates + moves the client to the Blood Moor" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal); // level 1 = Rogue Encampment town
    defer gi.deinit();
    const town = try gi.generateLevel();

    // The town carries an outgoing warp to the Blood Moor (id 2) — the whole world is meant
    // to be reachable from town. Without it the server would serve a single dead-end level.
    var warp_guid: u32 = 0;
    for (town.warps.items) |w| {
        if (w.dest_level == 2) warp_guid = w.guid;
    }
    try std.testing.expect(warp_guid != 0);
    try std.testing.expect(gi.levels.get(2) == null); // destination not generated yet

    const c = try gi.addClient(-1, "", "");
    try std.testing.expectEqual(@as(u16, 1), c.level_id);

    // Interact with the warp (C->S 0x13): the client should transition to the Blood Moor,
    // which is generated + populated on demand at that moment.
    var ibuf: [16]u8 = undefined;
    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = warp_guid }).encode(&ibuf));

    try std.testing.expectEqual(@as(u16, 2), c.level_id); // now in the Blood Moor
    const moor = gi.levels.get(2).?; // generated on demand
    try std.testing.expect(moor.units.contains(c.player_guid)); // player carried across
    try std.testing.expect(!town.units.contains(c.player_guid)); // and left the town
}

test "monster damage broadcasts 0xAB hp% to viewers who know it, threshold-gated" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;

    // Grab a monster and make the client already know it.
    var mguid: u32 = 0;
    var it = ls.units.iterator();
    while (it.next()) |e| if (e.value_ptr.unit_type == .monster) {
        mguid = e.key_ptr.*;
        break;
    };
    try std.testing.expect(mguid != 0);
    try c.known.put(gpa, mguid, .{ 0, 0 });
    const m = ls.units.getPtr(mguid).?;
    m.set(.maxhp, 100);
    m.setLife(50); // 50% -> pct 64, delta from seed 128 is 64 (>4) -> broadcast

    gi.broadcastHpChanges(ls);
    try std.testing.expect(c.pending.items.len >= sc.UnitHpPercent.SIZE);
    const hp = try sc.UnitHpPercent.decode(c.pending.items[0..]);
    try std.testing.expectEqual(mguid, hp.guid);
    try std.testing.expectEqual(@as(u8, 64), hp.hp_pct);
    try std.testing.expectEqual(@as(u8, 64), ls.hp_pct_sent.get(mguid).?);

    // A sub-threshold change (<=4) sends nothing more.
    c.pending.clearRetainingCapacity();
    m.setLife(49); // pct 62, |62-64| = 2 <= 4
    gi.broadcastHpChanges(ls);
    try std.testing.expectEqual(@as(usize, 0), c.pending.items.len);
}

test "statRegen accumulates the <<8 hpregen delta into whole HP over frames" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    defer gi.deinit();
    var ls = LevelState{
        .level_id = 0,
        .summary = .{ .level_id = 0, .seed = 0, .difficulty = .normal, .room_count = 0, .tile_count = 0, .collision_cells = 0 },
        .entry_x = 0,
        .entry_y = 0,
    };
    defer ls.deinit(gpa);

    var u = sim.Unit.init(.monster);
    u.unit_id = 42;
    u.set(.maxhp, 100);
    u.setLife(50);
    u.set(.hpregen, 200); // 200/256 hp per frame -> a whole HP every ~2 frames

    // Frame 1: 200 acc -> 0 whole (acc 200). Frame 2: 400 -> +1 whole (acc 144).
    gi.statRegen(&ls, &u);
    try std.testing.expectEqual(@as(i32, 50), u.life());
    gi.statRegen(&ls, &u);
    try std.testing.expectEqual(@as(i32, 51), u.life());

    // Runs to the maxhp cap and stops there.
    var i: usize = 0;
    while (i < 500) : (i += 1) gi.statRegen(&ls, &u);
    try std.testing.expectEqual(@as(i32, 100), u.life());
}

/// Minimal LevelState for the monster-behavior tests below.
fn testLevelState() LevelState {
    return .{
        .level_id = 0,
        .summary = .{ .level_id = 0, .seed = 0, .difficulty = .normal, .room_count = 0, .tile_count = 0, .collision_cells = 0 },
        .entry_x = 0,
        .entry_y = 0,
    };
}

fn testPlayer(id: u32, x: i32, y: i32, hp: i32) sim.Unit {
    var u = sim.Unit.init(.player);
    u.unit_id = id;
    u.x = x;
    u.y = y;
    u.set(.maxhp, hp);
    u.setLife(hp);
    return u;
}

fn testMonster(id: u32, x: i32, y: i32, hp: i32) sim.Unit {
    var u = sim.Unit.init(.monster);
    u.unit_id = id;
    u.x = x;
    u.y = y;
    u.set(.maxhp, hp);
    u.setLife(hp);
    return u;
}

test "behavior: suicide detonation damages enemies in the blast and kills the rusher" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 2, 0, 100)); // inside blast (dist^2 = 4 <= 25)
    try ls.units.put(gpa, 2, testPlayer(2, 50, 0, 100)); // outside blast
    var m = testMonster(3, 0, 0, 40);
    m.set(.mindamage, 10);
    m.set(.maxdamage, 10); // fixed roll -> 10 damage
    gi.suicideDetonate(&ls, &m);
    try std.testing.expect(!m.isAlive()); // died in its own blast
    const near_life = ls.units.getPtr(1).?.life();
    try std.testing.expect(near_life < 100 and near_life >= 88); // took ~10 (rolled 10..12) from the blast
    try std.testing.expectEqual(@as(i32, 100), ls.units.getPtr(2).?.life()); // too far, untouched
}

test "behavior: ally support heals the nearest wounded fellow monster only" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testMonster(1, 0, 0, 100)); // the healer
    var wounded = testMonster(2, 3, 0, 100); // nearby, wounded
    wounded.setLife(50);
    try ls.units.put(gpa, 2, wounded);
    try ls.units.put(gpa, 3, testMonster(3, 4, 0, 100)); // nearby, already full
    var far = testMonster(4, 40, 0, 100); // wounded but out of range
    far.setLife(50);
    try ls.units.put(gpa, 4, far);
    gi.supportHealAlly(&ls, 1, 0, 0);
    try std.testing.expectEqual(@as(i32, 53), ls.units.getPtr(2).?.life()); // +maxhp/32 = +3
    try std.testing.expectEqual(@as(i32, 100), ls.units.getPtr(3).?.life()); // full, skipped
    try std.testing.expectEqual(@as(i32, 50), ls.units.getPtr(4).?.life()); // out of range
    // A healer at full health among only-full allies heals nobody (no wounded target).
    gi.supportHealAlly(&ls, 1, 0, 0); // heals unit 2 again (still the nearest wounded)
    try std.testing.expectEqual(@as(i32, 56), ls.units.getPtr(2).?.life());
}

test "behavior: teleport lands the boss BOSS_TELEPORT_LANDING subtiles from the target" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var m = testMonster(3, 0, 0, 100);
    gi.teleportMonsterNear(&ls, &m, 3, 40, 0); // target at (40,0); no path grid -> exact landing
    try std.testing.expectEqual(@as(i32, 40 - GameInstance.BOSS_TELEPORT_LANDING), m.x); // lands 4 short of the target
    try std.testing.expectEqual(@as(i32, 0), m.y);
    try std.testing.expect(ls.moved.contains(3)); // broadcast as moved
}

test "behavior: monsterCorpseWithin sees a monster corpse only inside the range" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var corpse = testMonster(1, 10, 0, 100); // dist 10 from origin
    corpse.setLife(0); // a corpse
    try ls.units.put(gpa, 1, corpse);
    try ls.corpses.put(gpa, 1, 500);
    try std.testing.expect(gi.monsterCorpseWithin(&ls, 0, 0, 15)); // 15 >= 10 -> seen
    try std.testing.expect(!gi.monsterCorpseWithin(&ls, 0, 0, 5)); // 5 < 10 -> not seen
    // A live unit that is not tracked as a corpse never counts.
    _ = ls.corpses.remove(1);
    try std.testing.expect(!gi.monsterCorpseWithin(&ls, 0, 0, 15));
}

test "behavior: a hostile monster approaches a nearby player (generic AI end-to-end)" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    // 20 subtiles east: beyond melee_range (8) but inside aggro_radius (80) -> it approaches.
    try ls.units.put(gpa, 1, testPlayer(1, 20, 0, 100)); // the target
    try ls.units.put(gpa, 2, testMonster(2, 0, 0, 100)); // a plain hostile monster (class 0 -> generic)
    try ls.ai.put(gpa, 2, .{});
    const before_x = ls.units.getPtr(2).?.x;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(ls.units.getPtr(2).?.x > before_x); // stepped toward the player
    try std.testing.expect(ls.moved.contains(2)); // and was flagged for a position broadcast
}

test "behavior: a submerged burrower is skipped by hostile targeting end-to-end" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    // A PET hunts the nearest hostile monster; a submerged one must be invisible to it.
    var burrower = testMonster(2, 5, 0, 100);
    burrower.submerged = true;
    try ls.units.put(gpa, 2, burrower);
    var vit = ls.units.valueIterator();
    try std.testing.expect(sim.select.nearestMatching(&vit, 0, 0, sim.select.isHostileMonster) == null);
    // Once it surfaces, it becomes a valid target again.
    ls.units.getPtr(2).?.submerged = false;
    var vit2 = ls.units.valueIterator();
    try std.testing.expect(sim.select.nearestMatching(&vit2, 0, 0, sim.select.isHostileMonster) != null);
}

/// First monster class id whose MonStats.AI maps to `script` (null if none / tables unavailable) — lets
/// the end-to-end tests below pick a REAL monster of each behavior instead of hard-coding class ids.
fn firstClassForScript(gi: *GameInstance, script: sim.monai.Script) ?i32 {
    gi.ensureMonCombat() catch return null;
    const mc = gi.mon_combat.?;
    var id: i32 = 0;
    while (id < @as(i32, @intCast(mc.mon.len))) : (id += 1) {
        if (gi.aiScript(id) == script) return id;
    }
    return null;
}

test "behavior e2e: a coward monster flees the player while badly wounded" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    gi.ensureSkillTables() catch return;
    const cls = firstClassForScript(&gi, .coward) orelse return; // e.g. Vampire
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 20, 0, 100)); // player to the east
    var m = testMonster(2, 0, 0, 100);
    m.class_id = @intCast(cls);
    m.setLife(10); // 10% < COWARD_HP_PCT -> flee
    try ls.units.put(gpa, 2, m);
    try ls.ai.put(gpa, 2, .{});
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(ls.units.getPtr(2).?.x < 0); // ran AWAY from the eastern player
    gi.tick_count = ls.ai.get(2).?.walk_until;
    // At full health the same monster does NOT flee (falls through to the generic approach).
    ls.units.getPtr(2).?.x = 0;
    ls.units.getPtr(2).?.setLife(100);
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(ls.units.getPtr(2).?.x > 0); // approached instead
}

test "behavior e2e: a stationary monster holds position, never chasing the player" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    gi.ensureSkillTables() catch return;
    const cls = firstClassForScript(&gi, .stationary) orelse return; // e.g. Hydra / a turret
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 20, 0, 100));
    var m = testMonster(2, 0, 0, 100);
    m.class_id = @intCast(cls);
    try ls.units.put(gpa, 2, m);
    try ls.ai.put(gpa, 2, .{});
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(@as(i32, 0), ls.units.getPtr(2).?.x); // did not move
    try std.testing.expect(!ls.moved.contains(2));
}

test "behavior e2e: a ranged kiter back-pedals when the player closes inside its standoff" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    gi.ensureSkillTables() catch return;
    const cls = firstClassForScript(&gi, .ranged_kite) orelse return; // e.g. Skeleton Archer
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 5, 0, 100)); // close: dist 5 < standoff 10
    var m = testMonster(2, 0, 0, 100);
    m.class_id = @intCast(cls);
    try ls.units.put(gpa, 2, m);
    try ls.ai.put(gpa, 2, .{});
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(ls.units.getPtr(2).?.x < 0); // back-pedalled away from the close player
}

test "behavior e2e: a suicide rusher detonates on contact and dies" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    gi.ensureSkillTables() catch return;
    const cls = firstClassForScript(&gi, .suicide_rush) orelse return;
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 2, 0, 100)); // within contact range (dist 2 <= 3)
    var m = testMonster(2, 0, 0, 40);
    m.class_id = @intCast(cls);
    m.set(.mindamage, 10);
    m.set(.maxdamage, 10);
    try ls.units.put(gpa, 2, m);
    try ls.ai.put(gpa, 2, .{});
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(!ls.units.getPtr(2).?.isAlive()); // detonated + died
    try std.testing.expect(ls.units.getPtr(1).?.life() < 100); // player caught in the blast
}

test "behavior e2e: a fallen scatters from a fellow monster's corpse" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    gi.ensureSkillTables() catch return;
    const cls = firstClassForScript(&gi, .fallen) orelse return;
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 20, 0, 100)); // player east
    var m = testMonster(2, 0, 0, 100);
    m.class_id = @intCast(cls);
    try ls.units.put(gpa, 2, m);
    try ls.ai.put(gpa, 2, .{});
    var corpse = testMonster(3, 3, 0, 100); // a fellow's body 3 subtiles away (< flee range 15)
    corpse.setLife(0);
    try ls.units.put(gpa, 3, corpse);
    try ls.corpses.put(gpa, 3, 500);
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(ls.units.getPtr(2).?.x < 0); // scattered AWAY from the eastern player
    gi.tick_count = ls.ai.get(2).?.walk_until;
    // Remove the corpse: no longer scared -> it approaches instead.
    _ = ls.corpses.remove(3);
    _ = ls.units.remove(3);
    ls.units.getPtr(2).?.x = 0;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(ls.units.getPtr(2).?.x > 0);
}

test "behavior e2e: a teleporting boss blinks to a distant player" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    gi.ensureSkillTables() catch return;
    const cls = firstClassForScript(&gi, .boss_teleport) orelse return; // Mephisto / Baal
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 40, 0, 100)); // 40 > BOSS_TELEPORT_RANGE (26)
    var m = testMonster(2, 0, 0, 100);
    m.class_id = @intCast(cls);
    try ls.units.put(gpa, 2, m);
    try ls.ai.put(gpa, 2, .{});
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(ls.units.getPtr(2).?.x > 20); // blinked across the gap to the player
}

test "behavior e2e: Baal's weighted action table eventually spawns a clone" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    gi.ensureSkillTables() catch return;
    gi.world = drlg.World.init(gpa, 0x1, .normal) catch return; // baalSpawnClone -> buildMonsterUnit
    // Find the true Baal combat form (AI=BaalCrab), not Mephisto (the other boss_teleport monster).
    const mc = gi.mon_combat orelse return;
    var baal_cls: i32 = -1;
    var id: i32 = 0;
    while (id < @as(i32, @intCast(mc.mon.len))) : (id += 1) {
        if (std.ascii.eqlIgnoreCase(mc.aiName(@intCast(id)), "BaalCrab")) {
            baal_cls = id;
            break;
        }
    }
    if (baal_cls < 0) return;
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 3, 0, 1000)); // an adjacent target to fight
    var m = testMonster(2, 0, 0, 5000);
    m.class_id = @intCast(baal_cls);
    m.set(.level, 90);
    try ls.units.put(gpa, 2, m);
    try ls.ai.put(gpa, 2, .{});

    // The clone slot carries weight ~20 while Baal has no clone; over many thinks it fires and
    // AI_Baal_SpawnClone puts a baalclone in the world. (Verifies the weighted table -> host wiring.)
    var saw_clone = false;
    var i: usize = 0;
    while (i < 600 and !saw_clone) : (i += 1) {
        gi.aiThinkMonster(&ls, 2);
        if (gi.baal_clone_class >= 0) {
            var it = ls.units.valueIterator();
            while (it.next()) |u| {
                if (u.unit_type == .monster and u.isAlive() and u.class_id == @as(u32, @intCast(gi.baal_clone_class))) {
                    saw_clone = true;
                    break;
                }
            }
        }
    }
    try std.testing.expect(saw_clone);
}

test "behavior e2e: Baal's throne spawns 5 waves in sequence, then opens the chamber" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    try online.init(gpa);
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    gi.world = try drlg.World.init(gpa, 0x1, .normal);
    var ls = testLevelState();
    ls.level_id = GameInstance.THRONE_LEVEL; // Throne of Destruction
    defer ls.deinit(gpa);

    for ([_]usize{ 5, 3, 5, 8, 5 }, 0..) |expected, wave| {
        gi.driveBaalWaves(&ls);
        try std.testing.expectEqual(wave + 1, ls.baal_wave);
        var leaders: usize = 0;
        var followers: usize = 0;
        var it = ls.units.valueIterator();
        while (it.next()) |u| {
            if (!u.isAlive()) continue;
            if (u.pack_rank == .unique) {
                leaders += 1;
                u.setLife(0);
            } else {
                try std.testing.expectEqual(sim.Unit.PackRank.minion, u.pack_rank);
                followers += 1;
            }
        }
        try std.testing.expectEqual(1, leaders);
        try std.testing.expectEqual(expected, followers);
        gi.driveBaalWaves(&ls);
        try std.testing.expectEqual(wave + 1, ls.baal_wave);
        try std.testing.expect(!ls.baal_spawned);
        var clear = ls.units.valueIterator();
        while (clear.next()) |u| u.setLife(0);
    }
    // Clearing all five waves opens the chamber once.
    try std.testing.expect(!ls.baal_spawned);
    gi.driveBaalWaves(&ls);
    try std.testing.expect(ls.baal_spawned);
    try std.testing.expectEqual(@as(usize, 1), ls.objects.items.len);
    try std.testing.expectEqual(@as(u16, 132), ls.objects.items[0].portal_dest_level);
    gi.driveBaalWaves(&ls);
    try std.testing.expectEqual(@as(usize, 1), ls.objects.items.len);
}

test "behavior e2e: an aura_chill boss chills a nearby enemy" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    gi.ensureSkillTables() catch return;
    const cls = firstClassForScript(&gi, .aura_chill) orelse return; // Duriel
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 5, 0, 100)); // within AURA_CHILL_RANGE (12)
    try ls.units.put(gpa, 3, testPlayer(3, 40, 0, 100)); // far, out of range
    var m = testMonster(2, 0, 0, 100);
    m.class_id = @intCast(cls);
    try ls.units.put(gpa, 2, m);
    try ls.ai.put(gpa, 2, .{});
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(ls.chilled.contains(1)); // the near player is chilled
    try std.testing.expect(!ls.chilled.contains(3)); // the far one is not
}

test "behavior e2e: a burrower dives on its first think and becomes untargetable" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    gi.ensureSkillTables() catch return;
    const cls = firstClassForScript(&gi, .burrower) orelse return; // SandRaider / FrogDemon
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 20, 0, 100));
    var m = testMonster(2, 0, 0, 100);
    m.class_id = @intCast(cls);
    try ls.units.put(gpa, 2, m);
    try ls.ai.put(gpa, 2, .{});
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(ls.units.getPtr(2).?.submerged); // dived underground
    try std.testing.expect(!sim.select.isHostileMonster(ls.units.getPtr(2).?)); // now untargetable
}

test "behavior: a raiser resurrects a nearby corpse into a fresh hostile monster" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    gi.ensureSkillTables() catch return;
    gi.world = drlg.World.init(gpa, 0x1, .normal) catch return; // buildMonsterUnit needs a world
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var viewer = Client{ .player_guid = 1, .conn = 1, .level_id = ls.level_id, .outbuf = &.{} };
    defer viewer.known.deinit(gpa);
    defer viewer.pending.deinit(gpa);
    try gi.clients.append(gpa, &viewer);
    defer gi.clients.clearRetainingCapacity();
    try viewer.known.put(gpa, 2, .{ 0, 0 });
    try viewer.known.put(gpa, 3, .{ 3, 0 });
    var raiser = testMonster(2, 0, 0, 100);
    raiser.class_id = 58;
    try ls.units.put(gpa, 2, raiser);
    var corpse = testMonster(3, 3, 0, 100); // a monster corpse nearby
    corpse.class_id = 19; // a plain monster class
    corpse.setLife(0);
    try ls.units.put(gpa, 3, corpse);
    try ls.corpses.put(gpa, 3, 500);
    try gi.ensureMonCombat();
    const raised = gi.reviveNearbyCorpse(&ls, 2, 0, 0, 0, 20, 100, true);
    try std.testing.expectEqual(16, viewer.pending.items.len);
    try std.testing.expectEqual(16, viewer.pending.items[5]); // seq_shamanresurrect uses A2
    try std.testing.expectEqual(3, std.mem.readInt(u32, viewer.pending.items[7..11], .little));
    try std.testing.expect(raised);
    try std.testing.expect(!ls.corpses.contains(3)); // the body was consumed
    try std.testing.expect(!ls.units.contains(3));
    // A fresh LIVE hostile monster (not the raiser, not the old corpse) now exists.
    var live: usize = 0;
    var it = ls.units.valueIterator();
    while (it.next()) |u| {
        if (u.unit_type == .monster and u.isAlive()) live += 1;
    }
    try std.testing.expectEqual(@as(usize, 2), live); // the raiser + the newly raised
}

test "behavior: Nihlathak detonates a nearby corpse, damaging his enemies and consuming it" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    gi.ensureSkillTables() catch return;
    gi.ensureMonCombat() catch return;
    gi.world = drlg.World.init(gpa, 0x1, .normal) catch return;
    const cls = firstClassForScript(&gi, .nihlathak) orelse return; // the boss row (AI=Nihlathak)
    var ls = testLevelState();
    defer ls.deinit(gpa);

    var nih = testMonster(2, 0, 0, 500);
    nih.class_id = @intCast(cls);
    nih.set(.level, 30);
    try ls.units.put(gpa, 2, nih);
    // A monster corpse within reach of Nihlathak.
    var corpse = testMonster(3, 6, 0, 300);
    corpse.class_id = 19;
    corpse.set(.level, 10);
    corpse.setLife(0);
    try ls.units.put(gpa, 3, corpse);
    try ls.corpses.put(gpa, 3, 500);
    // A player standing on the corpse — squarely inside any blast radius.
    try ls.units.put(gpa, 4, testPlayer(4, 6, 0, 1000));
    const p_before = ls.units.getPtr(4).?.life();

    // aip3 = 80, so the explosion fires within a few rolls; drive the step directly until it does.
    var fired = false;
    var i: usize = 0;
    while (i < 100) : (i += 1) {
        const m = ls.units.getPtr(2).?;
        if (gi.nihlathakCorpseExplode(&ls, m)) {
            fired = true;
            break;
        }
    }
    try std.testing.expect(fired);
    try std.testing.expect(!ls.corpses.contains(3)); // the body was consumed
    try std.testing.expect(!ls.units.contains(3));
    try std.testing.expect(ls.units.getPtr(4).?.life() < p_before); // the player took blast damage
}

test "behavior: a spawner emits its minion class, capped at aip1" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    gi.ensureSkillTables() catch return;
    gi.world = drlg.World.init(gpa, 0x1, .normal) catch return;
    const cls = firstClassForScript(&gi, .spawner) orelse return; // SandMaggot(Queen) etc.
    var ls = testLevelState();
    defer ls.deinit(gpa);
    const cap = gi.aip(cls, 1);
    try std.testing.expect(cap > 0);
    for (0..@intCast(cap)) |_| {
        try std.testing.expect(gi.spawnerEmit(&ls, 0, 0, cls, 0) != 0);
    }
    try std.testing.expectEqual(@as(usize, @intCast(cap)), ls.units.count());
    try std.testing.expectEqual(@as(u32, 0), gi.spawnerEmit(&ls, 0, 0, cls, 0));
}

test "outdoor level spawns seeded objects" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(3); // Cold Plains — Act-1 wilderness carrying seeded shrines/objects
    defer gi.deinit();
    const ls = try gi.generateLevel();
    try std.testing.expect(ls.objects.items.len >= 1);
}

test "generate populates monsters + entry point" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 7, 0x13572468, 0, .normal);
    gi.setLevel(8); // Den of Evil (maze) — monster-bearing + generates standalone
    defer gi.deinit();
    const ls = try gi.generateLevel();
    try std.testing.expect(ls.summary.room_count >= 1);
    try std.testing.expect(ls.units.count() >= 1);
}

test "monster allocation: how many spawn in the level and where (queryable count + positions)" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 7, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    const ls = try gi.generateLevel();

    // Count the spawned monsters (not the player / pets) and their spatial spread — proving the
    // roster is placed across the level, not stacked at one point.
    var count: usize = 0;
    var minx: i32 = std.math.maxInt(i32);
    var maxx: i32 = std.math.minInt(i32);
    var miny: i32 = std.math.maxInt(i32);
    var maxy: i32 = std.math.minInt(i32);
    var it = ls.units.valueIterator();
    while (it.next()) |u| {
        if (u.unit_type != .monster or u.owner_id != sim.unit.NO_OWNER) continue;
        count += 1;
        minx = @min(minx, u.x);
        maxx = @max(maxx, u.x);
        miny = @min(miny, u.y);
        maxy = @max(maxy, u.y);
    }
    try std.testing.expect(count >= 3); // a real roster, not a placeholder
    try std.testing.expect(maxx > minx or maxy > miny); // spread across the area, not one cell
}

test "csPacketSize frames coord/entity/chat commands" {
    var buf: [16]u8 = undefined;
    const w = cs.WalkToLocation{ .x = 1, .y = 2 };
    try std.testing.expectEqual(@as(?usize, 5), csPacketSize(w.encode(&buf)));
    const e = cs.LeftSkillOnEntity{ .unit_type = 1, .guid = 3 };
    try std.testing.expectEqual(@as(?usize, 9), csPacketSize(e.encode(&buf)));
    try std.testing.expectEqual(@as(?usize, 0), csPacketSize(&[_]u8{0x7F}));
}

test "walk sets a target and tick moves the player toward it" {
    const gpa = std.testing.allocator;
    var lv = try bareLevel(gpa, 160, 40);
    defer lv.deinit();
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    const fixture = try gpa.create(LevelState);
    fixture.* = testLevelState();
    fixture.level_id = 8;
    fixture.level = &lv;
    fixture.entry_x = 10;
    fixture.entry_y = 20;
    try gi.levels.put(gpa, 8, fixture);

    const sink = struct {
        fn f(_: i32, _: []const u8) isize {
            return 0;
        }
    }.f;

    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const start_x = ls.units.getPtr(c.player_guid).?.x;

    var buf: [8]u8 = undefined;
    const walk = cs.WalkToLocation{ .x = clampU16(start_x + 1000), .y = clampU16(ls.entry_y) };
    _ = gi.handleCommand(c, walk.encode(&buf));
    try std.testing.expect(ls.targets.contains(c.player_guid));

    gi.tick(&sink);
    const new_x = ls.units.getPtr(c.player_guid).?.x;
    try std.testing.expect(new_x != start_x);
    try std.testing.expect(ls.moved.contains(c.player_guid));
}

/// A bare level for tests: `w`x`h` of open floor with nothing on it. Its origin is (0,0), so
/// level-local subtiles and world subtiles are the same coordinate — a test writes walls straight
/// into `cells` and talks about them in the same numbers it gives the units.
fn bareLevel(gpa: std.mem.Allocator, w: i32, h: i32) !drlg.Level {
    const cells = try gpa.alloc(u16, @intCast(w * h));
    @memset(cells, 0);
    errdefer gpa.free(cells);
    return drlg.Level.initBare(gpa, w, h, cells);
}

test "merchant stock fits the shop and honors vendor and difficulty rows" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 1, .outbuf = &.{}, .learned = .{}, .active_npc = 2 };
    defer c.pending.deinit(gpa);
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 1;
    var hero = testPlayer(1, 1, 1, 100);
    hero.set(.level, 75);
    try ls.units.put(gpa, 1, hero);
    try ls.units.put(gpa, 2, testMonster(2, 1, 2, 100));
    const tables = &gi.item_tables.?;
    try std.testing.expect(!gi.telekinesisPickup("mpi"));
    for ([_][]const u8{ "hp1", "mp5", "tsc", "isc", "rvs", "rvl", "vps", "yps", "wms" }) |code| try std.testing.expect(gi.telekinesisPickup(code));
    const cap = tables.itemRef("cap").?;
    for ([_]drlg.Difficulty{ .normal, .nightmare, .hell }, [_][]const u8{ "cap", "skp", "ghm" }) |diff, expected| {
        gi.difficulty = diff;
        try std.testing.expectEqualStrings(expected, tables.armor.str(gi.stockRow(&tables.armor, cap.row), "code"));
        for ([_]u16{ 147, 148, 154, 177, 178, 199, 202, 252, 253, 254, 255, 257, 405, 511, 512, 513 }, [_]u16{ 1, 1, 1, 40, 40, 40, 40, 75, 75, 75, 75, 103, 103, 109, 109, 109 }) |id, level| {
            ls.level_id = level;
            c.level_id = level;
            ls.units.getPtr(2).?.class_id = id;
            c.pending.clearRetainingCapacity();
            gi.openShop(&c, &ls, false);
            var cells: [10][10]bool = @splat(@splat(false));
            var ammo: usize = 0;
            var potions: usize = 0;
            try std.testing.expect(c.shop[0] != 0);
            for (c.shop, 0..) |guid, index| {
                if (guid == 0) break;
                const si = &c.stock[index];
                try std.testing.expectEqual(guid, si.guid);
                try std.testing.expect(si.x + si.w <= 10 and si.y + si.h <= 10);
                for (cells[si.y .. si.y + si.h]) |*row| {
                    for (row[si.x .. si.x + si.w]) |*cell| {
                        try std.testing.expect(!cell.*);
                        cell.* = true;
                    }
                }
                const code = si.code[0..3];
                if (std.mem.eql(u8, code, "aqv") or std.mem.eql(u8, code, "cqv")) ammo += 1;
                const ref = tables.itemRef(code).?;
                const kind = tables.itemTable(ref.table).str(ref.row, "type");
                if (std.mem.eql(u8, kind, "hpot") or std.mem.eql(u8, kind, "mpot")) potions += 1;
            }
            try std.testing.expectEqual(@as(usize, switch (id) {
                147, 154, 178, 199, 252, 253, 257, 511, 512 => 2,
                else => 0,
            }), ammo);
            if (diff != .normal) try std.testing.expectEqual(@as(usize, switch (id) {
                148, 177, 202, 255, 405, 513 => 2,
                else => 0,
            }), potions);
        }
    }
}

test "merchant discounts and gamble tier boundaries" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    const tables = &gi.item_tables.?;
    var hero = testPlayer(1, 0, 0, 100);
    hero.set(.item_reducedprices, 30);
    try std.testing.expectEqual(@as(i32, 63), GameInstance.discountedPrice(&hero, 90));
    const base = StoredItem{ .guid = 2, .code = "cap".* ++ [_]u8{0}, .x = 0, .y = 0, .w = 2, .h = 2, .drop = .{ .kind = .item, .quality = .normal, .item_code = "cap".* ++ [_]u8{0}, .item_level = 99 } };
    const exceptional = tables.itemRef("xap").?;
    const elite = tables.itemRef("uap").?;
    const rate: u32 = @intCast(100 + (99 - tables.armor.int(exceptional.row, "level")) * 90);
    const top: u32 = @intCast(100 + (99 - tables.armor.int(elite.row, "level")) * 33);
    for ([_]u32{ rate - 1, rate, rate + top - 1, rate + top }, [_][]const u8{ "xap", "uap", "uap", "cap" }) |roll, expected| {
        var si = base;
        GameInstance.gambleTier(tables, &si, .{ 90, 33 }, roll);
        try std.testing.expectEqualStrings(expected, si.drop.code());
        try std.testing.expectEqual(si.code, si.drop.item_code);
    }
    var low = base;
    low.drop.item_level = 1;
    GameInstance.gambleTier(tables, &low, .{ 90, 33 }, 0);
    try std.testing.expectEqualStrings("cap", low.drop.code());
}

test "blocked movement respects walls, step budgets, occupants and death" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0, 0, .normal);
    defer gi.deinit();
    var lv = try bareLevel(gpa, 40, 40);
    defer lv.deinit();
    for (0..40) |y| lv.cells[20 + y * 40] = pf.Colbit.wall;
    var ls = testLevelState();
    ls.level = &lv;
    defer ls.deinit(gpa);
    var spawn = testMonster(4, 20, 10, 100);
    try std.testing.expect(GameInstance.placeMonster(&ls, &spawn));
    try std.testing.expect(spawn.x != 20);
    try ls.units.put(gpa, 1, testPlayer(1, 23, 10, 100));
    try ls.units.put(gpa, 2, testMonster(2, 17, 10, 100));
    try ls.ai.put(gpa, 2, .{});
    ls.syncOccupancy(gpa);
    const m = ls.units.getPtr(2).?;
    const p = ls.units.getPtr(1).?;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(@as(i32, 100), p.life());
    _ = gi.moveUnitToward(&ls, m, 2, 35, 10, 5, false);
    try std.testing.expectEqual(@as(i32, 17), m.x);
    try std.testing.expect(!ls.moved.contains(2));
    _ = gi.moveUnitToward(&ls, m, 2, 5, 10, 5, false);
    try std.testing.expectEqual(@as(i32, 12), m.x);
    _ = gi.advanceUnit(&ls, m, 2, 8, 10, 5, false, GameInstance.SUICIDE_DETONATE_RANGE - 1);
    try std.testing.expect(@abs(m.x - 8) <= GameInstance.SUICIDE_DETONATE_RANGE);
    for (0..4) |_| _ = gi.moveUnitToward(&ls, m, 2, 24, 10, 5, false);
    try std.testing.expect(m.x < 20);
    _ = gi.moveUnitToward(&ls, p, 1, 20, 10, 6, true);
    try std.testing.expect(p.x > 20);
    try ls.units.put(gpa, 3, testMonster(3, 30, 10, 100));
    ls.syncOccupancy(gpa);
    const actor = ls.units.getPtr(1).?;
    for (0..3) |_| _ = gi.moveUnitToward(&ls, actor, 1, 30, 10, 6, true);
    try std.testing.expect(actor.x != 30 or actor.y != 10);
    const before = actor.x;
    actor.setLife(0);
    try gi.setPath(&ls, 1, 36, 10);
    gi.dispatchAllTimers(&ls);
    try std.testing.expectEqual(before, actor.x);
    try std.testing.expect(!ls.targets.contains(1));
}

test "player routes around a wall instead of walking through it" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0, 0, .normal);
    defer gi.deinit();

    // A solid 3-wide vertical wall at x in {19,20,21} for y in [0,31], leaving a gap along the
    // bottom (y in [32,39]). A straight line from the player to the target crosses the wall at
    // y=20, so a collision-blind stepper would land ON a blocked cell; the pathfinder must
    // detour through the gap.
    const w: i32 = 40;
    var lv = try bareLevel(gpa, w, 40);
    defer lv.deinit();
    var yy: i32 = 0;
    while (yy <= 31) : (yy += 1) {
        for ([_]i32{ 19, 20, 21 }) |xx| lv.cells[@intCast(xx + yy * w)] = pf.Colbit.wall;
    }

    var ls = LevelState{
        .level_id = 0,
        .summary = .{ .level_id = 0, .seed = 0, .difficulty = .normal, .room_count = 0, .tile_count = 0, .collision_cells = 0 },
        .entry_x = 5,
        .entry_y = 20,
        .level = &lv,
    };
    defer ls.deinit(gpa);

    const guid: u32 = 1;
    var u = sim.Unit.init(.player);
    u.unit_id = guid;
    u.x = 5;
    u.y = 20;
    try ls.units.put(gpa, guid, u);

    const target_x: i32 = 35;
    const target_y: i32 = 20;

    var reached = false;
    var max_y: i32 = 0;
    var ticks: usize = 0;
    while (ticks < 500) : (ticks += 1) {
        const up = ls.units.getPtr(guid).?;
        max_y = @max(max_y, up.y);
        if (gi.moveUnitToward(&ls, up, guid, target_x, target_y, MOVE_STEP, true)) {
            reached = true;
            break;
        }
        // The player must never occupy a blocked subtile. Against the TERRAIN, not the live world:
        // the player is itself an occupant of the cell it is standing on.
        const lp = ls.toLocal(up.x, up.y) orelse return error.PlayerLeftGrid;
        try std.testing.expectEqual(@as(u16, 0), lv.at(lp.x, lp.y) & GameInstance.PLAYER_MASK);
    }

    try std.testing.expect(reached);
    const fin = ls.units.getPtr(guid).?;
    try std.testing.expectEqual(target_x, fin.x);
    try std.testing.expectEqual(target_y, fin.y);
    // The gap is below y=31. Getting there at all means it went round; a stepper that ignored the
    // wall would have crossed at y=20 and never left the row.
    try std.testing.expect(max_y > 31);
    // Reaching the far side means it went around the bottom gap, not through the wall.
    try std.testing.expect(fin.x > 21);
}

test "a unit blocks the cell it stands on and releases it when it moves" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0, 0, .normal);
    defer gi.deinit();

    var lv = try bareLevel(gpa, 20, 20);
    defer lv.deinit();
    var ls = LevelState{
        .level_id = 0,
        .summary = .{ .level_id = 0, .seed = 0, .difficulty = .normal, .room_count = 0, .tile_count = 0, .collision_cells = 0 },
        .entry_x = 0,
        .entry_y = 0,
        .level = &lv,
    };
    defer ls.deinit(gpa);

    const guid: u32 = 7;
    var m = sim.Unit.init(.monster);
    m.unit_id = guid;
    m.x = 5;
    m.y = 5;
    m.setLife(10);
    m.collision = sim.unit.Collision.monster(2, false, .{});
    try ls.units.put(gpa, guid, m);

    // Terrain alone says the cell is open; the live world says it is not, once the unit is on it.
    try std.testing.expect(ls.passable(5, 5, GameInstance.PLAYER_MASK));
    ls.syncOccupancy(gpa);
    try std.testing.expect(!ls.passable(5, 5, GameInstance.PLAYER_MASK));
    try std.testing.expectEqual(sim.collision.Colbit.wall, lv.at(5, 5) | sim.collision.Colbit.wall); // terrain untouched

    // Walk it off. The cell it left goes back to what the terrain says, and the one it arrived on
    // takes over — the layer is restored, not accumulated.
    const mp = ls.units.getPtr(guid).?;
    mp.x = 9;
    mp.y = 5;
    ls.settle(guid, mp);
    try std.testing.expect(ls.passable(5, 5, GameInstance.PLAYER_MASK));
    try std.testing.expect(!ls.passable(9, 5, GameInstance.PLAYER_MASK));

    // And off the level entirely.
    _ = ls.units.remove(guid);
    ls.syncOccupancy(gpa);
    try std.testing.expect(ls.passable(9, 5, GameInstance.PLAYER_MASK));
    try std.testing.expect(lv.units.isEmpty());
}

test "a player routes through the free gap when a monster is standing in the near one" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0, 0, .normal);
    defer gi.deinit();

    // A full-height wall at x=20 with exactly two ways through it: y=10 (level with the player and
    // the target) and y=30 (a long way round).
    const w: i32 = 40;
    var lv = try bareLevel(gpa, w, 40);
    defer lv.deinit();
    var y: i32 = 0;
    while (y < 40) : (y += 1) {
        if (y == 10 or y == 30) continue;
        lv.cells[@intCast(20 + y * w)] = sim.collision.Colbit.wall;
    }

    var ls = LevelState{
        .level_id = 0,
        .summary = .{ .level_id = 0, .seed = 0, .difficulty = .normal, .room_count = 0, .tile_count = 0, .collision_cells = 0 },
        .entry_x = 5,
        .entry_y = 10,
        .level = &lv,
    };
    defer ls.deinit(gpa);

    const pguid: u32 = 1;
    var p = sim.Unit.init(.player);
    p.unit_id = pguid;
    p.x = 5;
    p.y = 10;
    p.collision = sim.unit.Collision.player(2);
    try ls.units.put(gpa, pguid, p);

    const mguid: u32 = 2;
    var m = sim.Unit.init(.monster);
    m.unit_id = mguid;
    m.x = 20;
    m.y = 10;
    m.setLife(10);
    m.collision = sim.unit.Collision.monster(2, false, .{});
    try ls.units.put(gpa, mguid, m);
    ls.syncOccupancy(gpa);

    var max_y: i32 = 0;
    var reached = false;
    var ticks: usize = 0;
    while (ticks < 400) : (ticks += 1) {
        const up = ls.units.getPtr(pguid).?;
        max_y = @max(max_y, up.y);
        // Never on the monster, never in the wall.
        try std.testing.expect(!(up.x == 20 and up.y == 10));
        if (gi.moveUnitToward(&ls, up, pguid, 35, 10, MOVE_STEP, true)) {
            reached = true;
            break;
        }
    }
    try std.testing.expect(reached);
    // The near gap is the straight line; taking the far one means it detoured around the monster.
    try std.testing.expect(max_y > 20);

    // And the detour was because of the monster, not because of the wall: take it off the level,
    // put the player back, and the same route now goes straight through the near gap.
    _ = ls.units.remove(mguid);
    ls.syncOccupancy(gpa);
    const back = ls.units.getPtr(pguid).?;
    back.x = 5;
    back.y = 10;
    ls.settle(pguid, back);
    max_y = 0;
    ticks = 0;
    while (ticks < 400) : (ticks += 1) {
        const up = ls.units.getPtr(pguid).?;
        max_y = @max(max_y, up.y);
        if (gi.moveUnitToward(&ls, up, pguid, 35, 10, MOVE_STEP, true)) break;
    }
    try std.testing.expectEqual(@as(i32, 10), max_y);
}

test "a corpse claims no ground" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0, 0, .normal);
    defer gi.deinit();

    var lv = try bareLevel(gpa, 20, 20);
    defer lv.deinit();
    var ls = LevelState{
        .level_id = 0,
        .summary = .{ .level_id = 0, .seed = 0, .difficulty = .normal, .room_count = 0, .tile_count = 0, .collision_cells = 0 },
        .entry_x = 0,
        .entry_y = 0,
        .level = &lv,
    };
    defer ls.deinit(gpa);

    const guid: u32 = 3;
    var m = sim.Unit.init(.monster);
    m.unit_id = guid;
    m.x = 6;
    m.y = 6;
    m.setLife(10);
    m.collision = sim.unit.Collision.monster(2, false, .{});
    try ls.units.put(gpa, guid, m);
    ls.syncOccupancy(gpa);
    try std.testing.expect(!ls.passable(6, 6, GameInstance.PLAYER_MASK));

    const mp = ls.units.getPtr(guid).?;
    mp.collision = mp.collision.dead();
    ls.settle(guid, mp);
    // The body is still there — it is still an occupant, so Corpse Explosion can find it — but it
    // no longer stops anyone walking over it.
    try std.testing.expect(ls.passable(6, 6, GameInstance.PLAYER_MASK));
    try std.testing.expect(lv.units.get(guid) != null);
}

test "Teleport moves the player to a passable in-range cell, rejects blocked/out-of-range/no-mana" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();

    // 60x60 grid: passable everywhere except a solid blocked block around (44,44) that is larger
    // than the teleport landing-snap radius (so a cast INTO it cannot snap out to a walkable cell).
    const w: i32 = 60;
    var lv = try bareLevel(gpa, w, 60);
    defer lv.deinit();
    var by: i32 = 30;
    while (by <= 58) : (by += 1) {
        var bx: i32 = 30;
        while (bx <= 58) : (bx += 1) lv.cells[@intCast(bx + by * w)] = pf.Colbit.wall;
    }

    var ls = LevelState{
        .level_id = 0,
        .summary = .{ .level_id = 0, .seed = 0, .difficulty = .normal, .room_count = 0, .tile_count = 0, .collision_cells = 0 },
        .entry_x = 5,
        .entry_y = 5,
        .level = &lv,
    };
    defer ls.deinit(gpa);

    const guid: u32 = 1;
    var u = sim.Unit.init(.player);
    u.unit_id = guid;
    u.x = 20;
    u.y = 10;
    u.set(.maxmana, 1000);
    u.set(.mana, 1000);
    try ls.units.put(gpa, guid, u);

    const cost = gi.skills.?.byId(SKILL_TELEPORT).?.manaCost();
    try std.testing.expect(cost > 0);

    // In-range, passable dest (20,10)->(28,15): dist^2 = 64+25 = 89 < 40^2 -> MOVED, mana deducted.
    {
        const up = ls.units.getPtr(guid).?;
        try gi.setPath(&ls, guid, 10, 10);
        try std.testing.expectEqual(GameInstance.TeleportResult.moved, gi.tryTeleport(&ls, up, guid, 28, 15));
        try std.testing.expect(!ls.targets.contains(guid));
        try std.testing.expectEqual(@as(i32, 28), up.x);
        try std.testing.expectEqual(@as(i32, 15), up.y);
        try std.testing.expectEqual(@as(i32, 1000 - cost), up.get(.mana));
        try std.testing.expect(ls.moved.contains(guid));
    }
    // Blocked dest deep in the blocked block (44,44), in range of (28,15) but with no walkable cell
    // within the landing-snap radius: rejected, position + mana unchanged.
    {
        const up = ls.units.getPtr(guid).?;
        const before = .{ up.x, up.y, up.get(.mana) };
        try std.testing.expectEqual(GameInstance.TeleportResult.blocked, gi.tryTeleport(&ls, up, guid, 44, 44));
        try std.testing.expectEqual(before[0], up.x);
        try std.testing.expectEqual(before[1], up.y);
        try std.testing.expectEqual(before[2], up.get(.mana)); // no mana spent on a rejected cast
    }
    // Out-of-range dest (28,15)->(28,58): dy=43 > 40 -> rejected.
    {
        const up = ls.units.getPtr(guid).?;
        try std.testing.expectEqual(GameInstance.TeleportResult.out_of_range, gi.tryTeleport(&ls, up, guid, 28, 58));
        try std.testing.expectEqual(@as(i32, 28), up.x);
    }
    // No mana: drain the pool, then an otherwise-valid cast (to passable (10,20)) is rejected.
    {
        const up = ls.units.getPtr(guid).?;
        up.set(.mana, cost - 1);
        try std.testing.expectEqual(GameInstance.TeleportResult.no_mana, gi.tryTeleport(&ls, up, guid, 10, 20));
        try std.testing.expectEqual(@as(i32, 28), up.x); // unchanged
        try std.testing.expectEqual(cost - 1, up.get(.mana));
    }
}

test "ground items announce the drop once even if visibility resets" {
    var gi = GameInstance.init(std.testing.allocator, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const player = ls.units.getPtr(c.player_guid).?;
    gi.spawnItem(ls, player.x, player.y, .{ 'g', 'c', 'g', 0 });
    gi.spawnGold(ls, player.x, player.y, 10);
    for ([_]bool{ true, false }) |fresh| {
        c.known_items.clearRetainingCapacity();
        g_capture_len = 0;
        gi.tick(&captureSink);
        var off: usize = 0;
        var seen: usize = 0;
        while (off < g_capture_len) {
            const packet = g_capture[off..g_capture_len];
            const size = sc.packetSize(packet) orelse return error.InvalidPacket;
            if (size == 0) return error.InvalidPacket;
            if (packet[0] == sc.ItemAction.OPCODE) {
                const action = try sc.ItemAction.decode(packet);
                const flags = std.mem.readInt(u32, action.body[0..4], .little);
                try std.testing.expectEqual(fresh, flags & items.wire.flag.NEW != 0);
                try std.testing.expect(flags & items.wire.flag.COMPACT != 0);
                seen += 1;
            }
            off += size;
        }
        try std.testing.expectEqual(2, seen);
    }
}

test "inventory: picked items occupy the grid; a full inventory rejects further pickups" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const p = ls.units.getPtr(c.player_guid).?;

    // Two potions (1x1) dropped in reach; pick both up -> stored left-to-right on the top row.
    gi.spawnItem(ls, p.x, p.y + 1, .{ 'h', 'p', '1', 0 });
    gi.spawnItem(ls, p.x, p.y + 1, .{ 'h', 'p', '1', 0 });
    const g1 = ls.ground_items.items[0].guid;
    const g2 = ls.ground_items.items[1].guid;
    var buf: [16]u8 = undefined;
    _ = gi.handleCommand(c, (cs.PickUpItem{ .unit_type = 4, .guid = g1 }).encode(&buf));
    _ = gi.handleCommand(c, (cs.PickUpItem{ .unit_type = 4, .guid = g2 }).encode(&buf));
    try std.testing.expectEqual(@as(usize, 2), c.inventory.items.len);
    try std.testing.expectEqual(@as(u8, 0), c.inventory.items[0].x);
    try std.testing.expectEqual(@as(u8, 0), c.inventory.items[0].y);
    try std.testing.expectEqual(@as(u8, 1), c.inventory.items[1].x); // next free cell over
    try std.testing.expectEqual(@as(u8, 0), c.inventory.items[1].y);
    try std.testing.expectEqual(@as(usize, 0), ls.ground_items.items.len); // both left the ground

    // Fill the whole INV_W x INV_H grid, then a further pickup is REJECTED (item stays on the ground).
    c.inventory.clearRetainingCapacity();
    var yy: u8 = 0;
    while (yy < INV_H) : (yy += 1) {
        var xx: u8 = 0;
        while (xx < INV_W) : (xx += 1) {
            try c.inventory.append(gpa, .{ .guid = 9000 + @as(u32, yy) * INV_W + xx, .code = .{ 'h', 'p', '1', 0 }, .x = xx, .y = yy, .w = 1, .h = 1 });
        }
    }
    try std.testing.expect(c.invFindSlot(1, 1) == null); // grid is full
    gi.spawnItem(ls, p.x, p.y + 1, .{ 'h', 'p', '1', 0 });
    const gf = ls.ground_items.items[ls.ground_items.items.len - 1].guid;
    const ground_before = ls.ground_items.items.len;
    _ = gi.handleCommand(c, (cs.PickUpItem{ .unit_type = 4, .guid = gf }).encode(&buf));
    try std.testing.expectEqual(ground_before, ls.ground_items.items.len); // rejected: still on the ground
    try std.testing.expectEqual(gf, ls.ground_items.items[ls.ground_items.items.len - 1].guid);
}

test "equip a unique item adds its rolled stats; unequip removes them exactly" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    gi.ensureItemTables() catch return;
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const player = ls.units.getPtr(c.player_guid).?;

    // Find a unique whose rolled mods include at least one modeled stat.
    const seed_val: u32 = 0xABCD;
    const ut = &gi.item_tables.?.unique_items;
    var uid: u16 = 0;
    var probe: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
    defer probe.deinit(gpa);
    for (0..ut.rowCount()) |row| {
        if (ut.int(row, "enabled") == 0) continue;
        probe.clearRetainingCapacity();
        var s = items.rng.Seed.fromValue(seed_val);
        var d = items.Drop{ .kind = .item, .quality = .unique, .unique_id = @intCast(row + 1), .item_level = 99 };
        items.properties.rollDropStats(gpa, &probe, &s, &gi.item_tables.?, &d) catch continue;
        if (probe.items.len > 0) {
            uid = @intCast(row + 1);
            break;
        }
    }
    if (uid == 0) return; // no valued unique (shouldn't happen with real data)

    // Stash it in the inventory with the SAME seed so equip reproduces those stats.
    var si = StoredItem{ .guid = gi.allocGuid(), .code = .{ 0, 0, 0, 0 }, .x = 0, .y = 0, .w = 2, .h = 2, .item_seed = seed_val };
    si.drop = .{ .kind = .item, .quality = .unique, .unique_id = uid, .item_level = 99 };
    const ucode = ut.str(uid - 1, "code");
    @memcpy(si.code[0..@min(4, ucode.len)], ucode[0..@min(4, ucode.len)]);
    try c.inventory.append(gpa, si);

    var before: [512]i32 = player.stats.values;
    try std.testing.expect(gi.equipItem(c, ls, si.guid, 3)); // torso slot
    try std.testing.expect(c.equipped.contains(3));
    try std.testing.expectEqual(@as(usize, 0), c.inventory.items.len); // left the grid
    try std.testing.expect(!std.mem.eql(i32, before[0..], player.stats.values[0..])); // stats gained

    try std.testing.expect(gi.unequipItem(c, ls, 3));
    try std.testing.expect(!c.equipped.contains(3));
    try std.testing.expectEqual(@as(usize, 1), c.inventory.items.len); // back in the grid
    try std.testing.expectEqualSlices(i32, before[0..], player.stats.values[0..]); // exact revert
}

test "serializeItem emits a wire item that parses back with its quality + stats" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    gi.ensureItemTables() catch return;

    const core = @import("d2-core");
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    try core.itemstatcost.install(arena.allocator());
    defer core.itemstatcost.uninstall();
    try core.itemtypes.install(arena.allocator());
    defer core.itemtypes.uninstall();

    // A valued unique, as a StoredItem.
    const ut = &gi.item_tables.?.unique_items;
    var uid: u16 = 0;
    var probe: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
    defer probe.deinit(gpa);
    for (0..ut.rowCount()) |row| {
        if (ut.int(row, "enabled") == 0) continue;
        probe.clearRetainingCapacity();
        var s = items.rng.Seed.fromValue(0xABCD);
        var d0 = items.Drop{ .kind = .item, .quality = .unique, .unique_id = @intCast(row + 1), .item_level = 99 };
        items.properties.rollDropStats(gpa, &probe, &s, &gi.item_tables.?, &d0) catch continue;
        if (probe.items.len > 0) {
            uid = @intCast(row + 1);
            break;
        }
    }
    if (uid == 0) return;
    var si = StoredItem{ .guid = 1, .code = .{ 0, 0, 0, 0 }, .x = 0, .y = 0, .w = 1, .h = 1, .item_seed = 0xABCD };
    si.drop = .{ .kind = .item, .quality = .unique, .unique_id = uid, .item_level = 99 };
    const ucode = ut.str(uid - 1, "code");
    @memcpy(si.code[0..@min(4, ucode.len)], ucode[0..@min(4, ucode.len)]);

    var buf: [128]u8 = @splat(0);
    const n = gi.serializeItem(&buf, &si, 3, 10, 20); // as a ground drop
    try std.testing.expect(n > 0);
    var r = items.WireBitReader.init(buf[0..n]);
    const got = items.wire.parseV105(&r);
    try std.testing.expectEqual(items.wire.Quality.unique, got.quality);
    try std.testing.expectEqual(GameInstance.wireRow(ut, uid), got.unique_id);
    try std.testing.expect(got.on_ground and got.x == 10 and got.y == 20);
    for (got.stats[0..got.n_stats]) |stat| {
        if (stat.id == probe.items[0].stat and stat.value == probe.items[0].value) break;
    } else return error.MissingUniqueModifier;

    var stack = items.wire.Item{
        .d2r_v105 = true,
        .version = 0x60,
        .code = .{ 'a', 'q', 'v', 0 },
        .code_len = 3,
        .quality = .normal,
        .quantity = 123,
        .flags = items.wire.flag.IDENTIFIED | items.wire.flag.PLAYERNAME,
    };
    @memcpy(stack.owner[0..3], "Bow");
    @memset(&buf, 0);
    var reader = items.WireBitReader.init(buf[0..items.wire.writeItemInto(&buf, &stack)]);
    const decoded = items.wire.parseV105(&reader);
    try std.testing.expectEqualStrings("Bow", decoded.ownerSlice());
    try std.testing.expectEqual(@as(u32, 123), decoded.quantity);
    stack.code = .{ 'j', 'a', 'v', 0 };
    stack.quantity = 0;
    @memset(&buf, 0);
    reader = items.WireBitReader.init(buf[0..items.wire.writeItemInto(&buf, &stack)]);
    const empty = items.wire.parseV105(&reader);
    try std.testing.expectEqualStrings("jav", empty.codeSlice());
    try std.testing.expectEqual(@as(u32, 0), empty.quantity);
}

test "a rolled ground item is announced to the client as a full item bitstream (0x9C)" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    gi.ensureItemTables() catch return;
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const player = ls.units.getPtr(c.player_guid).?;

    // A valued unique dropped on the ground next to the player.
    const ut = &gi.item_tables.?.unique_items;
    var uid: u16 = 0;
    var probe: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
    defer probe.deinit(gpa);
    for (0..ut.rowCount()) |row| {
        if (ut.int(row, "enabled") == 0) continue;
        probe.clearRetainingCapacity();
        var s = items.rng.Seed.fromValue(0xABCD);
        var d0 = items.Drop{ .kind = .item, .quality = .unique, .unique_id = @intCast(row + 1), .item_level = 99 };
        items.properties.rollDropStats(gpa, &probe, &s, &gi.item_tables.?, &d0) catch continue;
        if (probe.items.len > 0) {
            uid = @intCast(row + 1);
            break;
        }
    }
    if (uid == 0) return;
    var d = items.Drop{ .kind = .item, .quality = .unique, .unique_id = uid, .item_level = 99, .item_seed = 0xABCD };
    const ucode = ut.str(uid - 1, "code");
    @memcpy(d.item_code[0..@min(4, ucode.len)], ucode[0..@min(4, ucode.len)]);
    gi.spawnItemDrop(ls, player.x, player.y + 1, d);
    const item_guid = ls.ground_items.items[ls.ground_items.items.len - 1].guid;

    // The client diff announces it — its ItemAction body must be the full parseable item bitstream.
    var pw = sc.PacketWriter.init(c.outbuf);
    gi.diffClient(c, ls, &pw);
    const bytes = pw.bytes();

    var found = false;
    var pos: usize = 0;
    while (pos < bytes.len) : (pos += 1) {
        if (bytes[pos] != sc.ItemAction.OPCODE) continue;
        const ia = sc.ItemAction.decode(bytes[pos..]) catch continue;
        if (ia.guid != item_guid) continue;
        try std.testing.expect(ia.body.len > 8); // a real bitstream, not the 8-byte stub
        var r = items.WireBitReader.init(ia.body);
        const parsed = items.wire.parse(&r);
        try std.testing.expectEqual(items.wire.Quality.unique, parsed.quality);
        try std.testing.expectEqual(GameInstance.wireRow(ut, uid), parsed.unique_id);
        found = true;
        break;
    }
    try std.testing.expect(found);
}

test "a dropped unique keeps its identity through pickup and equips with stats" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    gi.ensureItemTables() catch return;
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const player = ls.units.getPtr(c.player_guid).?;

    // A valued unique for some base code.
    const seed_val: u32 = 0xABCD;
    const ut = &gi.item_tables.?.unique_items;
    var uid: u16 = 0;
    var probe: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
    defer probe.deinit(gpa);
    for (0..ut.rowCount()) |row| {
        if (ut.int(row, "enabled") == 0) continue;
        probe.clearRetainingCapacity();
        var s = items.rng.Seed.fromValue(seed_val);
        var d0 = items.Drop{ .kind = .item, .quality = .unique, .unique_id = @intCast(row + 1), .item_level = 99 };
        items.properties.rollDropStats(gpa, &probe, &s, &gi.item_tables.?, &d0) catch continue;
        if (probe.items.len > 0) {
            uid = @intCast(row + 1);
            break;
        }
    }
    if (uid == 0) return;

    // Drop it as a ground item carrying its full identity, next to the player.
    var d = items.Drop{ .kind = .item, .quality = .unique, .unique_id = uid, .item_level = 99, .item_seed = seed_val };
    const ucode = ut.str(uid - 1, "code");
    @memcpy(d.item_code[0..@min(4, ucode.len)], ucode[0..@min(4, ucode.len)]);
    gi.spawnItemDrop(ls, player.x, player.y + 1, d);
    const g = ls.ground_items.items[ls.ground_items.items.len - 1].guid;

    var buf: [16]u8 = undefined;
    _ = gi.handleCommand(c, (cs.PickUpItem{ .unit_type = 4, .guid = g }).encode(&buf));
    try std.testing.expectEqual(@as(usize, 1), c.inventory.items.len); // picked up
    try std.testing.expectEqual(uid, c.inventory.items[0].drop.unique_id); // identity survived
    try std.testing.expectEqual(seed_val, c.inventory.items[0].item_seed);

    var before: [512]i32 = player.stats.values;
    try std.testing.expect(gi.equipItem(c, ls, g, 3));
    try std.testing.expect(!std.mem.eql(i32, before[0..], player.stats.values[0..])); // stats gained
}

test "env cycle advances and its equipped-item recalc leaves stats unchanged" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    gi.ensureItemTables() catch return;
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const player = ls.units.getPtr(c.player_guid).?;

    // The environment cycle counter advances one per call.
    gi.updateActEnvironments();
    gi.updateActEnvironments();
    try std.testing.expectEqual(@as(u64, 2), gi.env_ticks);

    // Equip a valued unique, then trigger the cycle-boundary recalc and confirm it nets zero.
    const ut = &gi.item_tables.?.unique_items;
    var uid: u16 = 0;
    var probe: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
    defer probe.deinit(gpa);
    for (0..ut.rowCount()) |row| {
        if (ut.int(row, "enabled") == 0) continue;
        probe.clearRetainingCapacity();
        var s = items.rng.Seed.fromValue(0xABCD);
        var d0 = items.Drop{ .kind = .item, .quality = .unique, .unique_id = @intCast(row + 1), .item_level = 99 };
        items.properties.rollDropStats(gpa, &probe, &s, &gi.item_tables.?, &d0) catch continue;
        if (probe.items.len > 0) {
            uid = @intCast(row + 1);
            break;
        }
    }
    if (uid == 0) return;
    var si = StoredItem{ .guid = gi.allocGuid(), .code = .{ 0, 0, 0, 0 }, .x = 0, .y = 0, .w = 2, .h = 2, .item_seed = 0xABCD };
    si.drop = .{ .kind = .item, .quality = .unique, .unique_id = uid, .item_level = 99 };
    try c.inventory.append(gpa, si);
    _ = gi.equipItem(c, ls, si.guid, 3);

    const equipped_snapshot: [512]i32 = player.stats.values;
    gi.env_ticks = GameInstance.ENV_CYCLE_FRAMES - 1;
    gi.updateActEnvironments(); // hits the cycle boundary -> recalcEquippedItems
    try std.testing.expectEqual(GameInstance.ENV_CYCLE_FRAMES, gi.env_ticks);
    try std.testing.expectEqualSlices(i32, equipped_snapshot[0..], player.stats.values[0..]); // net zero
}

test "C->S equip (0x1A) and unequip (0x1C) drive the equipment model over the wire" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    gi.ensureItemTables() catch return;
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const player = ls.units.getPtr(c.player_guid).?;

    const ut = &gi.item_tables.?.unique_items;
    var uid: u16 = 0;
    var probe: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
    defer probe.deinit(gpa);
    for (0..ut.rowCount()) |row| {
        if (ut.int(row, "enabled") == 0) continue;
        probe.clearRetainingCapacity();
        var s = items.rng.Seed.fromValue(0xABCD);
        var d0 = items.Drop{ .kind = .item, .quality = .unique, .unique_id = @intCast(row + 1), .item_level = 99 };
        items.properties.rollDropStats(gpa, &probe, &s, &gi.item_tables.?, &d0) catch continue;
        if (probe.items.len > 0) {
            uid = @intCast(row + 1);
            break;
        }
    }
    if (uid == 0) return;
    var si = StoredItem{ .guid = gi.allocGuid(), .code = .{ 0, 0, 0, 0 }, .x = 0, .y = 0, .w = 2, .h = 2, .item_seed = 0xABCD };
    si.drop = .{ .kind = .item, .quality = .unique, .unique_id = uid, .item_level = 99 };
    try c.inventory.append(gpa, si);

    var before: [512]i32 = player.stats.values;
    var buf: [16]u8 = undefined;
    // Equip to the torso slot (3) via the 0x1A command.
    _ = gi.handleCommand(c, (cs.EquipItem{ .guid = si.guid, .body_loc = 3 }).encode(&buf));
    try std.testing.expect(c.equipped.contains(3));
    try std.testing.expectEqual(@as(usize, 0), c.inventory.items.len);
    try std.testing.expect(!std.mem.eql(i32, before[0..], player.stats.values[0..])); // stats gained

    // Unequip that slot via the 0x1C command.
    _ = gi.handleCommand(c, (cs.UnequipItem{ .body_loc = 3 }).encode(&buf));
    try std.testing.expect(!c.equipped.contains(3));
    try std.testing.expectEqual(@as(usize, 1), c.inventory.items.len);
    try std.testing.expectEqualSlices(i32, before[0..], player.stats.values[0..]); // exact revert
}

test "pick up gold and an item from the ground (C->S 0x16)" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const p = ls.units.getPtr(c.player_guid).?;

    // A 120-gold pile + an item within pickup range, plus a pile out of range.
    const near = try visibleSpotNear(ls, p.x, p.y, 0);
    gi.spawnGold(ls, near.x, near.y, 120);
    gi.spawnItem(ls, near.x, near.y, .{ 'h', 'p', '1', 0 });
    gi.spawnGold(ls, p.x + 500, p.y, 50);
    const gold_guid = ls.ground_items.items[0].guid;
    const item_guid = ls.ground_items.items[1].guid;
    const far_guid = ls.ground_items.items[2].guid;

    var buf: [16]u8 = undefined;
    _ = gi.handleCommand(c, (cs.PickUpItem{ .unit_type = 4, .guid = gold_guid }).encode(&buf));
    _ = gi.handleCommand(c, (cs.PickUpItem{ .unit_type = 4, .guid = item_guid }).encode(&buf));
    _ = gi.handleCommand(c, (cs.PickUpItem{ .unit_type = 4, .guid = far_guid }).encode(&buf)); // rejected: range

    try std.testing.expectEqual(@as(i32, 120), p.get(.gold));
    try std.testing.expectEqual(@as(usize, 1), ls.ground_items.items.len); // only the far pile left
    try std.testing.expectEqual(far_guid, ls.ground_items.items[0].guid);

    // The pending buffer holds GoldPickup (0x19, amount 120) then ItemAction (0x9C, picked).
    try std.testing.expect(c.pending.items.len >= 2);
    try std.testing.expectEqual(@as(u8, 0x19), c.pending.items[0]);
    try std.testing.expectEqual(@as(u8, 120), c.pending.items[1]);
    try std.testing.expectEqual(@as(u8, 0x9C), c.pending.items[2]);

    // A tick flushes the pending events ahead of the diff and clears the buffer. The wire is RAW
    // (AF00 = compression off), so split by the per-opcode size table (sc.packetSize) to read the
    // leading two packet opcodes.
    const cap = struct {
        var first_ops: [2]u8 = .{ 0, 0 };
        fn f(_: i32, bytes: []const u8) isize {
            if (first_ops[0] == 0) {
                var off: usize = 0;
                var seen: usize = 0;
                while (off < bytes.len and seen < 2) {
                    const n = sc.packetSize(bytes[off..]) orelse break;
                    if (n == 0 or off + n > bytes.len) break;
                    first_ops[seen] = bytes[off];
                    seen += 1;
                    off += n;
                }
            }
            return @intCast(bytes.len);
        }
    };
    gi.tick(&cap.f);
    try std.testing.expectEqual(@as(usize, 0), c.pending.items.len);
    try std.testing.expectEqual(@as(u8, 0x19), cap.first_ops[0]); // gold event leads the flush
    try std.testing.expectEqual(@as(u8, 0x9C), cap.first_ops[1]); // then the item action
}

test "srvdofunc gaps: Frenzy/Double Swing strike twice, Charge repositions + hits" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    gi.ensureSkillTables() catch return;
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const player = ls.units.getPtr(c.player_guid).?;
    player.set(.mindamage, 20);
    player.set(.maxdamage, 20);
    player.set(.tohit, 100000); // near-cap hit chance so the loop lands quickly

    // A durable target monster right next to the player.
    const near = try visibleSpotNear(ls, player.x, player.y, 0);
    try ls.units.put(gpa, 9001, testMonster(9001, near.x, near.y, 100000));

    const skills = &gi.skills.?;
    try c.equipped.put(gpa, 5, testSetPiece(3, "buc"));
    // Frenzy (9, buff + attack) / Double Swing (70, dual-strike) / Charge (67, close + strike): each
    // was a no-op before. Loop-cast until damage lands (hit rolls cap at ~95%, so a few casts suffice).
    for ([_][]const u8{
        "Frenzy",       "Double Swing", "Charge",    "Jab",  "Charged Strike",
        "Dragon Talon", "Dragon Claw",  "Sacrifice", "Maul", "Rabies",
        "Feral Rage",   "Smite",
    }) |name| {
        const sid = skills.idByName(name) orelse continue;
        var dealt = false;
        var i: usize = 0;
        while (i < 60 and !dealt) : (i += 1) {
            const before = ls.units.getPtr(9001).?.life();
            c.sequence = null;
            gi.castSkill(c, ls, sid, .{ .guid = 9001 });
            if (ls.units.getPtr(9001).?.life() < before) dealt = true;
        }
        try std.testing.expect(dealt); // the skill actually strikes now
    }

    c.sequence = null;
    // Volcano (123): a ground-fire effect placed at the cast point (was a no-op before).
    if (skills.idByName("Volcano")) |vid| {
        const p = ls.units.getPtr(c.player_guid).?;
        const ge_before = ls.ground_effects.items.len;
        gi.castSkill(c, ls, vid, .{ .x = @intCast(p.x + 5), .y = @intCast(p.y) });
        try std.testing.expect(ls.ground_effects.items.len > ge_before);
    }

    // Confuse changes target selection without stopping the monster.
    if (ls.units.getPtr(9001) != null and skills.idByName("Confuse") != null) {
        _ = ls.frozen.remove(9001);
        ls.units.getPtr(9001).?.setLife(100000); // keep it alive
        gi.castSkill(c, ls, skills.idByName("Confuse").?, .{ .guid = 9001 });
        try std.testing.expect(!ls.frozen.contains(9001));
        try std.testing.expect(ls.units.getPtr(9001).?.attacksBothSides());
    }
}

/// Sum of every server-side effect channel a cast can touch; the coverage test asserts each skill
/// changes it (or deals damage). Re-fetch the player each call — the units map rehashes in the test.
fn worldActivity(ls: *LevelState, c: *Client) u64 {
    var a: u64 = 0;
    if (ls.units.getPtr(c.player_guid)) |player| {
        if (player.energy_shield) |shield| a += @intCast(shield.frames);
        for (player.stats.values) |v| a +%= @as(u64, @bitCast(@as(i64, v))); // stat delta = buff/shapeshift
    }
    a += ls.missiles.items.len;
    a += ls.units.count();
    a += ls.ground_effects.items.len;
    a += ls.ground_items.items.len;
    a += ls.frozen.count();
    a += ls.chilled.count();
    a += ls.curses.count();
    a += ls.aura_debuffs.count();
    a += ls.moved.count();
    a += ls.wards.items.len;
    a += ls.stationary.count();
    a += ls.poison_dots.count(); // poison DoTs (Poison Dagger / Poison Explosion) tick over time
    for (c.storms) |storm| a += @intFromBool(storm != null);
    a += c.active_aura;
    a += c.form_skill;
    a += c.revives.items.len; // Necromancer Revive consumes a corpse + spawns a pet (nets 0 on unit count)
    a += @intFromBool(c.golem_guid != 0);
    a += c.level_id;
    return a;
}

test "srvdofunc coverage: every player active skill produces an observable server effect" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8); // Blood Moor — a non-town level (Hydra / golem-at-cursor refuse town)
    defer gi.deinit();
    _ = try gi.generateLevel();
    gi.ensureSkillTables() catch return;
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const player = ls.units.getPtr(c.player_guid).?;
    try c.equipped.put(gpa, 5, testSetPiece(3, "buc"));
    player.set(.mindamage, 50);
    player.set(.maxdamage, 50);
    player.set(.tohit, 1_000_000); // land melee/attack rolls immediately
    player.set(.mana, 1 << 24);
    player.set(.maxmana, 1 << 24);
    const mx: u16 = @intCast(player.x + 2);
    const my: u16 = @intCast(player.y);

    const skills = &gi.skills.?;

    // No server-side effect in the standalone model — client reveals + corpse-loot utilities.
    const allow = [_][]const u8{
        "Identify", "Telekinesis", "Find Potion", "Find Item", "Find Gold",
    };

    var unhandled: std.ArrayListUnmanaged([]const u8) = .empty;
    defer unhandled.deinit(gpa);

    var r: usize = 0;
    while (r < skills.table.rowCount()) : (r += 1) {
        const name = skills.table.get(r, "skill");
        if (name.len == 0) continue;
        if (skills.table.get(r, "charclass").len == 0) continue; // player skills only
        const id: u16 = @intCast(skills.table.getInt(i32, r, "Id") orelse continue);
        const sd = skills.byId(id) orelse continue;
        if (sd.is_passive) continue; // passives are always-on, never actively "cast"
        if (sd.doFunc() == .use_scroll_or_book) continue; // Town Portal / Identify book: client warp/reveal utility

        c.sequence = null; // Independent casts share no pending follow-up strikes.
        if (sd.is_aura) { // an aura cast makes it the active aura (tickAuras applies it each frame)
            gi.castSkill(c, ls, id, .{ .guid = 9001, .x = mx, .y = my });
            if (c.active_aura != id) unhandled.append(gpa, name) catch {};
            continue;
        }

        // Clean slate per skill so an effect that REPLACES (a re-keyed curse, a golem swap) still deltas.
        ls.missiles.clearRetainingCapacity();
        ls.ground_effects.clearRetainingCapacity();
        ls.ground_items.clearRetainingCapacity();
        ls.moved.clearRetainingCapacity();
        ls.frozen.clearRetainingCapacity();
        ls.chilled.clearRetainingCapacity();
        ls.curses.clearRetainingCapacity();
        ls.aura_debuffs.clearRetainingCapacity();
        ls.wards.clearRetainingCapacity();
        ls.stationary.clearRetainingCapacity();
        ls.poison_dots.clearRetainingCapacity();
        ls.corpses.clearRetainingCapacity();
        c.storms = @splat(null);
        c.buffs = .{}; // drop the slot list without reversing stat deltas (the reversal path is fragile)
        c.active_aura = 0;
        c.form_skill = 0;
        if (c.golem_guid != 0) {
            _ = ls.units.remove(c.golem_guid);
            c.golem_guid = 0;
        }
        // Fresh durable target + a registered corpse (for the corpse-consumers) for each skill.
        _ = ls.units.remove(9001);
        _ = ls.units.remove(9002);
        // Earlier movement skills may have moved the caster away from the original point.
        const current = ls.units.getPtr(c.player_guid).?;
        const enemy = if (sd.doFunc() == .conversion or id == 253) testMonster(9001, current.x + 1, current.y, 1_000_000) else testMonster(9001, mx, my, 1_000_000);
        try ls.units.put(gpa, 9001, enemy);
        var corpse = testMonster(9002, mx, my + 1, 1_000_000);
        corpse.class_id = 19; // a plain monster class so Revive can clone it
        corpse.setLife(0); // a consumable corpse near the cast point
        ls.units.put(gpa, 9002, corpse) catch {};
        ls.corpses.put(gpa, 9002, 1000) catch {}; // findCorpse only sees registered corpses

        var handled = false;
        var k: usize = 0;
        while (k < 40 and !handled) : (k += 1) {
            if (ls.units.getPtr(9001)) |t| t.setLife(1_000_000) else handled = true;
            c.sequence = null; // A missed opening strike can still schedule a follow-up.
            const a0 = worldActivity(ls, c);
            gi.castSkill(c, ls, id, .{ .guid = 9001, .x = mx, .y = my });
            if (worldActivity(ls, c) != a0) handled = true;
            if (ls.units.getPtr(9001)) |t| {
                if (t.life() < 1_000_000) handled = true;
            } else handled = true; // target destroyed
            if (c.buffs.isActive(id)) handled = true; // a timed buff/charge state was granted
        }
        if (!handled) unhandled.append(gpa, name) catch {};
    }

    // Every unhandled skill must be in the allowlist, else it is a silent no-op regression.
    var bad: usize = 0;
    for (unhandled.items) |n| {
        var ok = false;
        for (allow) |a| {
            if (std.mem.eql(u8, a, n)) ok = true;
        }
        if (!ok) {
            std.debug.print("UNHANDLED srvdofunc skill: {s}\n", .{n});
            bad += 1;
        }
    }
    try std.testing.expectEqual(@as(usize, 0), bad);
}

test "srvmissilea delivery: Inferno/Chain Lightning/Thunder Storm/Firestorm spawn their real missile" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    gi.ensureSkillTables() catch return;
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const player = ls.units.getPtr(c.player_guid).?;
    player.set(.mana, 1 << 24);
    player.set(.maxmana, 1 << 24);
    const mx: u16 = @intCast(player.x + 4);
    const my: u16 = @intCast(player.y);
    const skills = &gi.skills.?;

    // These deliver via srvmissilea (empty srvmissile) — each must now spawn a real projectile.
    for ([_][]const u8{ "Inferno", "Chain Lightning", "Thunder Storm", "Firestorm" }) |name| {
        const id = skills.idByName(name) orelse continue;
        ls.missiles.clearRetainingCapacity();
        gi.castSkill(c, ls, id, .{ .x = mx, .y = my });
        if (id == 57) {
            try std.testing.expectEqual(0, ls.missiles.items.len);
            try ls.units.put(gpa, 9001, testMonster(9001, mx - 4, my, 500));
            gi.tick_count = c.storms[0].?.next;
            gi.tickStorms(c, ls, ls.units.getPtr(c.player_guid).?);
            try std.testing.expectEqual(1, ls.missiles.items.len);
            try std.testing.expectEqual(166, ls.missiles.items[0].id);
            _ = ls.units.remove(9001);
        }
        try std.testing.expect(ls.missiles.items.len >= 1);
    }

    // Hydra (144) spawns three heads at the cursor.
    if (skills.idByName("Hydra")) |hid| {
        const before = ls.units.count();
        gi.castSkill(c, ls, hid, .{ .x = mx, .y = my });
        try std.testing.expectEqual(before + 3, ls.units.count());
        for (0..6) |_| gi.castSkill(c, ls, hid, .{ .x = mx, .y = my });
        try std.testing.expectEqual(before + 18, ls.units.count());
        try std.testing.expectEqual(@as(usize, 18), ls.stationary.count());
        gi.tick_count += 249;
        gi.expireSummons(ls);
        try std.testing.expectEqual(before + 18, ls.units.count());
        gi.tick_count += 1;
        gi.expireSummons(ls);
        try std.testing.expectEqual(before, ls.units.count());
        try std.testing.expectEqual(@as(usize, 0), ls.stationary.count());
    }
}

test "hosted casting rotates projectiles past non-damaging skills" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var viewer = Client{ .player_guid = 1, .conn = 1, .level_id = ls.level_id, .outbuf = &.{} };
    defer viewer.known.deinit(gpa);
    defer viewer.pending.deinit(gpa);
    try gi.clients.append(gpa, &viewer);
    defer gi.clients.clearRetainingCapacity();
    try viewer.known.put(gpa, 1, .{ 5, 1 });
    try viewer.known.put(gpa, 10, .{ 1, 1 });
    var m = testMonster(10, 1, 1, 100);
    var player = testPlayer(1, 100, 1, 100);
    const mc = sim.skill.resolveMonsterCaster(&gi.skills.?, &.{
        .{ .name = "Fire Bolt", .mode = "SC", .level = 1 },
        .{ .name = "Warmth", .mode = "SC", .level = 1 },
        .{ .name = "Ice Bolt", .mode = "S2", .level = 3 },
    });
    try gi.monster_casters.put(gpa, 0, mc);
    try std.testing.expect(!gi.tryMonsterCast(&ls, &m, &player));
    try std.testing.expectEqual(0, viewer.pending.items.len);
    player.x = 5;
    for ([_]u16{ 36, 39, 36, 39 }, 0..) |id, i| {
        try std.testing.expect(gi.tryMonsterCast(&ls, &m, &player));
        try std.testing.expectEqual(16, viewer.pending.items.len);
        const packet = viewer.pending.items;
        try std.testing.expectEqual(0x6c, packet[0]);
        try std.testing.expectEqual(m.unit_id, std.mem.readInt(u32, packet[1..5], .little));
        try std.testing.expectEqual(@as(u8, if (id == 36) 5 else 15), packet[5]);
        try std.testing.expectEqual(player.unit_id, std.mem.readInt(u32, packet[7..11], .little));
        viewer.pending.clearRetainingCapacity();
        const bolt = ls.missiles.items[i];
        const expected = gi.missile_data.?.byName(gi.skills.?.byId(id).?.serverMissile()).?;
        try std.testing.expectEqual(expected.id, bolt.id);
        try std.testing.expectEqual(mc.book.get(id), bolt.elem_cast.?.skill_level);
    }
    player.x = 21;
    try ls.units.put(gpa, m.unit_id, m);
    try ls.units.put(gpa, player.unit_id, player);
    try ls.ai.put(gpa, m.unit_id, .{});
    gi.aiThinkMonster(&ls, m.unit_id);
    // Generic AI must not append a second melee swing over the cast.
    try std.testing.expectEqual(16, viewer.pending.items.len);
    try std.testing.expectEqual(5, viewer.pending.items[5]);
    try std.testing.expectEqual(5, ls.missiles.items.len);
    try std.testing.expect(ls.missiles.items[4].flight.?.spell_hostile.?);
    try std.testing.expectEqual(1, ls.units.getPtr(m.unit_id).?.x);
}

test "hosted casting separates Psychic Hammer damage, knockback and kill credit" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var lv = try bareLevel(gpa, 40, 40);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    try ls.units.put(gpa, 1, testPlayer(1, 10, 10, 500));
    try ls.units.put(gpa, 2, testMonster(2, 14, 10, 500));
    try ls.units.put(gpa, 3, testMonster(3, 14, 11, 500));
    const caster = ls.units.getPtr(1).?;
    const victim = ls.units.getPtr(2).?;
    caster.set(.mana, 500);
    c.learned.?.set(253, 1);
    for ([_]i32{ 0, 100, 0, 100 }, [_]i32{ 100, 0, 0, 100 }, [_]i32{ 1, 1, 2, 0 }) |phys, magic, components| {
        victim.* = testMonster(2, 14, 10, 500);
        victim.last_attacker = 9;
        victim.set(.damageresist, phys);
        victim.set(.magicresist, magic);
        gi.castSkill(&c, &ls, 253, .{ .guid = 2 });
        const loss = 500 - victim.life();
        try std.testing.expect(loss >= components and loss <= 3 * components);
        try std.testing.expectEqual(if (components > 0) @as(u32, 1) else 9, victim.last_attacker);
        try std.testing.expectEqual(15, victim.x);
        try std.testing.expectEqual(10, victim.y);
        try std.testing.expectEqual(500, ls.units.get(3).?.life());
    }
    const mana = caster.get(.mana);
    victim.* = testMonster(2, 100, 10, 1);
    gi.castSkill(&c, &ls, 253, .{ .guid = 2 });
    try std.testing.expectEqual(mana, caster.get(.mana));
    try std.testing.expect(victim.isAlive());
    victim.x = 14;
    lv.cells[10 * 40 + 12] = pf.Colbit.wall;
    gi.castSkill(&c, &ls, 253, .{ .guid = 2 });
    try std.testing.expectEqual(mana, caster.get(.mana));
    try std.testing.expect(victim.isAlive());
    lv.cells[10 * 40 + 12] = 0;
    lv.cells[10 * 40 + 15] = pf.Colbit.wall;
    victim.setLife(500);
    gi.castSkill(&c, &ls, 253, .{ .guid = 2 });
    try std.testing.expect(victim.life() < 500);
    try std.testing.expectEqual(14, victim.x);
    try std.testing.expectEqual(10, victim.y);
    lv.cells[10 * 40 + 15] = 0;
    victim.setLife(1);
    victim.last_attacker = 9;
    gi.castSkill(&c, &ls, 253, .{ .guid = 2 });
    try std.testing.expect(!victim.isAlive());
    try std.testing.expectEqual(1, victim.last_attacker);
    try std.testing.expectEqual(14, victim.x);
}

test "hosted casting preserves fractional Poison Dagger damage" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    var sk = try sim.Skills.load(std.testing.allocator);
    defer sk.deinit();
    var syn: [sim.spell.MAX_SYNERGIES]sim.spell.Synergy = undefined;
    const cast = sim.skill.castElemental(&sk, .{}, 73, 1, &syn);
    try std.testing.expectEqual(50, cast.e_len);
    try std.testing.expectEqual(7, cast.damage().min);
    try std.testing.expectEqual(15, cast.damage().max);
    try std.testing.expectEqual(240, sk.byId(73).?.duration(20));

    const gpa = std.testing.allocator;
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 12, testMonster(12, 1, 1, 1000));
    const u = ls.units.getPtr(12).?;
    var seed = sim.Seed.fromValue(7);
    _ = sim.skill.castAreaOwned(&sk, .{}, 92, 1, 1, 1, 2, &.{u}, &seed, 9, .{ .gpa = gpa, .dots = &ls.poison_dots });
    try std.testing.expectEqual(1000, u.life());
    const dot = ls.poison_dots.get(12).?;
    for (0..50) |_| ls.tickPoison();
    try std.testing.expectEqual(1000 - dot.total, u.life());
    try std.testing.expectEqual(9, u.last_attacker);
    try std.testing.expect(!ls.poison_dots.contains(12));
}

test "hosted casting uses per-skill delays and whole mana after scaling" {
    for ([_]u16{ 25, 229, 257 }) |id| try std.testing.expectEqual(25, online.castDelay(id, 100));
    for ([_]u16{ 27, 32, 268, 279 }) |id| try std.testing.expectEqual(15, online.castDelay(id, 150));
    for ([_]u16{ 62, 249, 250, 275 }) |id| try std.testing.expectEqual(0, online.castDelay(id, 150));
    try std.testing.expectEqual(10, online.castDelay(121, 25));
    try std.testing.expectEqual(45, online.castDelay(59, 45));
    try std.testing.expectEqual(3, online.castMana(7, 20, 5));
    for ([_]u16{ 16, 27, 31 }, [_]i32{ 5, 6, 9 }) |id, base| {
        try std.testing.expectEqual(base, online.castMana(id, 4, base + 1));
        try std.testing.expectEqual(base + 1, online.castMana(id, 5, base + 2));
    }
}

/// The `skip`-th nearest cell to (x,y) that is both walkable and in plain sight of it — where a test
/// may put an object it intends to interact with. On a real generated level the cells a fixed offset
/// from the spawn point are as likely to be rock as floor, and an object in rock is one no player
/// could ever see, so a test that places one there is testing an impossible map.
fn visibleSpotNear(ls: *LevelState, x: i32, y: i32, skip: usize) !drlg.Point {
    var seen: usize = 0;
    var r: i32 = 1;
    while (r <= 20) : (r += 1) {
        var oy: i32 = -r;
        while (oy <= r) : (oy += 1) {
            var ox: i32 = -r;
            while (ox <= r) : (ox += 1) {
                if (@abs(ox) != r and @abs(oy) != r) continue;
                const cx = x + ox;
                const cy = y + oy;
                if (!ls.passable(cx, cy, GameInstance.PLAYER_MASK)) continue;
                if (!ls.hasLineOfSight(x, y, cx, cy)) continue;
                if (seen < skip) {
                    seen += 1;
                    continue;
                }
                return .{ .x = cx, .y = cy };
            }
        }
    }
    return error.NoVisibleSpot;
}

test "operate a chest (drops + Opened) and a shrine (Operating), broadcast 0x0E" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const p = ls.units.getPtr(c.player_guid).?;

    // A chest (OperateFn 4) + a shrine (OperateFn 2) beside the player, one chest far away.
    const base = ls.objects.items.len;
    const chest_at = try visibleSpotNear(ls, p.x, p.y, 0);
    const shrine_at = try visibleSpotNear(ls, p.x, p.y, 1);
    try ls.objects.append(gpa, .{ .guid = gi.allocGuid(), .class_id = 5, .x = chest_at.x, .y = chest_at.y, .operate_fn = OPFN_CHEST });
    try ls.objects.append(gpa, .{ .guid = gi.allocGuid(), .class_id = 2, .x = shrine_at.x, .y = shrine_at.y, .operate_fn = OPFN_SHRINE });
    try ls.objects.append(gpa, .{ .guid = gi.allocGuid(), .class_id = 5, .x = p.x + 500, .y = p.y, .operate_fn = OPFN_CHEST });
    const chest = ls.objects.items[base + 0].guid;
    const shrine = ls.objects.items[base + 1].guid;
    const far = ls.objects.items[base + 2].guid;

    var buf: [12]u8 = undefined;
    const before = ls.ground_items.items.len;
    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = chest }).encode(&buf));
    try std.testing.expectEqual(@as(u8, 2), ls.objects.items[base + 0].anim_mode); // Opened
    try std.testing.expect(ls.ground_items.items.len > before); // chest dropped loot

    // Re-opening does nothing (mode-gated).
    const after_open = ls.ground_items.items.len;
    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = chest }).encode(&buf));
    try std.testing.expectEqual(after_open, ls.ground_items.items.len);

    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = shrine }).encode(&buf));
    try std.testing.expectEqual(@as(u8, 1), ls.objects.items[base + 1].anim_mode); // Operating

    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = far }).encode(&buf));
    try std.testing.expectEqual(@as(u8, 0), ls.objects.items[base + 2].anim_mode); // out of range

    // Pending buffer carries the two ObjectState 0x0E broadcasts (chest then shrine).
    try std.testing.expect(c.pending.items.len >= 2 * sc.ObjectState.SIZE);
    const st1 = try sc.ObjectState.decode(c.pending.items[0..]);
    try std.testing.expectEqual(chest, st1.guid);
    try std.testing.expectEqual(@as(u32, 2), st1.anim_mode);
    const st2 = try sc.ObjectState.decode(c.pending.items[sc.ObjectState.SIZE..]);
    try std.testing.expectEqual(shrine, st2.guid);
    try std.testing.expectEqual(@as(u32, 1), st2.anim_mode);
}

test "operate waypoint / well / door through the resolve->apply path" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const p = ls.units.getPtr(c.player_guid).?;

    const base = ls.objects.items.len;
    const wp_at = try visibleSpotNear(ls, p.x, p.y, 0);
    const well_at = try visibleSpotNear(ls, p.x, p.y, 1);
    const door_at = try visibleSpotNear(ls, p.x, p.y, 2);
    try ls.objects.append(gpa, .{ .guid = gi.allocGuid(), .class_id = 5, .x = wp_at.x, .y = wp_at.y, .operate_fn = 23 }); // waypoint
    try ls.objects.append(gpa, .{ .guid = gi.allocGuid(), .class_id = 5, .x = well_at.x, .y = well_at.y, .operate_fn = 22 }); // well
    try ls.objects.append(gpa, .{ .guid = gi.allocGuid(), .class_id = 5, .x = door_at.x, .y = door_at.y, .operate_fn = 8 }); // door
    const wp = ls.objects.items[base + 0].guid;
    const well = ls.objects.items[base + 1].guid;
    const door = ls.objects.items[base + 2].guid;
    var buf: [12]u8 = undefined;

    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = wp }).encode(&buf));
    try std.testing.expectEqual(@as(u8, 2), GameInstance.objectByGuid(ls, wp).?.anim_mode); // waypoint active

    p.setLife(1); // wounded, then the well tops life+mana back up
    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = well }).encode(&buf));
    try std.testing.expectEqual(@as(u8, 1), GameInstance.objectByGuid(ls, well).?.anim_mode);
    try std.testing.expectEqual(p.get(.maxhp), p.life());

    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = door }).encode(&buf));
    try std.testing.expectEqual(@as(u8, 5), GameInstance.objectByGuid(ls, door).?.anim_mode); // door toggled closed
}

test "line of sight is broken by a wall between the endpoints, clear otherwise" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x1, 0, .normal);
    defer gi.deinit();
    const W: i32 = 5;
    var lv = try bareLevel(gpa, W, 5);
    defer lv.deinit();
    lv.cells[@intCast(2 * W + 2)] = pf.Colbit.wall; // a single wall cell at (2,2)

    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;

    try std.testing.expect(!ls.hasLineOfSight(0, 2, 4, 2)); // row 2 passes through the wall
    try std.testing.expect(ls.hasLineOfSight(0, 0, 4, 0)); // row 0 is clear
    try std.testing.expect(ls.hasLineOfSight(0, 0, 1, 0)); // adjacent endpoints — always clear
}

test "a closed door blocks the way through it and an open one does not" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const p = ls.units.getPtr(c.player_guid).?;

    // The first Objects.txt row that is a door with collision — no hardcoded class id, so a data
    // change cannot leave this testing something that is not a door any more.
    var door_class: i32 = -1;
    var id: i32 = 0;
    while (id < 600) : (id += 1) {
        const prof = gi.world.?.objCollision(id) orelse continue;
        if (prof.flag & sim.collision.Colbit.door != 0) {
            door_class = id;
            break;
        }
    }
    if (door_class < 0) return error.NoDoorInObjectsTxt;

    const at = try visibleSpotNear(ls, p.x, p.y, 0);
    try ls.objects.append(gpa, .{
        .guid = gi.allocGuid(),
        .class_id = door_class,
        .x = at.x,
        .y = at.y,
        .operate_fn = OPFN_DOOR,
        .anim_mode = 5, // starts open
    });
    const guid = ls.objects.items[ls.objects.items.len - 1].guid;
    try std.testing.expect(ls.passable(at.x, at.y, GameInstance.PLAYER_MASK));

    var buf: [12]u8 = undefined;
    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = guid }).encode(&buf));
    try std.testing.expectEqual(@as(u8, 0), GameInstance.objectByGuid(ls, guid).?.anim_mode); // closed
    try std.testing.expect(!ls.passable(at.x, at.y, GameInstance.PLAYER_MASK));

    gi.tick_count += GameInstance.DOOR_DEBOUNCE_FRAMES;
    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = guid }).encode(&buf));
    try std.testing.expectEqual(@as(u8, 5), GameInstance.objectByGuid(ls, guid).?.anim_mode); // open again
    try std.testing.expect(ls.passable(at.x, at.y, GameInstance.PLAYER_MASK));
}

test "a door toggles, then ignores re-operate until the debounce window passes" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const p = ls.units.getPtr(c.player_guid).?;

    gi.tick_count = 100; // past the start-of-game frame-0 edge
    try ls.objects.append(gpa, .{ .guid = gi.allocGuid(), .class_id = 9, .x = p.x, .y = p.y + 2, .operate_fn = OPFN_DOOR });
    const door = &ls.objects.items[ls.objects.items.len - 1];
    const guid = door.guid;

    var buf: [12]u8 = undefined;
    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = guid }).encode(&buf));
    try std.testing.expectEqual(@as(u8, 5), door.anim_mode); // opened door -> closing mode 5

    // Immediate re-operate is debounced (mode unchanged).
    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = guid }).encode(&buf));
    try std.testing.expectEqual(@as(u8, 5), door.anim_mode);

    // After the debounce window it toggles back.
    gi.tick_count += GameInstance.DOOR_DEBOUNCE_FRAMES;
    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = guid }).encode(&buf));
    try std.testing.expectEqual(@as(u8, 0), door.anim_mode);
}

test "operate a Refill shrine tops life+mana, then its reset timer re-enables it" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const p = ls.units.getPtr(c.player_guid).?;

    // A damaged, mana-drained player and a Refill shrine (reset 2 min) beside them.
    p.set(.maxhp, 500);
    p.setLife(100);
    p.set(.maxmana, 200);
    p.set(.mana, 20);
    try ls.objects.append(gpa, .{
        .guid = gi.allocGuid(),
        .class_id = 2,
        .x = p.x,
        .y = p.y + 3,
        .operate_fn = OPFN_SHRINE,
        .shrine_effect = .refill,
        .shrine_reset_min = 2,
    });
    const shrine = ls.objects.items[ls.objects.items.len - 1].guid;
    const timers_before = ls.timers.count();

    var buf: [12]u8 = undefined;
    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = shrine }).encode(&buf));

    const so = &ls.objects.items[ls.objects.items.len - 1];
    try std.testing.expectEqual(@as(u8, 1), so.anim_mode); // Operating
    try std.testing.expectEqual(@as(i32, 500), p.life()); // life topped to max
    try std.testing.expectEqual(@as(i32, 200), p.get(.mana)); // mana topped to max
    try std.testing.expectEqual(timers_before + 1, ls.timers.count()); // reset event scheduled

    // Fire the reset event at its target frame (now 0 + 2*1200+1) -> shrine re-enabled. (The
    // level's monster AI/regen timers also fire here; we assert only the shrine's own result.)
    gi.tick_count = sim.shrines.resetDelayFrames(2);
    gi.dispatchAllTimers(ls);
    try std.testing.expectEqual(@as(u8, 0), so.anim_mode); // Neutral again — reset event consumed

    // ...and the re-enabled shrine can be operated a second time.
    p.setLife(100);
    _ = gi.handleCommand(c, (cs.InteractWithEntity{ .unit_type = 2, .guid = shrine }).encode(&buf));
    try std.testing.expectEqual(@as(u8, 1), so.anim_mode);
    try std.testing.expectEqual(@as(i32, 500), p.life());
}

test "town NPCs come from DS1 presets: interactable, no AI, no hardcoded-fan duplicate" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(1); // Rogue Encampment (town)
    defer gi.deinit();
    _ = gi.generateLevel() catch return;
    const ls = gi.levels.get(1) orelse return;

    // Akara (class 148) is placed exactly once — from her DS1 preset, not doubled by a hardcoded fan.
    var akara: usize = 0;
    var it = ls.units.valueIterator();
    while (it.next()) |u| {
        if (u.class_id == 148) akara += 1;
    }
    try std.testing.expectEqual(@as(usize, 1), akara);

    // The town's people are interactable NPCs with NO combat AI armed (passive presets).
    try std.testing.expect(ls.npcs.count() > 0);
    var nit = ls.npcs.keyIterator();
    while (nit.next()) |g| {
        try std.testing.expect(ls.units.contains(g.*));
        try std.testing.expect(!ls.ai.contains(g.*)); // no AI-think state for a town NPC
    }
    try std.testing.expect(ls.npcs.contains(blk: {
        var kit = ls.units.iterator();
        break :blk while (kit.next()) |e| {
            if (e.value_ptr.class_id == 148) break e.key_ptr.*;
        } else 0;
    })); // Akara herself is an interactable NPC
}

test "freeDungeons reaps an idle empty level while an occupied one persists" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel(); // level 8 — will hold the client
    const c = try gi.addClient(-1, "", "");
    _ = c;
    _ = try gi.ensureLevel(2); // level 2 — no client, idle
    try std.testing.expect(gi.levels.get(2) != null);
    try std.testing.expect(gi.levels.get(8) != null);

    // First sweep just marks level 2 as newly-empty; nothing is freed yet.
    gi.tick_count = 100;
    gi.freeDungeons();
    try std.testing.expect(gi.levels.get(2) != null);

    // Past the idle window, the empty level is reaped; the occupied one stays.
    gi.tick_count = 100 + GameInstance.LEVEL_IDLE_FRAMES + 1;
    gi.freeDungeons();
    try std.testing.expect(gi.levels.get(2) == null); // reaped
    try std.testing.expect(gi.levels.get(8) != null); // client still present

    // A re-entered level regenerates from the seed.
    _ = try gi.ensureLevel(2);
    try std.testing.expect(gi.levels.get(2) != null);
}

test "warp transition moves the player to a connected level and re-populates it" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(29); // Jail 1 — warps to Jail 2 (30) via the real Vis graph
    defer gi.deinit();
    _ = try gi.generateLevel();

    const c = try gi.addClient(-1, "", "");
    const src = gi.levels.get(29).?;
    // Jail 1 has an outgoing warp to Jail 2 (30).
    var dest: u16 = 0;
    for (src.warps.items) |w| {
        if (w.dest_level == 30) dest = w.dest_level;
    }
    try std.testing.expectEqual(@as(u16, 30), dest);

    gi.warpClient(c, 30);
    try std.testing.expectEqual(@as(u16, 30), c.level_id);
    const dst = gi.levels.get(30).?;
    try std.testing.expect(dst.units.contains(c.player_guid)); // player moved into level 30
    try std.testing.expect(!src.units.contains(c.player_guid)); // and left level 29
    try std.testing.expect(dst.monsterCount() >= 1); // target level populated with monsters
    try std.testing.expect(c.pending_loadact); // client will get a fresh LoadAct
}

// --- headless session driver ------------------------------------------------
//
// Running the gameserver with NO sockets — a buffer where the networked host puts a write(2). This is
// the single-player / clientless path: the exact same GameInstance, driven a fixed number of ticks with
// scripted C->S input, its every server->client flush captured into memory. The host wraps these raw
// flushes into its own on-disk trace format; nothing here knows about files or sockets.

/// A C->S command to inject before a given game frame (already-encoded wire bytes).
pub const Cmd = struct { at_tick: u32, bytes: []const u8 };

/// One captured server->client flush: the logical tick it went out on (tick 0 = the join burst, tick
/// N+1 = frame N) and the RAW AF00 bytes. `bytes` is owned by the HeadlessRun that returned it.
pub const Flush = struct { tick: u32, bytes: []const u8 };

/// The captured output of a headless run: every server->client flush, in emission order.
pub const HeadlessRun = struct {
    flushes: std.ArrayListUnmanaged(Flush) = .empty,

    pub fn deinit(self: *HeadlessRun, gpa: std.mem.Allocator) void {
        for (self.flushes.items) |f| gpa.free(f.bytes);
        self.flushes.deinit(gpa);
    }
};

// The tick sink is a plain fn pointer (no context capture), so one run's flush lands in this scratch
// buffer and is copied out before the next tick. Threadlocal so concurrent headless runs on different
// threads don't clobber each other; a single run is inherently sequential.
threadlocal var g_capture: [1 << 20]u8 = undefined;
threadlocal var g_capture_len: usize = 0;

fn captureSink(_: i32, buf: []const u8) isize {
    const n = @min(buf.len, g_capture.len - g_capture_len);
    @memcpy(g_capture[g_capture_len..][0..n], buf[0..n]);
    g_capture_len += n;
    return @intCast(buf.len);
}

/// Drive a deterministic game headless for `ticks` frames — no sockets, a buffer sink — injecting each
/// `script` command before its frame, and capture every server->client flush. Tick 0 is the join burst;
/// tick N+1 is frame N. This is how a single-player or clientless host runs the gameserver. Caller owns
/// the returned HeadlessRun (call deinit).
pub fn runHeadless(
    gpa: std.mem.Allocator,
    seed: u32,
    level: u16,
    difficulty: sim.world.Difficulty,
    script: []const Cmd,
    ticks: u32,
) !HeadlessRun {
    var gi = GameInstance.init(gpa, 1, seed, 0, difficulty);
    gi.setLevel(level);
    defer gi.deinit();
    _ = try gi.generateLevel();
    const c = try gi.addClient(-1, "", "");

    var run = HeadlessRun{};
    errdefer run.deinit(gpa);

    // The join burst goes out RAW on the wire (AF00), same as every tick flush.
    var jbuf: [8192]u8 = undefined;
    try appendFlush(&run, gpa, 0, gi.buildJoinPackets(c, &jbuf));

    var t: u32 = 0;
    while (t < ticks) : (t += 1) {
        for (script) |cmd| {
            if (cmd.at_tick == t) _ = gi.handleCommand(c, cmd.bytes);
        }
        g_capture_len = 0;
        gi.tick(&captureSink);
        try appendFlush(&run, gpa, t + 1, g_capture[0..g_capture_len]);
    }
    return run;
}

fn appendFlush(run: *HeadlessRun, gpa: std.mem.Allocator, tick: u32, buf: []const u8) !void {
    const owned = try gpa.dupe(u8, buf);
    errdefer gpa.free(owned);
    try run.flushes.append(gpa, .{ .tick = tick, .bytes = owned });
}

test "runHeadless drives a game with a buffer sink and captures the join burst + frames" {
    const gpa = std.testing.allocator;
    var run = try runHeadless(gpa, 0x13572468, 1, .normal, &.{}, 3);
    defer run.deinit(gpa);
    // Join burst (tick 0) + one flush per driven frame (ticks 1..3).
    try std.testing.expectEqual(@as(usize, 4), run.flushes.items.len);
    try std.testing.expectEqual(@as(u32, 0), run.flushes.items[0].tick);
    try std.testing.expect(run.flushes.items[0].bytes.len > 0); // a real join burst went out
    try std.testing.expectEqual(@as(u32, 3), run.flushes.items[3].tick);
}

test "hostile Hellforge guardian and forge stay on the playable map when the act entry falls outside" {
    @import("d2-drlg").ds1_data.bytes = @import("d2-data").blob("ds1_blob.bin");
    @import("d2-formats").dt1_data.bytes = @import("d2-data").blob("dt1_blob.bin");
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 3689921436, 0, .normal);
    defer gi.deinit();
    const ls = try gi.ensureLevel(107);
    try std.testing.expect(ls.passable(ls.entry_x, ls.entry_y, GameInstance.PLAYER_MASK));
    for (ls.objects.items) |o| {
        if (o.class_id != 376) continue;
        try std.testing.expect(inRange(ls.entry_x, ls.entry_y, o.x, o.y));
        break;
    } else return error.MissingForge;
    var it = ls.units.valueIterator();
    while (it.next()) |m| {
        if (m.class_id != 409) continue;
        try std.testing.expect(inRange(ls.entry_x, ls.entry_y, m.x, m.y));
        break;
    } else return error.MissingGuardian;
}

test "Cube portal bosses drop keys, organs and one torch" {
    @import("d2-drlg").ds1_data.bytes = @import("d2-data").blob("ds1_blob.bin");
    @import("d2-formats").dt1_data.bytes = @import("d2-data").blob("dt1_blob.bin");
    const gpa = std.testing.allocator;
    try online.init(gpa);
    var gi = GameInstance.init(gpa, 1, 3689921436, 4, .hell);
    defer gi.deinit();
    const town = try gi.ensureLevel(109);
    const client = try gi.addClient(1, "key", "hero");
    client.expansion = true;
    const player = town.units.getPtr(client.player_guid) orelse return error.NoPlayer;
    for (0..3) |_| try std.testing.expect(gi.openCubePortal(client, player, .keys));
    try std.testing.expect(!gi.openCubePortal(client, player, .keys));
    for ([_]u16{ 25, 74, 124, 133, 134, 135 }, [_]u32{ 45, 250, 526, 707, 708, 706 }, [_]*const [3]u8{ "pk1", "pk2", "pk3", "dhn", "bey", "mbr" }) |level, id, code| {
        const ls = try gi.ensureLevel(level);
        var it = ls.units.valueIterator();
        const mob = while (it.next()) |m| {
            if (m.class_id == id and (id != 45 or m.quest_unique)) break m;
        } else return error.MissingBoss;
        const attempts: usize = if (level >= 133) 1 else 512;
        for (0..attempts) |_| {
            ls.ground_items.clearRetainingCapacity();
            gi.rollMonsterDrops(ls, mob.*, mob.last_attacker);
            for (ls.ground_items.items) |drop| {
                if (std.mem.eql(u8, drop.code[0..3], code)) break;
            } else continue;
            break;
        } else {
            std.debug.print("missing {s} for {d}\n", .{ code, level });
            return error.MissingLoot;
        }
    }
    const ls = try gi.ensureLevel(136);
    for ([_]u32{ 704, 705, 709 }, 0..) |id, i| {
        var it = ls.units.valueIterator();
        while (it.next()) |m| {
            if (m.class_id == id) m.set(.hitpoints, 0);
        }
        gi.sweepDeaths(ls);
        gi.sweepDeaths(ls);
        var count: usize = 0;
        for (ls.ground_items.items) |drop| {
            if (std.mem.eql(u8, drop.code[0..3], "cm2") and drop.drop.quality == .unique) count += 1;
        }
        try std.testing.expectEqual(@as(usize, if (i == 2) 1 else 0), count);
    }
    var stats: std.ArrayListUnmanaged(items.properties.RolledStat) = .empty;
    defer stats.deinit(gpa);
    var seed = items.rng.Seed.fromValue(1);
    try items.properties.rollDropStats(gpa, &stats, &seed, &gi.item_tables.?, &.{ .kind = .item, .quality = .crafted, .item_code = .{ 'a', 'm', 'u', 0 }, .item_level = 45, .craft_recipe = 89 });
    try std.testing.expect(stats.items.len >= 3);
    const cap = items.Drop{ .kind = .item, .quality = .rare, .item_code = .{ 'x', 'a', 'p', 0 }, .item_level = 40, .level_penalty = 5 };
    try std.testing.expectEqual(@as(i64, 27), GameInstance.requiredItemLevel(&gi.item_tables.?, &cap));
}

test "Cube sockets apply and remove rune and word bonuses together" {
    var gi = GameInstance.init(std.testing.allocator, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    var drop = items.Drop{ .kind = .item, .quality = .normal, .item_code = .{ 'c', 'a', 'p', 0 }, .sockets = 2, .item_level = 45 };
    drop.fillers[0] = Filler.fromDrop(.{ .kind = .item, .quality = .normal, .item_code = .{ 'r', '0', '9', 0 } });
    drop.fillers[1] = Filler.fromDrop(.{ .kind = .item, .quality = .normal, .item_code = .{ 'r', '1', '2', 0 } });
    drop.runeword = @intCast(gi.item_tables.?.runes.findByStr("Name", "Runeword75").? + 1);
    const cap = StoredItem{ .guid = 1, .code = drop.item_code, .x = 0, .y = 0, .w = 2, .h = 2, .drop = drop };
    var player = sim.Unit.init(.player);
    gi.applyItemMods(&player, &cap, true);
    try std.testing.expectEqual(@as(i32, 10), player.get(.energy));
    try std.testing.expectEqual(@as(i32, 30), player.get(.lightresist));
    gi.applyItemMods(&player, &cap, false);
    try std.testing.expectEqual(@as(i32, 0), player.get(.energy));
    try std.testing.expectEqual(@as(i32, 0), player.get(.lightresist));
}

test "hostile reentry shows actual life and pending events never split" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 3689921436, 0, .normal);
    defer gi.deinit();
    var monster = sim.Unit.init(.monster);
    monster.set(.maxhp, 100000000);
    monster.setLife(50000000);
    var buf: [32]u8 = undefined;
    var pw = sc.PacketWriter.init(&buf);
    gi.emitCreate(&pw, 42, &monster);
    try std.testing.expectEqual(@as(u8, 64), (try sc.AssignMonster.decode(pw.bytes())).hp_pct);
    monster.setLife(1);
    try std.testing.expectEqual(@as(u8, 1), GameInstance.monsterHealth(&monster));
    const ls = try gi.ensureLevel(1);
    const c = try gi.addClient(1, "health", "hero");
    const player = ls.units.getPtr(c.player_guid).?;
    player.set(.maxhp, 100);
    player.setLife(50);
    player.set(.hpregen, 128);
    const Sink = struct {
        var first: usize = 0;
        fn write(_: i32, b: []const u8) isize {
            if (first == 0) first = b.len;
            return @intCast(b.len);
        }
    };
    const batch = OUT_BUF / 7 + 1;
    c.pending.clearRetainingCapacity();
    for (0..batch) |_| gi.queueToClient(c, (sc.UnitHpPercent{ .unit_type = 1, .guid = 42, .hp_pct = 64 }).encode(&buf));
    gi.tick(&Sink.write);
    try std.testing.expectEqual(batch * 7, Sink.first);
    try std.testing.expectEqual(@as(i32, 50), player.life());
    gi.tick(&Sink.write);
    try std.testing.expectEqual(@as(i32, 51), player.life());
}

test "weapon combat switches active modifiers, aura and pending strikes together" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureItemTables();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    defer c.equipped.deinit(gpa);
    defer c.pending.deinit(gpa);
    var u = testPlayer(1, 1, 1, 500);
    u.set(.level, 75);
    u.set(.strength, 90);
    u.set(.dexterity, 90);
    u.class_id = 3;
    c.learned.?.set(99, 1);
    c.alternate_right = 99;
    c.sequence = .{ .skill = 106, .ed = 0, .due = 5, .spacing = 5, .hands = .{ 10, 0 }, .limit = 2 };
    const sword = StoredItem{ .guid = 10, .code = .{ 's', 's', 'd', 0 }, .x = 0, .y = 0, .w = 1, .h = 3 };
    var axe = sword;
    axe.guid = 11;
    axe.code = .{ 'g', 'i', 'x', 0 };
    axe.drop = .{ .kind = .item, .quality = .normal, .item_code = axe.code, .sockets = 1, .item_level = 50 };
    axe.drop.fillers[0] = Filler.fromDrop(.{ .kind = .item, .quality = .normal, .item_code = .{ 'r', '1', '1', 0 } });
    try c.equipped.put(gpa, 4, sword);
    try c.equipped.put(gpa, 11, axe);
    var cmd: [30]u8 = @splat(0xff);
    cmd[0] = 0x50;
    cmd[29] = 0;
    std.mem.writeInt(u32, cmd[5..9], 10, .little);
    std.mem.writeInt(u32, cmd[13..17], 11, .little);
    gi.switchWeapons(&c, &u, &cmd);
    try std.testing.expect(c.sequence == null);
    try std.testing.expectEqual(99, c.active_aura);
    try std.testing.expectEqual(22, u.weapon.min_damage);
    try std.testing.expectEqual(7, u.get(.lifedrainmindam));
    cmd[29] = 1;
    std.mem.swap(u8, &cmd[5], &cmd[13]);
    gi.switchWeapons(&c, &u, &cmd);
    try std.testing.expectEqual(0, c.active_aura);
    try std.testing.expectEqual(2, u.weapon.min_damage);
    try std.testing.expectEqual(0, u.get(.lifedrainmindam));
}

test "weapon combat uses active bases and matching mastery through death and recovery" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    try gi.ensureSkillTables();
    try gi.ensureItemTables();
    const c = try gpa.create(Client);
    c.* = .{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = try gpa.alloc(u8, 0), .learned = .{} };
    try gi.clients.append(gpa, c);
    c.learned.?.set(127, 1);
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    try ls.units.put(gpa, 1, testPlayer(1, 1, 1, 100));
    try ls.units.put(gpa, 2, testMonster(2, 2, 1, 1000));
    const u = ls.units.getPtr(1).?;
    u.set(.tohit, 10035);
    u.set(.level, 30);
    u.class_id = 4;
    ls.units.getPtr(2).?.set(.level, 1);
    try std.testing.expect(gi.blockFactor(u) == null);
    const sword: StoredItem = .{ .guid = 10, .code = .{ 's', 's', 'd', 0 }, .x = 0, .y = 0, .w = 1, .h = 3 };
    try c.equipped.put(gpa, 4, sword);
    gi.castSkill(c, &ls, 0, .{ .guid = 2 });
    try std.testing.expectEqual(@as(i32, 2), u.weapon.min_damage);
    try std.testing.expectEqual(@as(i32, 7), u.weapon.max_damage);
    try std.testing.expectEqual(@as(i32, 28), u.weapon.mastery_damage);
    try std.testing.expectEqual(@as(i32, 12800), sim.combat.getAttackRating(u));
    try std.testing.expect(u.weapon.mastery_critical > 0);
    c.equipped.getPtr(4).?.code = .{ 'g', 'i', 'x', 0 };
    for (0..5) |_| gi.castSkill(c, &ls, 0, .{ .guid = 2 });
    try std.testing.expect(ls.units.getPtr(2).?.life() < 970);
    try std.testing.expectEqual(@as(i32, 22), u.weapon.min_damage);
    try std.testing.expectEqual(@as(i32, 45), u.weapon.max_damage);
    try std.testing.expectEqual(@as(i32, 0), u.weapon.mastery_damage);
    c.equipped.getPtr(4).?.code = .{ 'c', 'l', 'm', 0 };
    try std.testing.expectEqual(@as(i32, 13), gi.attackWeapon(c, 0).min_damage);
    var shield = sword;
    shield.guid = 11;
    shield.code = .{ 'b', 'u', 'c', 0 };
    try c.equipped.put(gpa, 5, shield);
    try std.testing.expect(gi.blockFactor(u) != null);
    try std.testing.expectEqual(@as(i32, 5), gi.attackWeapon(c, 0).min_damage);
    c.corpse_id = 12;
    try std.testing.expect(gi.blockFactor(u) == null);
    try std.testing.expectEqual(@as(i32, 1), gi.attackWeapon(c, 0).min_damage);
    c.corpse_id = 0;
    c.equipped.getPtr(4).?.drop.ethereal = true;
    try std.testing.expectEqual(@as(i32, 7), gi.attackWeapon(c, 0).min_damage);
    c.equipped.getPtr(4).?.drop.ethereal = false;
    c.equipped.getPtr(4).?.code = .{ 'j', 'a', 'v', 0 };
    c.learned.?.set(135, 1);
    try std.testing.expectEqual(@as(i32, 1), gi.attackWeapon(c, 10).min_damage);
    try std.testing.expectEqual(@as(i32, 6), gi.attackWeapon(c, 2).min_damage);
    try std.testing.expect(gi.attackWeapon(c, 2).mastery_damage > 0);
    u.set(.passive_weaponblock, 100);
    try std.testing.expect(!gi.evades(&ls, u, false));
    for ([_]u8{ 4, 5 }) |slot| c.equipped.getPtr(slot).?.code = .{ 'k', 't', 'r', 0 };
    try std.testing.expect(gi.evades(&ls, u, false));
    u.analog_move_frame = 1;
    try std.testing.expect(!gi.evades(&ls, u, false));
    gi.tick_count = 2;
    try std.testing.expect(gi.evades(&ls, u, true));
}

test "weapon combat separates evasion, thorns, critical and elemental damage" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var u = testPlayer(1, 0, 0, 100);
    var m = testMonster(2, 1, 0, 100);
    u.set(.thorns_percent, 200);
    u.set(.passive_dodge, 100);
    try std.testing.expect(!gi.monsterMelee(&ls, &m, &u, 10 << 8, false));
    try std.testing.expect(!gi.evades(&ls, &u, true));
    u.set(.passive_avoid, 100);
    try std.testing.expect(gi.evades(&ls, &u, true));
    try ls.targets.put(gpa, 1, .{ .x = 10, .y = 1 });
    try std.testing.expect(!gi.evades(&ls, &u, true));
    m.set(.damageresist, 50);
    try std.testing.expect(gi.monsterMelee(&ls, &m, &u, 10 << 8, false));
    try std.testing.expectEqual(@as(i32, 90), m.life());
    try std.testing.expectEqual(u.unit_id, m.last_attacker);
    try std.testing.expectEqual(@as(i32, 90), u.life());
    u.set(.passive_evade, 100);
    try std.testing.expect(gi.evades(&ls, &u, true) and gi.evades(&ls, &u, false));
    u.set(.level, 10);
    u.set(.tohit, 10000);
    u.set(.passive_critical_strike, 100);
    u.set(.item_deadlystrike, 100);
    u.weapon = .{ .min_damage = 10, .max_damage = 10 };
    m.set(.level, 1);
    for (0..10) |_| {
        const r = sim.combat.resolveAttack(&u, &m, &gi.combat_seed, .{ .elem_element = .fire, .elem_min = 4, .elem_max = 4 });
        if (!r.hit) continue;
        try std.testing.expect(r.raw_damage >= 20 and r.raw_damage <= 21);
        try std.testing.expectEqual(@as(i32, 14), r.damage);
        return;
    }
    return error.NoHit;
}

test "Find Potion reads mana and rejuvenation thresholds" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    var gi = GameInstance.init(std.testing.allocator, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try std.testing.expectEqualStrings("mp1", gi.findPotion(29)[0..3]);
    try std.testing.expectEqualStrings("rvs", gi.findPotion(30)[0..3]);
    try std.testing.expectEqualStrings("rvs", gi.findPotion(39)[0..3]);
    try std.testing.expectEqualStrings("hp1", gi.findPotion(40)[0..3]);
}

test "weapon combat scales drain by monster and difficulty, expires curses and limits overkill" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureMonCombat();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var u = testPlayer(1, 1, 1, 500);
    u.set(.maxmana, 500);
    u.set(.lifedrainmindam, 30);
    u.set(.manadrainmindam, 60);
    var m = testMonster(2, 2, 1, 3000);
    const hit = sim.combat.AttackResult{ .hit = true, .raw_damage = 100, .damage = 150, .elem_damage = 50, .chance = 95, .ar = 100, .def = 1 };
    for ([_]i32{ 30, 11, 5 }, [_]i32{ 60, 22, 10 }, 0..) |life, mana, diff| {
        gi.difficulty = @fromBackingInt(@intCast(diff));
        u.setLife(10);
        u.set(.mana, 0);
        m.class_id = 0; // skeleton
        gi.applyWeaponHit(&ls, &u, &m, hit, .{});
        try std.testing.expectEqual(@as(i32, 10), u.life());
        try std.testing.expectEqual(@as(i32, 0), u.get(.mana));
        m.class_id = 5; // zombie
        gi.applyWeaponHit(&ls, &u, &m, hit, .{});
        try std.testing.expectEqual(10 + life, u.life());
        try std.testing.expectEqual(mana, u.get(.mana));
    }
    m.class_id = 0;
    try ls.curses.put(gpa, 2, .{});
    const curses = ls.curses.getPtr(2).?;
    const sk = &gi.skills.?;
    curses.apply(&m, sk, &gi.buff_ctx.?.isc, 82, 1, 1);
    u.setLife(10);
    gi.applyWeaponHit(&ls, &u, &m, hit, .{});
    try std.testing.expectEqual(@as(i32, 60), u.life());
    curses.tick(&m, 1);
    gi.applyWeaponHit(&ls, &u, &m, hit, .{});
    try std.testing.expectEqual(@as(i32, 60), u.life());
    curses.apply(&m, sk, &gi.buff_ctx.?.isc, 76, 1, 1);
    const hp = m.life();
    try std.testing.expect(gi.monsterMelee(&ls, &m, &u, 10 << 8, false));
    try std.testing.expect(m.life() < hp);
    curses.tick(&m, 1);
    const after = m.life();
    try std.testing.expect(gi.monsterMelee(&ls, &m, &u, 10 << 8, false));
    try std.testing.expectEqual(after, m.life());
    gi.difficulty = .normal;
    m.class_id = 5;
    m.setLife(10);
    u.set(.mana, 499);
    gi.applyWeaponHit(&ls, &u, &m, hit, .{});
    try std.testing.expectEqual(@as(i32, 43), u.life());
    try std.testing.expectEqual(@as(i32, 500), u.get(.mana));
    gi.applyWeaponHit(&ls, &u, &m, hit, .{});
    try std.testing.expectEqual(@as(i32, 43), u.life());
}

test "weapon combat uses both hands, charges once and converts before resistance" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureItemTables();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    defer c.equipped.deinit(gpa);
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    try ls.units.put(gpa, 1, testPlayer(1, 1, 1, 500));
    try ls.units.put(gpa, 2, testMonster(2, 2, 1, 10000));
    const u = ls.units.getPtr(1).?;
    const m = ls.units.getPtr(2).?;
    u.set(.level, 50);
    u.set(.tohit, 10035);
    u.set(.mana, 500);
    u.set(.maxmana, 500);
    m.set(.level, 1);
    m.class_id = 5;
    for ([_]u16{ 133, 147, 152, 111, 96, 242 }) |id| c.learned.?.set(id, 1);
    const dagger = StoredItem{ .guid = 10, .code = .{ 'd', 'g', 'r', 0 }, .x = 0, .y = 0, .w = 1, .h = 2 };
    try c.equipped.put(gpa, 4, dagger);
    gi.castSkill(&c, &ls, 147, .{ .guid = 2 });
    try std.testing.expectEqual(@as(i32, 500), u.get(.mana));
    try std.testing.expectEqual(@as(i32, 10000), m.life());
    var other = dagger;
    other.guid = 11;
    other.code = .{ '7', 'a', 'x', 0 };
    other.drop = .{ .kind = .item, .quality = .normal, .item_code = other.code, .sockets = 1, .item_level = 50 };
    other.drop.fillers[0] = Filler.fromDrop(.{ .kind = .item, .quality = .normal, .item_code = .{ 'r', '1', '1', 0 } });
    try c.equipped.put(gpa, 5, other);
    gi.applyItemMods(u, &other, true);
    try std.testing.expectEqual(@as(i32, 7), u.get(.lifedrainmindam));
    try std.testing.expectEqual(@as(i32, 0), gi.pairedHand(&c, u, 147, false).get(.lifedrainmindam));
    try std.testing.expectEqual(@as(i32, 7), gi.pairedHand(&c, u, 147, true).get(.lifedrainmindam));
    const cost = gi.skills.?.byId(147).?.manaCostAt(1);
    gi.castSkill(&c, &ls, 147, .{ .guid = 2 });
    try std.testing.expectEqual(500 - cost, u.get(.mana));
    try std.testing.expect(m.life() >= 9970);
    gi.tick_count = c.sequence.?.due;
    gi.nextStrike(&c, &ls);
    try std.testing.expect(c.sequence == null);
    try std.testing.expect(m.life() < 9970);
    try std.testing.expectEqual(gi.attackWeapon(&c, 0).min_damage, u.weapon.min_damage);
    gi.applyItemMods(u, &other, false);
    m.set(.damageresist, 100);
    const prev = m.life();
    u.set(.lifedrainmindam, 100);
    u.setLife(200);
    for (0..5) |_| gi.castSkill(&c, &ls, 152, .{ .guid = 2 });
    try std.testing.expect(m.life() < prev);
    try std.testing.expectEqual(@as(i32, 200), u.life());
    m.set(.magicresist, 100);
    const immune = m.life();
    for (0..5) |_| gi.castSkill(&c, &ls, 152, .{ .guid = 2 });
    try std.testing.expectEqual(immune, m.life());
    for (0..5) |_| gi.castSkill(&c, &ls, 111, .{ .guid = 2 });
    try std.testing.expect(m.life() < immune);
    m.set(.damageresist, 0);
    u.set(.lifedrainmindam, 0);
    _ = c.equipped.remove(5);
    c.equipped.getPtr(4).?.code = .{ 'g', 'm', 'a', 0 };
    for (0..5) |_| gi.castSkill(&c, &ls, 96, .{ .guid = 2 });
    try std.testing.expect(u.life() < 200);
    const wounded = u.life();
    try gi.ensureMonCombat();
    for (0..5) |_| gi.castSkill(&c, &ls, 242, .{ .guid = 2 });
    try std.testing.expect(u.life() > wounded);
}

test "weapon combat schedules follow-up strikes, skips dead targets and cancels changed weapons" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    defer c.equipped.deinit(gpa);
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    try ls.units.put(gpa, 1, testPlayer(1, 0, 0, 500));
    for ([_]u32{ 6, 4, 3, 2, 5 }) |guid| try ls.units.put(gpa, guid, testMonster(guid, @intCast(guid), 1, 1000));
    const u = ls.units.getPtr(1).?;
    const a = ls.units.getPtr(2).?;
    const b = ls.units.getPtr(3).?;
    const d = ls.units.getPtr(4).?;
    ls.units.getPtr(5).?.owner_id = 1;
    ls.units.getPtr(6).?.x = 60;
    u.set(.level, 50);
    u.set(.tohit, 10035);
    u.set(.mana, 500);
    u.set(.maxmana, 500);
    u.set(.strength, 1000);
    for ([_]u16{ 26, 30, 106, 248, 255 }) |id| c.learned.?.set(id, 6);
    gi.castSkill(&c, &ls, 106, .{ .guid = 4 });
    const seq = c.sequence orelse return error.NoSequence;
    try std.testing.expectEqualSlices(u32, &.{ 4, 2, 3 }, seq.targets[0..seq.count]);
    try std.testing.expectEqual(@as(usize, 5), seq.limit);
    try std.testing.expectEqual(@as(i32, 1000), a.life());
    const mana = u.get(.mana);
    gi.castSkill(&c, &ls, 106, .{ .guid = 4 });
    try std.testing.expectEqual(mana, u.get(.mana));
    gi.tick_count = seq.due - 1;
    gi.nextStrike(&c, &ls);
    try std.testing.expectEqual(@as(u8, 1), c.sequence.?.index);
    d.setLife(0);
    a.x = 100;
    gi.tick_count += 1;
    gi.nextStrike(&c, &ls);
    try std.testing.expectEqual(@as(i32, 1000), a.life());
    try std.testing.expectEqual(@as(u8, 2), c.sequence.?.index);
    while (c.sequence) |pending| {
        gi.tick_count = pending.due;
        gi.nextStrike(&c, &ls);
    }
    try std.testing.expect(b.life() < 1000);
    try std.testing.expectEqual(u.unit_id, b.last_attacker);
    try std.testing.expectEqual(mana, u.get(.mana));
    a.x = 2;
    gi.castSkill(&c, &ls, 30, .{ .guid = 2 });
    try std.testing.expectEqual(@as(usize, 2), c.sequence.?.limit);
    gi.tick_count = c.sequence.?.due;
    gi.nextStrike(&c, &ls);
    try std.testing.expect(c.sequence == null);
    a.x = 100;
    try gi.ensureItemTables();
    defer c.pending.deinit(gpa);
    try c.equipped.put(gpa, 4, .{ .guid = 91, .code = .{ 's', 'b', 'w', 0 }, .x = 0, .y = 0, .w = 2, .h = 3 });
    try c.equipped.put(gpa, 5, .{ .guid = 92, .code = .{ 'a', 'q', 'v', 0 }, .quantity = 1, .x = 0, .y = 0, .w = 1, .h = 3 });
    gi.castSkill(&c, &ls, 26, .{ .guid = 3 });
    try std.testing.expect(!c.equipped.contains(5));
    try std.testing.expectEqual(1, ls.missiles.items.len);
    try std.testing.expectEqual(@as(usize, 3), c.sequence.?.limit);
    try c.equipped.put(gpa, 4, .{ .guid = 90, .code = .{ 's', 's', 'd', 0 }, .x = 0, .y = 0, .w = 1, .h = 3 });
    gi.tick_count = c.sequence.?.due;
    gi.nextStrike(&c, &ls);
    try std.testing.expect(c.sequence == null);
    u.set(.attackrate, 50);
    gi.castSkill(&c, &ls, 248, .{ .guid = 3 });
    try std.testing.expect(c.sequence.?.spacing < seq.spacing);
    u.setLife(0);
    gi.tick_count = c.sequence.?.due;
    gi.nextStrike(&c, &ls);
    try std.testing.expect(c.sequence == null);
    u.setLife(500);
    gi.castSkill(&c, &ls, 255, .{ .guid = 3 });
    try std.testing.expectEqual(@as(usize, 2), c.sequence.?.limit);
}

test "weapon combat stacks independent charges, expires and releases only on contact" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    try ls.units.put(gpa, 1, testPlayer(1, 0, 0, 500));
    try ls.units.put(gpa, 2, testMonster(2, 1, 0, 10000));
    try ls.units.put(gpa, 3, testMonster(3, 3, 0, 10000));
    const u = ls.units.getPtr(1).?;
    const m = ls.units.getPtr(2).?;
    m.class_id = 5;
    u.set(.level, 50);
    u.set(.tohit, 10035);
    u.set(.strength, 1000);
    u.set(.mana, 500);
    u.set(.maxmana, 500);
    u.setLife(50);
    for (charge_ids, 0..) |id, i| {
        c.learned.?.set(id, 2);
        for (0..6) |_| gi.castSkill(&c, &ls, id, .{ .guid = 2 });
        try std.testing.expectEqual(@as(u8, 3), c.charges[i].count);
        gi.tick_count += 1;
    }
    try std.testing.expectEqual(@as(i32, 50), u.life());
    gi.castSkill(&c, &ls, 0, .{ .guid = 999 });
    try std.testing.expectEqual(@as(u8, 3), c.charges[0].count);
    for (0..6) |_| {
        gi.castSkill(&c, &ls, 0, .{ .guid = 2 });
        if (c.charges[0].count == 2) break;
    }
    for (c.charges) |charge| try std.testing.expectEqual(@as(u8, 2), charge.count);
    try std.testing.expect(u.life() > 50);
    try std.testing.expect(ls.units.getPtr(3).?.life() < 10000);
    try std.testing.expect(ls.frozen.contains(3));
    try std.testing.expectEqual(@as(usize, 88), ls.missiles.items.len);
    try std.testing.expectEqual(@as(usize, 1), ls.ground_effects.items.len);
    const nearby = ls.units.getPtr(3).?;
    const hp = nearby.life();
    const until = ls.ground_effects.items[0].end_frame;
    for (gi.tick_count..until + 1) |frame| ls.tickGroundEffects(&gi.skills.?, &gi.combat_seed, frame, gpa);
    try std.testing.expectEqual(@as(usize, 0), ls.ground_effects.items.len);
    try std.testing.expect(nearby.life() < hp);
    try std.testing.expectEqual(c.player_guid, nearby.last_attacker);
    const ctx = GameInstance.HitCtx{ .gi = &gi, .ls = &ls };
    const shot = &ls.missiles.items[0];
    ctx.applyHit(shot, nearby);
    try std.testing.expectEqual(shot.release_group, nearby.release_group);
    try std.testing.expect(nearby.release_until > gi.tick_count);
    c.expireCharges(375);
    try std.testing.expectEqual(@as(u8, 0), c.charges[0].count);
    try std.testing.expectEqual(@as(u8, 2), c.charges[1].count);
    c.expireCharges(381);
    try std.testing.expect(!c.hasCharges());
}

test "Find Potion weights higher tiers by act and difficulty without changing family" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    var gi = GameInstance.init(std.testing.allocator, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureItemTables();
    var seen: [6]bool = @splat(false);
    for (0..100) |_| {
        const first = gi.potionDrop(2, 40);
        try std.testing.expectEqualStrings("hp", first[0..2]);
        try std.testing.expect(first[2] == '1' or first[2] == '2');
        seen[first[2] - '0'] = true;
        try std.testing.expectEqualStrings("mp5", gi.potionDrop(110, 0)[0..3]);
        try std.testing.expectEqualStrings("rvs", gi.potionDrop(110, 32)[0..3]);
    }
    try std.testing.expect(seen[1] and seen[2]);
    gi.difficulty = .hell;
    for (0..100) |_| {
        const late = gi.potionDrop(2, 0);
        try std.testing.expectEqualStrings("mp", late[0..2]);
        try std.testing.expect(late[2] == '4' or late[2] == '5');
    }
}

test "merchant discounts use AutoMagic and preserve rolled item identity on the wire" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    const tables = &gi.item_tables.?;
    var si = StoredItem{ .guid = 2, .code = "pa1".* ++ [_]u8{0}, .x = 0, .y = 0, .w = 2, .h = 2, .drop = .{ .kind = .item, .quality = .rare, .item_code = "pa1".* ++ [_]u8{0}, .item_level = 50 } };
    try std.testing.expect(gi.rollMerchandise(&si.drop));
    const auto = si.drop.auto_prefix_id;
    try std.testing.expect(auto > 0);
    try std.testing.expectEqual(304, tables.auto_magic.int(auto - 1, "group"));
    var plain = si.drop;
    plain.auto_prefix_id = 0;
    try std.testing.expectEqual(GameInstance.merchandiseValue(tables, 1024, plain, 1, &.{}).purchase + tables.auto_magic.int(auto - 1, "multiply") + tables.auto_magic.int(auto - 1, "add"), GameInstance.merchandiseValue(tables, 1024, si.drop, 1, &.{}).purchase);
    si.drop.rare_prefix_ids = .{ 1, 0, 15 };
    si.drop.rare_suffix_ids = .{ 0, 2, 0 };
    for ([_]items.Quality{ .rare, .crafted, .low, .superior }) |q| {
        si.drop.quality = q;
        si.drop.low_quality_id = 3;
        si.drop.quality_id = 4;
        var buf: [239]u8 = @splat(0);
        const n = gi.serializeItem(&buf, &si, 0, 1, 1);
        var r = items.WireBitReader.init(buf[0..n]);
        const got = items.wire.parse(&r);
        try std.testing.expectEqual(auto, got.automagic);
        if (q == .low or q == .superior) {
            try std.testing.expectEqual(@as(u8, if (q == .low) 2 else 3), got.file_index);
        } else {
            try std.testing.expectEqual(si.drop.rare_prefix_ids, got.rare_prefixes);
            try std.testing.expectEqual(si.drop.rare_suffix_ids, got.rare_suffixes);
        }
    }
}

test "weapon combat chain lightning follows visible enemies once per cast and credits the owner" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var lv = try bareLevel(gpa, 64, 5);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    try ls.units.put(gpa, 1, testPlayer(1, 0, 2, 100));
    for (2..10) |i| {
        const id: u32 = @intCast(i);
        try ls.units.put(gpa, id, testMonster(id, @intCast((i - 2) * 8 + 1), 2, 10000));
    }
    try ls.units.put(gpa, 10, testMonster(10, 4, 2, 100));
    ls.units.getPtr(10).?.owner_id = 1;
    const player = ls.units.getPtr(1).?;
    player.set(.mana, 500);
    player.set(.maxmana, 500);
    player.set(.level, 50);
    c.learned.?.set(53, 1);
    gi.castSkill(&c, &ls, 53, .{ .guid = 2 });
    try std.testing.expectEqual(1, ls.missiles.items.len);
    var bolt = ls.missiles.items[0];
    try std.testing.expect(bolt.caster_derived and bolt.elem_cast != null);
    try std.testing.expectEqual(4, bolt.chain_jumps);
    try std.testing.expectEqual(20, bolt.chain_radius);
    bolt.elem_cast = .{ .dmg = .{ .etype = .lightning, .e_min = 20, .e_max = 20, .hit_shift = 8 }, .skill_level = 1 };
    const first = ls.units.getPtr(2).?;
    first.setLife(1);
    ls.units.getPtr(3).?.set(.lightresist, 50);
    ls.missiles.items[0] = bolt;
    gi.stepMissiles(&ls);
    try std.testing.expectEqual(10000, ls.units.getPtr(3).?.life());
    for (0..30) |_| gi.stepMissiles(&ls);
    try std.testing.expect(!first.isAlive());
    try std.testing.expectEqual(9990, ls.units.getPtr(3).?.life());
    for ([_]u32{ 4, 5, 6 }) |id| {
        try std.testing.expectEqual(9980, ls.units.getPtr(id).?.life());
        try std.testing.expectEqual(1, ls.units.getPtr(id).?.last_attacker);
    }
    try std.testing.expectEqual(10000, ls.units.getPtr(7).?.life());
    try std.testing.expectEqual(100, ls.units.getPtr(10).?.life());
    lv.cells[2 * 64 + 45] = pf.Colbit.wall;
    c.learned.?.set(280, 20);
    c.charges[5].count = 2;
    gi.releaseCharges(&c, &ls, first);
    try std.testing.expectEqual(10000, ls.units.getPtr(7).?.life());
    for (0..40) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(1, c.charges[5].count);
    try std.testing.expect(ls.units.getPtr(7).?.life() < 10000);
    try std.testing.expectEqual(10000, ls.units.getPtr(8).?.life());
    try std.testing.expectEqual(100, ls.units.getPtr(10).?.life());
}

test "Summit encounter resets on a wipe and discards guardian state" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    try online.init(gpa);
    var gi = GameInstance.init(gpa, 1, 0x01403123, 4, .normal);
    defer gi.deinit();
    const c = try gi.addClient(-1, "", "");
    gi.warpClient(c, 120);
    const ls = gi.levels.get(120).?;
    const altar = for (ls.objects.items) |o| {
        if (o.class_id == 546) break o;
    } else return error.MissingAltar;
    gi.startSummit(ls, altar.x, altar.y);
    const old = ls.summit_guardians;
    try std.testing.expect(ls.summitActive());
    ls.units.getPtr(old[0]).?.setLife(0);
    gi.processUnitUpdateFlags(ls);
    try std.testing.expect(!gi.summit_cleared and ls.summitActive());
    try std.testing.expect(!ls.corpses.contains(old[0]));
    try ls.frozen.put(gpa, old[1], 50);
    try ls.missiles.append(gpa, .{ .owner_id = old[2] });
    ls.units.getPtr(c.player_guid).?.setLife(0);
    gi.processUnitUpdateFlags(ls);
    try std.testing.expect(!ls.summitActive() and !gi.summit_cleared);
    for (old) |id| {
        try std.testing.expect(!ls.units.contains(id) and !ls.frozen.contains(id) and !ls.ai.contains(id));
    }
    try std.testing.expectEqual(0, ls.missiles.items.len);
    ls.units.getPtr(c.player_guid).?.setLife(100);
    gi.startSummit(ls, altar.x, altar.y);
    for (ls.summit_guardians, old) |id, prev| {
        try std.testing.expect(id != prev and ls.units.getPtr(id).?.isAlive());
    }
    for ([_]i32{ 20, 40, 60 }, 0..) |min, diff| {
        try std.testing.expect(online.summitBonus(diff, min - 1, 0) == null);
        try std.testing.expectEqual(online.threshold(min + 1) - online.threshold(min), online.summitBonus(diff, min, online.threshold(min - 1)).?);
    }
    try std.testing.expectEqual(1400000, online.summitBonus(0, 90, online.threshold(89)).?);
    try std.testing.expectEqual(40, online.summitBonus(2, 98, online.threshold(98) - 40).?);
    try std.testing.expectEqual(0, online.summitBonus(2, 99, online.threshold(98)).?);
}

test "weapon combat hireling level tiers, class restrictions and socket removal" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    try online.init(gpa);
    const base = online.hireStats(online.legacyProfile(271), 36).?;
    try std.testing.expectEqual(77, base.strength);
    try std.testing.expectEqual(111, base.dexterity);
    try std.testing.expectEqual(342, base.hp);
    try std.testing.expectEqual(900, online.hireStats(online.legacyProfile(271), 67).?.hp);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .merc_kind = 271 };
    var u = testPlayer(1, 1, 1, 500);
    u.set(.level, 36);
    u.set(.strength, base.strength);
    u.set(.dexterity, base.dexterity);
    var it = StoredItem{ .guid = 10, .code = .{ 's', 'b', 'w', 0 }, .x = 0, .y = 0, .w = 2, .h = 3 };
    it.drop = .{ .kind = .item, .quality = .normal, .item_code = it.code, .sockets = 1, .item_level = 25 };
    it.drop.fillers[0] = Filler.fromDrop(.{ .kind = .item, .quality = .normal, .item_code = .{ 'r', '1', '1', 0 } });
    try std.testing.expect(gi.hireCanWear(&c, &u, 4, it));
    gi.hireItemMods(&u, &it, true);
    try std.testing.expectEqual(7, u.get(.lifedrainmindam));
    try std.testing.expectEqual(4, u.weapon.max_damage);
    gi.hireItemMods(&u, &it, false);
    try std.testing.expectEqual(0, u.get(.lifedrainmindam));
    c.merc_kind = 338;
    try std.testing.expect(!gi.hireCanWear(&c, &u, 4, it));
    it.code = .{ 's', 'p', 'r', 0 };
    it.drop.item_code = it.code;
    try std.testing.expect(gi.hireCanWear(&c, &u, 4, it));
    it.code = .{ 's', 's', 'd', 0 };
    it.drop.item_code = it.code;
    try std.testing.expect(!gi.hireCanWear(&c, &u, 4, it));
    for ([_]u16{ 359, 561 }) |kind| {
        c.merc_kind = kind;
        try std.testing.expect(gi.hireCanWear(&c, &u, 4, it));
    }
}

test "weapon combat hireling experience credit, level ceiling and carried bonuses" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try online.init(gpa);
    try std.testing.expectEqual(3600, online.hireThreshold(online.legacyProfile(271), 3));
    try std.testing.expectEqual(68, online.hireGain(online.legacyProfile(271), 3, 3, 9999, true));
    try std.testing.expectEqual(22, online.hireGain(online.legacyProfile(271), 3, 3, 9999, false));
    try std.testing.expectEqual(375, online.reviveCost(5));
    try std.testing.expectEqual(50000, online.reviveCost(99));
    var ls = testLevelState();
    defer ls.units.deinit(gpa);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 0, .outbuf = &.{}, .merc_kind = 271, .merc_level = 3, .merc_guid = 2, .merc_alive = true, .merc_xp = 7999 };
    var hire = testMonster(2, 1, 2, 45);
    hire.owner_id = 1;
    hire.set(.strength, 45);
    try ls.units.put(gpa, 2, hire);
    gi.hireKillCredit(&c, &ls, 3, 2, 3, 9999);
    try std.testing.expectEqual(7999, c.merc_xp);
    gi.hireKillCredit(&c, &ls, 5, 2, 3, 9999);
    try std.testing.expectEqual(8067, c.merc_xp);
    try std.testing.expectEqual(4, c.merc_level);
    try std.testing.expectEqual(46, ls.units.getPtr(2).?.get(.strength));
    c.merc_alive = false;
    gi.hireKillCredit(&c, &ls, 5, 2, 3, 9999);
    try std.testing.expectEqual(8067, c.merc_xp);
}

test "weapon combat mobile pets follow past distant enemies and regroup outside visibility" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 40, 20, 100));
    var pet = testMonster(2, 20, 20, 100);
    pet.owner_id = 1;
    try ls.units.put(gpa, 2, pet);
    try ls.ai.put(gpa, 2, .{});
    try ls.units.put(gpa, 3, testMonster(3, 240, 20, 100));
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(ls.units.getPtr(2).?.x > 20);
    ls.units.getPtr(1).?.x = 180;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(inRange(180, 20, ls.units.getPtr(2).?.x, 20));
}

test "weapon combat archer attacks cross cells, stop at cover and can be dodged" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureMonCombat();
    try gi.ensureSkillTables();
    var lv = try bareLevel(gpa, 64, 64);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    var archer = testMonster(2, 5, 20, 100);
    archer.class_id = 170;
    archer.set(.level, 30);
    archer.set(.tohit, 9999);
    archer.set(.mindamage, 10);
    archer.set(.maxdamage, 10);
    try ls.units.put(gpa, 2, archer);
    try ls.ai.put(gpa, 2, .{});
    try ls.units.put(gpa, 1, testPlayer(1, 26, 20, 100));
    const player = ls.units.getPtr(1).?;
    player.set(.level, 1);
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(1, ls.missiles.items.len);
    try std.testing.expectEqual(gi.missile_data.?.byName("skbowarrow1").?.id, ls.missiles.items[0].id);
    try std.testing.expectEqual(5, ls.units.getPtr(2).?.x);
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(1, ls.missiles.items.len);
    // The second tick advances from x=6 to x=8. Cover at x=7 must intercept.
    lv.cells[7 + 20 * 64] = pf.Colbit.wall;
    gi.stepMissiles(&ls);
    try std.testing.expectEqual(6, ls.missiles.items[0].x);
    gi.stepMissiles(&ls);
    try std.testing.expectEqual(0, ls.missiles.items.len);
    lv.cells[7 + 20 * 64] = 0;
    try std.testing.expect(gi.fireBasicShot(&ls, &archer, player));
    player.y += 4;
    for (0..40) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(0, ls.missiles.items.len);
    try std.testing.expectEqual(100, player.life());
    player.y -= 4;
    try std.testing.expect(gi.fireBasicShot(&ls, &archer, player));
    ls.units.getPtr(2).?.setLife(0);
    for (0..12) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(100, player.life());
    for (0..3) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(90, player.life());
    try std.testing.expectEqual(2, player.last_attacker);
    archer.class_id = 63;
    try std.testing.expect(gi.fireBasicShot(&ls, &archer, player));
    const quill = ls.missiles.items[0];
    try std.testing.expectEqual(gi.missile_data.?.byName("spike1").?.id, quill.id);
    const stats = gi.mon_combat.?.scaled(63, 30, .normal).?;
    try std.testing.expectEqual(stats.attack_rating_a2, quill.flight.?.attack.?.attack_rating);
    try std.testing.expectEqual(stats.a2_max + 2, quill.flight.?.attack.?.max_damage);
    archer.class_id = 173;
    try std.testing.expect(gi.fireBasicShot(&ls, &archer, player));
    try std.testing.expectEqual(sim.spell.Element.fire, ls.missiles.items[1].flight.?.element);
    try std.testing.expect(ls.missiles.items[1].flight.?.elem_damage > 0);
}

test "weapon combat Rogue arrows use the hireling weapon and credit its owner" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .merc_guid = 2, .merc_alive = true, .merc_kind = 271 };
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    try ls.units.put(gpa, 1, testPlayer(1, 12, 10, 100));
    var rogue = testMonster(2, 5, 10, 100);
    rogue.class_id = 271;
    rogue.owner_id = 1;
    rogue.set(.level, 70);
    rogue.set(.tohit, 9999);
    rogue.weapon = .{ .min_damage = 20, .max_damage = 20 };
    try ls.units.put(gpa, 2, rogue);
    try ls.ai.put(gpa, 2, .{});
    try ls.units.put(gpa, 3, testMonster(3, 25, 10, 100));
    const target = ls.units.getPtr(3).?;
    target.set(.level, 1);
    try std.testing.expect(gi.fireBasicShot(&ls, ls.units.getPtr(2).?, target));
    try std.testing.expectEqual(1, ls.missiles.items.len);
    try std.testing.expectEqual(100, target.life());
    ls.units.getPtr(2).?.weapon = .{};
    for (0..16) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(80, target.life());
    try std.testing.expectEqual(2, target.last_attacker);
    try std.testing.expectEqual(100, ls.units.getPtr(1).?.life());
    try std.testing.expectEqual(0, ls.units.getPtr(2).?.weapon.min_damage);
}

test "weapon combat hosted bow skills launch volleys with one ammunition charge" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureItemTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    defer c.equipped.deinit(gpa);
    defer c.pending.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 10, 10, 100));
    try ls.units.put(gpa, 2, testMonster(2, 30, 10, 1000));
    const u = ls.units.getPtr(1).?;
    const enemy = ls.units.getPtr(2).?;
    u.set(.level, 60);
    u.set(.dexterity, 110);
    u.set(.mana, 500);
    u.set(.maxmana, 500);
    u.set(.tohit, 9999);
    enemy.set(.level, 1);
    try c.equipped.put(gpa, 4, .{ .guid = 81, .code = .{ 's', 'b', 'w', 0 }, .x = 0, .y = 0, .w = 2, .h = 3 });
    try c.equipped.put(gpa, 5, .{ .guid = 82, .code = .{ 'a', 'q', 'v', 0 }, .quantity = 9, .x = 0, .y = 0, .w = 1, .h = 3 });
    for ([_]u16{ 6, 7, 11, 12, 16, 21, 22, 27, 31, 26 }, 0..) |skill, index| {
        c.learned.?.set(skill, 2);
        gi.tick_count += 100;
        ls.missiles.clearRetainingCapacity();
        enemy.setLife(1000);
        gi.castSkill(&c, &ls, skill, .{ .guid = 2, .x = 30, .y = 10 });
        try std.testing.expectEqual(if (skill == 12) @as(usize, 3) else 1, ls.missiles.items.len);
        try std.testing.expectEqual(1000, enemy.life());
        if (index < 9) try std.testing.expectEqual(9 - @as(i32, @intCast(index)), c.equipped.getPtr(5).?.quantity);
        if (skill == 26) {
            try std.testing.expect(!c.equipped.contains(5));
            gi.tick_count = c.sequence.?.due;
            gi.nextStrike(&c, &ls);
            try std.testing.expectEqual(2, ls.missiles.items.len);
        }
        for (0..18) |_| gi.stepMissiles(&ls);
        if (skill == 22) {
            try std.testing.expect(enemy.life() < 1000);
            try std.testing.expectEqual(1, enemy.last_attacker);
        }
    }
}

test "weapon combat zombie must finish walking before melee and respects difficulty delay" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureMonCombat();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 9, 11, 100));
    var m = testMonster(2, 5, 10, 100);
    m.class_id = 5;
    try ls.units.put(gpa, 2, m);
    try ls.ai.put(gpa, 2, .{});
    gi.aiThinkMonster(&ls, 2);
    const st = ls.ai.getPtr(2).?;
    const zombie = ls.units.getPtr(2).?;
    try std.testing.expectEqual(6, zombie.x);
    try std.testing.expectEqual(25, st.walk_until);
    gi.tick_count = 24;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(0, st.next_attack_tick);
    gi.tick_count = 25;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(40, st.next_attack_tick);
    gi.difficulty = .hell;
    gi.tick_count = 40;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(53, st.next_attack_tick);
    ls.units.getPtr(1).?.x = 30;
    gi.tick_count = 53;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(7, zombie.x);
    try std.testing.expectEqual(71, st.walk_until);
    gi.tick_count = 71;
    try ls.chilled.put(gpa, 2, 150);
    gi.aiThinkMonster(&ls, 2);
    // Hell zombie1 has -25 chill effectiveness. A one-yard/s walker
    // needs round(1768 / 75) frames for an axial step.
    try std.testing.expectEqual(95, st.walk_until);
    ls.units.getPtr(1).?.x = 10;
    gi.tick_count = 95;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(112, st.next_attack_tick);
    gi.tick_count = 150;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(163, st.next_attack_tick);
}

test "weapon combat visible quill attack announces secondary mode without raw sound indexes" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 0, .outbuf = &.{} };
    defer c.known.deinit(gpa);
    defer c.pending.deinit(gpa);
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    try c.known.put(gpa, 1, .{ 25, 10 });
    try c.known.put(gpa, 2, .{ 5, 10 });
    try ls.units.put(gpa, 1, testPlayer(1, 25, 10, 100));
    var m = testMonster(2, 5, 10, 100);
    m.class_id = 63;
    m.set(.level, 2);
    try ls.units.put(gpa, 2, m);
    try ls.ai.put(gpa, 2, .{});
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(16, c.pending.items.len);
    try std.testing.expectEqual(0x6c, c.pending.items[0]);
    try std.testing.expectEqual(16, c.pending.items[5]);
}

test "weapon combat piercing cannot hit an earlier victim again in a crowd" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 11, testMonster(11, 0, 0, 100));
    try ls.units.put(gpa, 12, testMonster(12, 1, 0, 100));
    const ctx = GameInstance.HitCtx{ .gi = &gi, .ls = &ls };
    var shot = sim.Missile{ .owner_id = 1, .collide_type = 1, .collide_radius = 2, .flight = .{
        .pierced = 2,
    } };
    shot.flight.?.victims[0..2].* = .{ 11, 12 };
    try std.testing.expect(ctx.target(&shot) == null);
    shot.flight.?.pierced = 1;
    try std.testing.expectEqual(@as(u32, 12), ctx.target(&shot).?.unit_id);
}

test "timed shrines apply table values, replace one another and expire without persisting" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    try online.init(gpa);
    var gi = GameInstance.init(gpa, 1, 123, 0, .normal);
    defer gi.deinit();
    const ls = try gi.ensureLevel(1);
    const c = try gi.addClient(1, "shrine", "hero");
    const u = ls.units.getPtr(c.player_guid).?;
    c.learned = .{};
    c.learned.?.set(36, 1);
    u.class_id = 1;
    u.set(.maxstamina, 128);
    u.set(.stamina, 0);
    GameInstance.recoverStamina(c, u, false);
    try std.testing.expectEqual(0, u.get(.stamina));
    GameInstance.recoverStamina(c, u, false);
    try std.testing.expectEqual(1, u.get(.stamina));
    for (0..4) |_| GameInstance.recoverStamina(c, u, true);
    try std.testing.expectEqual(2, u.get(.stamina));
    gi.applyEffect(c, ls, .{ .grant_shrine = .stamina });
    try std.testing.expectEqual(128, u.get(.stamina));
    try std.testing.expectEqual(gi.tick_count + 4800, c.shrine_until);
    var data: [64]u8 = undefined;
    var writer = sc.PacketWriter.init(&data);
    gi.diffStates(c, ls, &writer, u);
    try std.testing.expectEqual(136, writer.bytes()[6]);
    gi.applyEffect(c, ls, .{ .grant_shrine = .combat });
    gi.diffStates(c, ls, &writer, u);
    try std.testing.expectEqual(0xa9, writer.bytes()[7]);
    try std.testing.expectEqual(136, writer.bytes()[13]);
    try std.testing.expectEqual(0xa7, writer.bytes()[14]);
    try std.testing.expectEqual(129, writer.bytes()[20]);
    try std.testing.expectEqual(200, u.get(.damagepercent));
    try std.testing.expectEqual(200, u.get(.item_tohit_percent));
    try std.testing.expectEqual(0, gi.withoutEquipment(c, u).get(.damagepercent));
    gi.applyEffect(c, ls, .{ .grant_shrine = .combat });
    try std.testing.expectEqual(200, u.get(.damagepercent));
    gi.applyEffect(c, ls, .{ .grant_shrine = .skills });
    try std.testing.expectEqual(0, u.get(.damagepercent));
    try std.testing.expectEqual(3, c.learned.?.get(36));
    try std.testing.expectEqual(0, c.learned.?.get(37));
    gi.refreshEquipmentSkills(c, u);
    try std.testing.expectEqual(3, c.learned.?.get(36));
    u.set(.curse_resistance, 25);
    gi.applyEffect(c, ls, .{ .grant_shrine = .experience });
    try std.testing.expectEqual(1, c.learned.?.get(36));
    try std.testing.expectEqual(gi.tick_count + 2700, c.shrine_until);
    try std.testing.expectEqual(150, online.scaleReward(100, u.get(.item_addexperience)));
    const sink = struct {
        fn write(_: i32, b: []const u8) isize {
            return @intCast(b.len);
        }
    };
    gi.tick_count = c.shrine_until - 1;
    gi.tick(&sink.write);
    try std.testing.expect(c.shrine == null);
    try std.testing.expectEqual(0, u.get(.item_addexperience));
    for ([_]sim.shrines.Effect{ .armor, .fire, .cold, .lightning, .poison, .recharge }, [_]sim.Stat{ .skill_armor_percent, .fireresist, .coldresist, .lightresist, .poisonresist, .manarecoverybonus }, [_]i32{ 100, 75, 75, 75, 75, 400 }) |effect, stat, bonus| {
        const before = u.get(stat);
        gi.applyEffect(c, ls, .{ .grant_shrine = effect });
        try std.testing.expectEqual(before + bonus, u.get(stat));
        gi.clearShrine(c, u);
        try std.testing.expectEqual(before, u.get(stat));
    }
}

test "monster mana and stamina damage affect the player resource and respect caps" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .hell);
    defer gi.deinit();
    try gi.ensureMonCombat();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{}, .expansion = true };
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    try ls.units.put(gpa, 1, testPlayer(1, 5, 5, 1000));
    const player = ls.units.getPtr(1).?;
    player.set(.maxmana, 1000);
    player.set(.mana, 1000);
    player.set(.maxstamina, 500);
    player.set(.stamina, 500);
    var m = testMonster(2, 6, 5, 1000);
    m.setLife(100);
    m.set(.level, 85);
    m.class_id = sim.skill.monClassByName(gpa, "wraith1") orelse return error.MissingWraith;
    const row = &gi.mon_combat.?.mon[m.class_id];
    try std.testing.expectEqual(40, row.chance[2]);
    row.chance[2] = 100;
    row.elem_max[2] = row.elem_min[2];
    try std.testing.expect(gi.monsterMelee(&ls, &m, player, 5 << 8, true));
    try std.testing.expectEqual(616, player.get(.mana));
    try std.testing.expectEqual(995, player.life());
    try std.testing.expectEqual(484, m.life());
    try std.testing.expectEqual(500, player.get(.stamina));
    c.expansion = false;
    try std.testing.expect(gi.monsterMelee(&ls, &m, player, 0, false));
    try std.testing.expectEqual(328, player.get(.mana));
    player.set(.mana, 9);
    m.setLife(999);
    try std.testing.expect(gi.monsterMelee(&ls, &m, player, 0, false));
    try std.testing.expectEqual(0, player.get(.mana));
    try std.testing.expectEqual(1000, m.life());
    player.set(.item_damagetomana, 50);
    m.setLife(100);
    try std.testing.expect(gi.monsterMelee(&ls, &m, player, 20 << 8, false));
    try std.testing.expectEqual(110, m.life());
    try std.testing.expectEqual(0, player.get(.mana));
    player.setLife(995);
    player.set(.item_damagetomana, 0);
    m.class_id = sim.skill.monClassByName(gpa, "swarm1") orelse return error.MissingSwarm;
    const swarm = &gi.mon_combat.?.mon[m.class_id];
    swarm.elem_max[2] = swarm.elem_min[2];
    c.expansion = true;
    try std.testing.expect(gi.monsterMelee(&ls, &m, player, 0, true));
    try std.testing.expectEqual(308, player.get(.stamina));
    try std.testing.expectEqual(995, player.life());
    c.remedies[2].frames = 1;
    try std.testing.expect(gi.monsterMelee(&ls, &m, player, 0, false));
    try std.testing.expectEqual(308, player.get(.stamina));
    c.remedies[2].frames = 0;
    try gi.ensureShrineTables();
    gi.applyEffect(&c, &ls, .{ .grant_shrine = .stamina });
    try std.testing.expect(gi.monsterMelee(&ls, &m, player, 0, false));
    try std.testing.expectEqual(500, player.get(.stamina));
}

test "monster native melee damage, critical hits and difficulty-specific chill timing" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureMonCombat();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var m = testMonster(2, 5, 5, 1000);
    var t = testPlayer(1, 6, 5, 1000);
    m.class_id = sim.skill.monClassByName(gpa, "zombie4") orelse return error.MissingZombie;
    m.set(.level, 80);
    const row = &gi.mon_combat.?.mon[m.class_id];
    try std.testing.expectEqual(75, row.chance[0]);
    row.chance[0] = 100;
    row.elem_min[0] = 20;
    row.elem_max[0] = 20;
    row.no_ratio = true;
    try std.testing.expect(gi.monsterMelee(&ls, &m, &t, 10 << 8, false));
    try std.testing.expectEqual(970, t.life());
    try std.testing.expectEqual(gi.tick_count + 25, ls.chilled.get(1).?);
    try std.testing.expectEqual(10, gi.strikeSpacing(&ls, &t));
    gi.tick_count += 25;
    try std.testing.expectEqual(5, gi.strikeSpacing(&ls, &t));
    try std.testing.expectEqual(5, row.critical);
    try std.testing.expect(gi.monsterMelee(&ls, &m, &t, 20 << 8, true));
    try std.testing.expectEqual(910, t.life());
    t.set(.normal_damage_reduction, 3);
    var attack = sim.combat.MonsterAttack{ .min_damage = 10, .max_damage = 10, .attack_rating = 10000, .monster_level = 80, .critical = 100 };
    for (0..32) |_| {
        const hit = sim.combat.resolveMonsterAttack(attack, &t, &gi.combat_seed, null);
        if (!hit.hit) continue;
        try std.testing.expect(hit.monster_critical);
        try std.testing.expect(hit.damage == 17 or hit.damage == 18);
        break;
    } else return error.NoHit;
    row.melee_element = .poison;
    row.elem_len[0] = 50;
    try std.testing.expect(gi.monsterMelee(&ls, &m, &t, 0, true));
    try std.testing.expectEqual(910, t.life());
    const poison = ls.poison_dots.get(1).?;
    try std.testing.expectEqual(40, poison.total);
    try std.testing.expectEqual(50, poison.frames);
    try std.testing.expectEqual(2, poison.owner);
    attack.critical = 0;
    try std.testing.expect(!attack.rollCritical(&gi.combat_seed));
    m.class_id = sim.skill.monClassByName(gpa, "zombie1") orelse return error.MissingZombie;
    try ls.ai.put(gpa, 2, .{});
    try ls.chilled.put(gpa, 2, gi.tick_count + 40);
    gi.difficulty = .hell;
    try std.testing.expectEqual(-25, gi.chillEffect(&ls, &m));
    gi.recordStep(&ls, &m, 2, 4, 5, 2);
    try std.testing.expectEqual(gi.tick_count + 12, ls.ai.get(2).?.walk_until);
    m.class_id = sim.skill.monClassByName(gpa, "andariel") orelse return error.MissingBoss;
    try std.testing.expectEqual(0, gi.chillEffect(&ls, &m));
}

test "Ghostly melee and missiles chill on hit and report cold expiry" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureMonCombat();
    try gi.ensureSkillTables();
    var lv = try bareLevel(gpa, 64, 64);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    var monster = testMonster(2, 5, 20, 100);
    monster.class_id = sim.skill.monClassByName(gpa, "trap-firebolt") orelse return error.MissingTrap;
    monster.set(.level, 80);
    try ls.units.put(gpa, 2, monster);
    try ls.units.put(gpa, 1, testPlayer(1, 18, 20, 1000));
    const player = ls.units.getPtr(1).?;
    const source = ls.units.getPtr(2).?;
    try std.testing.expect(gi.monsterMelee(&ls, source, player, 5 << 8, false));
    try std.testing.expectEqual(995, player.life());
    source.pack_rank = .ghostly;
    try std.testing.expect(gi.monsterMelee(&ls, source, player, 0, false));
    const dm = gi.mon_combat.?.lvlRow(80).?.dm[0];
    const dealt = 995 - player.life();
    try std.testing.expect(dealt >= @divTrunc(dm * 33, 100) and dealt <= @divTrunc(dm * 50, 100));
    try std.testing.expectEqual(gi.tick_count + 150, ls.chilled.get(1).?);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    defer c.known_states.deinit(gpa);
    var bytes: [64]u8 = undefined;
    var writer = sc.PacketWriter.init(&bytes);
    gi.diffStates(&c, &ls, &writer, player);
    player.set(.coldresist, 50);
    player.set(.item_halffreezeduration, 1);
    try std.testing.expect(gi.monsterMelee(&ls, source, player, 0, false));
    gi.tick_count += 149;
    gi.diffStates(&c, &ls, &writer, player);
    try std.testing.expectEqualSlices(u8, &.{ 0xa7, 0, 1, 0, 0, 0, 11 }, writer.bytes());
    gi.tick_count += 1;
    gi.diffStates(&c, &ls, &writer, player);
    try std.testing.expectEqualSlices(u8, &.{ 0xa9, 0, 1, 0, 0, 0, 11 }, writer.bytes()[7..]);
    ls.chilled.clearRetainingCapacity();
    // A native cold projectile has no rank bonus. Overcapped resistance
    // must use the player cap for both damage and duration.
    source.pack_rank = .ordinary;
    player.set(.coldresist, 120);
    try std.testing.expect(gi.fireBasicShot(&ls, source, player));
    const flight = &ls.missiles.items[0].flight.?;
    flight.element = .cold;
    flight.elem_damage = 80;
    flight.duration = 80;
    flight.attack.?.max_damage = 0;
    flight.attack.?.critical = 100;
    flight.check_accuracy = false;
    const prior = player.life();
    for (0..20) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(prior - 40, player.life());
    try std.testing.expectEqual(gi.tick_count + 10, ls.chilled.get(1).?);
    ls.chilled.clearRetainingCapacity();
    source.pack_rank = .ghostly;
    player.set(.coldresist, 50);
    player.set(.item_cannotbefrozen, 1);
    const before = player.life();
    try std.testing.expect(gi.monsterMelee(&ls, source, player, 0, false));
    try std.testing.expect(player.life() < before and !ls.chilled.contains(1));
    player.set(.item_cannotbefrozen, 0);
    try std.testing.expect(gi.fireBasicShot(&ls, source, player));
    try std.testing.expect(!ls.chilled.contains(1));
    try std.testing.expect(ls.missiles.items[0].flight.?.element == .fire);
    _ = ls.units.remove(2);
    for (0..20) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(gi.tick_count + 37, ls.chilled.get(1).?);
}

test "weapon combat stationary fire traps respect range, walls, cooldown and resistance" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureMonCombat();
    try gi.ensureSkillTables();
    var lv = try bareLevel(gpa, 64, 64);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    var trap = testMonster(2, 5, 20, 100);
    trap.class_id = sim.skill.monClassByName(gpa, "trap-firebolt") orelse return error.MissingTrap;
    try ls.units.put(gpa, 2, trap);
    try ls.ai.put(gpa, 2, .{});
    try ls.units.put(gpa, 1, testPlayer(1, 40, 20, 100));
    const player = ls.units.getPtr(1).?;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(0, ls.missiles.items.len);
    player.x = 18;
    lv.cells[9 + 20 * 64] = pf.Colbit.wall;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(0, ls.missiles.items.len);
    lv.cells[9 + 20 * 64] = 0;
    gi.aiThinkMonster(&ls, 2);
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(1, ls.missiles.items.len);
    try std.testing.expectEqual(5, ls.units.getPtr(2).?.x);
    const flight = ls.missiles.items[0].flight.?;
    try std.testing.expectEqual(sim.spell.Element.fire, flight.element);
    try std.testing.expect(flight.elem_damage >= 4 and flight.elem_damage <= 16);
    player.set(.fireresist, 50);
    for (0..20) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(100 - sim.spell.applyResist(flight.elem_damage, 50), player.life());
    try std.testing.expectEqual(2, player.last_attacker);
}

test "weapon combat grants difficulty properties and separates melee from ranged retaliation" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 123, 0, .hell);
    defer gi.deinit();
    try gi.ensureMonCombat();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var player = testPlayer(1, 1, 1, 100);
    var rat = testMonster(2, 2, 1, 100);
    rat.class_id = sim.skill.monClassByName(gpa, "quillrat6") orelse return error.MissingRat;
    gi.grantMonsterProperties(&rat);
    const thorns = rat.get(.item_attackertakesdamage);
    try std.testing.expect(thorns >= 30 and thorns <= 40);
    const hit = sim.combat.AttackResult{ .hit = true, .raw_damage = 10, .damage = 10, .chance = 95, .ar = 100, .def = 1 };
    gi.applyWeaponHit(&ls, &player, &rat, hit, .{ .ranged = true });
    try std.testing.expectEqual(100, player.life());
    gi.applyWeaponHit(&ls, &player, &rat, hit, .{});
    try std.testing.expectEqual(100 - thorns, player.life());
    try std.testing.expectEqual(2, player.last_attacker);

    var brute = testMonster(3, 2, 1, 100);
    brute.class_id = sim.skill.monClassByName(gpa, "blunderbore1") orelse return error.MissingBrute;
    gi.grantMonsterProperties(&brute);
    try std.testing.expectEqual(25, brute.get(.item_crushingblow));
    brute.set(.item_crushingblow, 100);
    player.setLife(100);
    player.set(.damageresist, 50);
    try std.testing.expect(gi.monsterMelee(&ls, &brute, &player, 20 << 8, false));
    try std.testing.expectEqual(85, player.life());
    var boss = testMonster(4, 2, 1, 100);
    boss.class_id = sim.skill.monClassByName(gpa, "mephisto") orelse return error.MissingBoss;
    gi.difficulty = .normal;
    gi.grantMonsterProperties(&boss);
    try std.testing.expectEqual(0, boss.get(.item_fasterattackrate));
    gi.difficulty = .nightmare;
    gi.grantMonsterProperties(&boss);
    try std.testing.expectEqual(15, boss.get(.item_fasterattackrate));
    try std.testing.expectEqual(15, boss.get(.item_fastercastrate));
}

test "weapon combat javelin poison trails, plague expiry and Fury child bolts" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 123, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureItemTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    defer c.equipped.deinit(gpa);
    defer c.pending.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 5, 10, 100));
    try ls.units.put(gpa, 2, testMonster(2, 35, 10, 1000));
    try ls.units.put(gpa, 3, testMonster(3, 10, 17, 1000));
    const u = ls.units.getPtr(1).?;
    const enemy = ls.units.getPtr(2).?;
    const other = ls.units.getPtr(3).?;
    u.set(.level, 50);
    u.set(.mana, 500);
    u.set(.maxmana, 500);
    u.set(.tohit, 9999);
    try c.equipped.put(gpa, 4, .{ .guid = 81, .code = .{ 'j', 'a', 'v', 0 }, .quantity = 10, .x = 0, .y = 0, .w = 1, .h = 3 });
    c.learned.?.set(15, 1);
    gi.castSkill(&c, &ls, 15, .{ .guid = 2 });
    for (0..6) |_| gi.stepMissiles(&ls);
    try std.testing.expect(ls.ground_effects.items.len > 0);
    other.y = 10;
    ls.tickGroundEffects(&gi.skills.?, &gi.combat_seed, gi.tick_count, gpa);
    const dot = ls.poison_dots.get(3).?;
    try std.testing.expectEqual(1, dot.owner);
    try std.testing.expectEqual(200, dot.frames);
    try std.testing.expect(dot.total >= 25 and dot.total <= 37);
    for (0..200) |_| ls.tickPoison();
    try std.testing.expectEqual(1000 - dot.total, other.life());
    try std.testing.expectEqual(1, other.last_attacker);
    ls.ground_effects.clearRetainingCapacity();
    ls.missiles.clearRetainingCapacity();
    gi.tick_count += 200;
    other.x = 27;
    other.y = 16;
    c.learned.?.set(25, 1);
    gi.castSkill(&c, &ls, 25, .{ .guid = 2 });
    for (0..16) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(1, ls.ground_effects.items.len);
    ls.tickGroundEffects(&gi.skills.?, &gi.combat_seed, gi.tick_count, gpa);
    try std.testing.expect(ls.poison_dots.contains(3));
    try std.testing.expectEqual(1000, enemy.life());

    gi.tick_count += 200;
    enemy.x = 15;
    other.x = 15;
    const before = other.life();
    c.learned.?.set(35, 1);
    gi.castSkill(&c, &ls, 35, .{ .guid = 2 });
    for (0..5) |_| gi.stepMissiles(&ls);
    try std.testing.expect(enemy.life() < 1000);
    try std.testing.expectEqual(before, other.life());
    try std.testing.expectEqual(1, ls.missiles.items.len);
    try std.testing.expect(ls.missiles.items[0].flight.?.fury_bolt);
    for (0..10) |_| gi.stepMissiles(&ls);
    try std.testing.expect(other.life() < before);
    try std.testing.expectEqual(1, other.last_attacker);
    try std.testing.expectEqual(7, c.equipped.get(4).?.quantity);
    ls.missiles.clearRetainingCapacity();
    enemy.x = u.x + 2;
    gi.tick_count += 100;
    c.learned.?.set(24, 5);
    gi.castSkill(&c, &ls, 24, .{ .guid = 2 });
    try std.testing.expectEqual(4, ls.missiles.items.len);
    const after_melee = enemy.life();
    for (0..4) |_| gi.stepMissiles(&ls);
    try std.testing.expect(enemy.life() < after_melee);
    ls.missiles.clearRetainingCapacity();
    gi.tick_count += 100;
    c.learned.?.set(34, 1);
    const before_chain = other.life();
    gi.castSkill(&c, &ls, 34, .{ .guid = 2 });
    try std.testing.expectEqual(before_chain, other.life());
    for (0..15) |_| gi.stepMissiles(&ls);
    try std.testing.expect(other.life() < before_chain);
}

test "weapon combat depleted ethereal javelins replenish and cap at the rolled stack size" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    defer c.equipped.deinit(gpa);
    defer c.pending.deinit(gpa);
    const row = gi.item_tables.?.unique_items.findByStr("index", "Titan's Revenge").?;
    const code = [4]u8{ 'a', 'm', 'a', 0 };
    try c.equipped.put(gpa, 4, .{ .guid = 12, .code = code, .quantity = 0, .x = 0, .y = 0, .w = 1, .h = 3, .drop = .{ .kind = .item, .quality = .unique, .item_code = code, .ethereal = true, .unique_id = @intCast(row + 1) } });
    const si = c.equipped.getPtr(4).?;
    const stats = gi.throwStats(si);
    try std.testing.expectEqual(30, stats.replenish);
    try std.testing.expectEqual(140, stats.capacity);
    for (0..83) |_| gi.replenishThrows(&c);
    try std.testing.expectEqual(0, si.quantity);
    gi.replenishThrows(&c);
    try std.testing.expectEqual(1, si.quantity);
    si.quantity = 139;
    for (0..200) |_| gi.replenishThrows(&c);
    try std.testing.expectEqual(140, si.quantity);
    try std.testing.expectEqual(140, si.drop.quantity);
}

test "weapon combat flat projectile transfers credit only on positive damage" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 123, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 0, 0, 100));
    try ls.units.put(gpa, 2, testMonster(2, 4, 4, 5));
    const victim = ls.units.getPtr(2).?;
    victim.last_attacker = 9;
    for ([_]i32{ 0, 5 }) |damage| {
        try ls.missiles.append(gpa, .{ .guid = 3, .owner_id = 1, .x = 4, .y = 4, .dmg_min = damage, .dmg_max = damage, .range_left = 50, .collide_type = 1 });
        gi.stepMissiles(&ls);
        try std.testing.expectEqual(0, ls.missiles.items.len);
        try std.testing.expectEqual(5 - damage, victim.life());
        try std.testing.expectEqual(@as(u32, if (damage == 0) 9 else 1), victim.last_attacker);
    }
}

test "weapon combat poison rate, credit, resisted fractions and living player floor" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 3, testMonster(3, 3, 3, 10));
    try ls.units.put(gpa, 4, testPlayer(4, 4, 4, 3));
    const target = ls.units.getPtr(3).?;
    const player = ls.units.getPtr(4).?;
    const sink = ls.poisonSink(gpa);
    target.setLife(7);
    target.set(.hpregen, 256);
    sink.apply(target, 1, 20, 10, false);
    gi.statRegen(&ls, target);
    ls.tickPoison();
    try std.testing.expectEqual(5, target.life());
    sink.apply(target, 2, 30, 30, false);
    ls.tickPoison();
    try std.testing.expectEqual(4, target.life());
    try std.testing.expectEqual(2, target.last_attacker);
    try std.testing.expectEqual(1, ls.poison_dots.get(3).?.owner);
    ls.tickPoison();
    ls.tickPoison();
    try std.testing.expectEqual(0, target.life());
    try std.testing.expectEqual(1, target.last_attacker);

    sink.apply(player, 5, 12, 6, false);
    ls.tickPoison();
    ls.tickPoison();
    try std.testing.expectEqual(1, player.life());
    sink.apply(player, 6, 6, 3, false);
    ls.tickPoison();
    try std.testing.expectEqual(0, player.life());
    try std.testing.expectEqual(6, player.last_attacker);

    target.setLife(10);
    for (0..10) |frame| {
        sink.apply(target, if (frame == 0) 1 else 2, 2, 10, false);
        ls.tickPoison();
    }
    try std.testing.expectEqual(8, target.life());
    try std.testing.expectEqual(2, target.last_attacker);
    sink.apply(target, 7, 5, 10, true);
    for (0..10) |_| {
        sink.apply(target, 8, 2, 10, true);
        ls.tickPoison();
    }
    try std.testing.expectEqual(3, target.life());
    try std.testing.expectEqual(7, target.last_attacker);
}

test "weapon combat remedies cure, extend duration, expire independently and preserve equipment" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 123, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 0, .outbuf = &.{} };
    defer c.inventory.deinit(gpa);
    defer c.pending.deinit(gpa);
    defer c.belt.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 1, 1, 100));
    const player = ls.units.getPtr(1).?;
    player.set(.poisonresist, 60);
    player.set(.maxstamina, 90);
    ls.poisonSink(gpa).apply(player, 7, 99, 10, false);
    try ls.chilled.put(gpa, 1, 99);
    try ls.frozen.put(gpa, 1, 99);
    for ([_]*const [3]u8{ "yps", "yps", "wms", "vps" }, 1..) |code, id| {
        try c.belt.append(gpa, .{ .guid = @intCast(id), .code = code.* ++ [_]u8{0}, .x = 0, .y = 0, .w = 1, .h = 1 });
        gi.useItem(&c, &ls, @intCast(id));
        try std.testing.expectEqual(0, c.belt.items.len);
    }
    try std.testing.expect(!ls.poison_dots.contains(1) and !ls.frozen.contains(1) and !ls.chilled.contains(1));
    try std.testing.expectEqual(90, player.get(.stamina));
    try std.testing.expectEqual(5000, player.get(.staminarecoverybonus));
    try std.testing.expectEqual(50, player.get(.coldresist));
    try std.testing.expectEqual(10, player.get(.maxcoldresist));
    try std.testing.expectEqual(110, player.get(.poisonresist));
    try std.testing.expectEqual(15, sim.combat.applyDamageComponent(100, .poison, player).applied);
    player.stats.add(.poisonresist, 5);
    for (0..750) |_| c.tickRemedies(player);
    try std.testing.expectEqual(0, player.get(.staminarecoverybonus));
    try std.testing.expectEqual(0, player.get(.coldresist));
    try std.testing.expectEqual(750, c.remedies[0].frames);
    try std.testing.expectEqual(115, player.get(.poisonresist));
    for (0..750) |_| c.tickRemedies(player);
    try std.testing.expectEqual(65, player.get(.poisonresist));
    try std.testing.expectEqual(0, player.get(.maxpoisonresist));
}

test "weapon combat mobile pets follow across levels without duplicate timers or orphan attacks" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(29);
    defer gi.deinit();
    _ = try gi.generateLevel();
    const c = try gi.addClient(-1, "", "");
    const peer = try gi.addClient(-2, "", "");
    const owner = c.player_guid;
    const src = gi.levels.get(29).?;
    const pet = try gi.spawnPet(src, 29, 289, c.x, c.y, owner);
    const guard = try gi.spawnPet(src, 29, 289, c.x, c.y, peer.player_guid);
    const trap = try gi.spawnPet(src, 29, 289, c.x, c.y, owner);
    try src.stationary.put(gpa, trap, 0);
    try src.chilled.put(gpa, pet, 40);
    src.poisonSink(gpa).apply(src.units.getPtr(owner).?, guard, 10, 5, false);
    src.poisonSink(gpa).apply(src.units.getPtr(pet).?, guard, 20, 10, false);
    try src.missiles.append(gpa, .{ .owner_id = pet });
    try src.missiles.append(gpa, .{ .owner_id = guard });
    gi.warpClient(c, 30);
    const dst = gi.levels.get(30).?;
    try std.testing.expect(!src.units.contains(pet) and !src.units.contains(trap));
    try std.testing.expect(!dst.units.contains(trap) and !src.stationary.contains(trap));
    try std.testing.expect(dst.units.contains(pet) and src.units.contains(guard));
    try std.testing.expectEqual(40, dst.chilled.get(pet).?);
    try std.testing.expectEqual(10, dst.poison_dots.get(pet).?.frames);
    try std.testing.expectEqual(5, dst.poison_dots.get(owner).?.frames);
    try std.testing.expectEqual(1, src.missiles.items.len);
    try std.testing.expectEqual(guard, src.missiles.items[0].owner_id);
    gi.warpClient(c, 29);
    var timers: usize = 0;
    for (src.timers.immediate[@backingInt(sim.UnitType.monster)].items) |timer| {
        if (timer.unit_guid == pet) timers += 1;
    }
    try std.testing.expectEqual(2, timers);
    try std.testing.expect(!dst.units.contains(pet) and !dst.ai.contains(pet));
    try peer.known.put(gpa, owner, .{ 0, 0 });
    src.poisonSink(gpa).apply(src.units.getPtr(guard).?, owner, 10, 5, false);
    try dst.missiles.append(gpa, .{ .owner_id = owner });
    gi.removeClient(c);
    try std.testing.expect(!peer.known.contains(owner));
    try std.testing.expect(!src.units.contains(owner) and !src.units.contains(pet));
    try std.testing.expect(!src.poison_dots.contains(guard) and !src.poison_dots.contains(owner));
    try std.testing.expect(src.units.contains(guard) and src.units.contains(peer.player_guid));
    try std.testing.expectEqual(0, dst.missiles.items.len);
}

test "weapon combat snapshots socket poison at launch and combines skill rates only on direct hits" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 1, 1, 100));
    try ls.units.put(gpa, 2, testMonster(2, 4, 1, 1000));
    const u = ls.units.getPtr(1).?;
    const m = ls.units.getPtr(2).?;
    m.set(.damageresist, 100);
    m.set(.poisonresist, 50);
    var bow = StoredItem{ .guid = 20, .code = .{ 's', 'b', 'w', 0 }, .x = 0, .y = 0, .w = 2, .h = 3 };
    bow.drop = .{ .kind = .item, .quality = .normal, .item_code = bow.code, .sockets = 2, .item_level = 50 };
    for (bow.drop.fillers[0..2]) |*f| f.* = Filler.fromDrop(.{ .kind = .item, .quality = .normal, .item_code = .{ 'g', 'p', 'g', 0 } });
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    defer c.equipped.deinit(gpa);
    try c.equipped.put(gpa, 4, bow);
    try std.testing.expect(!gi.hasKnife(&c));
    c.equipped.getPtr(4).?.code = .{ 't', 'k', 'f', 0 };
    try std.testing.expect(gi.hasKnife(&c));
    gi.applyItemMods(u, &bow, true);
    try std.testing.expectEqual(2, u.get(.poison_count));
    try std.testing.expectEqual(286, u.get(.poisonmindam));
    var shot = sim.Missile.launch(.{}, u, m, .{ .params = .{ .always_hit = true } });
    const combined = sim.combat.resolveAttack(u, m, &gi.combat_seed, .{ .always_hit = true, .poison_raw = 100, .poison_frames = 100 });
    try std.testing.expectEqual(229, combined.poison_frames);
    try std.testing.expectEqual(242, combined.poison_total);
    gi.applyWeaponHit(&ls, u, m, .{ .hit = true, .blocked = true, .chance = 100, .ar = 0, .def = 0, .raw_damage = 0, .damage = 0, .poison_total = 15, .poison_frames = 15 }, .{});
    try std.testing.expect(!ls.poison_dots.contains(2));
    gi.applyItemMods(u, &bow, false);
    try std.testing.expectEqual(0, u.get(.poison_count));
    const ctx = GameInstance.HitCtx{ .gi = &gi, .ls = &ls };
    ctx.arrowHit(&shot, m);
    try std.testing.expectEqual(1000, m.life());
    const dot = ls.poison_dots.get(2).?;
    try std.testing.expectEqual(1, dot.owner);
    try std.testing.expectEqual(179, dot.frames);
    try std.testing.expectEqual(99, dot.total);
    for (0..179) |_| ls.tickPoison();
    try std.testing.expectEqual(901, m.life());
    m.set(.poisonresist, 100);
    ctx.arrowHit(&shot, m);
    try std.testing.expect(!ls.poison_dots.contains(2));
}

test "blindness stops ranged pursuit and special attacks without freezing melee" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 1, 1, 1000));
    try ls.units.put(gpa, 2, testMonster(2, 12, 1, 1000));
    try ls.ai.put(gpa, 2, .{});
    const p = ls.units.getPtr(1).?;
    const rat = ls.units.getPtr(2).?;
    rat.class_id = sim.skill.monClassByName(gpa, "quillrat1").?;
    rat.set(.level, 1);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 0, .outbuf = &.{}, .learned = .{} };
    c.learned.?.set(71, 1);
    c.learned.?.set(264, 1);
    p.set(.mana, 500);
    gi.castSkill(&c, &ls, 71, .{ .x = 12, .y = 1 });
    try std.testing.expect(ls.curses.getPtr(2).?.isActive(71));
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(12, rat.x);
    try std.testing.expectEqual(0, ls.missiles.items.len);
    rat.x = 2;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expect(ls.ai.get(2).?.next_attack_tick > gi.tick_count);
    try std.testing.expectEqual(0, ls.missiles.items.len);
    for (0..175) |_| ls.tickCurses();
    try std.testing.expect(!ls.curses.contains(2));
    gi.difficulty = .hell;
    gi.dimVision(&ls, rat, 2);
    gi.dimVision(&ls, rat, 1);
    try std.testing.expectEqual(2, ls.curses.getPtr(2).?.activeLevel(71));
    for (0..56) |_| ls.tickCurses();
    try std.testing.expect(!ls.curses.contains(2));
    rat.quest_unique = true;
    gi.dimVision(&ls, rat, 20);
    try std.testing.expect(!ls.curses.contains(2));
    rat.quest_unique = false;
    rat.class_id = sim.skill.monClassByName(gpa, "mephisto").?;
    gi.dimVision(&ls, rat, 20);
    try std.testing.expect(!ls.curses.contains(2));
    rat.class_id = sim.skill.monClassByName(gpa, "quillrat1").?;
    gi.adjustPassives(p, c.learned.?, 1);
    try std.testing.expectEqual(0, p.get(.item_armor_percent));
    gi.castSkill(&c, &ls, 264, .{ .x = 500, .y = 500 });
    try std.testing.expectEqual(10, p.get(.item_armor_percent));
    try std.testing.expectEqual(0, p.get(.skill_armor_percent));
    try std.testing.expectEqual(-15, rat.get(.skill_armor_percent));
    const mana = p.get(.mana);
    gi.tick_count += 100;
    gi.castSkill(&c, &ls, 264, .{});
    try std.testing.expectEqual(mana, p.get(.mana));
    c.buffs.tick(p, 200);
    for (0..200) |_| ls.tickCurses();
    try std.testing.expectEqual(0, p.get(.item_armor_percent));
    try std.testing.expectEqual(0, rat.get(.skill_armor_percent));
}

test "Fade shortens new monster curses and replaces Burst of Speed" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    const ls = try gi.ensureLevel(2);
    const id = gi.allocGuid();
    const start = try visibleSpotNear(ls, ls.entry_x, ls.entry_y, 0);
    try ls.units.put(gpa, id, testPlayer(id, start.x, start.y, 1000));
    const p = ls.units.getPtr(id).?;
    var c = Client{ .player_guid = id, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    c.learned.?.set(267, 1);
    c.learned.?.set(258, 1);
    p.set(.mana, 500);
    gi.castSkill(&c, ls, 258, .{});
    try std.testing.expect(c.buffs.isActive(258));
    gi.castSkill(&c, ls, 267, .{});
    try std.testing.expect(!c.buffs.isActive(258));
    try std.testing.expectEqual(19, p.get(.fireresist));
    try std.testing.expectEqual(1, p.get(.damageresist));
    try std.testing.expectEqual(47, p.get(.curse_resistance));
    try std.testing.expect(gi.monsterCurse(ls, p, 66, 1));
    try std.testing.expectEqual(-99, p.get(.damageresist));
    try std.testing.expectEqual(0, gi.withoutEquipment(&c, p).get(.damageresist));
    const length = ls.curses.getPtr(id).?.buffs[0].remaining;
    try std.testing.expectEqual(106, length);
    gi.tick_count += 100;
    gi.castSkill(&c, ls, 258, .{});
    try std.testing.expectEqual(0, p.get(.curse_resistance));
    try std.testing.expectEqual(-100, p.get(.damageresist));
    for (0..106) |_| ls.tickCurses();
    try std.testing.expectEqual(0, p.get(.damageresist));
    try std.testing.expect(gi.monsterCurse(ls, p, 66, 1));
    try std.testing.expectEqual(200, ls.curses.getPtr(id).?.buffs[0].remaining);
    ls.cure(id);
    try std.testing.expectEqual(0, p.get(.damageresist));
    try std.testing.expect(!gi.monsterCurse(ls, p, 310, 1));
    p.set(.maxmana, 1000);
    try std.testing.expect(!gi.monsterCurse(ls, p, 309, 1));
    try std.testing.expect(gi.monsterCurse(ls, p, 310, 1));
    const mana = p.get(.mana);
    try std.testing.expect(!GameInstance.spendCastCost(ls, p, mana + 1));
    try std.testing.expectEqual(1000, p.life());
    try std.testing.expect(GameInstance.spendCastCost(ls, p, 20));
    try std.testing.expectEqual(980, p.life());
    try std.testing.expectEqual(mana, p.get(.mana));
    ls.cure(id);
    try std.testing.expect(GameInstance.spendCastCost(ls, p, 20));
    try std.testing.expectEqual(mana - 20, p.get(.mana));
    try std.testing.expectEqual(980, p.life());
    const spot = try visibleSpotNear(ls, p.x, p.y, 0);
    try std.testing.expect(ls.hasLineOfSight(spot.x, spot.y, p.x, p.y));
    var witch = testMonster(9007, spot.x, spot.y, 100);
    witch.class_id = sim.skill.monClassByName(gpa, "succubuswitch1").?;
    const mc = gi.monsterCaster(@intCast(witch.class_id));
    const slot = std.mem.indexOfScalar(u16, mc.ids[0..mc.count], 310) orelse return error.MissingBloodMana;
    try ls.cast_rotation.put(gpa, witch.unit_id, @intCast(slot));
    try std.testing.expect(gi.tryMonsterCast(ls, &witch, p));
    try std.testing.expect(ls.curses.getPtr(id).?.isActive(310));
    const previousMana = p.get(.mana);
    gi.castSkill(&c, ls, 267, .{});
    try std.testing.expectEqual(970, p.life());
    try std.testing.expectEqual(previousMana, p.get(.mana));
}

test "Raven attacks blind, cannot be targeted and expire after a finite number of strikes" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    _ = try gi.ensureWorld();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    try ls.units.put(gpa, 9001, testPlayer(9001, 1, 1, 500));
    try ls.units.put(gpa, 9002, testMonster(9002, 3, 1, 10000));
    ls.units.getPtr(9002).?.class_id = sim.skill.monClassByName(gpa, "zombie1").?;
    ls.units.getPtr(9002).?.set(.level, 1);
    ls.units.getPtr(9001).?.set(.level, 40);
    ls.units.getPtr(9001).?.set(.mana, 500);
    var c = Client{ .player_guid = 9001, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    c.learned.?.set(221, 2);
    c.learned.?.set(227, 1);
    gi.castSkill(&c, &ls, 221, .{ .x = 2, .y = 1 });
    try std.testing.expectEqual(3, ls.units.count());
    var it = ls.units.valueIterator();
    const bird = while (it.next()) |u| {
        if (u.isPet()) break u;
    } else return error.MissingRaven;
    const guid = bird.unit_id;
    try std.testing.expectEqual(40, bird.level());
    try std.testing.expectEqual(12, bird.get(.damagepercent));
    try std.testing.expectEqual(13, bird.raven_attacks.?);
    try std.testing.expect(!sim.select.isMonsterEnemy(bird));
    for (0..13) |_| {
        gi.tick_count += 100;
        gi.aiThinkMonster(&ls, guid);
    }
    try std.testing.expect(ls.units.getPtr(9002).?.life() < 10000);
    try std.testing.expect(ls.curses.getPtr(9002).?.isActive(71));
    try std.testing.expectEqual(0, bird.raven_attacks.?);
    gi.expireSummons(&ls);
    try std.testing.expect(!ls.units.contains(guid) and !ls.ai.contains(guid));
}

test "curse targeting, resistance to replacement, Terror and Taunt" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    for ([_]u16{ 77, 81, 86, 137, 66 }) |id| c.learned.?.set(id, 1);
    try ls.units.put(gpa, 1, testPlayer(1, 1, 10, 500));
    try ls.units.put(gpa, 2, testMonster(2, 15, 10, 500));
    try ls.units.put(gpa, 3, testMonster(3, 16, 10, 500));
    try ls.units.put(gpa, 4, testMonster(4, 26, 10, 500));
    try ls.ai.put(gpa, 2, .{});
    const p = ls.units.getPtr(1).?;
    const a = ls.units.getPtr(2).?;
    const b = ls.units.getPtr(3).?;
    const far = ls.units.getPtr(4).?;
    p.set(.mana, 500);
    a.class_id = sim.skill.monClassByName(gpa, "quillrat1").?;
    a.set(.mindamage, 100);
    a.set(.maxdamage, 100);
    a.set(.tohit, 100);
    gi.castSkill(&c, &ls, 81, .{ .guid = 2 });
    try std.testing.expect(a.attacksBothSides() and b.attacksBothSides() and !far.attacksBothSides());
    try std.testing.expectEqual(b, GameInstance.monsterTarget(&ls, a).?);
    try std.testing.expectEqual(a, GameInstance.monsterTarget(&ls, b).?);
    try std.testing.expectEqual(1, a.attackOwner());
    for (0..100) |_| ls.tickCurses();
    gi.influence(&ls, a, 1, 81, 20);
    for (0..150) |_| ls.tickCurses();
    try std.testing.expect(a.influence == null and b.influence == null);
    try std.testing.expectEqual(p, GameInstance.monsterTarget(&ls, a).?);
    gi.castSkill(&c, &ls, 86, .{ .x = 16, .y = 10 });
    try std.testing.expect(GameInstance.attracted(b) and a.influence == null);
    try std.testing.expectEqual(b, GameInstance.monsterTarget(&ls, a).?);
    gi.castSkill(&c, &ls, 66, .{ .guid = 3 });
    try std.testing.expectEqual(0, b.get(.damageresist));
    try std.testing.expectEqual(-100, a.get(.damageresist));
    try std.testing.expect(GameInstance.attracted(b));
    gi.castSkill(&c, &ls, 137, .{ .guid = 2 });
    try std.testing.expectEqual(137, a.influence.?.skill);
    try std.testing.expectEqual(95, sim.combat.monsterAttackFrom(a).attack_rating);
    try std.testing.expectEqual(95, sim.combat.monsterAttackFrom(a).min_damage);
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(14, a.x);
    try std.testing.expectEqual(0, ls.missiles.items.len);
    gi.tick_count += 100;
    gi.castSkill(&c, &ls, 77, .{ .guid = 2 });
    try std.testing.expectEqual(77, a.influence.?.skill);
    try std.testing.expectEqual(100, sim.combat.monsterAttackFrom(a).min_damage);
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(15, a.x);
    for (0..200) |_| ls.tickCurses();
    try std.testing.expect(a.influence == null and b.influence != null);
    p.x = 14;
    p.set(.level, 10);
    a.set(.level, 12);
    c.learned.?.set(130, 1);
    gi.castSkill(&c, &ls, 130, .{});
    for (0..12) |_| gi.stepMissiles(&ls);
    try std.testing.expect(a.influence == null);
    c.learned.?.set(130, 2);
    gi.castSkill(&c, &ls, 130, .{});
    try std.testing.expect(a.influence == null);
    try std.testing.expectEqual(14, ls.missiles.items[0].vel);
    for (0..2) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(29, a.influence.?.retreat);
    gi.tick_count += 100;
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(16, a.x);
    try std.testing.expectEqual(28, a.influence.?.retreat);
    for (0..99) |_| ls.tickCurses();
    try std.testing.expect(a.influence != null);
    ls.tickCurses();
    try std.testing.expect(a.influence == null);
    p.setLife(0);
    gi.expireSummons(&ls);
    try std.testing.expect(b.influence == null);
}

test "Conversion requires a landed strike and reverses temporary allegiance and scaling" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    c.learned.?.set(116, 20);
    try ls.units.put(gpa, 1, testPlayer(1, 0, 1, 500));
    try ls.units.put(gpa, 2, testMonster(2, 35, 1, 10000));
    try ls.units.put(gpa, 3, testMonster(3, 3, 1, 500));
    const p = ls.units.getPtr(1).?;
    const a = ls.units.getPtr(2).?;
    const b = ls.units.getPtr(3).?;
    p.set(.level, 25);
    p.set(.tohit, 10000);
    p.set(.mana, 1000);
    a.set(.level, 40);
    a.set(.armorclass, 200);
    a.set(.tohit, 500);
    gi.castSkill(&c, &ls, 116, .{ .guid = 2 });
    try std.testing.expectEqual(1000, p.get(.mana));
    a.x = 1;
    for (0..50) |_| {
        gi.tick_count += 50;
        gi.castSkill(&c, &ls, 116, .{ .guid = 2 });
        if (a.conversion != null) break;
    }
    try std.testing.expect(a.conversion != null and a.life() < 10000);
    try std.testing.expectEqual(gi.tick_count + 400, a.conversion.?.until);
    try std.testing.expect(!a.isPet() and !sim.select.isHostileMonster(a) and sim.select.isMonsterEnemy(a));
    try std.testing.expectEqual(b, GameInstance.monsterTarget(&ls, a).?);
    try std.testing.expectEqual(a, GameInstance.monsterTarget(&ls, b).?);
    try std.testing.expect(gi.monsterMelee(&ls, a, b, 10 << 8, false));
    try std.testing.expectEqual(1, b.last_attacker);
    var shot = sim.Missile{ .owner_id = 2, .collide_type = 1, .collide_radius = 1, .x = p.x, .y = p.y, .flight = .{ .attack = .{ .attack_rating = 100, .min_damage = 20, .max_damage = 20, .monster_level = 1 }, .check_accuracy = false } };
    shot.setAllegiance(a, b);
    const ctx = GameInstance.HitCtx{ .gi = &gi, .ls = &ls };
    try std.testing.expect(ctx.target(&shot) == null);
    const hp = a.life();
    a.stats.add(.armorclass, 10);
    gi.tick_count += 400;
    gi.expireSummons(&ls);
    try std.testing.expect(sim.select.isHostileMonster(a));
    try std.testing.expect(ctx.target(&shot) == null);
    shot.x = b.x;
    try std.testing.expectEqual(b, ctx.target(&shot).?);
    b.last_attacker = 0;
    ctx.applyHit(&shot, b);
    try std.testing.expectEqual(1, b.last_attacker);
    try std.testing.expectEqual(470, b.life());
    try std.testing.expectEqual(210, a.get(.armorclass));
    try std.testing.expectEqual(500, a.get(.tohit));
    try std.testing.expectEqual(hp, a.life());
    a.quest_unique = true;
    gi.convertMonster(p, a, 400);
    try std.testing.expect(a.conversion == null);
}

test "Mind Blast hits in radius and separates conversion from stun and cold" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    c.learned.?.set(273, 20);
    try ls.units.put(gpa, 1, testPlayer(1, 1, 1, 500));
    ls.units.getPtr(1).?.set(.mana, 500);
    for (2..22) |i| try ls.units.put(gpa, @intCast(i), testMonster(@intCast(i), 10, 1, 500));
    try ls.units.put(gpa, 22, testMonster(22, 15, 1, 500));
    gi.castSkill(&c, &ls, 273, .{ .guid = 2 });
    var converted: usize = 0;
    for (2..22) |i| {
        const u = ls.units.getPtr(@intCast(i)).?;
        try std.testing.expect(u.life() >= 394 and u.life() <= 404);
        try std.testing.expectEqual(11, u.x);
        if (u.conversion) |fx| {
            converted += 1;
            try std.testing.expect(fx.until >= 150 and fx.until <= 250);
            try std.testing.expectEqual(0, u.stunned_until);
        } else try std.testing.expectEqual(145, u.stunned_until);
    }
    try std.testing.expect(converted > 0 and converted < 20);
    try std.testing.expectEqual(0, ls.frozen.count());
    try std.testing.expectEqual(500, ls.units.getPtr(22).?.life());
}

test "Grim Ward consumes one corpse, catches later arrivals and expires" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    c.learned.?.set(150, 1);
    try ls.units.put(gpa, 1, testPlayer(1, 1, 10, 500));
    try ls.units.put(gpa, 2, testMonster(2, 4, 10, 500));
    try ls.units.put(gpa, 3, testMonster(3, 14, 10, 0));
    const caster = ls.units.getPtr(1).?;
    const enemy = ls.units.getPtr(2).?;
    caster.set(.mana, 500);
    gi.castSkill(&c, &ls, 150, .{ .x = 14, .y = 10 });
    try std.testing.expectEqual(500, caster.get(.mana));
    try ls.corpses.put(gpa, 3, 500);
    gi.castSkill(&c, &ls, 150, .{ .guid = 3 });
    try std.testing.expect(!ls.units.contains(3) and !ls.corpses.contains(3));
    try std.testing.expectEqual(1, ls.wards.items.len);
    try std.testing.expect(enemy.influence == null);
    enemy.x = 13;
    try ls.ai.put(gpa, 2, .{});
    gi.tick_count = 25;
    gi.tickWards(&ls);
    try std.testing.expectEqual(10, enemy.influence.?.retreat);
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(12, enemy.x);
    gi.tick_count = 1000;
    gi.tickWards(&ls);
    try std.testing.expectEqual(0, ls.wards.items.len);
}

test "overlapping Novas cross cells once per cast, respect walls, resistance and range" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var lv = try bareLevel(gpa, 64, 64);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    ls.level_id = 2;
    for (0..64) |y| lv.cells[y * 64 + 25] = pf.Colbit.wall;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    try ls.units.put(gpa, 1, testPlayer(1, 30, 30, 500));
    for ([_]i32{ 32, 42, 42, 20, 54, 38 }, 2..) |x, i| try ls.units.put(gpa, @intCast(i), testMonster(@intCast(i), x, 30, 500));
    ls.units.getPtr(1).?.set(.mana, 500);
    ls.units.getPtr(4).?.set(.lightresist, 50);
    ls.units.getPtr(7).?.owner_id = 1;
    c.learned.?.set(48, 5);
    gi.castSkill(&c, &ls, 48, .{});
    try std.testing.expectEqual(64, ls.missiles.items.len);
    _ = gi.launchWave(&ls, ls.units.getPtr(1).?, null, 48, 5, c.learned.?, 64) orelse return error.NoWave;
    try std.testing.expectEqual(2, ls.waves.items.len);
    for (ls.missiles.items) |*bolt| bolt.elem_cast = .{ .dmg = .{ .etype = .lightning, .e_min = 20, .e_max = 20, .hit_shift = 8 }, .skill_level = 1 };
    gi.stepMissiles(&ls);
    try std.testing.expectEqual(460, ls.units.getPtr(2).?.life());
    try std.testing.expectEqual(500, ls.units.getPtr(3).?.life());
    for (0..12) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(460, ls.units.getPtr(2).?.life());
    try std.testing.expectEqual(460, ls.units.getPtr(3).?.life());
    try std.testing.expectEqual(480, ls.units.getPtr(4).?.life());
    for ([_]u32{ 5, 6, 7 }) |id| try std.testing.expectEqual(500, ls.units.getPtr(id).?.life());
    try std.testing.expectEqual(0, ls.waves.items.len);
    try std.testing.expectEqual(0, ls.missiles.items.len);
}

test "monster Frost Nova radiates from its source and chills on arrival" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 12, 10, 500));
    try ls.units.put(gpa, 2, testMonster(2, 1, 10, 500));
    try ls.units.put(gpa, 3, testMonster(3, 5, 10, 500));
    const mc = sim.skill.resolveMonsterCaster(&gi.skills.?, &.{.{ .name = "Frost Nova", .mode = "SC", .level = 5 }});
    try gi.monster_casters.put(gpa, 0, mc);
    const player = ls.units.getPtr(1).?;
    try std.testing.expect(gi.tryMonsterCast(&ls, ls.units.getPtr(2).?, player));
    try std.testing.expectEqual(64, ls.missiles.items.len);
    gi.stepMissiles(&ls);
    try std.testing.expectEqual(500, player.life());
    try std.testing.expect(!ls.chilled.contains(1));
    for (0..14) |_| gi.stepMissiles(&ls);
    try std.testing.expect(player.life() < 500 and ls.chilled.contains(1));
    try std.testing.expectEqual(2, player.last_attacker);
    try std.testing.expectEqual(500, ls.units.getPtr(3).?.life());
}

test "spell projectiles travel to impact, pierce packs and splash only nearby enemies" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    for ([_]u16{ 36, 39, 45, 47, 49, 55, 84, 93, 67, 38 }) |id| {
        var ls = testLevelState();
        defer ls.deinit(gpa);
        ls.level_id = 2;
        var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
        try ls.units.put(gpa, 1, testPlayer(1, 10, 10, 500));
        try ls.units.put(gpa, 2, testMonster(2, 22, 10, 5000));
        try ls.units.put(gpa, 3, testMonster(3, 22, 13, 5000));
        try ls.units.put(gpa, 4, testMonster(4, 30, 10, 5000));
        try ls.units.put(gpa, 5, testMonster(5, 22, 12, 5000));
        ls.units.getPtr(1).?.set(.mana, 500);
        ls.units.getPtr(5).?.owner_id = 1;
        c.learned.?.set(id, 5);
        gi.castSkill(&c, &ls, id, .{ .guid = 2 });
        errdefer std.debug.print("spell {d}, shots {d}, hp {d}/{d}/{d}\n", .{ id, ls.missiles.items.len, ls.units.getPtr(2).?.life(), ls.units.getPtr(3).?.life(), ls.units.getPtr(4).?.life() });
        try std.testing.expect(ls.missiles.items.len > 0);
        const shot = ls.missiles.items[0];
        try std.testing.expect(shot.flight != null);
        const spread = id == 38 or id == 67;
        if (spread) try std.testing.expect(ls.missiles.items.len > 1 and shot.vx > 0);
        const splash = id == 47 or id == 55;
        const through = id == 49 or id == 84;
        if (splash) try std.testing.expectEqual(4, shot.flight.?.splash);
        gi.stepMissiles(&ls);
        try std.testing.expectEqual(5000, ls.units.getPtr(2).?.life());
        for (0..40) |_| gi.stepMissiles(&ls);
        try std.testing.expect(ls.units.getPtr(2).?.life() < 5000);
        try std.testing.expectEqual(1, ls.units.getPtr(2).?.last_attacker);
        if (!spread) {
            try std.testing.expectEqual(splash, ls.units.getPtr(3).?.life() < 5000);
            try std.testing.expectEqual(through, ls.units.getPtr(4).?.life() < 5000);
        }
        try std.testing.expectEqual(5000, ls.units.getPtr(5).?.life());
        if (id == 39) try std.testing.expect(ls.chilled.contains(2));
        if (id == 45 or id == 55) try std.testing.expect(ls.frozen.contains(2));
        if (id == 55) try std.testing.expect(ls.frozen.contains(3));
    }
}

test "Meteor locks the cast point, impacts once and leaves resisted fractional fire" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var lv = try bareLevel(gpa, 48, 48);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    try ls.units.put(gpa, 1, testPlayer(1, 10, 10, 500));
    for (2..7) |id| try ls.units.put(gpa, @intCast(id), testMonster(@intCast(id), 20, 20, 5000));
    ls.units.getPtr(1).?.set(.mana, 500);
    ls.units.getPtr(4).?.owner_id = 1;
    ls.units.getPtr(5).?.set(.fireresist, 50);
    ls.units.getPtr(6).?.x = 24;
    lv.cells[20 * 48 + 22] = pf.Colbit.wall;
    c.learned.?.set(56, 1);
    gi.castSkill(&c, &ls, 56, .{ .guid = 2 });
    try std.testing.expectEqual(1, ls.missiles.items.len);
    try std.testing.expectEqual(20, ls.missiles.items[0].x);
    ls.units.getPtr(2).?.x = 5;
    c.learned.?.set(56, 20);
    const victim = ls.units.getPtr(3).?;
    const resistant = ls.units.getPtr(5).?;
    for (0..59) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(5000, victim.life());
    gi.stepMissiles(&ls);
    try std.testing.expect(victim.life() >= 4900 and victim.life() <= 4920);
    try std.testing.expect(resistant.life() >= 4950 and resistant.life() <= 4960);
    try std.testing.expectEqual(1, ls.missiles.items.len);
    const fire = ls.missiles.items[0];
    try std.testing.expectEqual(45, fire.range_left);
    const before = victim.life();
    const reduced = resistant.life();
    for (0..45) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(0, ls.missiles.items.len);
    try std.testing.expectEqual((fire.flight.?.pattern.flames * 45) >> 8, before - victim.life());
    try std.testing.expectEqual(((fire.flight.?.pattern.flames >> 1) * 45) >> 8, reduced - resistant.life());
    try std.testing.expectEqual(1, victim.last_attacker);
    for ([_]u32{ 2, 4, 6 }) |id| try std.testing.expectEqual(5000, ls.units.getPtr(id).?.life());
}

test "VampireMeteor targets the original player location and also burns pets" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 1, testPlayer(1, 12, 10, 500));
    try ls.units.put(gpa, 2, testMonster(2, 1, 10, 500));
    try ls.units.put(gpa, 3, testMonster(3, 12, 10, 500));
    try ls.units.put(gpa, 4, testMonster(4, 12, 10, 500));
    const pet = ls.units.getPtr(3).?;
    pet.owner_id = 1;
    const mc = sim.skill.resolveMonsterCaster(&gi.skills.?, &.{.{ .name = "VampireMeteor", .mode = "SC", .level = 1 }});
    try gi.monster_casters.put(gpa, 0, mc);
    const player = ls.units.getPtr(1).?;
    try std.testing.expect(gi.tryMonsterCast(&ls, ls.units.getPtr(2).?, player));
    player.x = 30;
    for (0..59) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(500, pet.life());
    gi.stepMissiles(&ls);
    try std.testing.expect(pet.life() < 500);
    try std.testing.expectEqual(500, player.life());
    player.x = 12;
    for (0..45) |_| gi.stepMissiles(&ls);
    try std.testing.expect(player.life() < 500);
    try std.testing.expectEqual(2, player.last_attacker);
    try std.testing.expectEqual(500, ls.units.getPtr(4).?.life());
}

test "Blizzard drops timed shards inside the storm and stops after 100 frames" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    try ls.units.put(gpa, 1, testPlayer(1, 10, 10, 500));
    try ls.units.put(gpa, 2, testMonster(2, 20, 20, 5000));
    ls.units.getPtr(1).?.set(.mana, 500);
    c.learned.?.set(59, 1);
    gi.tick_count = 7;
    gi.castSkill(&c, &ls, 59, .{ .x = 20, .y = 20 });
    const victim = ls.units.getPtr(2).?;
    var count: usize = 0;
    for (0..110) |frame| {
        gi.tick_count += 1;
        gi.stepMissiles(&ls);
        for (ls.missiles.items) |m| {
            if (m.flight.?.pattern != .shard or m.range_left != 9) continue;
            try std.testing.expectEqual(count * 4, frame);
            try std.testing.expect(sim.select.dist2(m.x, m.y, 20, 20) <= 49);
            if (count == 0) {
                victim.x = m.x;
                victim.y = m.y;
            }
            count += 1;
        }
        if (frame < 9) try std.testing.expectEqual(5000, victim.life());
        if (frame == 9) {
            try std.testing.expect(victim.life() >= 4925 and victim.life() <= 4955);
            try std.testing.expect(ls.chilled.contains(2));
        }
    }
    try std.testing.expectEqual(25, count);
    try std.testing.expectEqual(0, ls.missiles.items.len);
    try std.testing.expectEqual(1, victim.last_attacker);
}

test "Frozen Orb rotates its bolts then releases sixteen shards at expiry or a wall" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    for ([_]bool{ false, true }) |wall| {
        var lv = try bareLevel(gpa, 80, 80);
        defer lv.deinit();
        var ls = testLevelState();
        defer ls.deinit(gpa);
        ls.level = &lv;
        ls.level_id = 2;
        if (wall) for (0..80) |y| {
            lv.cells[y * 80 + 35] = pf.Colbit.wall;
        };
        var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
        try ls.units.put(gpa, 1, testPlayer(1, 30, 40, 500));
        try ls.units.put(gpa, 2, testMonster(2, 53, 40, 5000));
        ls.units.getPtr(1).?.set(.mana, 500);
        c.learned.?.set(64, 1);
        gi.castSkill(&c, &ls, 64, .{ .guid = 2 });
        try std.testing.expectEqual(1, ls.missiles.items.len);
        const victim = ls.units.getPtr(2).?;
        gi.stepMissiles(&ls);
        try std.testing.expectEqual(2, ls.missiles.items.len);
        const first = ls.missiles.items[1];
        gi.stepMissiles(&ls);
        const second = ls.missiles.items[2];
        try std.testing.expect(first.vx != second.vx and first.vy != second.vy);
        try std.testing.expectEqual(5000, victim.life());
        const stop: usize = if (wall) 8 else 30;
        for (2..stop) |_| gi.stepMissiles(&ls);
        const nova = gi.missile_data.?.byName("frozenorbnova").?;
        var total: usize = 0;
        for (ls.missiles.items) |m| {
            if (m.id != nova.id) continue;
            try std.testing.expectEqual(if (wall) @as(i32, 34) else 48, m.x);
            try std.testing.expectEqual(40, m.y);
            total += 1;
        }
        try std.testing.expectEqual(16, total);
        for (0..25) |_| gi.stepMissiles(&ls);
        try std.testing.expectEqual(!wall, victim.life() < 5000);
        try std.testing.expectEqual(0, ls.missiles.items.len);
    }
}

test "Phoenix Strike delays the meteor and its third charge freezes on contact" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    try ls.units.put(gpa, 1, testPlayer(1, 10, 10, 500));
    try ls.units.put(gpa, 2, testMonster(2, 12, 10, 5000));
    try ls.units.put(gpa, 3, testMonster(3, 22, 10, 5000));
    try ls.units.put(gpa, 4, testMonster(4, 12, 20, 5000));
    const center = ls.units.getPtr(2).?;
    const other = ls.units.getPtr(3).?;
    c.learned.?.set(280, 1);
    c.charges[5].count = 1;
    gi.releaseCharges(&c, &ls, center);
    for (0..59) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(5000, center.life());
    gi.stepMissiles(&ls);
    try std.testing.expect(center.life() >= 4960 and center.life() <= 4980);
    const hp = center.life();
    for (0..45) |_| gi.stepMissiles(&ls);
    try std.testing.expect(center.life() < hp);
    try std.testing.expectEqual(5000, other.life());
    c.charges[5].count = 3;
    gi.releaseCharges(&c, &ls, center);
    try std.testing.expectEqual(16, ls.missiles.items.len);
    gi.stepMissiles(&ls);
    try std.testing.expectEqual(5000, other.life());
    for (0..12) |_| gi.stepMissiles(&ls);
    // The first bolt travels east and is spent on the original victim.
    // The perpendicular bolt continues to the enemy on the other axis.
    try std.testing.expect(ls.frozen.contains(2));
    try std.testing.expectEqual(5000, other.life());
    try std.testing.expect(ls.units.getPtr(4).?.life() < 5000 and ls.frozen.contains(4));
}

test "monster storm uses missile damage and HellMeteor observes the fall delay" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    for ([_]bool{ false, true }) |storm| {
        var ls = testLevelState();
        defer ls.deinit(gpa);
        try ls.units.put(gpa, 1, testPlayer(1, 12, 10, 500));
        try ls.units.put(gpa, 2, testMonster(2, 1, 10, 500));
        const mc = sim.skill.resolveMonsterCaster(&gi.skills.?, &.{.{ .name = if (storm) "MonBlizzard" else "HellMeteor", .mode = "SC", .level = 2 }});
        try gi.monster_casters.put(gpa, 0, mc);
        const player = ls.units.getPtr(1).?;
        try std.testing.expect(gi.tryMonsterCast(&ls, ls.units.getPtr(2).?, player));
        try std.testing.expectEqual(1, ls.missiles.items.len);
        if (storm) {
            try std.testing.expectEqual(40, ls.missiles.items[0].range_left);
            gi.stepMissiles(&ls);
            try std.testing.expectEqual(2, ls.missiles.items.len);
            const shard = ls.missiles.items[1];
            try std.testing.expectEqual(225, shard.elem_cast.?.e_len);
            player.x = shard.x;
            player.y = shard.y;
            for (0..8) |_| gi.stepMissiles(&ls);
        } else {
            for (0..224) |_| gi.stepMissiles(&ls);
        }
        try std.testing.expectEqual(500, player.life());
        gi.stepMissiles(&ls);
        try std.testing.expectEqual(2, player.last_attacker);
        if (storm) {
            try std.testing.expect(player.life() >= 473 and player.life() <= 479);
            try std.testing.expect(ls.chilled.contains(1));
        } else try std.testing.expect(player.life() >= 480 and player.life() <= 490);
    }
}

test "weapon combat hire offers match seed, edition, difficulty and price" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    try online.init(std.testing.allocator);
    const ice = online.hireOffer(271, true, 0, 9, 0x0f1e2737).?;
    try std.testing.expectEqual(2, ice.profile);
    try std.testing.expectEqual(285, ice.cost);
    try std.testing.expectEqual(85050, online.hireThreshold(ice.profile, ice.level));
    var seen: [61]bool = @splat(false);
    for ([_]bool{ false, true }) |exp| {
        for ([_]u16{ 271, 338, 359, 561 }) |kind| {
            for (0..3) |diff| {
                for (0..64) |seed| {
                    const offer = online.hireOffer(kind, exp, @intCast(diff), 80, @intCast(seed)).?;
                    try std.testing.expect(online.validProfile(kind, offer.profile));
                    try std.testing.expect((offer.profile <= 30) == exp);
                    try std.testing.expect(offer.cost > 0);
                    const row = online.hireStats(offer.profile, offer.level).?;
                    try std.testing.expect(row.skills[0].rank > 0 and row.skills[1].id != 0);
                    seen[offer.profile] = true;
                }
            }
        }
    }
    for (seen[1..]) |present| try std.testing.expect(present);
}

test "weapon combat hireling specialties affect enemies and living allies" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    try online.init(gpa);
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    try gi.levels.put(gpa, 2, &ls);
    defer _ = gi.levels.remove(2);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{}, .merc_guid = 2, .merc_alive = true, .merc_level = 45, .merc_kind = 271, .merc_profile = 2 };
    defer c.pending.deinit(gpa);
    defer c.known_states.deinit(gpa);
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    try ls.units.put(gpa, 1, testPlayer(1, 9, 10, 200));
    var hire = testMonster(2, 10, 10, 500);
    hire.class_id = 271;
    hire.owner_id = 1;
    hire.set(.level, 45);
    hire.set(.tohit, 9999);
    hire.weapon = .{ .min_damage = 20, .max_damage = 20 };
    try ls.units.put(gpa, 2, hire);
    try ls.units.put(gpa, 3, testMonster(3, 18, 10, 10000));
    try ls.ai.put(gpa, 2, .{});
    const owner = ls.units.getPtr(1).?;
    const merc = ls.units.getPtr(2).?;
    const foe = ls.units.getPtr(3).?;
    foe.set(.level, 1);
    var packets: [128]u8 = undefined;
    var writer = sc.PacketWriter.init(&packets);
    const ice = GameInstance.hireBook(online.hireStats(2, 45).?);
    try std.testing.expect(ice.get(11) > 0 and ice.get(7) == 0);
    try std.testing.expect(gi.useHireSkill(&c, &ls, merc, foe, ice, 8));
    try std.testing.expect(foe.get(.armorclass) < 0);
    gi.diffStates(&c, &ls, &writer, foe);
    try std.testing.expectEqualSlices(u8, &.{ 0xa7, 1, 3, 0, 0, 0, 17 }, writer.bytes());
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(1, ls.missiles.items.len);
    try std.testing.expectEqual(11, ls.missiles.items[0].flight.?.skill);
    for (0..16) |_| gi.stepMissiles(&ls);
    for (0..4) |_| {
        try std.testing.expect(gi.useHireSkill(&c, &ls, merc, foe, ice, 11));
        for (0..16) |_| gi.stepMissiles(&ls);
    }
    try std.testing.expect(ls.chilled.contains(3) and foe.life() < 10000);
    try std.testing.expectEqual(2, foe.last_attacker);
    merc.class_id = 359;
    c.merc_kind = 359;
    for ([_]u8{ 16, 17, 18 }) |profile| {
        c.merc_profile = profile;
        const row = online.hireStats(profile, 45).?;
        const book = GameInstance.hireBook(row);
        const before = foe.life();
        for (row.skills) |a| {
            if (a.id == 0) continue;
            if (!gi.useHireSkill(&c, &ls, merc, foe, book, a.id)) {
                std.debug.print("Iron Wolf failed skill {d}\n", .{a.id});
                return error.MissingHirelingCast;
            }
            for (0..32) |_| gi.stepMissiles(&ls);
        }
        try std.testing.expect(foe.life() < before);
    }
    try std.testing.expect(ls.aura_debuffs.getPtr(2).?.isActive(40));
    merc.class_id = 338;
    c.merc_kind = 338;
    c.merc_profile = 7;
    owner.setLife(50);
    gi.tick_count = 50;
    gi.tickAuras();
    try std.testing.expect(owner.life() > 50);
    c.merc_profile = 11;
    gi.tickAuras();
    try std.testing.expect(foe.get(.velocitypercent) < 0);
    gi.diffStates(&c, &ls, &writer, foe);
    try std.testing.expectEqualSlices(u8, &.{ 0x9f, 67, 3, 0, 0, 0 }, writer.bytes()[7..13]);
    try std.testing.expect(std.mem.readInt(u16, writer.bytes()[13..15], .little) < 100);
    try std.testing.expect(std.mem.indexOf(u8, writer.bytes()[15..], &.{ 0xa7, 1, 3, 0, 0, 0, 44 }) != null);
    c.merc_profile = 12;
    gi.tickAuras();
    try std.testing.expect(owner.get(.damagepercent) > 0 and merc.get(.damagepercent) > 0);
    c.merc_alive = false;
    for (0..3) |_| {
        gi.tickAuras();
        gi.tickBuffs();
    }
    try std.testing.expectEqual(0, owner.get(.damagepercent));
    try std.testing.expectEqual(0, merc.get(.damagepercent));
    c.merc_alive = true;
    c.merc_kind = 561;
    merc.class_id = 561;
    c.merc_profile = 25;
    foe.x = 11;
    const barb = GameInstance.hireBook(online.hireStats(25, 45).?);
    for (0..4) |_| try std.testing.expect(gi.useHireSkill(&c, &ls, merc, foe, barb, 139));
    try std.testing.expect(foe.stunned_until > gi.tick_count);
}

test "party Prayer charges once for nearby pets and Meditation excludes them" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    try online.init(gpa);
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    try gi.levels.put(gpa, 2, &ls);
    defer _ = gi.levels.remove(2);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{}, .active_aura = 99 };
    c.learned.?.set(99, 10);
    c.learned.?.set(120, 10);
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    try ls.units.put(gpa, 1, testPlayer(1, 10, 10, 200));
    for (2..5) |i| {
        const id: u32 = @intCast(i);
        var pet = testMonster(id, if (i == 4) 200 else 11, 10, 200);
        pet.owner_id = 1;
        pet.setLife(50);
        try ls.units.put(gpa, id, pet);
    }
    const caster = ls.units.getPtr(1).?;
    caster.set(.mana, 100);
    const cost = gi.skills.?.byId(99).?.manaCostAt(10);
    try std.testing.expect(cost > 0);
    gi.tick_count = 50;
    gi.tickAuras();
    try std.testing.expectEqual(100 - cost, caster.get(.mana));
    const healed = ls.units.getPtr(2).?.life();
    try std.testing.expect(healed > 50);
    try std.testing.expectEqual(healed, ls.units.getPtr(3).?.life());
    try std.testing.expectEqual(50, ls.units.getPtr(4).?.life());
    caster.set(.mana, 0);
    gi.tick_count = 100;
    gi.tickAuras();
    try std.testing.expectEqual(healed, ls.units.getPtr(2).?.life());
    c.active_aura = 120;
    gi.tick_count = 150;
    gi.tickAuras();
    try std.testing.expect(c.buffs.isActive(120));
    try std.testing.expect(!ls.aura_debuffs.contains(2));
    try std.testing.expectEqual(healed, ls.units.getPtr(2).?.life());
}

test "merchant quotes use rolled defense, socket contents, stack size and staged rounding" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    try online.init(gpa);
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    const tables = &gi.item_tables.?;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 1, .outbuf = &.{}, .learned = .{} };
    var hero = testPlayer(1, 0, 0, 100);
    var si = StoredItem{ .guid = 2, .code = "qui".* ++ [_]u8{0}, .x = 0, .y = 0, .w = 2, .h = 3, .wear = 4, .drop = .{ .kind = .item, .quality = .normal, .item_code = "qui".* ++ [_]u8{0}, .item_level = 1 } };
    const armor = tables.itemRef("qui").?;
    // The low and high defense rolls are 8 and 11. Charsi sells at 960/1024.
    si.item_seed = 2;
    const low = gi.merchantPrices(&c, &hero, 154, &si, armor);
    try std.testing.expectEqual(94, low.purchase);
    try std.testing.expectEqual(50, low.resale);
    try std.testing.expectEqual(2, low.base_repair);
    si.item_seed = 1;
    const high = gi.merchantPrices(&c, &hero, 154, &si, armor);
    try std.testing.expectEqual(131, high.purchase);
    try std.testing.expectEqual(70, high.resale);
    try std.testing.expectEqual(3, high.base_repair);
    si.drop.sockets = 1;
    si.drop.fillers[0] = Filler.fromDrop(.{ .kind = .item, .quality = .normal, .item_code = "r01".* ++ [_]u8{0}, .item_level = 1 });
    const filled = gi.merchantPrices(&c, &hero, 154, &si, armor);
    try std.testing.expectEqual(210, filled.resale);
    try std.testing.expectEqual(10, filled.base_repair);
    si.code = "tsp".* ++ [_]u8{0};
    si.drop = .{ .kind = .item, .quality = .normal, .item_code = si.code, .item_level = 1 };
    si.quantity = 60;
    const stack = gi.merchantPrices(&c, &hero, 154, &si, tables.itemRef("tsp").?);
    try std.testing.expectEqual(2700, stack.purchase);
    try std.testing.expectEqual(1800, stack.resale);
    try std.testing.expectEqual(120, stack.base_repair);
    hero.set(.item_reducedprices, 100);
    try std.testing.expectEqual(10, GameInstance.discountedPrice(&hero, 1000));
    try std.testing.expectEqual(32768, GameInstance.npcScale(66559, 512));
}

test "gambling uses level prices, a full grid of eligible bases and no overlapping offers" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    try online.init(gpa);
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    const tables = &gi.item_tables.?;
    var hero = testPlayer(1, 0, 0, 100);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 1, .outbuf = &.{}, .learned = .{}, .gambling = true };
    defer c.pending.deinit(gpa);
    for ([_]i32{ 1, 5, 34, 58, 75, 90, 99 }, [_]i32{ 736, 736, 8307, 25657, 53559, 84528, 105906 }, [_]i32{ 982, 982, 8757, 19835, 30100, 41024, 48372 }) |lvl, cap, jav| {
        hero.set(.level, lvl);
        try std.testing.expectEqual(cap, GameInstance.gamblePrice(tables, &hero, tables.itemRef("cap").?));
        try std.testing.expectEqual(jav, GameInstance.gamblePrice(tables, &hero, tables.itemRef("jav").?));
        try std.testing.expectEqual(50000, GameInstance.gamblePrice(tables, &hero, tables.itemRef("rin").?));
        try std.testing.expectEqual(63000, GameInstance.gamblePrice(tables, &hero, tables.itemRef("amu").?));
        for ([_]bool{ false, true }) |expansion| {
            c.expansion = expansion;
            c.shop = @splat(0);
            gi.gambleStock(&c, lvl);
            var cells: [10][10]bool = @splat(@splat(false));
            for (c.shop, 0..) |guid, i| {
                if (i >= 14) {
                    try std.testing.expectEqual(0, guid);
                    continue;
                }
                const si = c.stock[i];
                try std.testing.expect(guid != 0 and si.guid == guid);
                const code = si.drop.code();
                if (i == 0) try std.testing.expectEqualStrings("rin", code);
                if (i == 1) try std.testing.expectEqualStrings("amu", code);
                const ref = tables.itemRef(code).?;
                const tbl = tables.itemTable(ref.table);
                try std.testing.expect(expansion or tbl.int(ref.row, "version") < 100);
                const ilvl = si.drop.item_level;
                try std.testing.expect(ilvl >= @max(5, lvl - 5) and ilvl <= @min(99, lvl + 4) and ilvl >= tbl.int(ref.row, "level"));
                for (cells[si.y .. si.y + si.h]) |*row| for (row[si.x .. si.x + si.w]) |*cell| {
                    try std.testing.expect(!cell.*);
                    cell.* = true;
                };
            }
        }
    }
    hero.set(.item_reducedprices, 30);
    try std.testing.expectEqual(35000, GameInstance.gamblePrice(tables, &hero, tables.itemRef("rin").?));
    try std.testing.expectEqual(74135, GameInstance.gamblePrice(tables, &hero, tables.itemRef("cap").?));
}

fn testSetPiece(id: u16, code: *const [3]u8) StoredItem {
    const item_code = code.* ++ [_]u8{0};
    return .{ .guid = id, .code = item_code, .x = 0, .y = 0, .w = 1, .h = 1, .item_seed = 57, .drop = .{ .kind = .item, .quality = .set, .item_code = item_code, .set_id = id, .item_level = 90, .item_seed = 57 } };
}

test "Civerb companion slots and set-wide stats reverse independently" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 1, .outbuf = &.{} };
    defer c.equipped.deinit(gpa);
    var player = sim.Unit.init(.player);
    player.set(.level, 40);
    player.set(.strength, 100);
    try c.equipped.put(gpa, 5, testSetPiece(1, "lrg"));
    gi.refreshEquipmentSkills(&c, &player);
    try std.testing.expectEqual(0, player.get(.maxmana));
    try std.testing.expectEqual(0, player.get(.poisonresist));
    try c.equipped.put(gpa, 4, testSetPiece(3, "gsc"));
    gi.refreshEquipmentSkills(&c, &player);
    const poison = player.get(.poisonresist);
    try std.testing.expect(poison >= 25 and poison <= 26);
    try std.testing.expectEqual(0, player.get(.maxmana));
    try std.testing.expectEqual(40, player.get(.maxdamage));
    try std.testing.expectEqual(15, player.get(.fireresist));
    try c.equipped.put(gpa, 2, testSetPiece(2, "amu"));
    gi.refreshEquipmentSkills(&c, &player);
    gi.refreshEquipmentSkills(&c, &player);
    const mana = player.get(.maxmana);
    try std.testing.expect(mana >= 21 and mana <= 22);
    try std.testing.expectEqual(poison, player.get(.poisonresist));
    try std.testing.expectEqual(115, player.get(.strength));
    try std.testing.expectEqual(15, player.get(.fireresist));
    try std.testing.expectEqual(25, player.get(.lightresist));
    try std.testing.expectEqual(25, player.get(.armorclass));
    _ = c.equipped.remove(4);
    gi.refreshEquipmentSkills(&c, &player);
    try std.testing.expectEqual(mana, player.get(.maxmana));
    try std.testing.expectEqual(0, player.get(.poisonresist));
    try std.testing.expectEqual(100, player.get(.strength));
    try std.testing.expectEqual(0, player.get(.armorclass));
    c.corpse_id = 100;
    gi.refreshEquipmentSkills(&c, &player);
    try std.testing.expectEqual(0, player.get(.maxmana));
    try std.testing.expectEqual(0, player.get(.fireresist));
}

test "duplicate rings need another distinct active piece and merc gear is separate" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 1, .outbuf = &.{} };
    defer c.equipped.deinit(gpa);
    var player = sim.Unit.init(.player);
    var merc = sim.Unit.init(.monster);
    try c.equipped.put(gpa, 6, testSetPiece(30, "rin"));
    try c.equipped.put(gpa, 7, testSetPiece(30, "rin"));
    try c.equipped.put(gpa, 11, testSetPiece(26, "bst"));
    c.merc_gear[1] = testSetPiece(28, "msk");
    c.merc_gear[3] = testSetPiece(27, "chn");
    gi.refreshMercSets(&c, &merc);
    gi.refreshEquipmentSkills(&c, &player);
    try std.testing.expectEqual(0, player.get(.strength));
    try std.testing.expectEqual(5, merc.stats.values[78]);
    try c.equipped.put(gpa, 2, testSetPiece(29, "amu"));
    gi.refreshEquipmentSkills(&c, &player);
    try std.testing.expectEqual(20, player.get(.strength));
    try std.testing.expectEqual(50, player.get(.tohit));
    try std.testing.expectEqual(0, player.stats.values[80]);
    c.merc_gear[1] = null;
    gi.refreshMercSets(&c, &merc);
    try std.testing.expectEqual(0, merc.stats.values[78]);
}

test "scrolls and tomes use their Books.txt row in inventory and on the ground" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    const core = @import("d2-core");
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    try core.itemtypes.install(arena.allocator());
    defer core.itemtypes.uninstall();
    for ([_][]const u8{ "tsc", "isc", "tbk", "ibk" }, [_]u8{ 0, 1, 0, 1 }) |code, row| {
        var it = StoredItem{ .guid = 1, .code = .{ code[0], code[1], code[2], 0 }, .quantity = if (code[1] == 'b') 7 else 1, .x = 0, .y = 0, .w = 1, .h = 1 };
        it.drop.quality = .normal;
        for ([_]u8{ 0, 3 }) |dest| {
            var buf: [239]u8 = @splat(0);
            const n = gi.serializeItem(&buf, &it, dest, 1, 2);
            var r = items.WireBitReader.init(buf[0..n]);
            const got = items.wire.parseV105(&r);
            try std.testing.expectEqualStrings(code, got.codeSlice());
            try std.testing.expectEqual(row, got.file_index);
            if (code[1] == 'b') try std.testing.expectEqual(7, got.quantity);
        }
    }
}

test "set item packets retain sparse tiers, fixed defense, mana and compact IDs" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    const core = @import("d2-core");
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    try core.itemstatcost.install(arena.allocator());
    defer core.itemstatcost.uninstall();
    try core.itemtypes.install(arena.allocator());
    defer core.itemtypes.uninstall();
    for ([_]StoredItem{ testSetPiece(1, "lrg"), testSetPiece(88, "xul") }, [_]u16{ 0, 86 }, [_]u8{ 3, 10 }) |it, id, mask| {
        var buf: [239]u8 = @splat(0);
        const n = gi.serializeItem(&buf, &it, 1, 3, 0);
        var r = items.WireBitReader.init(buf[0..n]);
        const got = items.wire.parseV105(&r);
        try std.testing.expectEqual(id, got.set_id);
        var seen: u8 = 0;
        var mana: i32 = 0;
        var defense: i32 = 0;
        var bonus: i32 = 0;
        for (got.stats[0..got.n_stats]) |st| {
            if (st.list > 0 and st.list <= 5) seen |= @as(u8, 1) << @intCast(st.list - 1);
            if (st.id == 9 and st.list == 1) mana = st.value;
            if (st.id == 31 and st.list == 7) defense = st.value;
            if (st.id == 31 and st.list == 0) bonus = st.value;
        }
        try std.testing.expectEqual(mask, seen);
        if (id == 0) {
            try std.testing.expect(mana == 21 * 256 or mana == 22 * 256);
            try std.testing.expect(defense >= 12 and defense <= 14);
            try std.testing.expectEqual(15, bonus);
        }
    }
}

test "charm pickup, level threshold, base attributes and duplicate protection" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0x13572468, 0, .normal);
    gi.setLevel(8);
    defer gi.deinit();
    _ = try gi.generateLevel();
    try gi.ensureItemTables();
    const c = try gi.addClient(-1, "", "");
    const ls = gi.levels.get(gi.level_id).?;
    const player = ls.units.getPtr(c.player_guid).?;
    const base = player.get(.strength);
    player.set(.level, 69);
    const d = items.Drop{ .kind = .item, .quality = .unique, .unique_id = 383, .item_level = 99, .item_seed = 77, .item_code = .{ 'c', 'm', '1', 0 } };
    var buf: [16]u8 = undefined;
    for (0..2) |i| {
        gi.spawnItemDrop(ls, player.x, player.y + 1, d);
        const id = ls.ground_items.items[ls.ground_items.items.len - 1].guid;
        _ = gi.handleCommand(c, (cs.PickUpItem{ .unit_type = 4, .guid = id }).encode(&buf));
        try std.testing.expectEqual(1, c.inventory.items.len);
        if (i == 0) {
            try std.testing.expectEqual(base, player.get(.strength));
            player.set(.level, 70);
            gi.refreshEquipmentSkills(c, player);
            gi.refreshEquipmentSkills(c, player);
            const bonus = player.get(.strength) - base;
            try std.testing.expect(bonus >= 10 and bonus <= 20);
            const saved = gi.withoutEquipment(c, player);
            try std.testing.expectEqual(base, saved.get(.strength));
            const xp = online.scaleReward(100, player.get(.item_addexperience));
            try std.testing.expect(xp >= 105 and xp <= 110);
        }
    }
    try std.testing.expectEqual(1, ls.ground_items.items.len);
    const charm = c.inventory.orderedRemove(0);
    try c.stash.append(gpa, charm);
    try std.testing.expect(GameInstance.duplicateCharm(c, &d));
    gi.refreshEquipmentSkills(c, player);
    try std.testing.expectEqual(base, player.get(.strength));
    for ("123") |size| {
        for (0..12) |_| {
            var drop = items.Drop{ .kind = .item, .quality = .magic, .item_level = 80, .item_code = .{ 'c', 'm', size, 0 } };
            try std.testing.expect(gi.rollMerchandise(&drop));
            try std.testing.expect(drop.quality == .magic and (drop.prefix_id != 0 or drop.suffix_id != 0));
        }
    }
}

test "equipment trigger events combine matching levels and respect hands, mana and cooldowns" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    try online.init(gpa);
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureItemTables();
    var lv = try bareLevel(gpa, 64, 64);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    ls.level_id = 2;
    try gi.levels.put(gpa, 2, &ls);
    defer _ = gi.levels.remove(2);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{}, .merc_guid = 3, .merc_alive = true };
    defer c.pending.deinit(gpa);
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    try ls.units.put(gpa, 1, testPlayer(1, 10, 10, 500));
    try ls.units.put(gpa, 2, testMonster(2, 12, 10, 5000));
    try ls.units.put(gpa, 3, testMonster(3, 10, 11, 400));
    const player = ls.units.getPtr(1).?;
    const victim = ls.units.getPtr(2).?;
    const merc = ls.units.getPtr(3).?;
    merc.owner_id = 1;
    player.set(.mana, 1);
    c.learned.?.set(48, 1);
    c.next_cast[48] = 999;
    const chances = &c.set_effects.chances;
    chances.merge(.{ .event = .strike, .skill = 48, .rank = 8, .percent = 60, .hand = 5 });
    chances.merge(.{ .event = .strike, .skill = 48, .rank = 8, .percent = 40, .hand = 0 });
    chances.merge(.{ .event = .attack, .skill = 66, .rank = 3, .percent = 100, .hand = 5 });
    var hit = sim.combat.AttackResult{ .hit = false, .chance = 0, .ar = 0, .def = 0, .raw_damage = 0, .damage = 0 };
    gi.applyWeaponHit(&ls, player, victim, hit, .{ .slot = 4 });
    gi.applyWeaponHit(&ls, player, victim, hit, .{ .slot = 5, .ranged = true });
    try std.testing.expectEqual(0, gi.triggered.items.len);
    gi.applyWeaponHit(&ls, player, victim, hit, .{ .slot = 5 });
    try std.testing.expectEqual(1, gi.triggered.items.len);
    hit.hit = true;
    hit.blocked = true;
    gi.applyWeaponHit(&ls, player, victim, hit, .{ .slot = 5, .ranged = true });
    try std.testing.expectEqual(1, gi.triggered.items.len);
    hit.blocked = false;
    gi.applyWeaponHit(&ls, player, victim, hit, .{ .slot = 5, .ranged = true });
    try std.testing.expectEqual(2, gi.triggered.items.len);
    gi.drainTriggers();
    try std.testing.expectEqual(64, ls.missiles.items.len);
    try std.testing.expectEqual(8, ls.missiles.items[0].elem_cast.?.skill_level);
    try std.testing.expectEqual(1, player.get(.mana));
    try std.testing.expectEqual(999, c.next_cast[48]);
    try std.testing.expectEqual(1, c.learned.?.get(48));
    try std.testing.expectEqual(3, ls.curses.getPtr(2).?.activeLevel(66));
    chances.count = 0;
    chances.merge(.{ .event = .struck, .skill = 267, .rank = 4, .percent = 100, .hand = 0 });
    try std.testing.expect(gi.monsterMelee(&ls, victim, player, 1 << 8, false));
    gi.drainTriggers();
    try std.testing.expectEqual(4, c.buffs.activeLevel(267));
    c.merc_sets.chances.merge(.{ .event = .strike, .skill = 87, .rank = 2, .percent = 100, .hand = 0 });
    gi.applyWeaponHit(&ls, merc, victim, hit, .{});
    gi.drainTriggers();
    try std.testing.expectEqual(2, ls.curses.getPtr(2).?.activeLevel(87));
    chances.merge(.{ .event = .level, .skill = 48, .rank = 41, .percent = 100, .hand = 0 });
    gi.levelTrigger(&ls, player);
    gi.drainTriggers();
    try std.testing.expectEqual(128, ls.missiles.items.len);
    try std.testing.expectEqual(41, ls.missiles.items[64].elem_cast.?.skill_level);
    chances.merge(.{ .event = .kill, .skill = 197, .rank = 10, .percent = 100, .hand = 0 });
    hit.damage = victim.life();
    gi.applyWeaponHit(&ls, player, victim, hit, .{});
    gi.sweepDeaths(&ls);
    gi.sweepDeaths(&ls);
    try std.testing.expectEqual(1, gi.triggered.items.len);
    gi.drainTriggers();
    gi.stepMissiles(&ls);
    try std.testing.expect(ls.ground_effects.items.len > 0);
    try std.testing.expect(ls.ground_effects.items[0].physical256 > 0 and ls.ground_effects.items[0].fire256 > 0);
}

test "vendor modifiers use rank instead of trigger chance, remaining charges or packed layers" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    const tables = &gi.item_tables.?;
    const staff = items.Drop{ .quality = .magic, .item_code = .{ 's', 's', 't', 0 } };
    const stat = items.properties.RolledStat;
    for ([_]stat{
        .{ .stat = 204, .layer = 54 * 64 + 1, .value = 33 * 256 + 33 },
        .{ .stat = 204, .layer = 54 * 64 + 1, .value = 33 * 256 },
        .{ .stat = 201, .layer = 54 * 64 + 1, .value = 5 },
        .{ .stat = 97, .layer = 54, .value = 1 },
    }) |rs| {
        const v = GameInstance.merchandiseValue(tables, 168, staff, 1, &.{rs});
        try std.testing.expectEqual(16273, v.purchase);
        try std.testing.expectEqual(16194, v.resale);
    }
    const ring = items.Drop{ .quality = .rare, .item_code = .{ 'r', 'i', 'n', 0 } };
    const twice = GameInstance.merchandiseValue(tables, 1800, ring, 1, &.{ .{ .stat = 34, .value = 1 }, .{ .stat = 34, .value = 1 }, .{ .stat = 34, .value = 20, .list = 1 } });
    try std.testing.expectEqual(2691, twice.purchase);
    const stack = GameInstance.merchandiseValue(tables, 1800, ring, 10, &.{.{ .stat = 34, .value = 2 }});
    try std.testing.expectEqual(1889, stack.resale);
    const large = GameInstance.merchandiseValue(tables, 33000, ring, 1, &.{.{ .stat = 34, .value = 2 }});
    try std.testing.expectEqual(45988, large.purchase);
    const staffmod = GameInstance.merchandiseValue(tables, 168, staff, 1, &.{.{ .stat = 107, .layer = 54, .value = 1 }});
    try std.testing.expectEqual(16273 + 16000 + 10170, staffmod.purchase);
    try std.testing.expectEqual(16194 + 16000 + 2530, staffmod.resale);
}

test "dispatch follows wire types and replacing a path only moves once" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try std.testing.expectEqualSlices(u8, &.{ 3, 0, 1, 2, 4 }, &events.DISPATCH_ORDER);
    try ls.units.put(gpa, 1, testPlayer(1, 10, 10, 100));
    try gi.setPath(&ls, 1, 10, 30);
    _ = ls.targets.remove(1);
    try gi.setPath(&ls, 1, 10, 50);
    try gi.setPath(&ls, 1, 40, 10);
    try std.testing.expectEqual(@as(usize, 1), ls.timers.count());
    gi.dispatchAllTimers(&ls);
    const u = ls.units.getPtr(1).?;
    try std.testing.expectEqual(@as(i32, 10 + MOVE_STEP), u.x);
    try std.testing.expectEqual(@as(i32, 10), u.y);
    for (0..6) |_| gi.dispatchAllTimers(&ls);
    try std.testing.expectEqual(@as(i32, 40), u.x);
    try std.testing.expectEqual(@as(usize, 0), ls.timers.count());
    try std.testing.expect(!ls.targets.contains(1));
}

test "homing projectiles track elapsed flight independently of global frames" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 2, testMonster(2, 14, 25, 100));
    gi.tick_count = 10;
    for (0..7) |i| {
        if (i == 0 or i == 2) try ls.missiles.append(gpa, .{ .guid = @intCast(10 + i), .owner_id = 1, .x = 10, .y = 10, .vx = 1, .vel = 1, .range_left = 50, .homing = true });
        gi.stepMissiles(&ls);
        try std.testing.expectEqual(i >= 4, ls.missiles.items[0].vy > 0);
        if (i >= 2) try std.testing.expectEqual(i >= 6, ls.missiles.items[1].vy > 0);
        gi.tick_count += 1;
    }
}

test "crowded visibility sends each monster walk exactly once in whole packets" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0, 0, .normal);
    defer gi.deinit();
    const ls = try gpa.create(LevelState);
    ls.* = testLevelState();
    try gi.levels.put(gpa, 0, ls);
    const c = try gpa.create(Client);
    c.* = .{ .player_guid = 1, .conn = 1, .level_id = 0, .outbuf = try gpa.alloc(u8, OUT_BUF) };
    try gi.clients.append(gpa, c);
    const total = OUT_BUF / 22 + 10;
    for (0..total) |i| {
        const id: u32 = @intCast(i + 2);
        try ls.units.put(gpa, id, testMonster(id, 11, 10, 100));
        // Commands before timer dispatch can lose the movement flag.
        if (i % 2 == 0) try ls.moved.put(gpa, id, {});
        try c.known.put(gpa, id, .{ 10, 10 });
    }
    const Sink = struct {
        var seen: [total]bool = @splat(false);
        var writes: usize = 0;
        fn write(_: i32, b: []const u8) isize {
            writes += 1;
            std.debug.assert(b.len % 22 == 0);
            for (0..b.len / 22) |i| {
                const packet = b[i * 22 ..];
                std.debug.assert(packet[0] == 0x67 and packet[6] == 11 and packet[10] == 10);
                const index = std.mem.readInt(u32, packet[1..5], .little) - 2;
                std.debug.assert(!seen[index]);
                seen[index] = true;
            }
            return @intCast(b.len);
        }
    };
    gi.updateClients(Sink.write);
    try std.testing.expectEqual(@as(usize, 2), Sink.writes);
    for (Sink.seen) |seen| try std.testing.expect(seen);
    gi.updateClients(Sink.write);
    try std.testing.expectEqual(@as(usize, 2), Sink.writes);
}

test "Hurricane follows its caster, chills in range, refreshes and expires" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    try ls.units.put(gpa, 1, testPlayer(1, 10, 10, 500));
    try ls.units.put(gpa, 2, testMonster(2, 11, 10, 1000));
    try ls.units.put(gpa, 3, testMonster(3, 49, 10, 1000));
    try ls.units.put(gpa, 4, testMonster(4, 50, 10, 1000));
    const caster = ls.units.getPtr(1).?;
    const victim = ls.units.getPtr(3).?;
    caster.set(.mana, 500);
    c.learned.?.set(250, 1);
    c.learned.?.set(235, 2);
    c.learned.?.equipment[235] = 3;
    gi.tick_count = 7;
    gi.castSkill(&c, &ls, 250, .{ .x = 10, .y = 10 });
    try std.testing.expectEqual(470, caster.get(.mana));
    try std.testing.expectEqual(357, c.storms[2].?.end);
    try std.testing.expectEqual(0, ls.ground_effects.items.len);
    caster.x = 40;
    gi.tick_count = 26;
    gi.tickStorms(&c, &ls, caster);
    try std.testing.expectEqual(1000, victim.life());
    gi.tick_count = 27;
    gi.tickStorms(&c, &ls, caster);
    try std.testing.expect(victim.life() >= 950 and victim.life() <= 975);
    try std.testing.expectEqual(77, ls.chilled.get(3).?);
    try std.testing.expectEqual(1, victim.last_attacker);
    try std.testing.expectEqual(1000, ls.units.getPtr(2).?.life());
    try std.testing.expectEqual(1000, ls.units.getPtr(4).?.life());
    gi.tick_count = 42;
    gi.castSkill(&c, &ls, 250, .{});
    try std.testing.expectEqual(62, c.storms[2].?.next);
    const hp = victim.life();
    gi.tick_count = 47;
    gi.tickStorms(&c, &ls, caster);
    try std.testing.expectEqual(hp, victim.life());
    gi.tick_count = 392;
    gi.tickStorms(&c, &ls, caster);
    try std.testing.expect(c.storms[2] == null);
}

test "Thunder Storm cycles eligible enemies on the cast clock and stops on death" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    try ls.units.put(gpa, 1, testPlayer(1, 10, 10, 500));
    for (2..6) |i| try ls.units.put(gpa, @intCast(i), testMonster(@intCast(i), 27, 10, 5000));
    ls.units.getPtr(2).?.owner_id = 1;
    ls.units.getPtr(4).?.x = 28;
    const caster = ls.units.getPtr(1).?;
    caster.set(.mana, 500);
    c.learned.?.set(57, 20);
    c.learned.?.set(42, 10);
    c.learned.?.equipment[42] = 2;
    gi.tick_count = 17;
    gi.castSkill(&c, &ls, 57, .{});
    try std.testing.expectEqual(481, caster.get(.mana));
    const storm = c.storms[0].?;
    try std.testing.expectEqual(41, storm.interval);
    try std.testing.expectEqual(15017, storm.end);
    try std.testing.expectEqual(10, storm.cast.syn_store[0].skill_level);
    for ([_]u32{ 3, 5, 3 }) |id| {
        const victim = ls.units.getPtr(id).?;
        const hp = victim.life();
        gi.tick_count += 40;
        gi.tickStorms(&c, &ls, caster);
        try std.testing.expectEqual(hp, victim.life());
        gi.tick_count += 1;
        gi.tickStorms(&c, &ls, caster);
        try std.testing.expect(victim.life() < hp);
        try std.testing.expectEqual(1, victim.last_attacker);
    }
    try std.testing.expectEqual(5000, ls.units.getPtr(2).?.life());
    try std.testing.expectEqual(5000, ls.units.getPtr(4).?.life());
    caster.setLife(0);
    gi.tickStorms(&c, &ls, caster);
    try std.testing.expect(c.storms[0] == null);
}

test "Armageddon leaves delayed rocks behind and physical damage bypasses fire immunity" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    try ls.units.put(gpa, 1, testPlayer(1, 40, 40, 500));
    try ls.units.put(gpa, 2, testMonster(2, 10, 10, 5000));
    try ls.units.put(gpa, 3, testMonster(3, 10, 10, 5000));
    const caster = ls.units.getPtr(1).?;
    const victim = ls.units.getPtr(2).?;
    const other = ls.units.getPtr(3).?;
    caster.set(.mana, 500);
    c.learned.?.set(249, 20);
    c.learned.?.set(244, 20);
    c.learned.?.set(234, 1);
    c.learned.?.set(250, 1);
    gi.castSkill(&c, &ls, 249, .{});
    gi.castSkill(&c, &ls, 250, .{});
    try std.testing.expectEqual(435, caster.get(.mana));
    try std.testing.expectEqual(300, c.storms[1].?.end);
    try std.testing.expect(c.storms[2] != null);
    gi.tick_count = 5;
    gi.tickStorms(&c, &ls, caster);
    try std.testing.expectEqual(0, ls.missiles.items.len);
    gi.tick_count = 6;
    gi.tickStorms(&c, &ls, caster);
    try std.testing.expectEqual(1, ls.missiles.items.len);
    const rock = ls.missiles.items[0];
    try std.testing.expectEqual(25, rock.range_left);
    try std.testing.expectEqual(1122, rock.dmg_min);
    try std.testing.expectEqual(1246, rock.dmg_max);
    try std.testing.expectEqual(390, rock.elem_cast.?.damage().min);
    try std.testing.expect(@abs(rock.x - 40) <= 8 and @abs(rock.y - 40) <= 8);
    victim.x = rock.x + 4;
    victim.y = rock.y;
    victim.set(.fireresist, 100);
    other.x = rock.x;
    other.y = rock.y;
    caster.x = 100;
    for (0..24) |i| {
        gi.tick_count += 1;
        gi.stepMissiles(&ls);
        gi.tickStorms(&c, &ls, caster);
        if (i == 5) try std.testing.expect(ls.missiles.items[1].x >= 92);
    }
    try std.testing.expectEqual(5000, victim.life());
    gi.tick_count += 1;
    gi.stepMissiles(&ls);
    try std.testing.expect(victim.life() >= 3754 and victim.life() <= 3878);
    try std.testing.expect(other.life() < 3754);
    try std.testing.expectEqual(1, victim.last_attacker);
    const hp = other.life();
    for (0..37) |_| gi.stepMissiles(&ls);
    try std.testing.expect(other.life() < hp);
    const after = other.life();
    gi.stepMissiles(&ls);
    try std.testing.expectEqual(after, other.life());
}

test "weapon wounds keep launch stats, rate and credit across refresh and block regeneration" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try ls.units.put(gpa, 2, testMonster(2, 12, 10, 5000));
    const victim = ls.units.getPtr(2).?;
    victim.set(.hpregen, 256);
    var player = testPlayer(1, 10, 10, 500);
    player.set(.level, 99);
    player.set(.item_openwounds, 100);
    player.set(.item_preventheal, 1);
    const launch = sim.missile.LaunchStats.capture(&player);
    player.set(.item_openwounds, 0);
    player.set(.item_preventheal, 0);
    var hand = player;
    launch.restore(&hand);
    var hit = sim.combat.AttackResult{ .hit = true, .blocked = true, .chance = 100, .ar = 0, .def = 0, .raw_damage = 1, .damage = 1 };
    const costs = GameInstance.StrikeCosts{ .ranged = true, .slot = 5, .launch = &hand };
    gi.applyWeaponHit(&ls, &player, victim, hit, costs);
    try std.testing.expect(victim.wound == null and victim.heal_blocked_until == 0);
    hit.blocked = false;
    gi.applyWeaponHit(&ls, &player, victim, hit, costs);
    try std.testing.expectEqual(3136, victim.wound.?.rate);
    gi.tick_count = 1;
    gi.tickWounds(&ls);
    player.set(.level, 1);
    player.set(.item_openwounds, 100);
    gi.applyWeaponHit(&ls, &player, victim, hit, .{});
    try std.testing.expectEqual(5, victim.wound.?.hand);
    while (gi.tick_count < 201) {
        gi.tick_count += 1;
        gi.tickWounds(&ls);
        gi.statRegen(&ls, victim);
    }
    try std.testing.expect(victim.wound == null);
    try std.testing.expectEqual(4998 - @divTrunc(3136 * 200, 256), victim.life());
    gi.tick_count = 120000;
    gi.statRegen(&ls, victim);
    try std.testing.expectEqual(4999 - @divTrunc(3136 * 200, 256), victim.life());
    victim.class_id = 704;
    victim.quest_unique = true;
    victim.setLife(3);
    gi.applyWeaponHit(&ls, &player, victim, hit, costs);
    try std.testing.expectEqual(1568, victim.wound.?.rate);
    try std.testing.expectEqual(120000, victim.heal_blocked_until);
    gi.tick_count += 1;
    gi.tickWounds(&ls);
    try std.testing.expect(!victim.isAlive() and victim.wound == null);
    try std.testing.expectEqual(1, victim.last_attacker);
    try std.testing.expectEqual(5, victim.killing_hand);
}

test "poison keeps the killing weapon even for a weaker first frame" {
    const gpa = std.testing.allocator;
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var victim = testMonster(2, 12, 10, 6);
    const sink = ls.poisonSink(gpa);
    sink.applyFromHand(&victim, 1, 50, 10, false, 4);
    const dot = ls.poison_dots.getPtr(2).?;
    dot.tick(&victim);
    sink.applyFromHand(&victim, 3, 10, 10, false, 5);
    ls.poison_dots.getPtr(2).?.tick(&victim);
    try std.testing.expectEqual(3, victim.last_attacker);
    try std.testing.expectEqual(5, victim.killing_hand);
    victim.setLife(5);
    ls.poison_dots.getPtr(2).?.tick(&victim);
    try std.testing.expectEqual(1, victim.last_attacker);
    try std.testing.expectEqual(4, victim.killing_hand);
}

test "inactive weapons cannot wound and hirelings cannot prevent healing" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .merc_guid = 3, .merc_alive = true };
    c.set_effects.weapons = .{ true, true };
    c.set_effects.wound[1] = 100;
    c.set_effects.prevent[1] = 1;
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    var player = testPlayer(1, 10, 10, 500);
    player.set(.item_openwounds, 100);
    player.set(.item_preventheal, 1);
    var victim = testMonster(2, 12, 10, 500);
    var merc = testMonster(3, 10, 11, 400);
    merc.owner_id = 1;
    merc.set(.item_openwounds, 100);
    merc.set(.item_preventheal, 1);
    const hit = sim.combat.AttackResult{ .hit = true, .chance = 100, .ar = 0, .def = 0, .raw_damage = 1, .damage = 1, .poison_total = 20, .poison_frames = 10 };
    gi.applyWeaponHit(&ls, &player, &victim, hit, .{});
    try std.testing.expect(victim.wound == null and victim.heal_blocked_until == 0);
    gi.applyWeaponHit(&ls, &merc, &victim, hit, .{});
    try std.testing.expectEqual(3, victim.wound.?.owner);
    try std.testing.expectEqual(0, victim.heal_blocked_until);
    gi.applyWeaponHit(&ls, &player, &victim, hit, .{ .slot = 5 });
    try std.testing.expectEqual(3, victim.wound.?.owner);
    try std.testing.expectEqual(120000, victim.heal_blocked_until);
    try std.testing.expect(ls.poison_dots.contains(2));
}

test "hireling weapon and casting rates, delayed Jab, and Charged Bolt ownership" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    try online.init(gpa);
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{}, .merc_guid = 2, .merc_alive = true, .merc_level = 45, .merc_kind = 338, .merc_profile = 7 };
    defer c.pending.deinit(gpa);
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    try ls.units.put(gpa, 1, testPlayer(1, 12, 10, 200));
    try ls.units.put(gpa, 2, testMonster(2, 10, 10, 500));
    try ls.units.put(gpa, 3, testMonster(3, 11, 10, 100000));
    try ls.ai.put(gpa, 2, .{});
    const owner = ls.units.getPtr(1).?;
    const merc = ls.units.getPtr(2).?;
    const foe = ls.units.getPtr(3).?;
    merc.owner_id = 1;
    merc.class_id = 338;
    merc.set(.level, 45);
    merc.set(.tohit, 9999);
    merc.weapon = .{ .min_damage = 20, .max_damage = 20 };
    foe.set(.level, 1);
    merc.set(.item_fasterattackrate, 120);
    try std.testing.expectEqual(5, gi.hireInterval(&ls, merc, 8, false));
    try std.testing.expectEqual(8, gi.hireInterval(&ls, merc, 8, true));
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(5, ls.ai.get(2).?.next_attack_tick);
    c.jab = null;
    const guard = GameInstance.hireBook(online.hireStats(7, 45).?);
    try std.testing.expect(gi.useHireSkill(&c, &ls, merc, foe, guard, 10));
    const first = foe.life();
    const due = c.jab.?.due;
    try std.testing.expectEqual(4, due);
    gi.tick_count = due - 1;
    gi.dispatchAllTimers(&ls);
    try std.testing.expectEqual(first, foe.life());
    gi.tick_count = due;
    gi.dispatchAllTimers(&ls);
    try std.testing.expect(c.jab == null and foe.life() < first);
    try std.testing.expect(gi.useHireSkill(&c, &ls, merc, foe, guard, 10));
    const last = foe.life();
    foe.x = 30;
    gi.tick_count = c.jab.?.due;
    gi.dispatchAllTimers(&ls);
    try std.testing.expect(c.jab == null and foe.life() == last);

    c.merc_kind = 359;
    merc.class_id = 359;
    c.merc_profile = 18;
    merc.set(.item_fasterattackrate, 0);
    merc.set(.item_fastercastrate, 120);
    try std.testing.expectEqual(8, gi.hireInterval(&ls, merc, 8, false));
    foe.x = 18;
    const wolf = GameInstance.hireBook(online.hireStats(18, 45).?);
    const count = std.math.clamp(gi.skills.?.evalCalc(wolf, 0, 38, wolf.get(38), "calc1"), 1, 24);
    try std.testing.expect(count > 1);
    try std.testing.expect(gi.useHireSkill(&c, &ls, merc, foe, wolf, 38));
    try std.testing.expectEqual(@as(usize, @intCast(count)), ls.missiles.items.len);
    const bolts = ls.missiles.items;
    try std.testing.expect(bolts[0].vy != bolts[bolts.len - 1].vy);
    for (bolts) |bolt| {
        try std.testing.expectEqual(2, bolt.credit());
        try std.testing.expect(!bolt.flight.?.spell_hostile.?);
    }
    for (0..64) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(200, owner.life());
    try std.testing.expect(foe.life() < last);
    try std.testing.expectEqual(2, foe.last_attacker);
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(gi.tick_count + 5, ls.ai.get(2).?.next_attack_tick);

    // The hostile version must use the opposite collision filter.
    for (0..100) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(0, ls.missiles.items.len);
    const enemyLife = foe.life();
    try std.testing.expect(gi.castMonsterSkill(&ls, foe, owner, 38, wolf.get(38), wolf));
    try std.testing.expectEqual(@as(usize, @intCast(count)), ls.missiles.items.len);
    for (ls.missiles.items) |bolt| {
        try std.testing.expectEqual(3, bolt.credit());
        try std.testing.expect(bolt.flight.?.spell_hostile.?);
    }
    for (0..64) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(enemyLife, foe.life());
    try std.testing.expect(owner.life() < 200);
    try std.testing.expectEqual(3, owner.last_attacker);
}

test "death losses use the current level interval and personal wealth only" {
    const gpa = std.testing.allocator;
    try online.init(gpa);
    var gi = GameInstance.init(gpa, 1, 1, 0, .hell);
    defer gi.deinit();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{}, .expansion = true };
    defer c.pending.deinit(gpa);
    var u = testPlayer(1, 30, 40, 100);
    u.set(.level, 98);
    u.set(.gold, 100000);
    c.stash_gold = 900000;
    c.shared_gold[0] = 2500000;
    c.experience = 3500000000;
    gi.playerDeath(&c, &u);
    const loss = (online.threshold(98) - online.threshold(97)) / 10;
    try std.testing.expectEqual(3500000000 - loss, c.experience);
    try std.testing.expectEqual(loss * 3 / 4, c.bodies[0].refund);
    try std.testing.expectEqual(800000, c.stash_gold);
    try std.testing.expectEqual(2500000, c.shared_gold[0]);
    try std.testing.expectEqual(0, u.get(.gold));
    try std.testing.expectEqual(0, c.death_gold[0].id);
    u.x = 50;
    gi.playerDeath(&c, &u);
    try std.testing.expectEqual(3500000000 - 2 * loss, c.experience);
    try std.testing.expectEqual(30, c.bodies[0].x);
    try std.testing.expectEqual(50, c.bodies[1].x);
    try std.testing.expect(c.bodies[1].id != c.bodies[0].id);
    u.set(.level, 99);
    c.experience = online.threshold(98);
    gi.playerDeath(&c, &u);
    try std.testing.expectEqual(online.threshold(98), c.experience);
    try std.testing.expectEqual(0, c.bodies[2].id);
}

test "a nearby pickup supersedes an earlier walk before the next step" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 0, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var c = Client{ .player_guid = gi.allocGuid(), .conn = 1, .level_id = 0, .outbuf = &.{} };
    defer c.pending.deinit(gpa);
    defer c.inventory.deinit(gpa);
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    try ls.units.put(gpa, c.player_guid, testPlayer(c.player_guid, 10, 10, 100));
    gi.spawnGold(&ls, 40, 10, 25);
    gi.spawnItem(&ls, 10, 10, .{ 'c', 'a', 'p', 0 });
    const far = ls.ground_items.items[0].guid;
    const near = ls.ground_items.items[1].guid;
    gi.pickUpItem(&c, &ls, .{ .unit_type = 4, .guid = far });
    try std.testing.expectEqual(far, c.pickup_target);
    try std.testing.expect(ls.targets.contains(c.player_guid));
    gi.pickUpItem(&c, &ls, .{ .unit_type = 4, .guid = near });
    try std.testing.expectEqual(near, c.inventory.items[0].guid);
    try std.testing.expectEqual(0, c.pickup_target);
    gi.dispatchAllTimers(&ls);
    try std.testing.expectEqual(10, ls.units.get(c.player_guid).?.x);
    try std.testing.expectEqual(far, ls.ground_items.items[0].guid);
}

test "Fallen and wounded monsters retreat at melee range or fight when cornered" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    for ([_]sim.monai.Script{ .fallen, .coward }) |script| {
        const cls = firstClassForScript(&gi, script) orelse return error.MissingMonster;
        for (0..4) |walls| {
            gi.tick_count = 0;
            var lv = try bareLevel(gpa, 40, 40);
            defer lv.deinit();
            var ls = testLevelState();
            defer ls.deinit(gpa);
            ls.level = &lv;
            if (walls == 1 or walls == 2) for (0..40) |y| {
                lv.cells[19 + y * 40] = pf.Colbit.wall;
            };
            if (walls == 2) for (0..40) |x| {
                lv.cells[19 * 40 + x] = pf.Colbit.wall;
                lv.cells[21 * 40 + x] = pf.Colbit.wall;
            };
            if (walls == 3) try ls.units.put(gpa, 4, testMonster(4, 19, 20, 100));
            try ls.units.put(gpa, 1, testPlayer(1, 24, 20, 100));
            var m = testMonster(2, 20, 20, 100);
            m.class_id = @intCast(cls);
            if (script == .coward) m.setLife(10);
            try ls.units.put(gpa, 2, m);
            try ls.ai.put(gpa, 2, .{});
            if (script == .fallen) {
                var body = testMonster(3, 26, 20, 100);
                body.setLife(0);
                try ls.units.put(gpa, 3, body);
                try ls.corpses.put(gpa, 3, 500);
            }
            ls.syncOccupancy(gpa);
            const enemy = ls.units.getPtr(2).?;
            gi.aiThinkMonster(&ls, 2);
            const state = ls.ai.get(2).?;
            if (walls == 2) {
                try std.testing.expect(state.next_attack_tick > 0);
                try std.testing.expect(!ls.moved.contains(2));
                continue;
            }
            try std.testing.expectEqual(if (walls == 0) @as(i32, 19) else 20, enemy.x);
            try std.testing.expectEqual(@as(u32, @intFromBool(walls != 0)), @abs(enemy.y - 20));
            try std.testing.expect(ls.moved.contains(2) and state.walk_until > 0);
            const pos = [2]i32{ enemy.x, enemy.y };
            gi.tick_count = state.walk_until - 1;
            gi.aiThinkMonster(&ls, 2);
            try std.testing.expectEqual(pos, [2]i32{ enemy.x, enemy.y });
        }
    }
}

test "weapon combat armor wear disables defense and block until a paid repair" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    try online.init(gpa);
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    const core = @import("d2-core");
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    try core.itemstatcost.install(arena.allocator());
    defer core.itemstatcost.uninstall();
    try core.itemtypes.install(arena.allocator());
    defer core.itemtypes.uninstall();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 1;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 1, .active_npc = 2, .outbuf = &.{} };
    defer c.equipped.deinit(gpa);
    defer c.pending.deinit(gpa);
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    try ls.units.put(gpa, 1, testPlayer(1, 10, 10, 100));
    var smith = testMonster(2, 10, 11, 100);
    smith.class_id = 154;
    try ls.units.put(gpa, 2, smith);
    try ls.npcs.put(gpa, 2, {});
    const player = ls.units.getPtr(1).?;
    const code = "buc".* ++ [_]u8{0};
    try c.equipped.put(gpa, 5, .{ .guid = 3, .code = code, .x = 0, .y = 0, .w = 2, .h = 2, .wear = 11, .drop = .{ .kind = .item, .quality = .normal, .item_code = code, .item_level = 1 } });
    const shield = c.equipped.getPtr(5).?;
    gi.applyItemMods(player, shield, true);
    const defense = player.get(.armorclass);
    try std.testing.expect(defense > 0 and gi.blockFactor(player) != null);
    gi.wearArmor(&c, player);
    try std.testing.expectEqual(12, shield.wear);
    try std.testing.expectEqual(0, player.get(.armorclass));
    try std.testing.expectEqual(0, gi.withoutEquipment(&c, player).get(.armorclass));
    try std.testing.expect(gi.blockFactor(player) == null);
    const n = c.pending.items.len;
    var r = items.WireBitReader.init(c.pending.items[13..]);
    const got = items.wire.parseV105(&r);
    try std.testing.expect(got.flags & items.wire.flag.BROKEN != 0);
    for (got.stats[0..got.n_stats]) |st| {
        if (st.id == 72 and st.value == 0) break;
    } else return error.MissingZeroDurability;
    gi.wearArmor(&c, player);
    try std.testing.expectEqual(n, c.pending.items.len);
    try std.testing.expect(!gi.repairGear(&c, &ls, player, 2, 3));
    try std.testing.expectEqual(12, shield.wear);
    player.set(.gold, 10000);
    try std.testing.expect(gi.repairGear(&c, &ls, player, 2, 3));
    try std.testing.expectEqual(0, shield.wear);
    try std.testing.expectEqual(defense, player.get(.armorclass));
    try std.testing.expect(gi.blockFactor(player) != null);
    try std.testing.expect(!gi.repairGear(&c, &ls, player, 2, 3));
    try std.testing.expectEqual(defense, player.get(.armorclass));
}

test "weapon combat ethereal self-repair stops at breakage" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 1, .outbuf = &.{} };
    defer c.equipped.deinit(gpa);
    defer c.pending.deinit(gpa);
    var player = testPlayer(1, 0, 0, 100);
    const code = "qui".* ++ [_]u8{0};
    const suffix = gi.item_tables.?.magic_suffix.findByStr("Name", "of Self-Repair") orelse return error.MissingSuffix;
    try c.equipped.put(gpa, 3, .{ .guid = 2, .code = code, .x = 0, .y = 0, .w = 2, .h = 3, .wear = 1, .drop = .{ .kind = .item, .quality = .magic, .item_code = code, .item_level = 15, .suffix_id = @intCast(suffix + 1), .ethereal = true } });
    const chest = c.equipped.getPtr(3).?;
    gi.applyItemMods(&player, chest, true);
    gi.refreshEquipmentSkills(&c, &player);
    try std.testing.expectEqual(10, gi.durabilityLeft(chest).?);
    try std.testing.expectEqual(3, c.set_effects.repair_rate[3]);
    for (0..833) |_| gi.repairGearOverTime(&c);
    try std.testing.expectEqual(1, chest.wear);
    gi.repairGearOverTime(&c);
    try std.testing.expectEqual(0, chest.wear);
    for (0..11) |_| gi.wearArmor(&c, &player);
    for (0..900) |_| gi.repairGearOverTime(&c);
    try std.testing.expectEqual(11, chest.wear);
    try std.testing.expectEqual(0, player.get(.armorclass));
}

test "weapon combat armor wear excludes weapons, swapped gear and Zod" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureItemTables();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 1, .outbuf = &.{} };
    defer c.equipped.deinit(gpa);
    defer c.pending.deinit(gpa);
    var player = testPlayer(1, 0, 0, 100);
    const slots = [_]u8{ 1, 3, 4, 5, 8, 9, 10, 12 };
    for (slots, [_]*const [3]u8{ "cap", "qui", "axe", "buc", "lbl", "lbt", "lgl", "buc" }) |slot, base| {
        const code = base.* ++ [_]u8{0};
        var it = StoredItem{ .guid = slot + 10, .code = code, .x = 0, .y = 0, .w = 2, .h = 2, .drop = .{ .kind = .item, .quality = .normal, .item_code = code, .item_level = 1 } };
        if (slot == 1) {
            it.drop.sockets = 1;
            it.drop.fillers[0] = Filler.fromDrop(.{ .kind = .item, .quality = .normal, .item_code = "r33".* ++ [_]u8{0}, .item_level = 69 });
        }
        try c.equipped.put(gpa, slot, it);
        if (slot <= 10) gi.applyItemMods(&player, &it, true);
    }
    const capacity = gi.beltCapacity(&c);
    // Wear out all five eligible pieces. Once broken, no further
    // durability update should be produced for any slot.
    for (0..68) |_| gi.wearArmor(&c, &player);
    const n = c.pending.items.len;
    gi.wearArmor(&c, &player);
    try std.testing.expectEqual(n, c.pending.items.len);
    for (slots, [_]u8{ 0, 20, 0, 12, 12, 12, 12, 0 }) |slot, expected| {
        try std.testing.expectEqual(expected, c.equipped.get(slot).?.wear);
    }
    try std.testing.expectEqual(capacity, gi.beltCapacity(&c));
}

test "weapon combat melee wear follows the striking hand through breakage" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureItemTables();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 0, .outbuf = &.{}, .learned = .{} };
    defer c.equipped.deinit(gpa);
    defer c.pending.deinit(gpa);
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    var player = testPlayer(1, 0, 0, 100);
    var enemy = testMonster(2, 1, 0, 10000);
    for ([_]u8{ 4, 5 }, [_]*const [3]u8{ "axe", "dgr" }, [_]u8{ 23, 15 }) |slot, base, wear| {
        const code = base.* ++ [_]u8{0};
        try c.equipped.put(gpa, slot, .{ .guid = slot, .code = code, .x = 0, .y = 0, .w = 1, .h = 2, .wear = wear, .drop = .{ .kind = .item, .quality = .normal, .item_code = code, .item_level = 1 } });
    }
    gi.refreshEquipmentSkills(&c, &player);
    try std.testing.expect(gi.validPair(&c, 133));
    const first = c.equipped.getPtr(4).?;
    const second = c.equipped.getPtr(5).?;
    var hit = sim.combat.AttackResult{ .hit = true, .chance = 100, .ar = 0, .def = 0, .raw_damage = 1, .damage = 1 };
    // Exercise every possible wear roll without depending on the attack RNG.
    var rolls = sim.Seed.fromValue(93);
    var tested: [100]bool = @splat(false);
    for (0..2000) |_| {
        gi.combat_seed = rolls;
        const roll = rolls.pick(100);
        if (tested[roll]) continue;
        tested[roll] = true;
        gi.applyWeaponHit(&ls, &player, &enemy, hit, .{ .slot = 5 });
        try std.testing.expectEqual(if (roll < 4) @as(u8, 16) else 15, second.wear);
        try std.testing.expectEqual(23, first.wear);
        second.wear = 15;
        gi.refreshEquipmentSkills(&c, &player);
    }
    try std.testing.expect(std.mem.allEqual(bool, &tested, true));
    for (0..100) |_| {
        hit.hit = false;
        gi.applyWeaponHit(&ls, &player, &enemy, hit, .{});
        hit.hit = true;
        hit.blocked = true;
        gi.applyWeaponHit(&ls, &player, &enemy, hit, .{});
        hit.blocked = false;
        gi.applyWeaponHit(&ls, &player, &enemy, hit, .{ .ranged = true });
        for ([_]u16{ 1, 255, 270, 275 }) |id| gi.applyWeaponHit(&ls, &player, &enemy, hit, .{ .skill = id });
    }
    try std.testing.expectEqual(23, first.wear);
    gi.beginStrikes(&c, &ls, &player, &enemy, 133, 0, 2);
    try std.testing.expect(c.sequence != null);
    for (0..500) |_| {
        gi.applyWeaponHit(&ls, &player, &enemy, hit, .{});
        if (gi.brokenGear(first)) break;
    }
    try std.testing.expectEqual(24, first.wear);
    try std.testing.expectEqual(15, second.wear);
    try std.testing.expect(!gi.validPair(&c, 133) and gi.hasKnife(&c) and c.sequence == null);
    try std.testing.expectEqual(gi.handWeapon(&c, 0, true), player.weapon);
    for (0..500) |_| {
        gi.applyWeaponHit(&ls, &player, &enemy, hit, .{});
        if (gi.brokenGear(second)) break;
    }
    try std.testing.expectEqual(16, second.wear);
    try std.testing.expect(!gi.hasKnife(&c));
    try std.testing.expectEqual(1, player.weapon.min_damage);
    try std.testing.expectEqual(2, player.weapon.max_damage);
}

test "weapon combat Impale wears a spear but consumes a whole javelin" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureItemTables();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 0, .outbuf = &.{}, .learned = .{} };
    defer c.equipped.deinit(gpa);
    defer c.pending.deinit(gpa);
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    var player = testPlayer(1, 0, 0, 100);
    const suffix = gi.item_tables.?.magic_suffix.findByStr("Name", "of Self-Repair") orelse return error.MissingSuffix;
    for ([_]*const [3]u8{ "spr", "jav" }, [_]bool{ false, true }) |base, stack| {
        const code = base.* ++ [_]u8{0};
        try c.equipped.put(gpa, 4, .{ .guid = 4, .code = code, .quantity = if (stack) 10 else 1, .x = 0, .y = 0, .w = 1, .h = 4, .drop = .{ .kind = .item, .quality = .magic, .item_code = code, .item_level = 25, .suffix_id = if (stack) 0 else @intCast(suffix + 1) } });
        const it = c.equipped.getPtr(4).?;
        gi.refreshEquipmentSkills(&c, &player);
        // Param6 - dm34 gives 46% at rank 1 and 25% at rank 20.
        for ([_]i16{ 1, 20 }, [_]u32{ 46, 25 }) |rank, chance| {
            c.learned.?.set(19, rank);
            var rolls = sim.Seed.fromValue(95);
            for (0..256) |_| {
                gi.combat_seed = rolls;
                const lost = rolls.pick(100) < chance;
                gi.wearMelee(&player, 4, 19);
                try std.testing.expectEqual(@as(u8, @intFromBool(lost and !stack)), it.wear);
                try std.testing.expectEqual(if (stack) @as(i32, 10) - @as(i32, @intFromBool(lost)) else 1, it.quantity);
                it.wear = 0;
                it.quantity = if (stack) 10 else 1;
            }
        }
        if (!stack) {
            it.wear = 1;
            for (0..833) |_| gi.repairGearOverTime(&c);
            try std.testing.expectEqual(1, it.wear);
            gi.repairGearOverTime(&c);
            try std.testing.expectEqual(0, it.wear);
        }
    }
}

test "weapon combat Smite requires a working shield and bypasses weapon rolls" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureItemTables();
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{} };
    defer c.equipped.deinit(gpa);
    defer c.pending.deinit(gpa);
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 2;
    try ls.units.put(gpa, 1, testPlayer(1, 1, 1, 500));
    try ls.units.put(gpa, 2, testMonster(2, 2, 1, 10000));
    const u = ls.units.getPtr(1).?;
    const m = ls.units.getPtr(2).?;
    u.set(.level, 50);
    u.set(.mana, 500);
    u.set(.maxmana, 500);
    u.set(.strength, 85);
    u.set(.mindamage, 500);
    u.set(.maxdamage, 600);
    u.set(.firemindam, 100);
    u.set(.firemaxdam, 100);
    u.set(.item_deadlystrike, 100);
    u.set(.item_normaldamage, 4);
    m.set(.armorclass, 100000);
    m.set(.level, 99);
    m.class_id = 5;
    c.learned.?.set(97, 1);
    c.learned.?.set(117, 1);
    for ([_]?StoredItem{ null, testSetPiece(3, "dgr"), testSetPiece(3, "cap"), testSetPiece(3, "buc") }) |it| {
        if (it) |item| {
            try c.equipped.put(gpa, 5, item);
            c.equipped.getPtr(5).?.wear = if (item.code[0] == 'b') 12 else 0;
        }
        gi.castSkill(&c, &ls, 97, .{ .guid = 2 });
        gi.castSkill(&c, &ls, 117, .{});
        try std.testing.expectEqual(500, u.get(.mana));
        try std.testing.expectEqual(10000, m.life());
        try std.testing.expect(!c.buffs.isActive(117));
    }
    try c.equipped.put(gpa, 5, testSetPiece(4, "pae"));
    gi.castSkill(&c, &ls, 97, .{ .guid = 2 });
    try std.testing.expectEqual(498, u.get(.mana));
    try std.testing.expectEqual(9900, m.life());
    try std.testing.expectEqual(3, m.x);
    try std.testing.expectEqual(gi.tick_count + 15, m.stunned_until);
    gi.castSkill(&c, &ls, 117, .{});
    try std.testing.expect(c.buffs.isActive(117));
    try std.testing.expectEqual(25, u.get(.skill_armor_percent));
    m.set(.damageresist, 50);
    for (0..20) |_| {
        m.x = 2;
        const before = m.life();
        gi.castSkill(&c, &ls, 97, .{ .guid = 2 });
        try std.testing.expect(before - m.life() >= 53 and before - m.life() <= 56);
    }
    c.buffs.tick(u, 750);
    try std.testing.expectEqual(0, u.get(.skill_armor_percent));
    try std.testing.expect(!c.buffs.isActive(117));
    m.x = 2;
    m.set(.damageresist, 100);
    const immune = m.life();
    gi.castSkill(&c, &ls, 97, .{ .guid = 2 });
    try std.testing.expectEqual(immune, m.life());
}

test "Fallen Shaman retreats up close and approaches outside bolt range" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    const reach = gi.aip(58, 5);
    try std.testing.expectEqual(15, reach);
    for ([_]i32{ 3, reach }) |distance| {
        var lv = try bareLevel(gpa, 48, 48);
        defer lv.deinit();
        var ls = testLevelState();
        defer ls.deinit(gpa);
        ls.level = &lv;
        try ls.units.put(gpa, 1, testPlayer(1, 20 + distance, 20, 100));
        var m = testMonster(2, 20, 20, 100);
        m.class_id = 58;
        try ls.units.put(gpa, 2, m);
        try ls.ai.put(gpa, 2, .{});
        ls.syncOccupancy(gpa);
        gi.aiThinkMonster(&ls, 2);
        const x = ls.units.getPtr(2).?.x;
        try std.testing.expect(if (distance == 3) x < 20 else x > 20);
        try std.testing.expectEqual(0, ls.missiles.items.len);
    }
}

test "hostile resurrection grants kill credit and rolls treasure only on first death" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    try online.init(gpa);
    try gi.ensureItemTables();
    gi.world = try drlg.World.init(gpa, 1, .normal);
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 3;
    var credits: u32 = 0;
    gi.event_ctx = &credits;
    gi.on_monster_death = struct {
        fn count(ctx: ?*anyopaque, _: u16, _: i32, _: i32, _: i32, _: i32, _: u32, _: bool, _: u64) void {
            const total: *u32 = @ptrCast(@alignCast(ctx.?));
            total.* += 1;
        }
    }.count;
    var m = testMonster(3, 3, 0, 100);
    m.class_id = 19;
    m.setLife(0);
    try ls.units.put(gpa, 3, m);
    gi.next_guid = 4;
    const initial = gi.drop_seed;
    gi.sweepDeaths(&ls);
    try std.testing.expectEqual(1, credits);
    try std.testing.expect(!std.meta.eql(initial, gi.drop_seed));
    for (0..2) |_| {
        const id = gi.next_guid;
        try std.testing.expect(gi.reviveNearbyCorpse(&ls, 2, 0, 0, 3, 20, 100, true));
        const seed = gi.drop_seed;
        ls.units.getPtr(id).?.setLife(0);
        gi.sweepDeaths(&ls);
        try std.testing.expect(ls.corpses.contains(id));
        try std.testing.expectEqual(1, credits);
        try std.testing.expectEqualDeep(seed, gi.drop_seed);
    }
}

test "Fallen Shaman respects walls and waits between resurrection attempts" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    gi.world = try drlg.World.init(gpa, 1, .normal);
    gi.next_guid = 10;
    var lv = try bareLevel(gpa, 48, 48);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    ls.level_id = 3;
    var caster = testMonster(2, 20, 20, 100);
    caster.class_id = 58;
    try ls.units.put(gpa, 2, caster);
    try ls.ai.put(gpa, 2, .{});
    for (3..7) |i| {
        const id: u32 = @intCast(i);
        var body = testMonster(id, 20 + @as(i32, @intCast(i)), 20, 100);
        body.class_id = 19;
        if (id == 3) body.owner_id = 1;
        if (id == 4) body.quest_unique = true;
        body.setLife(0);
        try ls.units.put(gpa, id, body);
        try ls.corpses.put(gpa, id, 500);
    }
    try std.testing.expect(gi.revivalTarget(&ls, 2, 20, 20, 24, false) == null);
    const wall = 22 + 20 * 48;
    lv.cells[wall] = pf.Colbit.wall;
    try std.testing.expect(gi.revivalTarget(&ls, 2, 20, 20, 24, true) == null);
    lv.cells[wall] = 0;
    try std.testing.expectEqual(5, gi.revivalTarget(&ls, 2, 20, 20, 24, true).?);
    while (gi.tick_count < 1500) : (gi.tick_count += 1) {
        gi.aiThinkMonster(&ls, 2);
        if (!ls.corpses.contains(5)) break;
    }
    try std.testing.expect(!ls.corpses.contains(5));
    const deadline = ls.ai.getPtr(2).?.next_attack_tick;
    try std.testing.expectEqual(gi.tick_count + 15, deadline);
    const seed = gi.combat_seed;
    gi.tick_count += 1;
    while (gi.tick_count < deadline) : (gi.tick_count += 1) gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqualDeep(seed, gi.combat_seed);
    try std.testing.expect(ls.corpses.contains(6));
}

test "Greater Mummy raises a lesser undead instead of a closer demon or mummy" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    gi.world = try drlg.World.init(gpa, 1, .normal);
    gi.next_guid = 10;
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level_id = 47;
    var caster = testMonster(2, 0, 0, 100);
    caster.class_id = 101;
    try ls.units.put(gpa, 2, caster);
    try ls.ai.put(gpa, 2, .{});
    for ([_]u32{ 19, 101, 1 }, 3..) |cls, i| {
        const id: u32 = @intCast(i);
        var body = testMonster(id, @intCast(i), 0, 100);
        body.class_id = cls;
        body.setLife(0);
        try ls.units.put(gpa, id, body);
        try ls.corpses.put(gpa, id, 500);
    }
    while (gi.tick_count < 150) : (gi.tick_count += 1) {
        gi.aiThinkMonster(&ls, 2);
        if (!ls.corpses.contains(5)) break;
    }
    try std.testing.expect(!ls.corpses.contains(5));
    try std.testing.expect(ls.corpses.contains(3) and ls.corpses.contains(4));
    try std.testing.expect(ls.units.getPtr(10).?.raised_by_monster);
    try std.testing.expectEqual(1, ls.units.getPtr(10).?.class_id);
    try std.testing.expectEqual(gi.tick_count + 15, ls.ai.getPtr(2).?.next_attack_tick);
}

test "stationary attackers fire past a blocked target at a visible enemy" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureMonCombat();
    try gi.ensureSkillTables();
    for ([_]bool{ false, true }) |friendly| {
        var lv = try bareLevel(gpa, 48, 48);
        defer lv.deinit();
        var ls = testLevelState();
        defer ls.deinit(gpa);
        ls.level = &lv;
        var turret = testMonster(2, 20, 20, 100);
        if (friendly) {
            turret.owner_id = 1;
            try ls.stationary.put(gpa, 2, 500);
            try gi.monster_casters.put(gpa, 0, sim.skill.resolveMonsterCaster(&gi.skills.?, &.{.{ .name = "Fire Bolt", .mode = "SC", .level = 1 }}));
            try ls.units.put(gpa, 1, testPlayer(1, 18, 20, 100));
        } else {
            turret.class_id = sim.skill.monClassByName(gpa, "trap-firebolt") orelse return error.MissingTrap;
        }
        try ls.units.put(gpa, 2, turret);
        try ls.ai.put(gpa, 2, .{});
        try ls.units.put(gpa, 3, if (friendly) testMonster(3, 26, 20, 100) else testPlayer(3, 26, 20, 100));
        try ls.units.put(gpa, 4, if (friendly) testMonster(4, 20, 30, 100) else testPlayer(4, 20, 30, 100));
        lv.cells[23 + 20 * 48] = pf.Colbit.wall;
        gi.aiThinkMonster(&ls, 2);
        gi.aiThinkMonster(&ls, 2);
        try std.testing.expectEqual(1, ls.missiles.items.len);
        for (0..24) |_| gi.stepMissiles(&ls);
        try std.testing.expectEqual(100, ls.units.getPtr(3).?.life());
        try std.testing.expect(ls.units.getPtr(4).?.life() < 100);
        try std.testing.expectEqual(20, ls.units.getPtr(2).?.x);
        try std.testing.expectEqual(20, ls.units.getPtr(2).?.y);
    }
}

test "Fallen Shaman retargets a blocked or failed bolt to a distinct visible enemy" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureMonCombat();
    try gi.ensureSkillTables();
    var viewer = Client{ .player_guid = 1, .conn = 1, .level_id = 0, .outbuf = &.{} };
    defer viewer.known.deinit(gpa);
    defer viewer.pending.deinit(gpa);
    try gi.clients.append(gpa, &viewer);
    defer gi.clients.clearRetainingCapacity();
    try viewer.known.put(gpa, 1, .{ 27, 20 });
    try viewer.known.put(gpa, 2, .{ 20, 20 });
    try viewer.known.put(gpa, 3, .{ 20, 30 });
    for (0..5) |scenario| {
        var lv = try bareLevel(gpa, 48, 48);
        defer lv.deinit();
        var ls = testLevelState();
        defer ls.deinit(gpa);
        ls.level = &lv;
        var shaman = testMonster(2, 20, 20, 100);
        shaman.class_id = 58;
        try ls.units.put(gpa, 2, shaman);
        try ls.ai.put(gpa, 2, .{});
        try ls.units.put(gpa, 1, testPlayer(1, 27, 20, 100));
        try ls.units.put(gpa, 3, testPlayer(3, 20, if (scenario == 3) 35 else 30, 100));
        if (scenario == 0) lv.cells[23 + 20 * 48] = pf.Colbit.wall;
        if (scenario == 4) ls.units.getPtr(3).?.setLife(0);
        // Seed 5 misses the primary bolt roll (73) and passes the retry (5).
        gi.combat_seed = sim.Seed.fromValue(if (scenario == 0 or scenario == 2) 1 else 5);
        viewer.pending.clearRetainingCapacity();
        gi.aiThinkMonster(&ls, 2);
        if (scenario >= 3) {
            try std.testing.expectEqual(0, viewer.pending.items.len);
            continue;
        }
        try std.testing.expectEqual(16, viewer.pending.items.len);
        try std.testing.expectEqual(0x6c, viewer.pending.items[0]);
        try std.testing.expectEqual(@as(u32, if (scenario == 2) 1 else 3), std.mem.readInt(u32, viewer.pending.items[7..11], .little));
        try std.testing.expectEqual(15, ls.ai.getPtr(2).?.next_attack_tick);
    }
}

test "normal monster packs honor group and party bounds without duplicating presets" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureMonCombat();
    gi.world = try drlg.World.init(gpa, 1, .normal);
    var sizes: [16]usize = undefined;
    for (0..2) |pass| {
        for (0..sizes.len) |index| {
            var lv = try bareLevel(gpa, 48, 48);
            defer lv.deinit();
            var ls = testLevelState();
            defer ls.deinit(gpa);
            ls.level = &lv;
            ls.level_id = 3;
            for (0..48) |y| lv.cells[19 + y * 48] = pf.Colbit.wall;
            const id = gi.spawnHostileMonster(&ls, 3, 58, 20, 20);
            var spawn = drlg.Spawn{ .class_id = 58, .x = 20, .y = 20, .count = 1, .unique = true };
            spawn.preset = true;
            gi.populatePack(&ls, spawn, id, index);
            spawn.unique = false;
            gi.populatePack(&ls, spawn, id, index);
            try std.testing.expectEqual(1, ls.units.count());
            spawn.preset = false;
            gi.populatePack(&ls, spawn, id, index);
            const members = ls.units.count() - 1;
            try std.testing.expect(members >= 2 and members <= 6);
            if (pass == 0) sizes[index] = members else try std.testing.expectEqual(sizes[index], members);
            var occupied: [48 * 48]bool = @splat(false);
            var it = ls.units.valueIterator();
            while (it.next()) |u| {
                try std.testing.expect(u.x >= 20 and ls.ai.contains(u.unit_id));
                if (u.unit_id != id) try std.testing.expectEqual(19, u.class_id);
                const cell: usize = @intCast(u.x + u.y * 48);
                try std.testing.expect(!occupied[cell]);
                occupied[cell] = true;
            }
        }
    }
    try std.testing.expect(std.mem.min(usize, &sizes) < std.mem.max(usize, &sizes));
}

test "normal group count includes its leader and respects blocked cells" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureMonCombat();
    gi.world = try drlg.World.init(gpa, 1, .normal);
    for ([_]bool{ false, true }) |blocked| {
        var lv = try bareLevel(gpa, 48, 48);
        defer lv.deinit();
        var ls = testLevelState();
        defer ls.deinit(gpa);
        ls.level = &lv;
        ls.level_id = 3;
        const id = gi.spawnHostileMonster(&ls, 3, 9, 20, 20);
        if (blocked) {
            @memset(lv.cells, pf.Colbit.wall);
            lv.cells[20 + 20 * 48] = 0;
        }
        gi.populatePack(&ls, .{ .class_id = 9, .x = 20, .y = 20, .count = 3, .unique = false }, id, 0);
        const count = ls.units.count();
        if (blocked) {
            try std.testing.expectEqual(1, count);
        } else {
            try std.testing.expect(count >= 3 and count <= 4);
        }
    }
}

test "Cube portal prefers open ground outside melee and retains a crowded exit" {
    const gpa = std.testing.allocator;
    var lv = try bareLevel(gpa, 48, 48);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    ls.entry_x = 20;
    ls.entry_y = 20;
    try ls.units.put(gpa, 2, testMonster(2, 21, 20, 100));
    const at = GameInstance.cubeArrival(&ls).?;
    try std.testing.expect(sim.select.dist2(at.x, at.y, 21, 20) > AI_CONFIG.melee_range * AI_CONFIG.melee_range);
    @memset(lv.cells, pf.Colbit.wall);
    lv.cells[20 + 20 * 48] = 0;
    lv.cells[21 + 20 * 48] = 0;
    const fallback = GameInstance.cubeArrival(&ls).?;
    try std.testing.expectEqual(20, fallback.x);
    try std.testing.expectEqual(20, fallback.y);
}

test "random elite packs contain a unique with followers or a company of champions" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureMonCombat();
    gi.world = try drlg.World.init(gpa, 1, .normal);
    var saw_unique = false;
    var saw_champions = false;
    for (0..32) |index| {
        var lv = try bareLevel(gpa, 48, 48);
        defer lv.deinit();
        var ls = testLevelState();
        defer ls.deinit(gpa);
        ls.level = &lv;
        ls.level_id = 3;
        const id = gi.spawnHostileMonster(&ls, 3, 9, 20, 20);
        ls.units.getPtr(id).?.quest_unique = true;
        const spawn = drlg.Spawn{ .class_id = 9, .x = 20, .y = 20, .count = 1, .unique = true };
        gi.populatePack(&ls, spawn, id, index);
        const count = ls.units.count();
        try std.testing.expect(count >= 2);
        var elites: usize = 0;
        var it = ls.units.valueIterator();
        while (it.next()) |u| {
            try std.testing.expect(u.isAlive() and ls.ai.contains(u.unit_id));
            try std.testing.expectEqual(9, u.class_id);
            if (u.quest_unique) elites += 1;
        }
        if (elites == 1) {
            saw_unique = true;
            try std.testing.expect(ls.units.getPtr(id).?.unique_mods[0] != 0);
            try std.testing.expect(count >= 4 and count <= 7);
        } else {
            saw_champions = true;
            try std.testing.expect(count <= 4);
            try std.testing.expectEqual(count, elites);
        }
    }
    try std.testing.expect(saw_unique and saw_champions);
}

test "pack rank uses base life defense and XP but elevated attack level" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    try online.init(gpa);
    for ([_]drlg.Difficulty{ .normal, .nightmare, .hell }, 0..) |diff, d| {
        var gi = GameInstance.init(gpa, 1, 1, 0, diff);
        defer gi.deinit();
        try gi.ensureMonCombat();
        gi.world = try drlg.World.init(gpa, 1, diff);
        const ordinary = gi.buildMonsterUnit(2, 9, 20, 20, 3, false);
        const xp = gi.killExperience(&ordinary);
        try std.testing.expect(xp > 0);
        const Case = struct { rank: sim.Unit.PackRank, life: [3]i32, level: i32, xp: u64 };
        for ([_]Case{
            .{ .rank = .unique, .life = .{ 400, 300, 200 }, .level = 3, .xp = 5 },
            .{ .rank = .minion, .life = .{ 200, 175, 150 }, .level = 3, .xp = 5 },
            .{ .rank = .champion, .life = .{ 300, 250, 200 }, .level = 2, .xp = 3 },
            .{ .rank = .possessed, .life = .{ 600, 500, 400 }, .level = 2, .xp = 3 },
        }) |case| {
            var mob = ordinary;
            gi.promoteMonster(&mob, case.rank);
            gi.promoteMonster(&mob, case.rank);
            try std.testing.expectEqual(sim.combat.applyPercent(ordinary.life(), case.life[d], 100), mob.life());
            try std.testing.expectEqual(mob.get(.maxhp), mob.life());
            try std.testing.expectEqual(ordinary.level() + case.level, mob.level());
            try std.testing.expectEqual(ordinary.get(.armorclass), mob.get(.armorclass));
            try std.testing.expectEqual(xp * case.xp, gi.killExperience(&mob));
            try std.testing.expectEqual(case.rank != .minion, mob.quest_unique);
            if (case.rank.isChampion()) {
                try std.testing.expectEqual(online.championDamage[d], mob.get(.damagepercent) - ordinary.get(.damagepercent));
            }
        }
        var fanatic = ordinary;
        gi.promoteMonster(&fanatic, .fanatic);
        try std.testing.expectEqual(sim.combat.applyPercent(ordinary.get(.armorclass), 30, 100), fanatic.get(.armorclass));
        var ghost = ordinary;
        gi.promoteMonster(&ghost, .ghostly);
        try std.testing.expectEqual(80, ghost.get(.damageresist));
        var berserker = ordinary;
        gi.promoteMonster(&berserker, .berserker);
        try std.testing.expectEqual(ordinary.level() + 3, berserker.level());
        try std.testing.expectEqual(xp * 5, gi.killExperience(&berserker));
        const champ = online.treasureClass(3, 9, d, .champion);
        try std.testing.expect(std.mem.indexOf(u8, champ, "Champ") != null);
        try std.testing.expect(!std.mem.eql(u8, champ, online.treasureClass(3, 9, d, .unique)));
        try std.testing.expect(!std.mem.eql(u8, champ, online.treasureClass(3, 9, d, .normal)));
    }
}

test "Energy Shield uses cast rank and hard Telekinesis points before resistance" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    try gi.levels.put(gpa, 2, &ls);
    defer _ = gi.levels.remove(2);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{}, .expansion = true };
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    try ls.units.put(gpa, 1, testPlayer(1, 5, 5, 1000));
    const u = ls.units.getPtr(1).?;
    u.set(.maxmana, 1000);
    u.set(.mana, 1000);
    c.learned.?.set(58, 20);
    c.learned.?.equipment[43] = 5;
    gi.castSkill(&c, &ls, 58, .{});
    const first = u.energy_shield orelse return error.NoShield;
    try std.testing.expectEqual(75, first.percent);
    try std.testing.expectEqual(32, first.cost16);
    try std.testing.expectEqual(32100, first.frames);
    u.set(.fireresist, 60);
    try std.testing.expectEqual(10, gi.monsterElements(&ls, u, 2, .fire, 100, 0, 0, false).damage);
    try std.testing.expectEqual(845, u.get(.mana));
    try std.testing.expectEqual(100, sim.combat.incomingDamage(100, .poison, u));
    try std.testing.expectEqual(845, u.get(.mana));
    c.learned.?.set(43, 20);
    gi.castSkill(&c, &ls, 58, .{});
    try std.testing.expectEqual(12, u.energy_shield.?.cost16);
    var m = testMonster(2, 6, 5, 1000);
    for (0..4) |_| try std.testing.expect(gi.monsterMelee(&ls, &m, u, 100 << 8, false));
    try std.testing.expectEqual(900, u.life());
    try std.testing.expectEqual(615, u.get(.mana));
    for (0..4) |_| try std.testing.expect(gi.monsterMelee(&ls, &m, u, 1 << 8, false));
    try std.testing.expectEqual(899, u.life());
    try std.testing.expectEqual(613, u.get(.mana));
    u.setLife(900);
    c.learned.?.equipment[58] = 25;
    gi.castSkill(&c, &ls, 58, .{});
    try std.testing.expectEqual(95, u.energy_shield.?.percent);
    u.set(.mana, 60);
    try std.testing.expect(gi.monsterMelee(&ls, &m, u, 100 << 8, false));
    try std.testing.expectEqual(880, u.life());
    try std.testing.expectEqual(0, u.get(.mana));
    try std.testing.expect(u.energy_shield == null);
    u.set(.mana, 100);
    gi.castSkill(&c, &ls, 58, .{});
    u.energy_shield.?.frames = 1;
    gi.tickBuffs();
    try std.testing.expect(u.energy_shield == null);
    gi.castSkill(&c, &ls, 58, .{});
    try std.testing.expect(u.energy_shield != null);
    u.setLife(0);
    try std.testing.expect(u.energy_shield == null);
}

test "unique bonuses roll without replacement, transfer selectively and respect immunity order" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    try online.init(gpa);
    try std.testing.expectEqualSlices(u8, &.{ 9, 23, 17, 6, 27 }, &online.waveMods);
    const Mod = GameInstance.Mod;
    var seen: [43]bool = @splat(false);
    for ([_]drlg.Difficulty{ .normal, .nightmare, .hell }, 0..) |diff, d| {
        var gi = GameInstance.init(gpa, 1, 1, 0, diff);
        defer gi.deinit();
        var seed = sim.Seed.fromValue(135);
        for (0..256) |_| {
            const mods = gi.uniqueRoll(&seed, 9, &.{ .velocity = 6, .can_multishot = true, .can_teleport = true }, 0);
            for (mods, 0..) |id, i| {
                try std.testing.expectEqual(i <= d, id != 0);
                if (id == 0) continue;
                try std.testing.expect(std.mem.indexOfScalar(u8, mods[0..i], id) == null);
                if (d == 0) try std.testing.expect(id != Mod.resistant);
                seen[id] = true;
            }
            const fixed = gi.uniqueRoll(&seed, 78, &.{}, Mod.fire);
            try std.testing.expectEqual(Mod.fire, fixed[0]);
            for (fixed) |id| try std.testing.expect(id != Mod.lightning and id != Mod.fast and id != Mod.teleport and id != Mod.multishot);
        }
        var leader = testMonster(2, 1, 1, 500);
        leader.pack_rank = .unique;
        var minion = leader;
        minion.pack_rank = .minion;
        const mods = [3]u8{ Mod.strong, Mod.fast, Mod.fire };
        for (0..2) |_| {
            gi.applyUniqueMods(&leader, mods, 9);
            gi.applyUniqueMods(&minion, mods, 9);
        }
        try std.testing.expectEqual(([_]i32{ 135, 112, 99 })[d], leader.get(.damagepercent));
        try std.testing.expectEqual(([_]i32{ 67, 56, 49 })[d], minion.get(.damagepercent));
        try std.testing.expectEqual(([_]i32{ 45, 37, 33 })[d], minion.get(.item_tohit_percent));
        try std.testing.expectEqual(100, minion.get(.velocitypercent));
        try std.testing.expectEqual(75, leader.get(.fireresist));
        try std.testing.expectEqual(0, minion.get(.fireresist));
        try std.testing.expectEqual(d != 0, minion.unique_mods[2] == Mod.fire);
        var tough = testMonster(3, 1, 1, 500);
        tough.pack_rank = .unique;
        tough.set(.armorclass, 90);
        for ([_]sim.Stat{ .coldresist, .fireresist, .lightresist, .damageresist }) |stat| tough.set(stat, 50);
        gi.applyUniqueMods(&tough, .{ Mod.spectral, Mod.resistant, Mod.stone }, 9);
        try std.testing.expectEqual(110, tough.get(.coldresist));
        try std.testing.expectEqual(110, tough.get(.fireresist));
        try std.testing.expectEqual(70, tough.get(.lightresist));
        try std.testing.expectEqual(50, tough.get(.damageresist));
        try std.testing.expectEqual(180, tough.get(.armorclass));
    }
    for ([_]u8{ 5, 6, 7, 8, 9, 17, 18, 25, 26, 27, 28, 29 }) |id| try std.testing.expect(seen[id]);
}

test "unique attacks apply mana burn, curse, and persistent projectile bonuses" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .hell);
    defer gi.deinit();
    try gi.ensureMonCombat();
    try gi.ensureSkillTables();
    var lv = try bareLevel(gpa, 64, 64);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{}, .learned = .{}, .expansion = true };
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    var monster = testMonster(2, 5, 20, 2000);
    monster.class_id = sim.skill.monClassByName(gpa, "trap-firebolt") orelse return error.MissingTrap;
    monster.set(.level, 80);
    monster.pack_rank = .unique;
    monster.setLife(100);
    try ls.units.put(gpa, 2, monster);
    try ls.units.put(gpa, 1, testPlayer(1, 18, 20, 10000));
    const player = ls.units.getPtr(1).?;
    const source = ls.units.getPtr(2).?;
    player.set(.maxmana, 1000);
    player.set(.mana, 1000);
    const Mod = GameInstance.Mod;
    source.unique_mods = .{ Mod.mana, Mod.cursed, Mod.cold };
    const dm = gi.mon_combat.?.lvlRow(80).?.dm[2];
    const lo = @divTrunc(dm * 66, 100);
    try std.testing.expect(gi.monsterMelee(&ls, source, player, 0, true));
    const lost = 1000 - player.get(.mana);
    try std.testing.expect(lost >= lo * 2 and lost <= dm * 2);
    try std.testing.expectEqual(100 + lost, source.life());
    try std.testing.expect(10000 - player.life() >= lo * 2 and 10000 - player.life() <= dm * 2);
    try std.testing.expectEqual(gi.tick_count + 500, ls.chilled.get(1).?);
    for (0..20) |_| gi.curseOnHit(&ls, player, gi.rollBonuses(source));
    try std.testing.expectEqual(17, ls.curses.getPtr(1).?.activeLevel(66));
    source.unique_mods = .{ Mod.lightning, Mod.fire, Mod.mana };
    try std.testing.expect(gi.fireBasicShot(&ls, source, player));
    const flight = &ls.missiles.items[0].flight.?;
    flight.attack.?.max_damage = 0;
    flight.elem_damage = 0;
    flight.attack.?.critical = 0;
    flight.check_accuracy = false;
    const expected = flight.bonuses[0].amount + flight.bonuses[1].amount;
    try std.testing.expect(expected >= lo * 2);
    const burn = flight.bonuses[2].mana;
    const life = player.life();
    const mana = player.get(.mana);
    _ = ls.units.remove(2);
    for (0..20) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(life - expected, player.life());
    try std.testing.expectEqual(mana - burn * 2, player.get(.mana));
}

test "monster velocity and strike rates change once per viewer and recover after chill" {
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 2, .outbuf = &.{} };
    defer c.known_states.deinit(gpa);
    var m = testMonster(2, 1, 1, 100);
    m.pack_rank = .unique;
    gi.applyUniqueMods(&m, .{ GameInstance.Mod.fast, 0, 0 }, 9);
    var bytes: [128]u8 = undefined;
    var pw = sc.PacketWriter.init(&bytes);
    gi.diffStates(&c, &ls, &pw, &m);
    gi.diffStates(&c, &ls, &pw, &m);
    try std.testing.expectEqualSlices(u8, &.{ 0x9f, 67, 2, 0, 0, 0, 200, 0 }, pw.bytes());
    try ls.chilled.put(gpa, 2, 1);
    gi.diffStates(&c, &ls, &pw, &m);
    try std.testing.expectEqualSlices(u8, &.{ 0x9f, 67, 2, 0, 0, 0, 150, 0, 0x9f, 68, 2, 0, 0, 0, 50, 0 }, pw.bytes()[8..24]);
    gi.tick_count = 1;
    gi.diffStates(&c, &ls, &pw, &m);
    try std.testing.expectEqualSlices(u8, &.{ 0x9f, 67, 2, 0, 0, 0, 200, 0, 0x9f, 68, 2, 0, 0, 0, 100, 0 }, pw.bytes()[31..47]);
    try std.testing.expectEqual(0xa9, pw.bytes()[47]);
}

test "Multiple Shots filters classes and missiles and sends a single ranged action" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureSkillTables();
    try gi.ensureMonCombat();
    const tables = &gi.mon_combat.?;
    for ([_][]const u8{ "quillrat1", "fallenshaman1", "vampire1", "skeleton1" }, 0..) |name, i| {
        const id = sim.skill.monClassByName(gpa, name) orelse return error.MissingMonster;
        try std.testing.expectEqual(i < 2, tables.combat(@intCast(id)).?.can_multishot);
    }
    var lv = try bareLevel(gpa, 48, 48);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 0, .outbuf = &.{} };
    defer c.known.deinit(gpa);
    defer c.pending.deinit(gpa);
    try gi.clients.append(gpa, &c);
    defer gi.clients.clearRetainingCapacity();
    try c.known.put(gpa, 1, .{ 25, 20 });
    try c.known.put(gpa, 2, .{ 5, 20 });
    var rat = testMonster(2, 5, 20, 200);
    rat.class_id = 63;
    rat.set(.level, 5);
    rat.pack_rank = .unique;
    rat.unique_mods[0] = GameInstance.Mod.multishot;
    try ls.units.put(gpa, 2, rat);
    try ls.ai.put(gpa, 2, .{});
    try ls.units.put(gpa, 1, testPlayer(1, 25, 20, 1000));
    gi.aiThinkMonster(&ls, 2);
    try std.testing.expectEqual(16, c.pending.items.len);
    try std.testing.expectEqual(0x6c, c.pending.items[0]);
    try std.testing.expectEqual(3, ls.missiles.items.len);
    const shots = ls.missiles.items;
    try std.testing.expectEqual(0, shots[0].vy);
    try std.testing.expect(shots[1].vy < 0 and shots[2].vy == -shots[1].vy);
    for (shots, 0..) |*shot, i| {
        for (shots[0..i]) |earlier| try std.testing.expect(earlier.guid != shot.guid);
        try std.testing.expectEqual(2, shot.owner_id);
        try std.testing.expectEqual(7, shot.id);
        shot.flight.?.check_accuracy = false;
        shot.flight.?.attack.?.min_damage = 10;
        shot.flight.?.attack.?.max_damage = 10;
        shot.flight.?.attack.?.critical = 0;
    }
    // Both side shots have independent flight and collision. A wall
    // intercepts just the upper one after the archer has fired.
    try ls.units.put(gpa, 3, testPlayer(3, 25, 16, 1000));
    try ls.units.put(gpa, 4, testPlayer(4, 25, 24, 1000));
    for (15..19) |y| lv.cells[18 + y * 48] = pf.Colbit.wall;
    for (0..45) |_| gi.stepMissiles(&ls);
    try std.testing.expectEqual(990, ls.units.getPtr(1).?.life());
    try std.testing.expectEqual(1000, ls.units.getPtr(3).?.life());
    try std.testing.expectEqual(990, ls.units.getPtr(4).?.life());
    try std.testing.expectEqual(0, ls.missiles.items.len);
    const source = ls.units.getPtr(2).?;
    const player = ls.units.getPtr(1).?;
    const blocked = gi.missile_data.?.byName("lightunique").?;
    try std.testing.expect(blocked.no_multishot);
    try std.testing.expect(gi.appendVolley(&ls, source, blocked, sim.Missile.launch(blocked, source, player, .{})));
    try std.testing.expectEqual(1, ls.missiles.items.len);
    ls.missiles.clearRetainingCapacity();
    source.class_id = 58;
    try std.testing.expect(gi.tryMonsterCast(&ls, source, player));
    try std.testing.expectEqual(3, ls.missiles.items.len);
    for (ls.missiles.items) |shot| try std.testing.expect(shot.elem_cast != null);
    source.pack_rank = .minion;
    ls.missiles.clearRetainingCapacity();
    try std.testing.expect(gi.tryMonsterCast(&ls, source, player));
    try std.testing.expectEqual(1, ls.missiles.items.len);
}

test "Teleportation checks low life, range, blocked landings and short reposition packets" {
    if (std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") == null) return error.SkipZigTest;
    const gpa = std.testing.allocator;
    var gi = GameInstance.init(gpa, 1, 1, 0, .normal);
    defer gi.deinit();
    try gi.ensureMonCombat();
    const suicide = sim.skill.monClassByName(gpa, "suicideminion1") orelse return error.MissingMonster;
    try std.testing.expect(!gi.mon_combat.?.combat(@intCast(suicide)).?.can_teleport);
    var lv = try bareLevel(gpa, 48, 48);
    defer lv.deinit();
    var ls = testLevelState();
    defer ls.deinit(gpa);
    ls.level = &lv;
    var c = Client{ .player_guid = 1, .conn = 1, .level_id = 0, .outbuf = &.{} };
    defer c.known.deinit(gpa);
    defer c.known_states.deinit(gpa);
    try c.known.put(gpa, 1, .{ 23, 20 });
    try c.known.put(gpa, 2, .{ 20, 20 });
    try ls.units.put(gpa, 1, testPlayer(1, 23, 20, 100));
    try ls.units.put(gpa, 2, testMonster(2, 20, 20, 100));
    try ls.ai.put(gpa, 2, .{});
    const m = ls.units.getPtr(2).?;
    const player = ls.units.getPtr(1).?;
    c.last_hp = player.life();
    c.last_mana = player.get(.mana);
    c.last_stamina = player.get(.stamina);
    const state = ls.ai.getPtr(2).?;
    m.class_id = 0;
    m.pack_rank = .unique;
    m.unique_mods[0] = GameInstance.Mod.teleport;
    m.setLife(30);
    try std.testing.expect(!gi.tryUniqueEscape(&ls, m, player, state));
    try std.testing.expectEqual(0, state.next_escape_check);
    m.setLife(29);
    @memset(lv.cells, pf.Colbit.monster);
    for (0..12) |_| {
        gi.tick_count += 25;
        try std.testing.expect(!gi.tryUniqueEscape(&ls, m, player, state));
    }
    try std.testing.expectEqual(29, m.life());
    @memset(lv.cells, 0);
    m.heal_blocked_until = 10000;
    for (0..32) |_| {
        gi.tick_count += 25;
        if (gi.tryUniqueEscape(&ls, m, player, state)) break;
    }
    try std.testing.expectEqual(gi.tick_count, state.last_teleport.?);
    try std.testing.expectEqual(29, m.life());
    try std.testing.expect(sim.select.dist2(m.x, m.y, player.x, player.y) > 9);
    try std.testing.expect(!gi.tryUniqueEscape(&ls, m, player, state));
    var packet: [128]u8 = undefined;
    var pw = sc.PacketWriter.init(&packet);
    gi.diffClient(&c, &ls, &pw);
    try std.testing.expectEqual(11, pw.bytes().len);
    try std.testing.expectEqualSlices(u8, &.{ 0x15, 1, 2, 0, 0, 0 }, pw.bytes()[0..6]);
    try std.testing.expectEqual(m.x, std.mem.readInt(u16, pw.bytes()[6..8], .little));
    try std.testing.expectEqual(m.y, std.mem.readInt(u16, pw.bytes()[8..10], .little));
    try std.testing.expectEqual(1, pw.bytes()[10]);
    gi.tick_count += 10;
    m.x += 1;
    gi.diffClient(&c, &ls, &pw);
    try std.testing.expectEqual(0x67, pw.bytes()[11]);
    m.class_id = 63;
    m.setLife(100);
    player.x = m.x + 5;
    player.y = m.y;
    gi.tick_count += 25;
    try std.testing.expect(!gi.tryUniqueEscape(&ls, m, player, state));
    player.x = m.x + 2;
    for (0..32) |_| {
        gi.tick_count += 25;
        if (gi.tryUniqueEscape(&ls, m, player, state)) break;
    }
    try std.testing.expectEqual(gi.tick_count, state.last_teleport.?);
    try std.testing.expectEqual(100, m.life());
    m.class_id = 0;
    m.setLife(29);
    m.heal_blocked_until = 0;
    for (0..64) |_| {
        m.x = 20;
        m.y = 20;
        player.x = 23;
        player.y = 20;
        gi.tick_count += 25;
        _ = gi.tryUniqueEscape(&ls, m, player, state);
        if (m.life() > 29) break;
    }
    try std.testing.expectEqual(39, m.life());
    gi.tick_count += 25;
    try std.testing.expect(!gi.tryUniqueEscape(&ls, m, player, state));
}
