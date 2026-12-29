//! Monster AI decision core — a pure state-machine step for a single monster.
//!
//! Ghidra session 62fbfe69, 1.14d Game.exe: the aggro / approach / melee-cadence loop is a
//! slice-level approximation of the monster AI srvdofunc path (AI_*); exact per-AI behaviours
//! (fleeing, casting, packs) are a TODO. The host iterates its unit set, supplies each monster
//! its nearest player and the shared config, and EXECUTES the returned AiAction (move via
//! Unit.stepToward, attack via combat.attackAndApply). decideMonster only decides; it mutates
//! the passed-in per-monster AI state and nothing else.

const unit = @import("unit.zig");
const Unit = unit.Unit;

/// Tunables the host shares across every monster (were hardcoded in the game host).
pub const AiConfig = struct {
    /// Aggro radius (world subtiles): a monster only pursues a player inside this range.
    aggro_radius: i32 = 80,
    /// Melee reach (world subtiles).
    melee_range: i32 = 8,
    /// Movement per tick (world subtiles).
    monster_step: i32 = 5,
    /// Ticks between a monster's melee swings.
    attack_interval: u64 = 8,
};

pub const State = enum { idle, approach, attack };

/// Per-monster AI state the host stores and threads back in each tick.
pub const MonsterAI = struct {
    pub const Charge = struct {
        target: u32,
        skill: u16,
        bonus: i32,
        x: i32,
        y: i32,
        dx: i32,
        dy: i32,
        steps: i32,
        index: i32 = 0,

        // Round both coordinates from the origin to preserve the original
        // line even when the target moves sideways during the rush.
        pub fn point(self: Charge, i: i32) [2]i32 {
            return .{
                self.x + @divFloor(self.dx * i + @divTrunc(self.steps, 2), self.steps),
                self.y + @divFloor(self.dy * i + @divTrunc(self.steps, 2), self.steps),
            };
        }
    };

    state: State = .idle,
    next_attack_tick: u64 = 0,
    approach_until: u64 = 0,
    run_pursuit: bool = false,
    last_run_step: ?u64 = null,
    burst_count: u8 = 0,
    spray: ?struct { target: u32, start: u64, speed: u16, dx: i32, dy: i32, index: u8 = 0 } = null,
    chilling_armor: ?struct { armor: i32, expires: u64 } = null,
    retreat_steps: u8 = 0,
    observed_life: i32 = 0,
    roost_until: u64 = 0,
    roost_regen: i32 = 0,
    food_target: ?u32 = null,
    corpse_loaded: bool = false,
    decision_seed: ?@import("rng.zig").Seed = null,
    diablo_slot: u8 = 0,
    prison: ?struct { caster: u32, expires: u64 } = null,
    prison_until: u64 = 0,
    rock_until: u64 = 0,
    next_rock: u64 = 0,
    next_nova: u64 = 0,
    next_firewall: u64 = 0,
    frenzy_until: u64 = 0,
    frenzy_speed: i32 = 0,
    frenzy_hits_left: u8 = 0,
    frenzy_target: u32 = 0,
    leap: ?struct { from_x: i32, from_y: i32, x: i32, y: i32, due: u64, target: ?u32 = null, start: u64 = 0, speed: u16 = 100 } = null,
    whirlwind: ?struct { path: Charge, start: u64, speed: u16 } = null,
    shout: ?struct { expires: u64, armor: i32 } = null,
    charge: ?Charge = null,
    next_charge_check: u64 = 0,
    wisp_hidden: bool = false,
    next_inferno: u64 = 0,
    breath: ?struct {
        target: u32,
        skill: u16,
        first: u64,
        next: u64,
        end: u64,
        spacing: u64,
        reach: i32,
    } = null,
    melee_sequence: ?struct {
        start: u64,
        target: u32,
        speed: u16,
        skill: u16,
        hit: u8 = 0,
    } = null,
    scarab_jab: ?struct { due: u64, target: u32 } = null,
    hydra_rank: i32 = 0,
    summon_rank: i32 = 0,
    mage_kind: u2 = 0,
    mage_rank: i32 = 0,
    fire_rank: i32 = 0,
    heal_fraction: i32 = 0,
    slow_pct: i32 = 0,
    slow_until: u64 = 0,
    rage_until: u64 = 0,
    shadow_followup: ?struct { target: u32, due: u64 } = null,
    dragon_flight_until: u64 = 0,
    recycle: ?struct { corpse: u32, due: u64 } = null,
    next_support_tick: u64 = 0,
    next_spawn_tick: ?u64 = null,
    spawned: i32 = 0,
    close_after_retreat: bool = false,
    walk_until: u64 = 0,
    walk_rate: i32 = 0,
    step_percent: i32 = 100,
    swooping: bool = false,
    flight_until: u64 = 0,
    reversed_step: bool = false,
    walk_delta: [2]i32 = .{ 0, 0 },
    walk_remainder: i32 = 0,

    last_teleport: ?u64 = null,
    next_escape_check: u64 = 0,

    /// Keep sub-frame rounding error only while walking continuously at
    /// the same speed. Never accumulate credit while idle or above 25 cells/s.
    pub fn scheduleStep(self: *MonsterAI, now: u64, distance: i32, rate: i32) void {
        const carry = if (self.walk_until == now and self.walk_rate == rate) self.walk_remainder else 0;
        const cost = @max(rate, distance) + carry;
        const frames = @divTrunc(cost + @divTrunc(rate, 2), rate);
        self.walk_until = now + @as(u64, @intCast(frames));
        self.walk_rate = rate;
        self.walk_remainder = cost - frames * rate;
    }
};

/// What the host should do with this monster this tick.
pub const AiAction = union(enum) {
    idle,
    approach: struct { tx: i32, ty: i32 },
    attack,
};

/// Decide a monster's action for tick `tick` given its `nearest_player` (null = none in the
/// level). Updates `state` (aggro state + the swing-cooldown stamp); returns the action for
/// the host to execute. `.attack` is only returned when a swing is off cooldown — in reach
/// but cooling down yields `.idle` (hold position, no swing), matching the game host.
pub fn decideMonster(m: *const Unit, nearest_player: ?*const Unit, cfg: AiConfig, tick: u64, state: *MonsterAI) AiAction {
    return decideInRange(m, nearest_player, cfg, tick, state, null);
}

/// Hosts with unit footprints supply the result of their contact and
/// projectile checks. Standalone simulations can use the radius fallback.
pub fn decideInRange(m: *const Unit, nearest_player: ?*const Unit, cfg: AiConfig, tick: u64, state: *MonsterAI, attackable: ?bool) AiAction {
    const tgt = nearest_player orelse {
        state.state = .idle;
        return .idle;
    };
    const d2 = sq(tgt.x - m.x) + sq(tgt.y - m.y);
    if (d2 > sq(cfg.aggro_radius)) {
        state.state = .idle;
        return .idle;
    }
    if (attackable orelse (d2 <= sq(cfg.melee_range))) {
        state.state = .attack;
        if (tick >= state.next_attack_tick) {
            state.next_attack_tick = tick + cfg.attack_interval;
            return .attack;
        }
        return .idle;
    }
    state.state = .approach;
    return .{ .approach = .{ .tx = tgt.x, .ty = tgt.y } };
}

fn sq(v: i32) i64 {
    const w: i64 = v;
    return w * w;
}

const std = @import("std");
const testing = std.testing;

fn mkMonster(x: i32, y: i32) Unit {
    var m = Unit.init(.monster);
    m.x = x;
    m.y = y;
    m.setLife(60);
    return m;
}
fn mkPlayer(x: i32, y: i32) Unit {
    var p = Unit.init(.player);
    p.x = x;
    p.y = y;
    p.setLife(100);
    return p;
}

test "no player -> idle" {
    const m = mkMonster(0, 0);
    var st = MonsterAI{};
    try testing.expect(decideMonster(&m, null, .{}, 0, &st) == .idle);
    try testing.expectEqual(State.idle, st.state);
}

test "player beyond aggro radius -> idle" {
    const m = mkMonster(0, 0);
    const p = mkPlayer(1000, 0); // > aggro 80
    var st = MonsterAI{};
    try testing.expect(decideMonster(&m, &p, .{}, 5, &st) == .idle);
    try testing.expectEqual(State.idle, st.state);
}

test "player in aggro but out of melee -> approach toward the player" {
    const m = mkMonster(0, 0);
    const p = mkPlayer(50, 0); // within aggro 80, outside melee 8
    var st = MonsterAI{};
    const a = decideMonster(&m, &p, .{}, 5, &st);
    try testing.expect(a == .approach);
    try testing.expectEqual(@as(i32, 50), a.approach.tx);
    try testing.expectEqual(State.approach, st.state);
}

test "player in melee -> attack, then cooldown gates the next swing" {
    const m = mkMonster(0, 0);
    const p = mkPlayer(4, 0); // within melee 8
    var st = MonsterAI{};
    // First swing lands at tick 10, arming cooldown to 10 + interval(8) = 18.
    try testing.expect(decideMonster(&m, &p, .{}, 10, &st) == .attack);
    try testing.expectEqual(@as(u64, 18), st.next_attack_tick);
    try testing.expectEqual(State.attack, st.state);
    // Still cooling down at tick 12 -> idle (holds, no swing).
    try testing.expect(decideMonster(&m, &p, .{}, 12, &st) == .idle);
    try testing.expectEqual(State.attack, st.state);
    // Cooldown elapsed at tick 18 -> swings again.
    try testing.expect(decideMonster(&m, &p, .{}, 18, &st) == .attack);
    try testing.expectEqual(@as(u64, 26), st.next_attack_tick);
}
