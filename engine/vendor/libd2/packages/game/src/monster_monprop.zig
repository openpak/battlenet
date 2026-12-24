//! Monster granted properties — faithful table-driven port of D2 1.14d MonProp.txt.
//!
//! MonProp.txt contains per-monster-id innate bonuses (granted properties): auras, resist
//! modifiers, attack rate bonuses, etc. Each row has up to 6 entries per difficulty band
//! (Normal / Nightmare / Hell). Empty prop codes are skipped.
//!
//! Read the runtime table into a caller-owned buffer. Strings reference
//! the installed data pack for the lifetime of the hosted engine.

const std = @import("std");
const d2data = @import("d2-data");
const ctsv = @import("ctsv.zig");
const Difficulty = @import("difficulty.zig").Difficulty;

// ---------------------------------------------------------------------------
// Public types
// ---------------------------------------------------------------------------

/// One granted property entry from MonProp.txt.
pub const MonPropEntry = struct {
    /// The property code string (e.g. "cast2", "thorns", "extra-fire", "fade").
    /// Slice into the loaded table bytes — always valid for the program lifetime.
    code: []const u8,
    /// Parameter (par column); empty string when the column was blank.
    par: []const u8,
    min: i32,
    max: i32,
    /// Chance column (0 when blank — interpreted as "always" in D2).
    chance: i32,
};

pub const Buffer = [6]MonPropEntry;

fn cell(hdr: []const u8, row: []const u8, col: []const u8) []const u8 {
    const idx = ctsv.columnIndex(hdr, col) orelse return "";
    var fields = std.mem.splitScalar(u8, row, '\t');
    var i: usize = 0;
    while (fields.next()) |field| : (i += 1) {
        if (i == idx) return std.mem.trim(u8, field, " \r");
    }
    return "";
}

pub fn propsFor(monster_id: []const u8, diff: Difficulty, buf: *Buffer) []const MonPropEntry {
    const txt = d2data.file("MonProp");
    const hdr = ctsv.header(txt);
    const row = ctsv.findRow(txt, monster_id) orelse return &.{};
    const suffix = ([_][]const u8{ "", " (N)", " (H)" })[@backingInt(diff)];
    var count: usize = 0;
    for (1..buf.len + 1) |slot| {
        var name: [24]u8 = undefined;
        const code = cell(hdr, row, std.fmt.bufPrint(&name, "prop{d}{s}", .{ slot, suffix }) catch unreachable);
        if (code.len == 0) continue;
        buf[count] = .{
            .code = code,
            .par = cell(hdr, row, std.fmt.bufPrint(&name, "par{d}{s}", .{ slot, suffix }) catch unreachable),
            .min = ctsv.cellInt(hdr, row, std.fmt.bufPrint(&name, "min{d}{s}", .{ slot, suffix }) catch unreachable),
            .max = ctsv.cellInt(hdr, row, std.fmt.bufPrint(&name, "max{d}{s}", .{ slot, suffix }) catch unreachable),
            .chance = ctsv.cellInt(hdr, row, std.fmt.bufPrint(&name, "chance{d}{s}", .{ slot, suffix }) catch unreachable),
        };
        count += 1;
    }
    return buf[0..count];
}

test "mephisto NM: cast2 min=15 max=15, swing2 min=15 max=15" {
    var buf: Buffer = undefined;
    const props = propsFor("mephisto", .nightmare, &buf);
    try std.testing.expectEqual(@as(usize, 2), props.len);
    try std.testing.expectEqualStrings("cast2", props[0].code);
    try std.testing.expectEqual(@as(i32, 15), props[0].min);
    try std.testing.expectEqual(@as(i32, 15), props[0].max);
    try std.testing.expectEqualStrings("swing2", props[1].code);
    try std.testing.expectEqual(@as(i32, 15), props[1].min);
    try std.testing.expectEqual(@as(i32, 15), props[1].max);
}

test "mephisto Hell: cast2 min=30 max=30, swing2 min=30 max=30" {
    var buf: Buffer = undefined;
    const props = propsFor("mephisto", .hell, &buf);
    try std.testing.expectEqual(@as(usize, 2), props.len);
    try std.testing.expectEqualStrings("cast2", props[0].code);
    try std.testing.expectEqual(@as(i32, 30), props[0].min);
    try std.testing.expectEqual(@as(i32, 30), props[0].max);
    try std.testing.expectEqualStrings("swing2", props[1].code);
    try std.testing.expectEqual(@as(i32, 30), props[1].min);
}

test "mephisto Normal: no props" {
    var buf: Buffer = undefined;
    const props = propsFor("mephisto", .normal, &buf);
    try std.testing.expectEqual(@as(usize, 0), props.len);
}

test "quillrat6 NM: thorns min=15 max=20" {
    var buf: Buffer = undefined;
    const props = propsFor("quillrat6", .nightmare, &buf);
    try std.testing.expectEqual(@as(usize, 1), props.len);
    try std.testing.expectEqualStrings("thorns", props[0].code);
    try std.testing.expectEqual(@as(i32, 15), props[0].min);
    try std.testing.expectEqual(@as(i32, 20), props[0].max);
}

test "quillrat6 Hell: thorns min=30 max=40" {
    var buf: Buffer = undefined;
    const props = propsFor("quillrat6", .hell, &buf);
    try std.testing.expectEqual(@as(usize, 1), props.len);
    try std.testing.expectEqualStrings("thorns", props[0].code);
    try std.testing.expectEqual(@as(i32, 30), props[0].min);
    try std.testing.expectEqual(@as(i32, 40), props[0].max);
}

test "unknown monster returns empty slice" {
    var buf: Buffer = undefined;
    const props = propsFor("NONEXISTENT_MONSTER_XYZ", .hell, &buf);
    try std.testing.expectEqual(@as(usize, 0), props.len);
}
