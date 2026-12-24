// Lookup tables for online games. Built once from the server's runtime data.
const std = @import("std");
const data = @import("d2-data");
const Training = struct { level: u8 = 1, requires: [3]u16 = @splat(0) };
var training: [512]Training = @splat(.{});
var thresholds: [100]u32 = @splat(0xffffffff);
var xpBase: [256][3]u32 = @splat(@splat(0));
const Loot = struct { normal: [64]u8 = @splat(0), unique: [64]u8 = @splat(0) };
var loot: [1024][3]Loot = @splat(@splat(.{}));
pub fn treasureClass(level: u16, id: u32, diff: usize, unique: bool) []const u8 {
    if (id >= loot.len or diff >= 3) return "";
    if (level == 25 and id == 45 and unique) return ([_][]const u8{ "Countess", "Countess (N)", "Countess (H)" })[diff];
    const tc = &loot[@intCast(id)][diff];
    return std.mem.sliceTo(if (unique and tc.unique[0] != 0) &tc.unique else &tc.normal, 0);
}
var xpScale: [1024][3]u32 = @splat(@splat(0));
pub var attackSound: [1024]u16 = @splat(0);
pub var secondarySound: [1024]u16 = @splat(0);
pub const HireStats = struct {
    strength: i32,
    dexterity: i32,
    hp: i32,
    defense: i32,
    ar: i32,
    min: i32,
    max: i32,
    resist: i32,
};

// Match the descriptors advertised in AssignMerc. Later tiers replace
// earlier ones starting at the level given in the row.
const hireKinds = [_]u16{ 271, 338, 359, 561 };
var hireRates: [4]u32 = @splat(0);
var expRatio: [100]u32 = @splat(1024);

pub fn hireThreshold(kind: u16, level: u32) u32 {
    for (hireKinds, 0..) |k, i| {
        if (kind == k) return hireRates[i] * level * level * (level + 1);
    }
    return 0;
}

pub fn hireGain(kind: u16, level: u8, monster: i32, base: u64, direct: bool) u32 {
    if (level == 0 or level >= 99 or monster <= 0) return 0;
    const below = [_]u32{ 256, 256, 256, 256, 256, 256, 207, 159, 110, 61, 13 };
    const above = [_]u32{ 256, 256, 256, 256, 256, 256, 225, 174, 92, 38, 5 };
    const gap = @min(10, @abs(@as(i32, level) - monster));
    const scaled = if (monster <= level) base * below[gap] / 256 else if (level < 25) base * above[gap] / 256 else base * level / @as(u64, @intCast(monster));
    const limit = (hireThreshold(kind, level + 1) - hireThreshold(kind, level)) / 64;
    const amount = @min(limit, scaled * expRatio[level] / 1024);
    return @intCast(if (direct) amount else amount * 86 / 256);
}

pub fn reviveCost(level: u8) u32 {
    return @min(50000, @as(u32, level) * level * 15);
}

var hireLevels: [4][100]?HireStats = @splat(@splat(null));
pub fn hireStats(kind: u16, level: u8) ?HireStats {
    for (hireKinds, 0..) |k, i| {
        if (kind == k) return hireLevels[i][@min(level, 99)];
    }
    return null;
}

var hirePrices: [6][3]u32 = @splat(@splat(0));

const Merchant = struct {
    buy: i64 = 512,
    sell: i64 = 1024,
    repair: i64 = 128,
    cap: [3]i64 = @splat(25000),
    quests: [3]u16 = @splat(0),
    discounts: [3]i64 = @splat(1024),
};
pub var merchants: [1024]Merchant = @splat(.{});
pub var gambleCodes: [512][4]u8 = undefined;
pub var gambleCount: usize = 0;

pub var gambleTierRates: [3][2]i32 = @splat(.{ 90, 33 });
pub var gambleOdds: [3][3]u32 = @splat(.{ 50, 100, 10000 });
pub var waveSizes: [5]u8 = @splat(0);
pub var beltSlots: [7]u8 = @splat(4);
pub fn init(gpa: std.mem.Allocator) !void {
    var diffTbl = try data.open(gpa, "DifficultyLevels");
    defer diffTbl.deinit();
    for (0..3) |i| for ([_][]const u8{ "GambleUnique", "GambleSet", "GambleRare" }, 0..) |key, j| {
        gambleOdds[i][j] = diffTbl.getInt(u32, i, key) orelse gambleOdds[i][j];
    };
    for (0..3) |i| for ([_][]const u8{ "GambleUber", "GambleUltra" }, 0..) |key, j| {
        gambleTierRates[i][j] = diffTbl.getInt(i32, i, key) orelse gambleTierRates[i][j];
    };
    var uniques = try data.open(gpa, "SuperUniques");
    defer uniques.deinit();
    for ([_][]const u8{ "Baal Subject 1", "Baal Subject 2", "Baal Subject 3", "Baal Subject 4", "Baal Subject 5" }, 0..) |name, i| {
        const row = uniques.findRow("Superunique", name) orelse continue;
        waveSizes[i] = uniques.getInt(u8, row, "MinGrp") orelse 0;
    }
    var belts = try data.open(gpa, "Belts");
    defer belts.deinit();
    for (0..@min(belts.rowCount(), beltSlots.len)) |i| beltSlots[i] = @min(16, belts.getInt(u8, i, "numboxes") orelse 4);
    var skills = try data.open(gpa, "Skills");
    defer skills.deinit();
    for (0..skills.rowCount()) |row| {
        const id = skills.getInt(u16, row, "Id") orelse continue;
        if (id >= training.len) continue;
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
    var monsters = try data.open(gpa, "MonStats");
    defer monsters.deinit();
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
    var voices = try data.open(gpa, "MonSounds");
    defer voices.deinit();
    var sounds = try data.open(gpa, "Sounds");
    defer sounds.deinit();
    for (0..monsters.rowCount()) |row| {
        const id = monsters.getInt(u16, row, "hcIdx") orelse continue;
        if (id >= xpScale.len) continue;
        inline for (.{ "", "(N)", "(H)" }, 0..) |suffix, i| {
            const tc = &loot[id][i];
            @memset(&tc.normal, 0);
            @memset(&tc.unique, 0);
            const normal = monsters.get(row, "TreasureClass1" ++ suffix);
            const unique = monsters.get(row, "TreasureClass3" ++ suffix);
            if (normal.len >= tc.normal.len or unique.len >= tc.unique.len) return error.InvalidTreasureClass;
            @memcpy(tc.normal[0..normal.len], normal);
            @memcpy(tc.unique[0..unique.len], unique);
        }
        for ([_][]const u8{ "Exp", "Exp(N)", "Exp(H)" }, 0..) |key, i| xpScale[id][i] = monsters.getInt(u32, row, key) orelse 0;
        const name = monsters.get(row, "MonSound");
        if (name.len == 0) continue;
        const voice = voices.findRow("Id", name) orelse continue;
        inline for (.{ "1", "2" }, .{ &attackSound, &secondarySound }) |suffix, dest| {
            for ([_][]const u8{ "Attack" ++ suffix, "Weapon" ++ suffix }) |key| {
                const sound = voices.get(voice, key);
                if (sound.len == 0) continue;
                const index = sounds.findRow("Sound", sound) orelse continue;
                dest[id] = sounds.getInt(u16, index, "Index") orelse continue;
                break;
            }
        }
    }
    var hire = try data.open(gpa, "Hireling");
    defer hire.deinit();
    for (0..hire.rowCount()) |row| {
        if (hire.getInt(u16, row, "Version") == 100) {
            const id = hire.getInt(u16, row, "Id") orelse continue;
            const start = hire.getInt(i32, row, "Level") orelse continue;
            for ([_]u16{ 0, 6, 15, 24 }, 0..) |desc, index| {
                if (desc != id) continue;
                hireRates[index] = hire.getInt(u32, row, "Exp/Lvl") orelse return error.InvalidExperience;
                for (0..100) |level| {
                    const delta = @as(i32, @intCast(level)) - start;
                    if (delta < 0 and hireLevels[index][level] != null) continue;
                    var stats: HireStats = undefined;
                    inline for (.{ "Str", "Dex", "HP", "Defense", "AR", "Dmg-Min", "Dmg-Max", "Resist" }, .{ "Str/Lvl", "Dex/Lvl", "HP/Lvl", "Def/Lvl", "AR/Lvl", "Dmg/Lvl", "Dmg/Lvl", "Resist/Lvl" }, .{ 8, 8, 1, 1, 1, 8, 8, 4 }, .{ "strength", "dexterity", "hp", "defense", "ar", "min", "max", "resist" }) |base, growth, divisor, field| {
                        @field(stats, field) = (hire.getInt(i32, row, base) orelse 0) +
                            @divTrunc(@max(0, delta) * (hire.getInt(i32, row, growth) orelse 0), divisor);
                    }
                    hireLevels[index][level] = stats;
                }
            }
        }
        const act = hire.getInt(u8, row, "Act") orelse continue;
        const diff = hire.getInt(u8, row, "Difficulty") orelse continue;
        if (act >= 6 or diff == 0 or diff > 3) continue;
        const cost = hire.getInt(u32, row, "Gold") orelse continue;
        if (cost > 0 and hirePrices[act][diff - 1] == 0) hirePrices[act][diff - 1] = cost;
    }
}
pub fn hirePrice(act: u8, difficulty: usize) u32 {
    const prices = hirePrices[act + 1];
    return if (prices[difficulty] != 0) prices[difficulty] else prices[0];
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

pub fn canLearn(book: anytype, id: u16, level: i32) bool {
    if (id >= training.len or level < training[id].level + book.get(id)) return false;
    for (training[id].requires) |req| {
        if (id == 249 and req == 250) continue; // Armageddon no longer requires Hurricane.
        if (req != 0 and book.get(req) == 0) return false;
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
