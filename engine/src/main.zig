//! d2engine — Clean-room Diablo II game simulation daemon for OpenPak battlenet.
//!
//! Loads Diablo II data tables and DS1/DT1 structure blobs at runtime from the
//! directory given on argv[1] (or BATTLENET_D2_DATA_DIR). Zero proprietary files
//! are embedded in this binary.
//!
//! Speaks length-prefixed binary RPC over stdin (fd 0) and stdout (fd 1):
//!   frame = [u32 LE body_len][u8 opcode][payload...]
//!
//! Requests (Go -> d2engine):
//!   0x01 CREATE_GAME   : u32 game_id, u32 seed, u8 diff, u8 act
//!   0x02 DESTROY_GAME  : u32 game_id
//!   0x03 ADD_CLIENT    : u32 game_id, u32 conn_id, u8 class_id, u8 level,
//!                        u16 str, u16 dex, u16 vit, u16 ene,
//!                        u32 hp, u32 maxhp, u32 mana, u32 maxmana,
//!                        u32 stamina, u32 maxstamina, u32 gold, u32 xp,
//!                        u16 stat_pts, u16 skill_pts, u8 name_len, name[],
//!                        u8 flags, quests[96], stages[48], optional u32 stash_gold (flag 128), (u16 skill, u8 rank)[]
//!   0x04 REMOVE_CLIENT : u32 game_id, u32 conn_id
//!   0x05 CLIENT_CMD    : u32 game_id, u32 conn_id, raw 1.14d C2S bytes[]
//!   0x06 CLIENT_POS    : u32 game_id, u32 conn_id, u16 x, u16 y
//!   0x07 CLIENT_STAT   : u32 game_id, u32 conn_id, u16 stat_id, u16 count
//!   0x08 CLIENT_WARP   : u32 game_id, u32 conn_id, u16 dest_level
//!   0x09 TICK_ALL      : u32 game_id (0 = all active games)
//!   0x0A QUERY_SNAP    : u32 game_id, u32 conn_id
//!   0x0D LOAD_STATE    : game and client, flags (1 merc, 128 tabs, 64 gold, 32 previous season),
//!                        optional merc, u16 count, item records, optional 3 or 6 u32 balances
//!   0x0B PING          : (no payload) -> replies 0x8B PONG
//!
//!   0x10 STAGE_DROP    : game and client, validated drop command (0x17, 0x47, 0x5E)
//!   0x11 PUBLISH_DROP  : game and client. Both return OK with both IDs and a status byte.
//!   0x12 DEATH_GOLD   : game, client and u32 pending death pile ID. Same reply as PUBLISH_DROP.
//! Responses / Events (d2engine -> Go):
//!   0x81 GAME_CREATED  : u32 game_id, u8 ok
//!   0x82 OK            : u32 game_id
//!   0x83 CLIENT_JOINED : u32 game_id, u32 conn_id, u32 player_guid,
//!                        u8 act, u16 level_id, u32 seed, u16 x, u16 y,
//!                        u16 room_count, room_count*(u16 tileX, u16 tileY, u8 areaId),
//!                        u32 burst_len, burst_bytes[]
//!   0x84 CLIENT_SNAP   : u32 game_id, u32 conn_id, u8 level,
//!                        u16 str, u16 dex, u16 vit, u16 ene,
//!                        u32 hp, u32 maxhp, u32 mana, u32 maxmana,
//!                        u32 stamina, u32 maxstamina, u32 gold, u32 xp,
//!                        u16 stat_pts, u16 skill_pts, u8 current_act, stages[48], completed[6], u32 stash_gold, weapon sets[9], optional 3 or 6 u32 balances, optional learned ranks[512]
//!   0x89 TICK_DONE     : u32 game_id
//!   0x8B PONG          : u32 version
//!   0x90 S2C_PACKETS   : u32 game_id, u32 conn_id, raw 1.14d S2C bytes[]
//!   0x91 LEVEL_ROOMS   : u32 game_id, u32 conn_id, u8 act, u16 level_id, u32 seed,
//!                        u16 x, u16 y, u16 room_count,
//!                        room_count*(u16 tileX, u16 tileY, u8 areaId)
//!   0x92 GAME_EVENT    : u32 game_id, u32 conn_id, u8 event_kind, u32 arg1, u32 arg2
//!                        event_kind: 1=monster_kill(class_id, total_xp),
//!                                    2=boss_kill(boss_class_id, act_num),
//!                                    3=level_up(new_level, total_xp),
//!                                    4=act_clear(act_num, diff),
//!                                    5=quest(slot, skill_points),
//!                                    6=stage(slot, accumulated_bits)

const std = @import("std");

extern "c" fn open(path: [*:0]const u8, flags: c_int) c_int;
extern "c" fn close(fd: c_int) c_int;
extern "c" fn read(fd: c_int, buf: [*]u8, count: usize) isize;
extern "c" fn write(fd: c_int, buf: [*]const u8, count: usize) isize;
extern "c" fn lseek(fd: c_int, offset: i64, whence: c_int) i64;
extern "c" fn getenv(name: [*:0]const u8) ?[*:0]const u8;

const O_RDONLY: c_int = 0;
const SEEK_SET: c_int = 0;
const SEEK_END: c_int = 2;

const d2data = @import("d2-data");
const d2core = @import("d2-core");
const d2formats = @import("d2-formats");
const d2drlg = @import("d2-drlg");
const d2game = @import("d2-game");
const gs = d2game.gameserver;

const OP_CREATE_GAME: u8 = 0x01;
const OP_DESTROY_GAME: u8 = 0x02;
const OP_ADD_CLIENT: u8 = 0x03;
const OP_REMOVE_CLIENT: u8 = 0x04;
const OP_CLIENT_CMD: u8 = 0x05;
const OP_CLIENT_POS: u8 = 0x06;
const OP_CLIENT_STAT: u8 = 0x07;
const OP_CLIENT_WARP: u8 = 0x08;
const OP_TICK_ALL: u8 = 0x09;
const OP_QUERY_SNAP: u8 = 0x0A;
const OP_PING: u8 = 0x0B;
const OP_CLIENT_HEAL: u8 = 0x0C;
const OP_LOAD_STATE: u8 = 0x0D;
const OP_QUERY_STATE: u8 = 0x0E;
const OP_PARTY: u8 = 0x0F;
const OP_STAGE_DROP: u8 = 0x10;
const OP_PUBLISH_DROP: u8 = 0x11;
const OP_DEATH_GOLD: u8 = 0x12;

const REP_GAME_CREATED: u8 = 0x81;
const REP_OK: u8 = 0x82;
const REP_CLIENT_JOINED: u8 = 0x83;
const REP_CLIENT_SNAP: u8 = 0x84;
const REP_CLIENT_STATE: u8 = 0x85;
const REP_TICK_DONE: u8 = 0x89;
const REP_PONG: u8 = 0x8B;
const EVT_S2C_PACKETS: u8 = 0x90;
const EVT_LEVEL_ROOMS: u8 = 0x91;
const EVT_GAME_EVENT: u8 = 0x92;

const EVENT_MONSTER_KILL: u8 = 1;
const EVENT_BOSS_KILL: u8 = 2;
const EVENT_LEVEL_UP: u8 = 3;
const EVENT_ACT_CLEAR: u8 = 4;
const EVENT_PICKUP: u8 = 7;
const EVENT_DEATH_CHANGE: u8 = 8;

fn logErr(comptime fmt: []const u8, args: anytype) void {
    var buf: [512]u8 = undefined;
    const msg = std.mem.print(&buf, fmt, args) catch return;
    _ = write(2, msg.ptr, msg.len);
}

fn fmtPathZ(buf: []u8, comptime fmt: []const u8, args: anytype) ![*:0]const u8 {
    const s = try std.mem.print(buf[0 .. buf.len - 1], fmt, args);
    buf[s.len] = 0;
    return @ptrCast(buf.ptr);
}

fn readAllFile(gpa: std.mem.Allocator, path_z: [*:0]const u8) ![]u8 {
    const fd = open(path_z, O_RDONLY);
    if (fd < 0) return error.FileNotFound;
    defer _ = close(fd);
    const end = lseek(fd, 0, SEEK_END);
    if (end < 0) return error.StatFailed;
    _ = lseek(fd, 0, SEEK_SET);
    const size: usize = @intCast(end);
    const buf = try gpa.alloc(u8, size);
    errdefer gpa.free(buf);
    var off: usize = 0;
    while (off < size) {
        const n = read(fd, buf[off..].ptr, size - off);
        if (n <= 0) return error.ShortRead;
        off += @intCast(n);
    }
    return buf;
}

fn loadDataDir(gpa: std.mem.Allocator, dir: []const u8) !void {
    var path_buf: [1024]u8 = undefined;
    var loaded: usize = 0;
    for (d2data.table_names) |name| {
        const p = try fmtPathZ(&path_buf, "{s}/excel/{s}.txt", .{ dir, name });
        const bytes = readAllFile(gpa, p) catch |err| {
            logErr("d2engine: missing table {s}: {s}\n", .{ p, @errorName(err) });
            return err;
        };
        try d2data.registerTable(name, bytes);
        loaded += 1;
    }

    // String tables (optional for server simulation, loaded when present).
    if (fmtPathZ(&path_buf, "{s}/strings/string.tbl", .{dir})) |p| {
        if (readAllFile(gpa, p)) |b| d2data.strings.base = b else |_| {}
    } else |_| {}
    if (fmtPathZ(&path_buf, "{s}/strings/expansionstring.tbl", .{dir})) |p| {
        if (readAllFile(gpa, p)) |b| d2data.strings.expansion = b else |_| {}
    } else |_| {}
    if (fmtPathZ(&path_buf, "{s}/strings/patchstring.tbl", .{dir})) |p| {
        if (readAllFile(gpa, p)) |b| d2data.strings.patch = b else |_| {}
    } else |_| {}

    // Blobs required by DRLG.
    {
        const p = try fmtPathZ(&path_buf, "{s}/blobs/ds1_blob.bin", .{dir});
        const b = try readAllFile(gpa, p);
        try d2data.registerBlob("ds1_blob.bin", b);
        d2drlg.ds1_data.bytes = b;
    }
    {
        const p = try fmtPathZ(&path_buf, "{s}/blobs/dt1_blob.bin", .{dir});
        const b = try readAllFile(gpa, p);
        try d2data.registerBlob("dt1_blob.bin", b);
        d2formats.dt1_data.bytes = b;
    }
    {
        const p = try fmtPathZ(&path_buf, "{s}/blobs/PresetObjectTable.bin", .{dir});
        const b = try readAllFile(gpa, p);
        try d2data.registerBlob("PresetObjectTable.bin", b);
    }

    // Populate wire item decoders from loaded Excel tables.
    try d2core.itemstatcost.install(gpa);
    try d2core.itemtypes.install(gpa);
    try gs.online.init(gpa);
    logErr("d2engine: loaded {d} excel tables + blobs from {s}\n", .{ loaded, dir });
}

fn readExact(fd: c_int, buf: []u8) bool {
    var off: usize = 0;
    while (off < buf.len) {
        const n = read(fd, buf[off..].ptr, buf.len - off);
        if (n <= 0) return false;
        off += @intCast(n);
    }
    return true;
}

fn writeAll(fd: c_int, buf: []const u8) bool {
    var off: usize = 0;
    while (off < buf.len) {
        const n = write(fd, buf[off..].ptr, buf.len - off);
        if (n <= 0) return false;
        off += @intCast(n);
    }
    return true;
}

fn writeFrame(opcode: u8, payload: []const u8) void {
    var hdr: [5]u8 = undefined;
    std.mem.writeInt(u32, hdr[0..4], @intCast(payload.len + 1), .little);
    hdr[4] = opcode;
    _ = writeAll(1, &hdr);
    if (payload.len > 0) _ = writeAll(1, payload);
}

fn levelToAct(level_id: u16) u8 {
    if (level_id <= 39) return 0;
    if (level_id <= 74) return 1;
    if (level_id <= 102) return 2;
    if (level_id <= 108) return 3;
    return 4;
}

fn actBossAct(class_id: i32) ?u8 {
    return switch (class_id) {
        156 => 1, // Andariel
        211 => 2, // Duriel
        242 => 3, // Mephisto
        243 => 4, // Diablo
        544 => 5, // Baal
        else => null,
    };
}

const HostedClient = struct {
    staged: ?struct { level: u16, item: d2game.GroundItem } = null,
    conn_id: u32,
    client: *gs.Client,
    party: u16 = 0xffff,
    gold: u32 = 0,
    stat_pts: u16 = 0,
    skill_pts: u16 = 0,
    stamina: u32 = 84,
    maxstamina: u32 = 84,
};

const HostedGame = struct {
    game_id: u32,
    gi: *gs.GameInstance,
    clients: std.AutoHashMapUnmanaged(u32, HostedClient) = .empty,

    fn deinit(self: *HostedGame, gpa: std.mem.Allocator) void {
        self.clients.deinit(gpa);
        self.gi.deinit();
        gpa.destroy(self.gi);
    }
};

var g_active_game_id: u32 = 0;

fn tickWriteSink(conn: i32, bytes: []const u8) isize {
    if (bytes.len == 0) return 0;
    var hdr: [13]u8 = undefined;
    std.mem.writeInt(u32, hdr[0..4], @intCast(bytes.len + 9), .little);
    hdr[4] = EVT_S2C_PACKETS;
    std.mem.writeInt(u32, hdr[5..9], g_active_game_id, .little);
    std.mem.writeInt(u32, hdr[9..13], @intCast(conn), .little);
    _ = writeAll(1, &hdr);
    _ = writeAll(1, bytes);
    return @intCast(bytes.len);
}

fn isTownLevel(level_id: u16) bool {
    return level_id == 1 or level_id == 40 or level_id == 75 or level_id == 103 or level_id == 109;
}

fn completeQuest(hg: *HostedGame, hc: *HostedClient, slot: u16) void {
    if (hc.client.quests.isDone(slot)) return;
    if (!hg.gi.questReward(hc.client, slot)) return;
    hc.client.quests.setDone(slot, true);
    const points: u16 = switch (slot) {
        1, 9 => 1,
        25 => 2,
        else => 0,
    };
    hc.skill_pts +|= points;
    if (slot == 17) hc.stat_pts +|= 5;
    if (slot == 37) {
        if (hg.gi.levels.get(hc.client.level_id)) |zone| {
            if (zone.units.getPtr(hc.client.player_guid)) |p| {
                for ([_]d2game.Stat{ .fireresist, .coldresist, .lightresist, .poisonresist }) |stat| p.set(stat, p.get(stat) + 10);
            }
        }
    }
    if (slot == 20) {
        if (hg.gi.levels.get(hc.client.level_id)) |zone| {
            if (zone.units.getPtr(hc.client.player_guid)) |p| {
                p.set(.maxhp, p.get(.maxhp) + 20);
                if (p.isAlive()) p.setLife(p.life() + 20);
            }
        }
    }
    emitEvent(hg.game_id, hc.conn_id, 5, slot, hc.skill_pts);
}

fn tickHosted(hg: *HostedGame) void {
    hg.gi.tick(tickWriteSink);
    var clients = hg.clients.valueIterator();
    while (clients.next()) |hc| {
        const c = hc.client;
        if (c.refunded) {
            if (hg.gi.levels.get(c.level_id)) |ls| checkLevelUp(hg, hc, ls);
        }
        var sent = false;
        for (&c.death_gold) |*pile| {
            if (pile.id == 0 or pile.retry > hg.gi.tick_count) continue;
            emitEvent(hg.game_id, hc.conn_id, EVENT_DEATH_CHANGE, c.experience, pile.id);
            pile.retry = hg.gi.tick_count + 25;
            sent = true;
        }
        if (!sent and (c.death_changed or c.refunded)) emitEvent(hg.game_id, hc.conn_id, EVENT_DEATH_CHANGE, c.experience, 0);
        c.death_changed = false;
        c.refunded = false;
        if (c.pickup_completed) {
            c.pickup_completed = false;
            emitEvent(hg.game_id, hc.conn_id, EVENT_PICKUP, 0, 0);
        }
        while (c.dirty_stages != 0) {
            const slot: u6 = @intCast(@ctz(c.dirty_stages));
            c.dirty_stages &= c.dirty_stages - 1;
            emitEvent(hg.game_id, hc.conn_id, 6, slot, c.stages[slot]);
        }
        while (c.completed_turnins != 0) {
            const slot: u6 = @intCast(@ctz(c.completed_turnins));
            c.completed_turnins &= c.completed_turnins - 1;
            emitEvent(hg.game_id, hc.conn_id, 5, slot, hc.skill_pts);
        }
        while (c.pending_quests != 0) {
            const slot: u6 = @intCast(@ctz(c.pending_quests));
            c.pending_quests &= c.pending_quests - 1;
            completeQuest(hg, hc, slot);
        }
    }
}

fn denCleared(ctx: ?*anyopaque, conn: i32) void {
    const hg: *HostedGame = @ptrCast(@alignCast(ctx orelse return));
    if (hg.clients.getPtr(@intCast(conn))) |hc| completeQuest(hg, hc, 1);
}

fn onMonsterDeath(ctx_opt: ?*anyopaque, level_id: u16, class_id: i32, mlvl: i32, x: i32, y: i32, attacker: u32, unique: bool) void {
    if (isTownLevel(level_id)) return;
    const hg: *HostedGame = @ptrCast(@alignCast(ctx_opt orelse return));
    const ls = hg.gi.levels.get(level_id) orelse return;
    const boss_act = actBossAct(class_id);
    const owner = ls.units.getPtr(attacker);
    const killer = if (owner) |unit| (if (unit.isPet()) unit.owner_id else attacker) else attacker;
    var leader: ?*HostedClient = null;
    var it = hg.clients.valueIterator();
    while (it.next()) |member| {
        if (member.client.player_guid == killer and member.client.level_id == level_id) {
            leader = member;
            break;
        }
    }
    const source = leader orelse return;
    var eligible: [8]*HostedClient = undefined;
    var count: usize = 0;
    var weights: u64 = 0;
    it = hg.clients.valueIterator();
    while (it.next()) |member| {
        if (member.client.level_id != level_id or count == eligible.len) continue;
        if (member != source and (source.party == 0xffff or member.party != source.party)) continue;
        const u = ls.units.getPtr(member.client.player_guid) orelse continue;
        if (!u.isAlive()) continue;
        const dx: i64 = u.x - x;
        const dy: i64 = u.y - y;
        if (member != source and dx * dx + dy * dy > 80 * 80) continue;
        eligible[count] = member;
        count += 1;
        weights += @intCast(@max(1, u.get(.level)));
    }
    const base: u64 = gs.online.experience(@bitCast(class_id), mlvl, @backingInt(hg.gi.difficulty));
    for (eligible[0..count]) |hc| {
        const player = ls.units.getPtr(hc.client.player_guid) orelse continue;
        const weight: u64 = @intCast(@max(1, player.get(.level)));
        const summit = level_id == 120 and unique and class_id >= 540 and class_id <= 542;
        if (summit) {
            if (hc.client.quests.isDone(39)) continue;
            const bonus = gs.online.summitBonus(@backingInt(hg.gi.difficulty), player.get(.level), hc.client.experience) orelse continue;
            hc.client.experience +|= bonus;
            completeQuest(hg, hc, 39);
        } else {
            if (hc == source) hg.gi.hireKillCredit(hc.client, ls, player.get(.level), attacker, mlvl, base);
            const xp_gain = gs.online.scaleReward(base * weight / weights, player.get(.item_addexperience));
            hc.client.experience = @min(gs.online.threshold(98), hc.client.experience +| xp_gain);
        }
        emitEvent(hg.game_id, hc.conn_id, EVENT_MONSTER_KILL, @bitCast(class_id), hc.client.experience);
        const client = hc.client;
        if (level_id == 107 and class_id == 409) {
            client.advance(27, 1);
            _ = hg.gi.questIngredient(client, 27, "hfh");
        }
        if (level_id == 102 and class_id == 242 and client.stages[27] & 4 == 0) {
            client.advance(27, 2);
            _ = hg.gi.questIngredient(client, 27, "mss");
        }
        if (level_id >= 76 and level_id <= 102 and unique) client.advance(20, 1);
        if (level_id == 78 and class_id == 143 and client.stages[19] & 1 != 0 and unique) client.advance(19, 2);
        if (level_id == 83 and class_id >= 345 and class_id <= 347 and unique) {
            // The Council may already be dead when the player frees bag space.
            // Retain stage credit for the orb interaction in that case.
            _ = hg.gi.questIngredient(client, 18, "qf1");
            client.advance(18, 8);
            var remaining = ls.units.valueIterator();
            while (remaining.next()) |mob| {
                if (mob.isAlive() and mob.class_id >= 345 and mob.class_id <= 347 and mob.quest_unique) break;
            } else completeQuest(hg, hc, 21);
        }
        if (level_id == 111 and class_id == 434) client.advance(36, if (client.stages[36] & 1 == 0) 1 else if (client.stages[36] & 2 == 0) 2 else 4);
        const objective: u16 = switch (class_id) {
            45 => if (level_id == 25 and unique) 5 else 0,
            479 => if (level_id == 110 and unique) 35 else 0,
            526 => if (level_id == 124) 38 else 0,
            267 => if (level_id == 17) 2 else 0,
            229 => if (level_id == 49) 9 else 0,
            250 => if (level_id == 74) 13 else 0,
            256 => if (level_id == 105) 25 else 0,
            else => 0,
        };
        if (objective != 0) completeQuest(hg, hc, objective);
        if (boss_act) |act_num| {
            // Keep the live quest mask in sync with the gateway before a portal attempt.
            client.quests.setDone(([_]u16{ 0, 6, 14, 22, 26, 40 })[act_num], true);
            emitEvent(hg.game_id, hc.conn_id, EVENT_BOSS_KILL, @bitCast(class_id), act_num);
            emitEvent(hg.game_id, hc.conn_id, EVENT_ACT_CLEAR, act_num, @backingInt(hg.gi.difficulty));
        }
        checkLevelUp(hg, hc, ls);
    }
}

fn checkLevelUp(hg: *HostedGame, hc: *HostedClient, ls: *d2game.LevelState) void {
    if (ls.units.getPtr(hc.client.player_guid)) |u| {
        var cur_lvl = u.get(.level);
        while (cur_lvl < 99 and hc.client.experience >= gs.online.threshold(cur_lvl)) {
            cur_lvl += 1;
            u.set(.level, cur_lvl);
            hg.gi.refreshEquipmentSkills(hc.client, u);
            hg.gi.levelTrigger(ls, u);
            hc.stat_pts +|= 5;
            hc.skill_pts +|= 1;
            const class: d2game.derive.Class = @fromBackingInt(@intCast(@as(u8, @intCast(u.class_id))));
            const old = d2game.derive.derive(class, cur_lvl - 1, u.get(.vitality), u.get(.energy));
            const next = d2game.derive.derive(class, cur_lvl, u.get(.vitality), u.get(.energy));
            const new_maxhp = u.get(.maxhp) + next.max_life - old.max_life;
            const new_maxmana = u.get(.maxmana) + next.max_mana - old.max_mana;
            u.set(.maxhp, new_maxhp);
            u.setLife(new_maxhp);
            u.set(.maxmana, new_maxmana);
            u.set(.mana, new_maxmana);
            hc.maxstamina += @intCast(@max(0, next.max_stamina - old.max_stamina));
            u.set(.maxstamina, @intCast(hc.maxstamina));
            u.set(.stamina, @intCast(hc.maxstamina));
            hc.stamina = hc.maxstamina;
            emitEvent(hg.game_id, hc.conn_id, EVENT_LEVEL_UP, @intCast(cur_lvl), hc.client.experience);
        }
    }
}

fn emitEvent(game_id: u32, conn_id: u32, kind: u8, arg1: u32, arg2: u32) void {
    var payload: [17]u8 = undefined;
    std.mem.writeInt(u32, payload[0..4], game_id, .little);
    std.mem.writeInt(u32, payload[4..8], conn_id, .little);
    payload[8] = kind;
    std.mem.writeInt(u32, payload[9..13], arg1, .little);
    std.mem.writeInt(u32, payload[13..17], arg2, .little);
    writeFrame(EVT_GAME_EVENT, &payload);
}

fn collectRooms(gpa: std.mem.Allocator, ls: *gs.LevelState, out: *std.ArrayListUnmanaged(u8)) !u16 {
    var count: u16 = 0;
    const area_byte: u8 = @truncate(ls.level_id);
    if (ls.level) |lvl| {
        for (lvl.rooms.rooms) |r| {
            const tx: u16 = @intCast(@max(0, @min(65535, lvl.origin_x + r.x)));
            const ty: u16 = @intCast(@max(0, @min(65535, lvl.origin_y + r.y)));
            const tw: u8 = @intCast(@max(1, @min(255, r.w)));
            const th: u8 = @intCast(@max(1, @min(255, r.h)));
            var entry: [7]u8 = undefined;
            std.mem.writeInt(u16, entry[0..2], tx, .little);
            std.mem.writeInt(u16, entry[2..4], ty, .little);
            entry[4] = area_byte;
            entry[5] = tw;
            entry[6] = th;
            try out.appendSlice(gpa, &entry);
            count += 1;
        }
    } else {
        for (ls.summary.rooms.items) |r| {
            const tx: u16 = @intCast(@max(0, @min(65535, r.x)));
            const ty: u16 = @intCast(@max(0, @min(65535, r.y)));
            const tw: u8 = @intCast(@max(1, @min(255, r.w)));
            const th: u8 = @intCast(@max(1, @min(255, r.h)));
            var entry: [7]u8 = undefined;
            std.mem.writeInt(u16, entry[0..2], tx, .little);
            std.mem.writeInt(u16, entry[2..4], ty, .little);
            entry[4] = area_byte;
            entry[5] = tw;
            entry[6] = th;
            try out.appendSlice(gpa, &entry);
            count += 1;
        }
    }
    return count;
}

fn collectLevelAndSeamNeighbors(gpa: std.mem.Allocator, hg: *HostedGame, ls: *gs.LevelState, out: *std.ArrayListUnmanaged(u8)) !u16 {
    var count = try collectRooms(gpa, ls, out);
    const lvl = ls.level orelse return count;
    var seen: [8]u16 = @splat(0);
    var nseen: usize = 0;
    seen[nseen] = ls.level_id;
    nseen += 1;
    for (lvl.exits) |ex| {
        if (ex.kind != .seam) continue;
        if (ex.to_level <= 0) continue;
        const dest: u16 = @intCast(ex.to_level);
        var dup = false;
        for (seen[0..nseen]) |s| {
            if (s == dest) {
                dup = true;
                break;
            }
        }
        if (dup) continue;
        if (nseen < seen.len) {
            seen[nseen] = dest;
            nseen += 1;
        }
        const nls = hg.gi.ensureLevel(dest) catch continue;
        count += try collectRooms(gpa, nls, out);
    }
    return count;
}

fn emitLevelRooms(gpa: std.mem.Allocator, hg: *HostedGame, hc: *HostedClient) void {
    const ls = hg.gi.levels.get(hc.client.level_id) orelse return;
    var room_bytes: std.ArrayListUnmanaged(u8) = .empty;
    defer room_bytes.deinit(gpa);
    const rcount = collectLevelAndSeamNeighbors(gpa, hg, ls, &room_bytes) catch return;

    var buf: std.ArrayListUnmanaged(u8) = .empty;
    defer buf.deinit(gpa);
    var hdr: [21]u8 = undefined;
    std.mem.writeInt(u32, hdr[0..4], hg.game_id, .little);
    std.mem.writeInt(u32, hdr[4..8], hc.conn_id, .little);
    hdr[8] = levelToAct(ls.level_id);
    std.mem.writeInt(u16, hdr[9..11], ls.level_id, .little);
    std.mem.writeInt(u32, hdr[11..15], hg.gi.seed, .little);
    std.mem.writeInt(u16, hdr[15..17], @intCast(@max(0, @min(65535, hc.client.x))), .little);
    std.mem.writeInt(u16, hdr[17..19], @intCast(@max(0, @min(65535, hc.client.y))), .little);
    std.mem.writeInt(u16, hdr[19..21], rcount, .little);
    buf.appendSlice(gpa, &hdr) catch return;
    buf.appendSlice(gpa, room_bytes.items) catch return;
    writeFrame(EVT_LEVEL_ROOMS, buf.items);
}

const name_offset = 55 + 6 * 32;
const charge_offset = name_offset + 16;
const item_record_size = charge_offset + 8;
fn appendSerializedItem(gpa: std.mem.Allocator, out: *std.ArrayListUnmanaged(u8), container: u8, body_loc: u8, si: *const gs.StoredItem) !void {
    var rec: [item_record_size]u8 = @splat(0);
    rec[26] = si.wear;
    rec[49] = (si.drop.sockets & 7) | (if (si.drop.ethereal) @as(u8, 8) else 0);
    const d = si.drop;
    if (d.recharged) rec[49] |= 16;
    std.mem.writeInt(u16, rec[50..52], d.craft_recipe, .little);
    rec[52] = d.level_penalty;
    std.mem.writeInt(u16, rec[53..55], d.runeword, .little);
    @memcpy(rec[name_offset..charge_offset], &d.personalized);
    @memcpy(rec[charge_offset..], &d.charge_uses);
    for (d.fillers, 0..) |f, i| @memcpy(rec[55 + i * 32 ..][0..32], &f.bytes);
    const mods = d.rare_prefix_ids ++ d.rare_suffix_ids ++ [_]u16{ d.rare_prefix_name, d.rare_suffix_name, d.auto_prefix_id, d.quality_id, d.low_quality_id };
    for (mods, 0..) |id, j| std.mem.writeInt(u16, rec[27 + j * 2 ..][0..2], id, .little);
    rec[0] = container;
    rec[1] = body_loc;
    rec[2] = si.x;
    rec[3] = si.y;
    @memcpy(rec[4..8], &si.code);
    std.mem.writeInt(i32, rec[8..12], si.quantity, .little);
    rec[12] = @backingInt(si.drop.quality);
    rec[13] = @intCast(std.math.clamp(si.drop.item_level, 0, 127));
    std.mem.writeInt(u16, rec[14..16], si.drop.prefix_id, .little);
    std.mem.writeInt(u16, rec[16..18], si.drop.suffix_id, .little);
    std.mem.writeInt(u16, rec[18..20], si.drop.unique_id, .little);
    std.mem.writeInt(u16, rec[20..22], si.drop.set_id, .little);
    std.mem.writeInt(u32, rec[22..26], si.item_seed, .little);
    try out.appendSlice(gpa, &rec);
}

fn sendClientState(gpa: std.mem.Allocator, hg: *HostedGame, hc: *HostedClient) void {
    var out: std.ArrayListUnmanaged(u8) = .empty;
    defer out.deinit(gpa);
    var hdr: [9]u8 = @splat(0);
    std.mem.writeInt(u32, hdr[0..4], hg.game_id, .little);
    std.mem.writeInt(u32, hdr[4..8], hc.conn_id, .little);
    const has_merc: u8 = if (hc.client.merc_kind != 0) 1 else 0;
    hdr[8] = has_merc;
    out.appendSlice(gpa, &hdr) catch return;
    if (has_merc != 0) {
        var mb: [16]u8 = @splat(0);
        std.mem.writeInt(u16, mb[0..2], hc.client.merc_kind, .little);
        std.mem.writeInt(u16, mb[2..4], hc.client.merc_hire_id, .little);
        std.mem.writeInt(u16, mb[4..6], hc.client.merc_name_id, .little);
        std.mem.writeInt(u32, mb[6..10], hc.client.merc_seed, .little);
        mb[10] = hc.client.merc_level;
        std.mem.writeInt(u32, mb[11..15], hc.client.merc_xp, .little);
        mb[15] = (hc.client.merc_profile << 1) | @as(u8, @intFromBool(hc.client.merc_alive));
        out.appendSlice(gpa, &mb) catch return;
    }
    var hire_items: usize = 0;
    for (hc.client.merc_gear) |it| hire_items += @intFromBool(it != null);
    var tab_items: usize = 0;
    for (&hc.client.shared) |*tab| tab_items += tab.items.len;
    const total_items: u16 = @intCast(@min(65535, hc.client.inventory.items.len + hc.client.belt.items.len + hc.client.cube.items.len + hc.client.stash.items.len + tab_items + hc.client.equipped.count() + hire_items));
    var cnt: [2]u8 = undefined;
    std.mem.writeInt(u16, &cnt, total_items, .little);
    out.appendSlice(gpa, &cnt) catch return;
    for (hc.client.inventory.items) |*si| {
        appendSerializedItem(gpa, &out, 0, 0, si) catch return;
    }
    for (hc.client.belt.items) |*si| appendSerializedItem(gpa, &out, 2, 0, si) catch return;
    for (hc.client.cube.items) |*si| appendSerializedItem(gpa, &out, 3, 0, si) catch return;
    for (hc.client.stash.items) |*si| {
        appendSerializedItem(gpa, &out, 4, 0, si) catch return;
    }
    for (&hc.client.shared, 6..) |*tab, container| {
        for (tab.items) |*si| appendSerializedItem(gpa, &out, @intCast(container), 0, si) catch return;
    }
    var eq_it = hc.client.equipped.iterator();
    while (eq_it.next()) |e| {
        appendSerializedItem(gpa, &out, 1, e.key_ptr.*, e.value_ptr) catch return;
    }
    for (&hc.client.merc_gear, 0..) |*gear, slot| {
        if (gear.*) |*it| appendSerializedItem(gpa, &out, 5, @intCast(slot), it) catch return;
    }
    writeFrame(REP_CLIENT_STATE, out.items);
}

fn sendSnapshot(hg: *HostedGame, hc: *HostedClient) void {
    var payload: [145 + 512]u8 = @splat(0);
    std.mem.writeInt(u32, payload[0..4], hg.game_id, .little);
    std.mem.writeInt(u32, payload[4..8], hc.conn_id, .little);
    var lvl: u8 = 1;
    var str: u16 = 20;
    var dex: u16 = 20;
    var vit: u16 = 20;
    var ene: u16 = 20;
    var gold = hc.gold;
    var hp: u32 = 50;
    var maxhp: u32 = 50;
    var mana: u32 = 20;
    var maxmana: u32 = 20;
    if (hg.gi.levels.get(hc.client.level_id)) |ls| {
        if (ls.units.getPtr(hc.client.player_guid)) |live| {
            const u = hg.gi.withoutEquipment(hc.client, live);
            lvl = @intCast(@max(1, @min(99, u.get(.level))));
            str = @intCast(@max(1, @min(65535, u.get(.strength))));
            dex = @intCast(@max(1, @min(65535, u.get(.dexterity))));
            vit = @intCast(@max(1, @min(65535, u.get(.vitality))));
            ene = @intCast(@max(1, @min(65535, u.get(.energy))));
            hc.stamina = @intCast(std.math.clamp(u.get(.stamina), 0, @as(i64, hc.maxstamina)));
            gold = @intCast(@max(0, u.get(.gold)));
            hp = @intCast(@max(0, u.life()));
            maxhp = @intCast(@max(1, u.get(.maxhp)));
            mana = @intCast(@max(0, u.get(.mana)));
            maxmana = @intCast(@max(1, u.get(.maxmana)));
        }
    }
    payload[8] = lvl;
    std.mem.writeInt(u16, payload[9..11], str, .little);
    std.mem.writeInt(u16, payload[11..13], dex, .little);
    std.mem.writeInt(u16, payload[13..15], vit, .little);
    std.mem.writeInt(u16, payload[15..17], ene, .little);
    std.mem.writeInt(u32, payload[17..21], hp, .little);
    std.mem.writeInt(u32, payload[21..25], maxhp, .little);
    std.mem.writeInt(u32, payload[25..29], mana, .little);
    std.mem.writeInt(u32, payload[29..33], maxmana, .little);
    std.mem.writeInt(u32, payload[33..37], hc.stamina, .little);
    std.mem.writeInt(u32, payload[37..41], hc.maxstamina, .little);
    std.mem.writeInt(u32, payload[41..45], gold, .little);
    std.mem.writeInt(u32, payload[45..49], hc.client.experience, .little);
    std.mem.writeInt(u16, payload[49..51], hc.stat_pts, .little);
    std.mem.writeInt(u16, payload[51..53], hc.skill_pts, .little);
    payload[53] = levelToAct(hc.client.level_id);
    @memcpy(payload[54..102], &hc.client.stages);
    for (0..48) |slot| {
        if (hc.client.quests.isDone(@intCast(slot))) payload[102 + slot / 8] |= @as(u8, 1) << @intCast(slot % 8);
    }
    std.mem.writeInt(u32, payload[108..112], hc.client.stash_gold, .little);
    const c = hc.client;
    payload[112] = @intFromBool(c.alternate_set);
    for ([_]u16{ c.left_skill, c.right_skill, c.alternate_left, c.alternate_right }, 0..) |id, i| {
        std.mem.writeInt(u16, payload[113 + 2 * i ..][0..2], id, .little);
    }
    if (c.shared_ids[0] != 0) {
        for (c.shared_gold, 0..) |balance, i| std.mem.writeInt(u32, payload[121 + 4 * i ..][0..4], balance, .little);
    }
    const groups: usize = if (c.shared_ids[0] == 0) 0 else if (c.shared_ids[3] != 0) 2 else 1;
    const end = 121 + 12 * groups;
    if (c.learned) |*book| {
        // Mark the extension and encode the balance count to detect short frames.
        payload[112] |= 0x80 | (@as(u8, @intCast(groups)) << 1);
        for (book.levels, 0..) |rank, i| payload[end + i] = @intCast(std.math.clamp(rank, 0, 255));
        writeFrame(REP_CLIENT_SNAP, payload[0 .. end + book.levels.len]);
    } else writeFrame(REP_CLIENT_SNAP, payload[0..end]);
}

pub fn main() !void {
    const gpa = std.heap.c_allocator;

    // Resolve data directory from BATTLENET_D2_DATA_DIR env var.
    const env_ptr = getenv("BATTLENET_D2_DATA_DIR");
    if (env_ptr == null) {
        logErr("d2engine: BATTLENET_D2_DATA_DIR not set\n", .{});
        std.process.exit(2);
    }
    const data_dir = std.mem.span(env_ptr.?);
    loadDataDir(gpa, data_dir) catch |err| {
        logErr("d2engine: failed to load data dir {s}: {s}\n", .{ data_dir, @errorName(err) });
        std.process.exit(3);
    };

    var games: std.AutoHashMapUnmanaged(u32, *HostedGame) = .empty;
    defer {
        var it = games.valueIterator();
        while (it.next()) |hp| {
            hp.*.deinit(gpa);
            gpa.destroy(hp.*);
        }
        games.deinit(gpa);
    }

    var req_buf: std.ArrayListUnmanaged(u8) = .empty;
    defer req_buf.deinit(gpa);

    while (true) {
        var len_bytes: [4]u8 = undefined;
        if (!readExact(0, &len_bytes)) break;
        const frame_len = std.mem.readInt(u32, &len_bytes, .little);
        if (frame_len == 0 or frame_len > 1024 * 1024) break;

        req_buf.clearRetainingCapacity();
        try req_buf.resize(gpa, frame_len);
        if (!readExact(0, req_buf.items)) break;

        const op = req_buf.items[0];
        const body = req_buf.items[1..];

        switch (op) {
            OP_PING => {
                var p: [4]u8 = undefined;
                std.mem.writeInt(u32, &p, 1, .little);
                writeFrame(REP_PONG, &p);
            },
            OP_CREATE_GAME => {
                if (body.len < 10) continue;
                const game_id = std.mem.readInt(u32, body[0..4], .little);
                const seed = std.mem.readInt(u32, body[4..8], .little);
                const diff_raw = @min(body[8], 2);
                const act = @min(body[9], 4);
                const diff: d2game.world.Difficulty = @fromBackingInt(@intCast(diff_raw));

                if (games.fetchRemove(game_id)) |old| {
                    old.value.deinit(gpa);
                    gpa.destroy(old.value);
                }

                const gi = try gpa.create(gs.GameInstance);
                gi.* = gs.GameInstance.init(gpa, game_id, seed, act, diff);
                const hg = try gpa.create(HostedGame);
                hg.* = .{ .game_id = game_id, .gi = gi };
                gi.on_monster_death = onMonsterDeath;
                gi.on_den_cleared = denCleared;
                gi.event_ctx = hg;

                var ok: u8 = 1;
                _ = gi.generateLevel() catch |err| {
                    logErr("d2engine: generateLevel game={d} seed=0x{x}: {s}\n", .{ game_id, seed, @errorName(err) });
                    ok = 0;
                };
                if (ok == 1) {
                    try games.put(gpa, game_id, hg);
                } else {
                    hg.deinit(gpa);
                    gpa.destroy(hg);
                }
                var rep: [5]u8 = undefined;
                std.mem.writeInt(u32, rep[0..4], game_id, .little);
                rep[4] = ok;
                writeFrame(REP_GAME_CREATED, &rep);
            },
            OP_DESTROY_GAME => {
                if (body.len < 4) continue;
                const game_id = std.mem.readInt(u32, body[0..4], .little);
                if (games.fetchRemove(game_id)) |old| {
                    old.value.deinit(gpa);
                    gpa.destroy(old.value);
                }
                writeFrame(REP_OK, body[0..4]);
            },
            OP_ADD_CLIENT => {
                if (body.len < 55) continue;
                const game_id = std.mem.readInt(u32, body[0..4], .little);
                const conn_id = std.mem.readInt(u32, body[4..8], .little);
                const class_id = @min(body[8], 6);
                const level = @max(@as(u8, 1), @min(body[9], 99));
                const str = std.mem.readInt(u16, body[10..12], .little);
                const dex = std.mem.readInt(u16, body[12..14], .little);
                const vit = std.mem.readInt(u16, body[14..16], .little);
                const ene = std.mem.readInt(u16, body[16..18], .little);
                const hp = std.mem.readInt(u32, body[18..22], .little);
                const maxhp = std.mem.readInt(u32, body[22..26], .little);
                const mana = std.mem.readInt(u32, body[26..30], .little);
                const maxmana = std.mem.readInt(u32, body[30..34], .little);
                const stamina = std.mem.readInt(u32, body[34..38], .little);
                const maxstamina = std.mem.readInt(u32, body[38..42], .little);
                const gold = std.mem.readInt(u32, body[42..46], .little);
                const xp = std.mem.readInt(u32, body[46..50], .little);
                const stat_pts = std.mem.readInt(u16, body[50..52], .little);
                const skill_pts = std.mem.readInt(u16, body[52..54], .little);
                const name_len = @min(@as(usize, body[54]), body.len - 55);
                const charname = body[55 .. 55 + name_len];

                const hg = games.get(game_id) orelse {
                    writeFrame(REP_OK, body[0..4]);
                    continue;
                };
                const cl = hg.gi.addClient(@intCast(conn_id), "", charname) catch |err| {
                    logErr("d2engine: addClient failed: {s}\n", .{@errorName(err)});
                    writeFrame(REP_OK, body[0..4]);
                    continue;
                };
                if (hg.gi.levels.get(cl.level_id)) |ls| {
                    if (ls.units.getPtr(cl.player_guid)) |u| {
                        u.class_id = class_id;
                        u.set(.gold, @intCast(@min(gold, 0x7fffffff)));
                        cl.learned = .{};
                        var off: usize = 55 + name_len;
                        if (off < body.len) {
                            cl.starter_received = body[off] & 1 != 0;
                            cl.expansion = body[off] & 64 != 0;
                            cl.hardcore = body[off] & 2 != 0;
                            cl.ladder = body[off] & 32 != 0;
                            const reward: i32 = @as(i32, (body[off] >> 3) & 3) * 10;
                            const resist = reward + d2game.resistPenalty(@fromBackingInt(@intCast(@backingInt(hg.gi.difficulty))));
                            for ([_]d2game.Stat{ .fireresist, .coldresist, .lightresist, .poisonresist }) |stat| u.set(stat, resist);
                            off += 1;
                        }
                        if (off + 96 <= body.len) {
                            for (0..48) |slot| cl.quests.setDone(@intCast(slot), body[off + 2 * slot] & 1 != 0);
                            off += 96;
                            if (body[55 + name_len] & 4 != 0 and off + 48 <= body.len) {
                                @memcpy(&cl.stages, body[off..][0..48]);
                                off += 48;
                            }
                        }
                        if (off + 4 <= body.len and body[55 + name_len] & 128 != 0) {
                            cl.stash_gold = std.mem.readInt(u32, body[off..][0..4], .little);
                            off += 4;
                        }
                        while (off + 3 <= body.len) : (off += 3) {
                            const id = std.mem.readInt(u16, body[off..][0..2], .little);
                            if (id == 0xffff and body.len - off == 11) {
                                hg.gi.restoreWeaponSets(cl, body[off + 2 ..][0..9]);
                                break;
                            }
                            cl.learned.?.set(id, body[off + 2]);
                        }
                        u.set(.level, level);
                        u.set(.strength, str);
                        u.set(.dexterity, dex);
                        u.set(.vitality, vit);
                        u.set(.energy, ene);
                        u.set(.maxhp, @intCast(@max(1, maxhp)));
                        u.setLife(@intCast(@max(1, @min(hp, maxhp))));
                        u.set(.maxmana, @intCast(@max(1, maxmana)));
                        u.set(.mana, @intCast(@min(mana, maxmana)));
                        u.set(.maxstamina, @intCast(@max(1, maxstamina)));
                        u.set(.stamina, @intCast(@max(1, @min(stamina, maxstamina))));
                        hg.gi.adjustPassives(u, cl.learned.?, 1);
                    }
                }
                cl.experience = xp;
                const hc = HostedClient{
                    .conn_id = conn_id,
                    .client = cl,
                    .gold = gold,
                    .stat_pts = stat_pts,
                    .skill_pts = skill_pts,
                    .stamina = stamina,
                    .maxstamina = maxstamina,
                };
                try hg.clients.put(gpa, conn_id, hc);

                var join_buf: [4096]u8 = undefined;
                const burst = hg.gi.buildJoinPackets(cl, &join_buf);

                var room_bytes: std.ArrayListUnmanaged(u8) = .empty;
                defer room_bytes.deinit(gpa);
                var rcount: u16 = 0;
                if (hg.gi.levels.get(cl.level_id)) |ls| {
                    rcount = try collectLevelAndSeamNeighbors(gpa, hg, ls, &room_bytes);
                }

                var rep: std.ArrayListUnmanaged(u8) = .empty;
                defer rep.deinit(gpa);
                var hdr: [25]u8 = undefined;
                std.mem.writeInt(u32, hdr[0..4], game_id, .little);
                std.mem.writeInt(u32, hdr[4..8], conn_id, .little);
                std.mem.writeInt(u32, hdr[8..12], cl.player_guid, .little);
                hdr[12] = levelToAct(cl.level_id);
                std.mem.writeInt(u16, hdr[13..15], cl.level_id, .little);
                std.mem.writeInt(u32, hdr[15..19], hg.gi.seed, .little);
                std.mem.writeInt(u16, hdr[19..21], @intCast(@max(0, @min(65535, cl.x))), .little);
                std.mem.writeInt(u16, hdr[21..23], @intCast(@max(0, @min(65535, cl.y))), .little);
                std.mem.writeInt(u16, hdr[23..25], rcount, .little);
                try rep.appendSlice(gpa, &hdr);
                try rep.appendSlice(gpa, room_bytes.items);
                var blen: [4]u8 = undefined;
                std.mem.writeInt(u32, &blen, @intCast(burst.len), .little);
                try rep.appendSlice(gpa, &blen);
                try rep.appendSlice(gpa, burst);
                writeFrame(REP_CLIENT_JOINED, rep.items);
            },
            OP_REMOVE_CLIENT => {
                if (body.len < 8) {
                    writeFrame(REP_OK, &.{ 0, 0, 0, 0 });
                    continue;
                }
                const game_id = std.mem.readInt(u32, body[0..4], .little);
                const conn_id = std.mem.readInt(u32, body[4..8], .little);
                var replied = false;
                if (games.get(game_id)) |hg| {
                    if (hg.clients.fetchRemove(conn_id)) |kv| {
                        var hc = kv.value;
                        sendSnapshot(hg, &hc);
                        hg.gi.removeClient(hc.client);
                        replied = true;
                    }
                }
                if (!replied) writeFrame(REP_OK, body[0..4]);
            },
            OP_PARTY => {
                if (body.len != 10) continue;
                if (games.get(std.mem.readInt(u32, body[0..4], .little))) |hg| {
                    if (hg.clients.getPtr(std.mem.readInt(u32, body[4..8], .little))) |hc| {
                        hc.party = std.mem.readInt(u16, body[8..10], .little);
                        hc.client.party = hc.party;
                    }
                }
            },
            OP_STAGE_DROP, OP_PUBLISH_DROP, OP_DEATH_GOLD => {
                var reply: [9]u8 = @splat(0);
                defer writeFrame(REP_OK, &reply);
                if (body.len < 8) continue;
                @memcpy(reply[0..8], body[0..8]);
                const hg = games.get(std.mem.readInt(u32, body[0..4], .little)) orelse continue;
                const hc = hg.clients.getPtr(std.mem.readInt(u32, body[4..8], .little)) orelse continue;
                if (op == OP_DEATH_GOLD) {
                    if (body.len == 12 and hg.gi.publishDeathGold(hc.client, std.mem.readInt(u32, body[8..12], .little))) reply[8] = 1;
                    continue;
                }
                if (op == OP_PUBLISH_DROP) {
                    const drop = hc.staged orelse continue;
                    const ls = hg.gi.levels.get(drop.level) orelse continue;
                    ls.ground_items.append(gpa, drop.item) catch continue;
                    hc.staged = null;
                    reply[8] = 1;
                    continue;
                }
                if (hc.staged != null or body.len < 9) continue;
                const cmd = body[8..];
                const level = hc.client.level_id;
                const ls = hg.gi.levels.get(level) orelse continue;
                const before = ls.ground_items.items.len;
                // The command and pop run in one dispatch. No tick, pickup or
                // other client command can observe the uncommitted pile.
                switch (cmd[0]) {
                    0x17 => {
                        if (cmd.len != 5 and cmd.len != 17) continue;
                        _ = hg.gi.handleCommand(hc.client, cmd);
                    },
                    0x47 => hg.gi.goldCommand(hc.client, cmd),
                    0x5e => {
                        if (cmd.len != 33 or cmd[13] != 255) continue;
                        hg.gi.controllerBatch(hc.client, cmd);
                    },
                    else => continue,
                }
                if (ls.ground_items.items.len == before) {
                    reply[8] = 2; // Rejected or replayed request.
                    continue;
                }
                hc.staged = .{ .level = level, .item = ls.ground_items.pop().? };
                reply[8] = 1;
            },
            OP_CLIENT_CMD => {
                if (body.len < 9) continue;
                const game_id = std.mem.readInt(u32, body[0..4], .little);
                const conn_id = std.mem.readInt(u32, body[4..8], .little);
                const cmd_bytes = body[8..];
                if (games.get(game_id)) |hg| {
                    if (hg.clients.getPtr(conn_id)) |hc| {
                        const prev_lvl = hc.client.level_id;
                        // Hosted gold commands retain the Switch balance fields.
                        if (cmd_bytes[0] == 0x27 or cmd_bytes[0] == 0x47) {
                            hg.gi.goldCommand(hc.client, cmd_bytes);
                        } else if (cmd_bytes[0] == 0x37) {
                            hg.gi.npcTravel(hc.client, cmd_bytes);
                        } else if (cmd_bytes[0] == 0x2e) {
                            hg.gi.questService(hc.client, cmd_bytes);
                        } else if (cmd_bytes[0] == 0x1c and cmd_bytes.len == 9) {
                            const slot = std.mem.readInt(u32, cmd_bytes[5..9], .little);
                            if (slot == 0 or slot > 12) continue;
                            const worn = hc.client.equipped.get(@intCast(slot)) orelse continue;
                            const id = std.mem.readInt(u32, cmd_bytes[1..5], .little);
                            if (id != 0xffffffff and worn.guid != id) continue;
                            _ = hg.gi.handleCommand(hc.client, &.{ 0x1c, @intCast(slot), 0 });
                        } else if (cmd_bytes[0] == 0x51 or cmd_bytes[0] == 0x5b) {
                            hg.gi.hirelingGear(hc.client, cmd_bytes);
                        } else if ((cmd_bytes[0] == 0x19 and cmd_bytes.len == 17) or cmd_bytes[0] == 0x1b or cmd_bytes[0] == 0x50 or cmd_bytes[0] == 0x4e or cmd_bytes[0] == 0x5d or cmd_bytes[0] == 0x24 or cmd_bytes[0] == 0x5e or cmd_bytes[0] == 0x45 or cmd_bytes[0] == 0x46 or cmd_bytes[0] == 0x55 or cmd_bytes[0] == 0x53 or cmd_bytes[0] == 0x5a or cmd_bytes[0] == 0x1e) {
                            hg.gi.controllerBatch(hc.client, cmd_bytes);
                        } else if (cmd_bytes[0] == 0x54 or cmd_bytes[0] == 0x56 or cmd_bytes[0] == 0x57 or cmd_bytes[0] == 0x58) {
                            hg.gi.controllerGear(hc.client, cmd_bytes);
                        } else if (cmd_bytes[0] == 0x1d) {
                            // Validate the requested slot before forwarding the two GUIDs.
                            if (cmd_bytes.len != 13) continue;
                            const slot = std.mem.readInt(u32, cmd_bytes[9..13], .little);
                            if (slot == 0 or slot > 12) continue;
                            const worn = hc.client.equipped.get(@intCast(slot)) orelse continue;
                            if (worn.guid != std.mem.readInt(u32, cmd_bytes[5..9], .little)) continue;
                            _ = hg.gi.handleCommand(hc.client, cmd_bytes[0..9]);
                        } else _ = hg.gi.handleCommand(hc.client, cmd_bytes);
                        if (hc.client.level_id != prev_lvl) {
                            emitLevelRooms(gpa, hg, hc);
                        }
                    }
                }
            },
            OP_CLIENT_POS => {
                if (body.len < 12) continue;
                const game_id = std.mem.readInt(u32, body[0..4], .little);
                const conn_id = std.mem.readInt(u32, body[4..8], .little);
                const x = std.mem.readInt(u16, body[8..10], .little);
                const y = std.mem.readInt(u16, body[10..12], .little);
                if (games.get(game_id)) |hg| {
                    if (hg.clients.getPtr(conn_id)) |hc| {
                        if (hg.gi.levels.get(hc.client.level_id)) |ls| {
                            if (ls.units.getPtr(hc.client.player_guid)) |u| {
                                if (!u.isAlive()) continue;
                                if (u.x != x or u.y != y) u.analog_move_frame = hg.gi.tick_count + 1;
                                u.x = x;
                                u.y = y;
                                // Stick movement supersedes any previous walk or pickup.
                                hc.client.pickup_target = 0;
                                _ = ls.targets.remove(hc.client.player_guid);
                                hc.client.x = x;
                                hc.client.y = y;
                                ls.settle(hc.client.player_guid, u);
                            }
                            // Check if player walked across an outdoor level seam into an adjacent level.
                            if (ls.level) |lvl| {
                                const lx: i32 = @as(i32, x) - lvl.origin_x * 5;
                                const ly: i32 = @as(i32, y) - lvl.origin_y * 5;
                                const w_sub: i32 = lvl.w;
                                const h_sub: i32 = lvl.h;
                                if (lx < 0 or ly < 0 or lx >= w_sub or ly >= h_sub) {
                                    var matched_dest: u16 = 0;
                                    // Prefer exact world bounding-box containment on any seam neighbor.
                                    for (lvl.exits) |ex| {
                                        if (ex.kind != .seam or ex.to_level <= 0) continue;
                                        const dest: u16 = @intCast(ex.to_level);
                                        if (hg.gi.levels.get(dest)) |dls| {
                                            if (dls.level) |dlvl| {
                                                const dlx: i32 = @as(i32, x) - dlvl.origin_x * 5;
                                                const dly: i32 = @as(i32, y) - dlvl.origin_y * 5;
                                                if (dlx >= 0 and dly >= 0 and dlx < dlvl.w and dly < dlvl.h) {
                                                    matched_dest = dest;
                                                    break;
                                                }
                                            }
                                        }
                                    }
                                    if (matched_dest == 0) {
                                        for (lvl.exits) |ex| {
                                            if (ex.kind != .seam or ex.to_level <= 0) continue;
                                            const dx = lx - ex.x;
                                            const dy = ly - ex.y;
                                            if (dx * dx + dy * dy <= 60 * 60) {
                                                matched_dest = @intCast(ex.to_level);
                                                break;
                                            }
                                        }
                                    }
                                    if (matched_dest != 0) {
                                        hg.gi.warpClient(hc.client, matched_dest);
                                        if (hc.client.level_id != matched_dest) continue;
                                        if (hg.gi.levels.get(matched_dest)) |dls| {
                                            if (dls.units.getPtr(hc.client.player_guid)) |du| {
                                                du.x = x;
                                                du.y = y;
                                                hc.client.x = x;
                                                hc.client.y = y;
                                                dls.settle(hc.client.player_guid, du);
                                            }
                                        }
                                        emitLevelRooms(gpa, hg, hc);
                                    }
                                }
                            }
                        }
                    }
                }
            },
            OP_CLIENT_STAT => {
                if (body.len < 12) {
                    writeFrame(REP_OK, &.{ 0, 0, 0, 0 });
                    continue;
                }
                const game_id = std.mem.readInt(u32, body[0..4], .little);
                const conn_id = std.mem.readInt(u32, body[4..8], .little);
                const stat_id = std.mem.readInt(u16, body[8..10], .little);
                const count = @max(@as(u16, 1), std.mem.readInt(u16, body[10..12], .little));
                var replied = false;
                if (games.get(game_id)) |hg| {
                    if (hg.clients.getPtr(conn_id)) |hc| {
                        if (stat_id >= 0x8000 and hc.skill_pts > 0) {
                            const id = stat_id & 0x7fff;
                            if (hc.client.learned) |*book| {
                                const rank = book.base(id);
                                const zone = hg.gi.levels.get(hc.client.level_id) orelse {
                                    writeFrame(REP_OK, body[0..4]);
                                    continue;
                                };
                                const player = zone.units.getPtr(hc.client.player_guid) orelse {
                                    writeFrame(REP_OK, body[0..4]);
                                    continue;
                                };
                                if (gs.online.canLearn(book, id, player.get(.level)) and rank < 20 and count == rank + 1) {
                                    hg.gi.adjustPassives(player, book.*, -1);
                                    book.set(id, @intCast(count));
                                    hg.gi.adjustPassives(player, book.*, 1);
                                    hg.gi.refreshEquipmentSkills(hc.client, player);
                                    hc.skill_pts -= 1;
                                }
                            }
                        }
                        const spend = if (stat_id < 4) @min(count, hc.stat_pts) else 0;
                        if (spend > 0) {
                            if (hg.gi.levels.get(hc.client.level_id)) |ls| {
                                if (ls.units.getPtr(hc.client.player_guid)) |u| {
                                    const class: d2game.derive.Class = @fromBackingInt(@intCast(@as(u8, @intCast(u.class_id))));
                                    const old = d2game.derive.derive(class, u.get(.level), u.get(.vitality), u.get(.energy));
                                    switch (stat_id) {
                                        0 => u.set(.strength, u.get(.strength) + spend),
                                        1 => {
                                            u.set(.energy, u.get(.energy) + spend);
                                            const next = d2game.derive.derive(class, u.get(.level), u.get(.vitality), u.get(.energy));
                                            u.set(.maxmana, u.get(.maxmana) + next.max_mana - old.max_mana);
                                            u.set(.mana, u.get(.maxmana));
                                        },
                                        2 => u.set(.dexterity, u.get(.dexterity) + spend),
                                        3 => {
                                            u.set(.vitality, u.get(.vitality) + spend);
                                            const next = d2game.derive.derive(class, u.get(.level), u.get(.vitality), u.get(.energy));
                                            u.set(.maxhp, u.get(.maxhp) + next.max_life - old.max_life);
                                            u.setLife(u.get(.maxhp));
                                            hc.maxstamina += @intCast(@max(0, next.max_stamina - old.max_stamina));
                                            u.set(.maxstamina, @intCast(hc.maxstamina));
                                            u.set(.stamina, @intCast(hc.maxstamina));
                                            hc.stamina = hc.maxstamina;
                                        },
                                        else => {},
                                    }
                                    hc.stat_pts -= spend;
                                }
                            }
                        }
                        sendSnapshot(hg, hc);
                        replied = true;
                    }
                }
                if (!replied) writeFrame(REP_OK, body[0..4]);
            },
            OP_CLIENT_WARP => {
                if (body.len < 10) continue;
                const game_id = std.mem.readInt(u32, body[0..4], .little);
                const conn_id = std.mem.readInt(u32, body[4..8], .little);
                const dest_level = std.mem.readInt(u16, body[8..10], .little);
                if (games.get(game_id)) |hg| {
                    if (hg.clients.getPtr(conn_id)) |hc| {
                        hg.gi.warpClient(hc.client, dest_level);
                        if (hc.client.level_id != dest_level) continue;
                        if (isTownLevel(dest_level)) {
                            if (hg.gi.levels.get(hc.client.level_id)) |ls| {
                                if (ls.units.getPtr(hc.client.player_guid)) |u| {
                                    u.setLife(u.get(.maxhp));
                                    u.set(.mana, u.get(.maxmana));
                                    hc.stamina = hc.maxstamina;
                                    u.set(.stamina, u.get(.maxstamina));
                                    ls.cure(hc.client.player_guid);
                                    hc.client.last_hp = -1;
                                }
                            }
                        }
                        emitLevelRooms(gpa, hg, hc);
                    }
                }
            },
            OP_CLIENT_HEAL => {
                if (body.len < 8) continue;
                const game_id = std.mem.readInt(u32, body[0..4], .little);
                const conn_id = std.mem.readInt(u32, body[4..8], .little);
                if (games.get(game_id)) |hg| {
                    if (hg.clients.getPtr(conn_id)) |hc| {
                        if (hg.gi.levels.get(hc.client.level_id)) |ls| {
                            if (ls.units.getPtr(hc.client.player_guid)) |u| {
                                u.setLife(u.get(.maxhp));
                                u.set(.mana, u.get(.maxmana));
                                hc.stamina = hc.maxstamina;
                                u.set(.stamina, u.get(.maxstamina));
                                ls.cure(hc.client.player_guid);
                                hc.client.last_hp = -1;
                            }
                        }
                    }
                }
            },
            OP_TICK_ALL => {
                const target_game = if (body.len >= 4) std.mem.readInt(u32, body[0..4], .little) else 0;
                if (target_game != 0) {
                    if (games.get(target_game)) |hg| {
                        g_active_game_id = hg.game_id;
                        tickHosted(hg);
                    }
                } else {
                    var git = games.valueIterator();
                    while (git.next()) |hp| {
                        const hg = hp.*;
                        g_active_game_id = hg.game_id;
                        tickHosted(hg);
                    }
                }
                var rep: [4]u8 = undefined;
                std.mem.writeInt(u32, &rep, target_game, .little);
                writeFrame(REP_TICK_DONE, &rep);
            },
            OP_QUERY_SNAP => {
                if (body.len < 8) {
                    writeFrame(REP_OK, &.{ 0, 0, 0, 0 });
                    continue;
                }
                const game_id = std.mem.readInt(u32, body[0..4], .little);
                const conn_id = std.mem.readInt(u32, body[4..8], .little);
                var replied = false;
                if (games.get(game_id)) |hg| {
                    if (hg.clients.getPtr(conn_id)) |hc| {
                        sendSnapshot(hg, hc);
                        replied = true;
                    }
                }
                if (!replied) writeFrame(REP_OK, body[0..4]);
            },
            OP_LOAD_STATE => {
                if (body.len < 11) {
                    writeFrame(REP_OK, &.{ 0, 0, 0, 0 });
                    continue;
                }
                const game_id = std.mem.readInt(u32, body[0..4], .little);
                const conn_id = std.mem.readInt(u32, body[4..8], .little);
                if (games.get(game_id)) |hg| {
                    if (hg.clients.getPtr(conn_id)) |hc| {
                        var off: usize = 8;
                        const shared = body[off] & 128 != 0;
                        const balances = body[off] & 64 != 0;
                        const past = body[off] & 32 != 0;
                        const tab_count: usize = if (past) 6 else if (shared) 3 else 0;
                        const has_merc = body[off] & 31;
                        off += 1;
                        // Validate the entire record layout before restoring any unit.
                        const count_off = off + @as(usize, has_merc) * 16;
                        if ((past and !balances) or (balances and !shared) or has_merc > 1 or count_off + 2 > body.len) {
                            writeFrame(REP_OK, &.{});
                            continue;
                        }
                        const expected: usize = std.mem.readInt(u16, body[count_off..][0..2], .little);
                        const end = count_off + 2 + expected * item_record_size;
                        if (expected > (if (past) @as(usize, 800) else 512) or body.len != end + (if (balances) 4 * tab_count else 0)) {
                            writeFrame(REP_OK, &.{});
                            continue;
                        }
                        var gold: [6]u32 = @splat(0);
                        if (balances) {
                            for (gold[0..tab_count], 0..) |*amount, i| amount.* = std.mem.readInt(u32, body[end + 4 * i ..][0..4], .little);
                            if (@max(gold[0], gold[1], gold[2], gold[3], gold[4], gold[5]) > 2500000) {
                                writeFrame(REP_OK, &.{});
                                continue;
                            }
                        }
                        var slots: [800]gs.GameInstance.RestoreSlot = undefined;
                        for (slots[0..expected], 0..) |*slot, i| {
                            const rec = body[count_off + 2 + i * item_record_size ..];
                            slot.* = .{ .container = rec[0], .body_loc = rec[1], .x = rec[2], .y = rec[3], .code = rec[4..8].* };
                        }
                        const with_merc = has_merc != 0 and std.mem.readInt(u16, body[off..][0..2], .little) != 0;
                        hg.gi.prepareRestore(hc.client, slots[0..expected], with_merc, tab_count) catch {
                            writeFrame(REP_OK, &.{});
                            continue;
                        };
                        if (has_merc != 0) {
                            const kind = std.mem.readInt(u16, body[off..][0..2], .little);
                            const hire_id = std.mem.readInt(u16, body[off + 2 ..][0..2], .little);
                            const name_id = std.mem.readInt(u16, body[off + 4 ..][0..2], .little);
                            const mseed = std.mem.readInt(u32, body[off + 6 ..][0..4], .little);
                            const mlvl = body[off + 10];
                            const mxp = std.mem.readInt(u32, body[off + 11 ..][0..4], .little);
                            const malive = body[off + 15] & 1 != 0;
                            const profile = body[off + 15] >> 1;
                            if (!gs.online.validProfile(kind, if (profile == 0) gs.online.legacyProfile(kind) else profile)) {
                                writeFrame(REP_OK, &.{});
                                continue;
                            }
                            off += 16;
                            hg.gi.loadPersistedMerc(hc.client, kind, profile, hire_id, name_id, mseed, mlvl, mxp, malive);
                        }
                        off += 2;
                        for (slots[0..expected]) |slot| {
                            const rec = body[off .. off + item_record_size];
                            off += item_record_size;
                            var fillers: [6]gs.Filler = @splat(.{});
                            for (&fillers, 0..) |*f, k| @memcpy(&f.bytes, rec[55 + k * 32 ..][0..32]);
                            var mods: [11]u16 = undefined;
                            for (&mods, 0..) |*id, j| id.* = std.mem.readInt(u16, rec[27 + j * 2 ..][0..2], .little);
                            hg.gi.loadPersistedItem(
                                hc.client,
                                slot,
                                std.mem.readInt(i32, rec[8..12], .little),
                                rec[12],
                                rec[13],
                                std.mem.readInt(u16, rec[14..16], .little),
                                std.mem.readInt(u16, rec[16..18], .little),
                                std.mem.readInt(u16, rec[18..20], .little),
                                std.mem.readInt(u16, rec[20..22], .little),
                                std.mem.readInt(u32, rec[22..26], .little),
                                rec[26],
                                rec[49],
                                std.mem.readInt(u16, rec[50..52], .little),
                                rec[52],
                                mods,
                                rec[name_offset..charge_offset].*,
                                rec[charge_offset..item_record_size].*,
                                fillers,
                                std.mem.readInt(u16, rec[53..55], .little),
                            );
                        }
                        if (hg.gi.levels.get(hc.client.level_id)) |zone| {
                            if (zone.units.getPtr(hc.client.player_guid)) |player| hg.gi.refreshEquipmentSkills(hc.client, player);
                        }
                        if (!hc.client.starter_received) hg.gi.ensureStarterPortalTome(hc.client);
                        if (shared) {
                            hc.client.shared_gold = gold;
                            for (gold, 0..) |amount, i| {
                                if (amount != 0) hg.gi.sendSharedGold(hc.client, i);
                            }
                            var reply: [32]u8 = undefined;
                            @memcpy(reply[0..8], body[0..8]);
                            for (hc.client.shared_ids, 0..) |id, index| std.mem.writeInt(u32, reply[8 + 4 * index ..][0..4], id, .little);
                            writeFrame(REP_OK, reply[0 .. 8 + tab_count * 4]);
                            continue;
                        }
                        writeFrame(REP_OK, body[0..8]);
                        continue;
                    }
                }
                writeFrame(REP_OK, &.{});
            },
            OP_QUERY_STATE => {
                if (body.len < 8) {
                    writeFrame(REP_OK, &.{ 0, 0, 0, 0 });
                    continue;
                }
                const game_id = std.mem.readInt(u32, body[0..4], .little);
                const conn_id = std.mem.readInt(u32, body[4..8], .little);
                var replied = false;
                if (games.get(game_id)) |hg| {
                    if (hg.clients.getPtr(conn_id)) |hc| {
                        sendClientState(gpa, hg, hc);
                        replied = true;
                    }
                }
                if (!replied) writeFrame(REP_OK, body[0..4]);
            },
            else => {},
        }
    }
}
