// Lookup tables for online games. Built once from the server's runtime data.
const std = @import("std");
const data = @import("d2-data");
const Training = struct { owner: u8 = 255, page: u8 = 0, fire: bool = false, level: u8 = 1, requires: [3]u16 = @splat(0) };
var training: [512]Training = @splat(.{});
var thresholds: [100]u32 = @splat(0xffffffff);
var xpBase: [256][3]u32 = @splat(@splat(0));
pub const TreasureRank = enum { normal, champion, unique };
const Loot = struct { normal: [64]u8 = @splat(0), champion: [64]u8 = @splat(0), unique: [64]u8 = @splat(0) };
var loot: [1024][3]Loot = @splat(@splat(.{}));
pub fn treasureClass(_: u16, id: u32, diff: usize, rank: TreasureRank) []const u8 {
    if (id >= loot.len or diff >= 3) return "";
    const tc = &loot[@intCast(id)][diff];
    const selected = switch (rank) {
        .normal => &tc.normal,
        .champion => &tc.champion,
        .unique => &tc.unique,
    };
    return std.mem.sliceTo(if (selected[0] != 0) selected else &tc.normal, 0);
}
var xpScale: [1024][3]u32 = @splat(@splat(0));
pub const HireSkill = struct { id: u16 = 0, rank: i16 = 0, weight: u32 = 0 };
pub const HireStats = struct {
    skills: [6]HireSkill = @splat(.{}),
    basic: u32 = 0,
    strength: i32,
    dexterity: i32,
    hp: i32,
    defense: i32,
    ar: i32,
    min: i32,
    max: i32,
    resist: i32,
};

// One-based indices keep zero available for saves from before profiles.
// Expansion uses 1..30 and Classic uses 31..60.
const HireProfile = struct {
    kind: u16 = 0,
    rate: u32 = 0,
    start: u8 = 0,
    cost: u32 = 0,
    spread: u8 = 0,
    levels: [100]?HireStats = @splat(null),
};
var profiles: [61]HireProfile = @splat(.{});
pub fn legacyProfile(kind: u16) u8 {
    return switch (kind) {
        271 => 1,
        338 => 7,
        359 => 16,
        561 => 25,
        else => 0,
    };
}
pub fn validProfile(kind: u16, index: u8) bool {
    return kind != 0 and index < profiles.len and profiles[index].kind == kind;
}
pub const HireOffer = struct { profile: u8, level: u8, cost: i32 };
pub fn hireOffer(kind: u16, expansion: bool, difficulty: u8, level: i32, seed: u32) ?HireOffer {
    const count: u8 = switch (kind) {
        271, 561 => 2,
        338, 359 => 3,
        else => return null,
    };
    if (difficulty > 2) return null;
    const roll = @as(u64, seed) * 0x6ac690c5 + 0x29a;
    const pick: u8 = @intCast(@as(u32, @truncate(roll)) % count);
    const index = legacyProfile(kind) + difficulty * count + pick + @as(u8, if (expansion) 0 else 30);
    if (!validProfile(kind, index)) return null;
    const row = &profiles[index];
    const next: u32 = @truncate(roll *% 0x6ac690c5 +% (roll >> 32));
    const offset: i32 = if (row.spread == 0) 0 else @intCast(row.spread - next % row.spread);
    const hired = std.math.clamp(level - offset, 2, 99);
    const cost = @as(i64, row.cost) * (100 + 15 * @as(i64, @max(0, hired - row.start)));
    return .{ .profile = index, .level = @intCast(hired), .cost = @intCast(@min(std.math.maxInt(i32), @divTrunc(cost, 100))) };
}

var expRatio: [100]u32 = @splat(1024);

pub fn hireThreshold(profile: u8, level: u32) u32 {
    return profiles[profile].rate * level * level * (level + 1);
}

pub fn hireGain(profile: u8, level: u8, monster: i32, base: u64, direct: bool) u32 {
    if (level == 0 or level >= 99 or monster <= 0) return 0;
    const below = [_]u32{ 256, 256, 256, 256, 256, 256, 207, 159, 110, 61, 13 };
    const above = [_]u32{ 256, 256, 256, 256, 256, 256, 225, 174, 92, 38, 5 };
    const gap = @min(10, @abs(@as(i32, level) - monster));
    const scaled = if (monster <= level) base * below[gap] / 256 else if (level < 25) base * above[gap] / 256 else base * level / @as(u64, @intCast(monster));
    const limit = (hireThreshold(profile, level + 1) - hireThreshold(profile, level)) / 64;
    const amount = @min(limit, scaled * expRatio[level] / 1024);
    return @intCast(if (direct) amount else amount * 86 / 256);
}

pub fn reviveCost(level: u8) u32 {
    return @min(50000, @as(u32, level) * level * 15);
}

pub fn hireStats(profile: u8, level: u8) ?HireStats {
    return profiles[profile].levels[@min(level, 99)];
}

const Merchant = struct {
    buy: i64 = 512,
    sell: i64 = 1024,
    repair: i64 = 128,
    cap: [3]i64 = @splat(25000),
    quests: [3]u16 = @splat(0),
    buy_factors: [3]i64 = @splat(1024),
    repair_factors: [3]i64 = @splat(1024),
    discounts: [3]i64 = @splat(1024),
};
const Book = struct { code: [3]u8, charge: u16 };
var books: [16]Book = undefined;
var book_count: usize = 0;
pub fn bookCharge(code: []const u8) i64 {
    for (books[0..book_count]) |book| if (std.mem.eql(u8, &book.code, code)) return book.charge;
    return 0;
}
pub var merchants: [1024]Merchant = @splat(.{});
pub var gambleCodes: [512][4]u8 = undefined;
pub var gambleCount: usize = 0;

pub var gambleTierRates: [3][2]i32 = @splat(.{ 90, 33 });
pub var gambleOdds: [3][3]u32 = @splat(.{ 50, 100, 10000 });
pub var championDamage: [3]i32 = .{ 90, 75, 66 };
pub const NamedPack = struct {
    class_id: i32 = -1,
    count: u8 = 0,
    max_count: u8 = 0,
    mods: [3]u8 = @splat(0),
    tc: [3][64]u8 = @splat(@splat(0)),
};
pub var namedPacks: [66]NamedPack = @splat(.{});

pub fn isTravincalLeader(id: ?u16) bool {
    return id == 26 or id == 27 or id == 29;
}

pub fn namedTreasure(id: u16, diff: usize) []const u8 {
    if (id >= namedPacks.len or diff >= 3) return "";
    return std.mem.sliceTo(&namedPacks[id].tc[diff], 0);
}

pub var beltSlots: [7]u8 = @splat(4);
pub fn init(gpa: std.mem.Allocator) !void {
    var diffTbl = try data.open(gpa, "DifficultyLevels");
    defer diffTbl.deinit();
    for (&championDamage, 0..) |*bonus, i| bonus.* = diffTbl.getInt(i32, i, "ChampionDamageBonus") orelse bonus.*;
    for (0..3) |i| for ([_][]const u8{ "GambleUnique", "GambleSet", "GambleRare" }, 0..) |key, j| {
        gambleOdds[i][j] = diffTbl.getInt(u32, i, key) orelse gambleOdds[i][j];
    };
    for (0..3) |i| for ([_][]const u8{ "GambleUber", "GambleUltra" }, 0..) |key, j| {
        gambleTierRates[i][j] = diffTbl.getInt(i32, i, key) orelse gambleTierRates[i][j];
    };
    var uniques = try data.open(gpa, "SuperUniques");
    defer uniques.deinit();
    var monsters = try data.open(gpa, "MonStats");
    defer monsters.deinit();
    namedPacks = @splat(.{});
    var loaded: usize = 0;
    for (0..uniques.rowCount()) |row| {
        if (std.mem.eql(u8, uniques.get(row, "Superunique"), "Expansion")) continue;
        const id = uniques.getInt(u16, row, "hcIdx") orelse return error.InvalidSuperUnique;
        if (id != loaded or id >= namedPacks.len) return error.InvalidSuperUnique;
        const pack = &namedPacks[id];
        const mon = monsters.findRow("Id", uniques.get(row, "Class")) orelse return error.InvalidSuperUniqueClass;
        pack.class_id = monsters.getInt(i32, mon, "hcIdx") orelse return error.InvalidSuperUniqueClass;
        pack.count = uniques.getInt(u8, row, "MinGrp") orelse 0;
        pack.max_count = uniques.getInt(u8, row, "MaxGrp") orelse pack.count;
        if (pack.count > pack.max_count or pack.max_count > 10) return error.InvalidSuperUniqueGroup;
        loaded += 1;
        for (&pack.mods, [_][]const u8{ "Mod1", "Mod2", "Mod3" }) |*mod, key| mod.* = uniques.getInt(u8, row, key) orelse 0;
        for (&pack.tc, [_][]const u8{ "TC", "TC(N)", "TC(H)" }) |*out, key| {
            const value = uniques.get(row, key);
            if (value.len >= out.len) return error.InvalidTreasureClass;
            @memset(out, 0);
            @memcpy(out[0..value.len], value);
        }
    }
    if (loaded != namedPacks.len) return error.MissingSuperUnique;
    var belts = try data.open(gpa, "Belts");
    defer belts.deinit();
    for (0..@min(belts.rowCount(), beltSlots.len)) |i| beltSlots[i] = @min(16, belts.getInt(u8, i, "numboxes") orelse 4);
    var skills = try data.open(gpa, "Skills");
    defer skills.deinit();
    var descriptions = try data.open(gpa, "SkillDesc");
    defer descriptions.deinit();
    for (0..skills.rowCount()) |row| {
        const id = skills.getInt(u16, row, "Id") orelse continue;
        if (id >= training.len) continue;
        const class = skills.get(row, "charclass");
        for ([_][]const u8{ "ama", "sor", "nec", "pal", "bar", "dru", "ass" }, 0..) |name, index| {
            if (!std.ascii.eqlIgnoreCase(class, name)) continue;
            training[id].owner = @intCast(index);
            training[id].fire = std.ascii.eqlIgnoreCase(skills.get(row, "EType"), "fire");
            if (descriptions.findRow("skilldesc", skills.get(row, "skilldesc"))) |desc|
                training[id].page = descriptions.getInt(u8, desc, "SkillPage") orelse 0;
            break;
        }
        training[id].level = skills.getInt(u8, row, "reqlevel") orelse 1;
        for ([_][]const u8{ "reqskill1", "reqskill2", "reqskill3" }, 0..) |key, i| {
            const name = skills.get(row, key);
            if (name.len == 0) continue;
            const r = skills.findRow("skill", name) orelse continue;
            training[id].requires[i] = skills.getInt(u16, r, "Id") orelse 0;
        }
    }
    var exp = try data.open(gpa, "Experience");
    defer exp.deinit();
    for (0..exp.rowCount()) |row| {
        const lvl = exp.getInt(u8, row, "Level") orelse continue;
        if (lvl < expRatio.len) expRatio[lvl] = exp.getInt(u32, row, "ExpRatio") orelse 1024;
        if (lvl < 99) thresholds[lvl] = exp.getInt(u32, row, "Amazon") orelse return error.InvalidExperience;
    }
    var levels = try data.open(gpa, "MonLvl");
    defer levels.deinit();
    for (0..levels.rowCount()) |row| {
        const lvl = levels.getInt(u8, row, "Level") orelse continue;
        for ([_][]const u8{ "XP", "XP(N)", "XP(H)" }, 0..) |key, i| xpBase[lvl][i] = levels.getInt(u32, row, key) orelse 0;
    }
    var tomes = try data.open(gpa, "Books");
    defer tomes.deinit();
    book_count = 0;
    for (0..tomes.rowCount()) |row| {
        const code = tomes.get(row, "BookSpellCode");
        if (code.len != 3 or book_count >= books.len) continue;
        books[book_count] = .{ .code = code[0..3].*, .charge = tomes.getInt(u16, row, "CostPerCharge") orelse 0 };
        book_count += 1;
    }
    var npc = try data.open(gpa, "NPC");
    defer npc.deinit();
    for (0..npc.rowCount()) |row| {
        const mon = monsters.findRow("Id", npc.get(row, "npc")) orelse continue;
        const id = monsters.getInt(u16, mon, "hcIdx") orelse continue;
        if (id >= merchants.len) continue;
        const m = &merchants[id];
        m.buy = npc.getInt(u16, row, "buy mult") orelse 512;
        m.sell = npc.getInt(u16, row, "sell mult") orelse 1024;
        m.repair = npc.getInt(u16, row, "rep mult") orelse 128;
        inline for (.{ "A", "B", "C" }, .{ "max buy", "max buy (N)", "max buy (H)" }, 0..) |suffix, cap, i| {
            m.cap[i] = npc.getInt(u32, row, cap) orelse 25000;
            m.quests[i] = npc.getInt(u16, row, "questflag " ++ suffix) orelse 0;
            m.buy_factors[i] = npc.getInt(u16, row, "questbuymult " ++ suffix) orelse 1024;
            m.repair_factors[i] = npc.getInt(u16, row, "questrepmult " ++ suffix) orelse 1024;
            m.discounts[i] = npc.getInt(u16, row, "questsellmult " ++ suffix) orelse 1024;
        }
    }
    var gamble = try data.open(gpa, "Gamble");
    defer gamble.deinit();
    gambleCount = 0;
    for (0..gamble.rowCount()) |row| {
        const code = gamble.get(row, "code");
        if (code.len != 3 or gambleCount == gambleCodes.len) continue;
        gambleCodes[gambleCount] = .{ code[0], code[1], code[2], 0 };
        gambleCount += 1;
    }
    for (0..monsters.rowCount()) |row| {
        const id = monsters.getInt(u16, row, "hcIdx") orelse continue;
        if (id >= xpScale.len) continue;
        inline for (.{ "", "(N)", "(H)" }, 0..) |suffix, i| {
            const tc = &loot[id][i];
            inline for (.{ "TreasureClass1", "TreasureClass2", "TreasureClass3" }, .{ &tc.normal, &tc.champion, &tc.unique }) |column, out| {
                const value = monsters.get(row, column ++ suffix);
                if (value.len >= out.len) return error.InvalidTreasureClass;
                @memset(out, 0);
                @memcpy(out[0..value.len], value);
            }
        }
        for ([_][]const u8{ "Exp", "Exp(N)", "Exp(H)" }, 0..) |key, i| xpScale[id][i] = monsters.getInt(u32, row, key) orelse 0;
    }
    var hire = try data.open(gpa, "Hireling");
    defer hire.deinit();
    profiles = @splat(.{});
    for (0..hire.rowCount()) |row| {
        const version = hire.getInt(u16, row, "Version") orelse continue;
        const id = hire.getInt(u8, row, "Id") orelse continue;
        if (id >= 30 or (version != 0 and version != 100)) continue;
        const index = id + @as(u8, if (version == 100) 1 else 31);
        const start = hire.getInt(u8, row, "Level") orelse continue;
        const profile = &profiles[index];
        if (profile.kind == 0) {
            profile.kind = hire.getInt(u16, row, "Class") orelse return error.InvalidHireling;
            profile.rate = hire.getInt(u32, row, "Exp/Lvl") orelse return error.InvalidExperience;
            if (profile.rate == 0 or profile.rate > 4000) return error.InvalidExperience;
            profile.cost = hire.getInt(u32, row, "Gold") orelse return error.InvalidHireling;
            profile.start = start;
            profile.spread = hire.getInt(u8, row, "HiringMaxLevelDifference") orelse 0;
        }
        var abilities: [6]HireSkill = @splat(.{});
        var growth_rates: [6]i32 = @splat(0);
        var weights: [6]i32 = @splat(0);
        inline for (.{ "1", "2", "3", "4", "5", "6" }, 0..) |n, i| {
            const name = hire.get(row, "Skill" ++ n);
            if (name.len != 0) {
                if (skills.findRow("skill", name)) |idx| {
                    abilities[i].id = skills.getInt(u16, idx, "Id") orelse 0;
                    abilities[i].rank = hire.getInt(i16, row, "Level" ++ n) orelse 0;
                    abilities[i].weight = hire.getInt(u16, row, "Chance" ++ n) orelse 0;
                    growth_rates[i] = hire.getInt(i16, row, "LvlPerLvl" ++ n) orelse 0;
                    weights[i] = hire.getInt(i16, row, "ChancePerLvl" ++ n) orelse 0;
                }
            }
        }
        for (0..100) |level| {
            const delta = @as(i32, @intCast(level)) - start;
            if (delta < 0 and profile.levels[level] != null) continue;
            var stats: HireStats = undefined;
            inline for (.{ "Str", "Dex", "HP", "Defense", "AR", "Dmg-Min", "Dmg-Max", "Resist" }, .{ "Str/Lvl", "Dex/Lvl", "HP/Lvl", "Def/Lvl", "AR/Lvl", "Dmg/Lvl", "Dmg/Lvl", "Resist/Lvl" }, .{ 8, 8, 1, 1, 1, 8, 8, 4 }, .{ "strength", "dexterity", "hp", "defense", "ar", "min", "max", "resist" }, .{ 10, 10, 40, 0, 0, 0, 1, -100 }) |base, growth, divisor, field, floor| {
                @field(stats, field) = @max(floor, (hire.getInt(i32, row, base) orelse 0) + @divFloor(delta * (hire.getInt(i32, row, growth) orelse 0), divisor));
            }
            stats.basic = hire.getInt(u16, row, "DefaultChance") orelse 0;
            stats.skills = abilities;
            for (&stats.skills, 0..) |*skill, i| {
                if (skill.id == 0) continue;
                skill.rank = @intCast(std.math.clamp(skill.rank + @divFloor(growth_rates[i] * delta, 32), 1, 99));
                skill.weight = @intCast(@max(0, @as(i32, @intCast(skill.weight)) + @divFloor(weights[i] * delta, 4)));
            }
            profile.levels[level] = stats;
        }
    }
}
// Hosted games use Resurrected 2.4 rules over the classic Skills.txt data.
// A game tick is one frame (25 Hz).
// Expansion Throwing Mastery adds conservation and piercing to the
// classic table and changes the base attack rating.
pub fn throwingMastery(rank: i32) struct { rating: i32 = 0, conserve: i32 = 0, pierce: i32 = 0 } {
    if (rank <= 0) return .{};
    const diminishing = @import("calc.zig").diminishing;
    return .{
        .rating = 44 + 8 * (rank - 1),
        .conserve = @intCast(diminishing(rank, 0, 66)),
        .pierce = @intCast(diminishing(rank, 0, 55)),
    };
}

test "weapon combat Throwing Mastery rank progression" {
    const expect = std.testing.expectEqual;
    try expect(0, throwingMastery(0).conserve);
    try expect(9, throwingMastery(1).conserve);
    try expect(8, throwingMastery(1).pierce);
    try expect(44, throwingMastery(1).rating);
    try expect(55, throwingMastery(20).conserve);
    try expect(46, throwingMastery(20).pierce);
    try expect(196, throwingMastery(20).rating);
}

pub fn castDelay(id: u16, classic: i32) u64 {
    return switch (id) {
        25, 229, 257 => 25, // Plague Javelin, Molten Boulder, Blade Sentinel
        27, 32, 268, 279 => 15, // Immolation Arrow, Valkyrie, Shadows
        121 => 10, // Fist of the Heavens
        62, 249, 250, 275 => 0, // Hydra, Armageddon, Hurricane, Dragon Flight
        else => @intCast(@max(0, classic)),
    };
}

pub fn castMana(id: u16, rank: i32, classic: i32) i32 {
    // Match manaCostAt's whole-point rounding after scaling.
    return switch (id) {
        7 => 3, // Fire Arrow
        16 => 5 + @divTrunc(rank - 1, 4),
        27 => 6 + @divTrunc(rank - 1, 4),
        31 => 9 + @divTrunc(rank - 1, 4),
        else => @max(0, classic),
    };
}

// Class, tree and elemental bonuses increase an available skill. Only
// a specific native skill or an oskill can grant one without training.
pub const EquipmentSkills = struct {
    all: i16 = 0,
    fire: i16 = 0,
    class: i16 = 0,
    tabs: [3]i16 = @splat(0),
    single: [512]i16 = @splat(0),
    granted: [512]i16 = @splat(0),

    pub fn add(self: *EquipmentSkills, class: u32, stat: i32, layer: i32, value: i32) void {
        const v = std.math.cast(i16, value) orelse return;
        const key = std.math.cast(usize, layer) orelse return;
        switch (stat) {
            83 => if (key == class) {
                self.class +|= v;
            },
            97 => if (key < self.granted.len) {
                self.granted[key] +|= v;
            },
            107 => if (key < self.single.len) {
                self.single[key] +|= v;
            },
            126 => if (key == 1) {
                self.fire +|= v;
            },
            127 => self.all +|= v,
            188 => if (key / 8 == class and key % 8 < 3) {
                self.tabs[key % 8] +|= v;
            },
            else => {},
        }
    }

    pub fn ranks(self: *const EquipmentSkills, class: u32, base: *const [512]i16) [512]i16 {
        var result: [512]i16 = @splat(0);
        for (&training, 0..) |*info, i| {
            if (info.owner == 255) continue;
            const native = info.owner == class;
            var bonus = if (native) @min(3, self.granted[i]) else self.granted[i];
            if (native or bonus > 0) bonus +|= self.single[i];
            if (base[i] == 0 and bonus <= 0) continue;
            bonus +|= self.all;
            if (info.fire) bonus +|= self.fire;
            if (native) {
                bonus +|= self.class;
                if (info.page >= 1 and info.page <= 3) bonus +|= self.tabs[info.page - 1];
            }
            result[i] = bonus;
        }
        return result;
    }
};

pub fn canLearn(book: anytype, id: u16, level: i32) bool {
    if (id >= training.len or level < training[id].level + book.base(id)) return false;
    for (training[id].requires) |req| {
        if (id == 249 and req == 250) continue; // Armageddon no longer requires Hurricane.
        if (req != 0 and book.base(req) == 0) return false;
    }
    return true;
}
pub fn threshold(level: i32) u32 {
    return thresholds[@intCast(std.math.clamp(level, 1, 99))];
}
// The quest grants at most one level. If the full award would cross
// two thresholds, carry the remaining distance into the next level.
pub fn summitBonus(difficulty: usize, level: i32, xp: u32) ?u32 {
    const minimum = [_]i32{ 20, 40, 60 };
    const reward = [_]u32{ 1400000, 20000000, 40000000 };
    if (difficulty >= minimum.len or level < minimum[difficulty]) return null;
    if (level >= 99) return 0;
    const goal = threshold(level);
    const full = reward[difficulty];
    if (level == 98) return @min(full, goal -| xp);
    const next = threshold(level + 1);
    if (xp +| full >= next) return next -| goal;
    return full;
}

pub fn experience(id: u32, level: i32, difficulty: usize) u32 {
    if (id >= xpScale.len) return 0;
    const base: u64 = xpBase[@intCast(std.math.clamp(level, 0, 255))][difficulty];
    return @intCast(base * xpScale[id][difficulty] / 100);
}

pub fn scaleReward(base: u64, percent: i32) u32 {
    const factor: u64 = @intCast(@max(0, 100 +| percent));
    return @intCast(@min(0xffffffff, @as(u128, base) * factor / 100));
}
