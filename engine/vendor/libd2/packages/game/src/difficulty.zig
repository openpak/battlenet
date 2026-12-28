//! Per-difficulty combat rules, loaded lazily at runtime from DifficultyLevels.txt (d2-data).

const std = @import("std");
const d2data = @import("d2-data");
const ctsv = @import("ctsv.zig");

pub const Difficulty = @import("montable.zig").Difficulty;

const DiffRules = struct {
    monster_skill_bonus: [3]i32 = .{ 0, 3, 7 },
    resist_penalty: [3]i32 = .{ 0, -40, -100 },
    static_field_min: [3]i32 = .{ 0, 33, 50 },
    life_steal_divisor: [3]i32 = .{ 1, 2, 3 },
    mana_steal_divisor: [3]i32 = .{ 1, 2, 3 },
};

var cached: ?DiffRules = null;

fn loadRules() *const DiffRules {
    if (cached) |*r| return r;
    var r = DiffRules{};
    const txt = d2data.file("DifficultyLevels");
    if (txt.len > 0) {
        const hdr = ctsv.header(txt);
        if (ctsv.findRow(txt, "Normal")) |rn| {
            r.resist_penalty[0] = ctsv.cellInt(hdr, rn, "ResistPenalty");
            r.monster_skill_bonus[0] = ctsv.cellInt(hdr, rn, "MonsterSkillBonus");
            r.static_field_min[0] = ctsv.cellInt(hdr, rn, "StaticFieldMin");
            r.life_steal_divisor[0] = ctsv.cellInt(hdr, rn, "LifeStealDivisor");
            r.mana_steal_divisor[0] = ctsv.cellInt(hdr, rn, "ManaStealDivisor");
        }
        if (ctsv.findRow(txt, "Nightmare")) |rnm| {
            r.resist_penalty[1] = ctsv.cellInt(hdr, rnm, "ResistPenalty");
            r.monster_skill_bonus[1] = ctsv.cellInt(hdr, rnm, "MonsterSkillBonus");
            r.static_field_min[1] = ctsv.cellInt(hdr, rnm, "StaticFieldMin");
            r.life_steal_divisor[1] = ctsv.cellInt(hdr, rnm, "LifeStealDivisor");
            r.mana_steal_divisor[1] = ctsv.cellInt(hdr, rnm, "ManaStealDivisor");
        }
        if (ctsv.findRow(txt, "Hell")) |rh| {
            r.resist_penalty[2] = ctsv.cellInt(hdr, rh, "ResistPenalty");
            r.monster_skill_bonus[2] = ctsv.cellInt(hdr, rh, "MonsterSkillBonus");
            r.static_field_min[2] = ctsv.cellInt(hdr, rh, "StaticFieldMin");
            r.life_steal_divisor[2] = ctsv.cellInt(hdr, rh, "LifeStealDivisor");
            r.mana_steal_divisor[2] = ctsv.cellInt(hdr, rh, "ManaStealDivisor");
        }
    }
    cached = r;
    return &cached.?;
}

pub fn resistPenalty(diff: Difficulty) i32 {
    return loadRules().resist_penalty[@backingInt(diff)];
}

pub fn monsterSkillBonus(diff: Difficulty) i32 {
    return loadRules().monster_skill_bonus[@backingInt(diff)];
}

pub fn staticFieldMin(diff: Difficulty) i32 {
    return loadRules().static_field_min[@backingInt(diff)];
}

pub fn lifeStealDivisor(diff: Difficulty) i32 {
    return loadRules().life_steal_divisor[@backingInt(diff)];
}

pub fn manaStealDivisor(diff: Difficulty) i32 {
    return loadRules().mana_steal_divisor[@backingInt(diff)];
}
