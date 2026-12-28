//! Unit selection queries — pure spatial lookups over the host's live unit set.
//!
//! The host owns unit storage (a map or array); these helpers take its iterator plus a
//! predicate and RETURN the chosen unit pointer. Nothing is mutated. Mirrors the lib's
//! "pure decision, host applies" split: the query decides, the host acts on the result.

const std = @import("std");
const unit = @import("unit.zig");
const Unit = unit.Unit;

/// Switch 0x5c6e90 measures the gap between unit footprints. Near
/// offsets use a discrete table, including an explicit overlapping region.
pub fn meleeDistance(dx: u32, dy: u32, a: i32, b: i32) i32 {
    const near = [8][8]i8{
        .{ -1, -1, -1, 0, 2, 4, 6, 8 },
        .{ -1, -1, 0, 1, 2, 4, 6, 8 },
        .{ -1, 0, 0, 2, 3, 5, 7, 8 },
        .{ 0, 1, 2, 2, 4, 5, 7, 8 },
        .{ 2, 2, 3, 4, 5, 6, 7, 9 },
        .{ 4, 4, 5, 5, 6, 7, 8, 9 },
        .{ 6, 6, 7, 7, 7, 8, 10, 10 },
        .{ 8, 8, 8, 8, 9, 9, 10, 11 },
    };
    if (dx < 8 and dy < 8 and a <= 3 and b <= 3) {
        const d: i32 = near[dy][dx];
        if (d < 0) return 0;
        const large: i32 = @intFromBool(a == 3 or b == 3);
        const small: i32 = @intFromBool(a < 2 or b < 2);
        return @max(0, d - large) + small;
    }
    const size = @divTrunc(a, 2) + @divTrunc(b, 2);
    const x = @max(0, @as(i32, @intCast(dx)) - size);
    const y = @max(0, @as(i32, @intCast(dy)) - size);
    return 2 * @max(x, y) + @min(x, y);
}

test "melee distance handles overlapping, diagonal, large and distant units" {
    for (0..12) |x| {
        for (0..12) |y| {
            const dx: u32 = @intCast(x);
            const dy: u32 = @intCast(y);
            try std.testing.expectEqual(meleeDistance(dx, dy, 3, 1), meleeDistance(dy, dx, 1, 3));
        }
    }
    try std.testing.expectEqual(0, meleeDistance(2, 0, 2, 1));
    try std.testing.expectEqual(1, meleeDistance(3, 1, 2, 2));
    try std.testing.expectEqual(2, meleeDistance(3, 3, 2, 2));
    try std.testing.expectEqual(1, meleeDistance(3, 3, 2, 3));
    try std.testing.expectEqual(3, meleeDistance(3, 3, 2, 1));
    try std.testing.expectEqual(11, meleeDistance(7, 7, 2, 2));
    try std.testing.expectEqual(14, meleeDistance(8, 4, 2, 2));
}

/// Squared distance between two points (world subtiles). i64 avoids the i32 overflow a
/// far-apart pair would hit.
pub fn dist2(ax: i32, ay: i32, bx: i32, by: i32) i64 {
    const dx: i64 = ax - bx;
    const dy: i64 = ay - by;
    return dx * dx + dy * dy;
}

/// Nearest unit to (x,y) among those `iter` yields for which `accept` is true. `iter` is any
/// pointer exposing `next() ?*Unit` (e.g. an AutoHashMap ValueIterator); it is consumed.
/// Returns the winning `*Unit` (the host may then target/mutate it), or null.
pub fn nearestMatching(iter: anytype, x: i32, y: i32, accept: *const fn (*const Unit) bool) ?*Unit {
    var best: ?*Unit = null;
    var best_d2: i64 = std.math.maxInt(i64);
    while (iter.next()) |u| {
        if (!accept(u)) continue;
        const d = dist2(u.x, u.y, x, y);
        if (d < best_d2) {
            best_d2 = d;
            best = u;
        }
    }
    return best;
}

/// Predicate: a live player unit (the monster-AI target filter).
pub fn isLivePlayer(u: *const Unit) bool {
    return u.unit_type == .player and u.isAlive();
}

/// Predicate: a live monster unit.
pub fn isLiveMonster(u: *const Unit) bool {
    return u.unit_type == .monster and u.isAlive();
}

/// The Act V field troops fight alongside players without a pet owner.
pub fn isBarbarianAlly(u: *const Unit) bool {
    return u.unit_type == .monster and (u.class_id == 522 or u.class_id == 523) and !u.isPet();
}

/// Predicate: a live HOSTILE monster (no owner) — a pet's/player's attack target. Excludes summoned
/// minions and monsters currently SUBMERGED (a burrowed SandRaider can't be targeted until it surfaces).
pub fn isHostileMonster(u: *const Unit) bool {
    return u.unit_type == .monster and u.isAlive() and u.owner_id == unit.NO_OWNER and u.conversion == null and !u.outOfReach() and !u.noncombatant and !isBarbarianAlly(u);
}

/// Predicate: a live summoned PET (a monster carrying an owner). Excluded from a player's own attacks.
pub fn isPet(u: *const Unit) bool {
    return u.unit_type == .monster and u.isAlive() and u.owner_id != unit.NO_OWNER;
}

/// Predicate: anything a hostile monster may attack, including captive Barbarians. Lets monster
/// AI go after skeletons/golems/valkyries standing between it and the player, not only the player.
pub fn isMonsterEnemy(u: *const Unit) bool {
    if (u.isPet() and (u.class_id >= 410 and u.class_id <= 413 or u.class_id == 415 or u.class_id == 416)) return false;
    return isLivePlayer(u) or (isLiveMonster(u) and !u.outOfReach() and (isBarbarianAlly(u) or (u.noncombatant and u.class_id == 534) or u.conversion != null or (u.isPet() and u.raven_attacks == null)));
}

pub fn isEnemyOfCaster(caster: *const Unit, target: *const Unit) bool {
    if (target == caster) return false;
    if (isBarbarianAlly(caster) or caster.isPet() or caster.conversion != null) return isHostileMonster(target);
    return isMonsterEnemy(target) or (isHostileMonster(target) and (caster.attacksBothSides() or target.attacksBothSides()));
}

const testing = std.testing;

test "owner_id tells friend from foe: hostile-monster / pet / monster-enemy predicates" {
    var enemy = Unit.init(.monster); // owner_id defaults to NO_OWNER => hostile
    var pet = Unit.init(.monster);
    pet.owner_id = 42; // a summoner's minion
    var player = Unit.init(.player);
    inline for (.{ &enemy, &pet, &player }) |u| {
        u.set(.maxhp, 10);
        u.setLife(10);
    }

    // A pet's attack target = a hostile monster only (never the player, never another pet).
    try testing.expect(isHostileMonster(&enemy));
    try testing.expect(!isHostileMonster(&pet));
    try testing.expect(!isHostileMonster(&player));

    try testing.expect(isPet(&pet));
    try testing.expect(!isPet(&enemy));
    try testing.expect(!isPet(&player));

    // A hostile monster's target = the player OR a pet, but not another hostile monster.
    try testing.expect(isMonsterEnemy(&player));
    try testing.expect(isMonsterEnemy(&pet));
    try testing.expect(!isMonsterEnemy(&enemy));

    try testing.expect(isEnemyOfCaster(&pet, &enemy));
    try testing.expect(!isEnemyOfCaster(&pet, &player));
    try testing.expect(!isEnemyOfCaster(&pet, &pet));
    try testing.expect(isEnemyOfCaster(&enemy, &pet));
    try testing.expect(isEnemyOfCaster(&enemy, &player));

    // A dead pet is neither a valid target nor counted as a pet.
    pet.setLife(0);
    try testing.expect(!isPet(&pet));
    try testing.expect(!isMonsterEnemy(&pet));
}

test "submerged monster is untargetable (burrow invulnerability)" {
    var mon = Unit.init(.monster);
    mon.set(.maxhp, 10);
    mon.setLife(10);
    try testing.expect(isHostileMonster(&mon)); // surfaced -> targetable
    mon.submerged = true;
    try testing.expect(!isHostileMonster(&mon)); // underground -> cannot be targeted
    mon.submerged = false;
    try testing.expect(isHostileMonster(&mon)); // surfaces again -> targetable
}

const SliceIter = struct {
    items: []Unit,
    i: usize = 0,
    fn next(self: *SliceIter) ?*Unit {
        if (self.i >= self.items.len) return null;
        defer self.i += 1;
        return &self.items[self.i];
    }
};

test "nearestMatching returns the closest live player, ignoring monsters + the dead" {
    var units = [_]Unit{ Unit.init(.player), Unit.init(.monster), Unit.init(.player), Unit.init(.player) };
    units[0].x = 100; // live player, far
    units[0].y = 0;
    units[0].setLife(10);
    units[1].x = 3; // monster right next to origin — must be ignored
    units[1].y = 0;
    units[1].setLife(10);
    units[2].x = 20; // closest live player
    units[2].y = 0;
    units[2].setLife(10);
    units[3].x = 5; // dead player — ignored
    units[3].y = 0;
    units[3].setLife(0);

    var it = SliceIter{ .items = &units };
    const got = nearestMatching(&it, 0, 0, isLivePlayer).?;
    try testing.expectEqual(@as(i32, 20), got.x);
}

test "nearestMatching with no match returns null" {
    var units = [_]Unit{Unit.init(.monster)};
    units[0].setLife(10);
    var it = SliceIter{ .items = &units };
    try testing.expectEqual(@as(?*Unit, null), nearestMatching(&it, 0, 0, isLivePlayer));
}

test "dist2 is exact and overflow-safe for large coordinates" {
    try testing.expectEqual(@as(i64, 25), dist2(0, 0, 3, 4));
    try testing.expectEqual(@as(i64, 2_000_000_000), dist2(0, 0, 40000, 20000));
}
