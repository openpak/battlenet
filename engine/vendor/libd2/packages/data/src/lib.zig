//! d2-data — runtime loader for Diablo II game tables and baked blobs.
//!
//! No Blizzard data files are embedded in this binary or committed to this repository.
//! Call `loadDir(gpa, dir)` once at startup with a directory containing:
//!   - excel/*.txt
//!   - strings/{string.tbl,expansionstring.tbl,patchstring.tbl}
//!   - blobs/{ds1_blob.bin,dt1_blob.bin,PresetObjectTable.bin}

const std = @import("std");
pub const tsv = @import("tsv.zig");
pub const Table = tsv.Table;

const Entry = struct { name: []const u8, bytes: []const u8 };

const max_tables = 128;
var loaded_tables: [max_tables]Entry = undefined;
var loaded_table_count: usize = 0;

const max_blobs = 16;
var loaded_blobs: [max_blobs]Entry = undefined;
var loaded_blob_count: usize = 0;

const max_overrides = 16;
var override_names: [max_overrides][]const u8 = undefined;
var override_bytes: [max_overrides][]const u8 = undefined;
var override_count: usize = 0;

pub const strings = struct {
    pub var base: []const u8 = &.{};
    pub var expansion: []const u8 = &.{};
    pub var patch: []const u8 = &.{};
};

pub const table_names = [_][]const u8{
    "Armor",        "AutoMagic",    "AutoMap",         "Belts",
    "BodyLocs",     "Books",        "CharStats",       "Colors",
    "CompCode",     "Composit",     "CubeMain",        "DifficultyLevels",
    "ElemTypes",    "Events",       "Experience",      "Gamble",
    "Gems",         "Hireling",     "Inventory",       "ItemRatio",
    "ItemStatCost", "ItemTypes",    "Levels",          "LowQualityItems",
    "LvlMaze",      "LvlPrest",     "LvlSub",          "LvlTypes",
    "LvlWarp",      "MagicPrefix",  "MagicSuffix",     "Misc",
    "MissCalc",     "Missiles",     "MonAI",           "MonEquip",
    "MonLvl",       "MonMode",      "MonPlace",        "MonPreset",
    "MonProp",      "MonSeq",       "MonSounds",       "MonStats",
    "MonStats2",    "MonType",      "MonUMod",         "NPC",
    "ObjMode",      "Objects",      "Overlay",         "PetType",
    "Properties",   "QualityItems", "RarePrefix",      "RareSuffix",
    "Runes",        "SetItems",     "Sets",            "Shrines",
    "SkillCalc",    "SkillDesc",    "Skills",          "Sounds",
    "States",       "SuperUniques", "TreasureClassEx", "UniqueAppellation",
    "UniqueItems",  "UniquePrefix", "UniqueSuffix",    "Weapons",
    "objgroup",
};

pub fn registerTable(name: []const u8, bytes: []const u8) !void {
    for (loaded_tables[0..loaded_table_count], 0..) |e, i| {
        if (std.ascii.eqlIgnoreCase(e.name, name)) {
            loaded_tables[i].bytes = bytes;
            return;
        }
    }
    if (loaded_table_count >= max_tables) return error.TooManyTables;
    loaded_tables[loaded_table_count] = .{ .name = name, .bytes = bytes };
    loaded_table_count += 1;
}

pub fn registerBlob(name: []const u8, bytes: []const u8) !void {
    for (loaded_blobs[0..loaded_blob_count], 0..) |e, i| {
        if (std.ascii.eqlIgnoreCase(e.name, name)) {
            loaded_blobs[i].bytes = bytes;
            return;
        }
    }
    if (loaded_blob_count >= max_blobs) return error.TooManyBlobs;
    loaded_blobs[loaded_blob_count] = .{ .name = name, .bytes = bytes };
    loaded_blob_count += 1;
}

pub fn blob(name: []const u8) []const u8 {
    for (loaded_blobs[0..loaded_blob_count]) |e| {
        if (std.ascii.eqlIgnoreCase(e.name, name)) return e.bytes;
    }
    if (@import("builtin").is_test and !@inComptime()) {
        for ([_][]const u8{ "PresetObjectTable.bin", "ds1_blob.bin", "dt1_blob.bin" }) |key| {
            if (!std.mem.eql(u8, key, name)) continue;
            const bytes = testFixture("blobs", key, "") orelse break;
            registerBlob(key, bytes) catch break;
            return bytes;
        }
    }
    return &.{};
}

fn testFixture(folder: []const u8, name: []const u8, suffix: []const u8) ?[]const u8 {
    const dir = std.testing.environ.getPosix("BATTLENET_D2_DATA_DIR") orelse return null;
    var buf: [4096]u8 = undefined;
    const path = std.fmt.bufPrint(&buf, "{s}/{s}/{s}{s}", .{ dir, folder, name, suffix }) catch return null;
    return std.Io.Dir.cwd().readFileAlloc(std.testing.io, path, std.heap.page_allocator, .limited(512 << 20)) catch null;
}

pub fn setOverride(name: []const u8, bytes: []const u8) error{TooManyOverrides}!void {
    for (override_names[0..override_count], 0..) |n, i| {
        if (std.ascii.eqlIgnoreCase(n, name)) {
            override_bytes[i] = bytes;
            return;
        }
    }
    if (override_count == max_overrides) return error.TooManyOverrides;
    override_names[override_count] = name;
    override_bytes[override_count] = bytes;
    override_count += 1;
}

pub fn clearOverrides() void {
    override_count = 0;
}

fn overrideOf(name: []const u8) ?[]const u8 {
    for (override_names[0..override_count], 0..) |n, i| {
        if (std.ascii.eqlIgnoreCase(n, name)) return override_bytes[i];
    }
    return null;
}

pub fn raw(name: []const u8) ?[]const u8 {
    if (overrideOf(name)) |b| return b;
    for (loaded_tables[0..loaded_table_count]) |t| {
        if (std.ascii.eqlIgnoreCase(t.name, name)) return t.bytes;
    }
    if (@import("builtin").is_test and !@inComptime()) {
        // Unit tests run without the host's startup loader. Only load known tables.
        for (table_names) |table| {
            if (!std.ascii.eqlIgnoreCase(table, name)) continue;
            const bytes = testFixture("excel", table, ".txt") orelse return null;
            registerTable(table, bytes) catch return null;
            return bytes;
        }
    }
    return null;
}

pub fn file(comptime name: []const u8) []const u8 {
    return raw(name) orelse "";
}

pub fn current(comptime name: []const u8) []const u8 {
    return raw(name) orelse "";
}

pub fn has(name: []const u8) bool {
    return raw(name) != null;
}

pub fn open(gpa: std.mem.Allocator, comptime name: []const u8) !Table {
    return tsv.parse(gpa, current(name));
}

pub fn load(gpa: std.mem.Allocator, name: []const u8) !Table {
    const bytes = raw(name) orelse return error.UnknownTable;
    return tsv.parse(gpa, bytes);
}
