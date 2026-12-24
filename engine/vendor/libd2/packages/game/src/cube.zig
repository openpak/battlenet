// CubeMain matching uses owned items. The client only describes the expected grid.
const std = @import("std");

const items = @import("d2-item");
const StoredItem = @import("gameserver.zig").StoredItem;

fn eq(a: []const u8, b: []const u8) bool {
    return std.mem.eql(u8, a, b);
}

pub fn matchesGrid(packet: []const u8, grid: []const StoredItem) bool {
    if (grid.len == 0 or grid.len > 12 or packet.len != 8 + grid.len * 5 or packet[7] != grid.len - 1) return false;
    var seen: [12]bool = @splat(false);
    for (0..grid.len) |i| {
        const input = packet[8 + i * 5 ..];
        const guid = std.mem.readInt(u32, input[0..4], .little);
        for (grid, 0..) |it, j| {
            if (it.guid != guid) continue;
            if (seen[j] or input[4] != it.x | (it.y << 4)) return false;
            seen[j] = true;
            break;
        } else return false;
    }
    return true;
}

fn accepts(t: *const items.Tables, it: StoredItem, types: *const items.itemtype.TypeSet, spec: []const u8) bool {
    var parts = std.mem.splitScalar(u8, spec, ',');
    const base = parts.first();
    const code = std.mem.sliceTo(&it.code, 0);
    const ref = t.itemRef(code) orelse return false;
    const tbl = t.itemTable(ref.table);
    if (eq(base, "The Stone of Jordan")) {
        if (it.drop.quality != .unique or it.drop.unique_id == 0 or !eq(t.unique_items.str(it.drop.unique_id - 1, "index"), base)) return false;
    } else if (!eq(base, "any") and !eq(base, code) and !types.has(base)) {
        if (!std.mem.endsWith(u8, spec, ",upg") or !eq(base, tbl.str(ref.row, "normcode"))) return false;
    }
    while (parts.next()) |field| {
        if (std.mem.startsWith(u8, field, "qty=")) continue;
        if (eq(field, "upg")) continue;
        if (eq(field, "bas")) {
            if (!eq(code, tbl.str(ref.row, "normcode"))) return false;
        } else if (eq(field, "exc")) {
            if (!eq(code, tbl.str(ref.row, "ubercode"))) return false;
        } else if (eq(field, "uni")) {
            if (it.drop.quality != .unique) return false;
        } else if (eq(field, "mag")) {
            if (it.drop.quality != .magic) return false;
        } else if (eq(field, "rar")) {
            if (it.drop.quality != .rare) return false;
        } else if (eq(field, "nor")) {
            if (it.drop.quality != .normal) return false;
        } else if (eq(field, "low")) {
            if (it.drop.quality != .low) return false;
        } else if (eq(field, "nos")) {
            if (it.drop.sockets != 0) return false;
        } else if (eq(field, "noe")) {
            if (it.drop.ethereal) return false;
        } else if (eq(field, "sock")) {
            if (it.drop.sockets == 0) return false;
        } else return false;
    }
    return true;
}

// Reassign a previous match when a later, more specific requirement needs it.
fn assign(index: usize, masks: []const u16, owners: *[12]?usize, seen: *u16) bool {
    for (owners, 0..) |*owner, i| {
        const bit = @as(u16, 1) << @intCast(i);
        if (masks[index] & bit == 0 or seen.* & bit != 0) continue;
        seen.* |= bit;
        if (owner.* == null or assign(owner.*.?, masks, owners, seen)) {
            owner.* = index;
            return true;
        }
    }
    return false;
}

fn match(t: *const items.Tables, table: *const items.txt.Table, row: usize, grid: []const StoredItem, types: []const items.itemtype.TypeSet) ?usize {
    var masks: [12]u16 = undefined;
    var n: usize = 0;
    for ([_][]const u8{ "input 1", "input 2", "input 3", "input 4", "input 5", "input 6", "input 7" }) |key| {
        const spec = std.mem.trim(u8, table.str(row, key), "\" ");
        if (spec.len == 0) continue;
        var count: usize = 1;
        var tokens = std.mem.splitScalar(u8, spec, ',');
        while (tokens.next()) |field| {
            if (std.mem.startsWith(u8, field, "qty=")) count = std.fmt.parseInt(u8, field[4..], 10) catch return null;
        }
        if (count == 0 or n + count > grid.len) return null;
        var mask: u16 = 0;
        for (grid, 0..) |it, i| if (accepts(t, it, &types[i], spec)) {
            mask |= @as(u16, 1) << @intCast(i);
        };
        if (mask == 0) return null;
        @memset(masks[n .. n + count], mask);
        n += count;
    }
    if (n != grid.len) return null;
    var owners: [12]?usize = @splat(null);
    for (0..n) |i| {
        var seen: u16 = 0;
        if (!assign(i, masks[0..n], &owners, &seen)) return null;
    }
    for (owners, 0..) |owner, i| if (owner == 0) return i;
    return null;
}

pub const Portal = enum { cow, keys, organs };
pub const Result = struct { item: StoredItem, portal: ?Portal = null, roll: bool = false, sockets: u8 = 0, prefix: u16 = 0, suffix: u16 = 0 };
pub fn recipe(gpa: std.mem.Allocator, t: *const items.Tables, grid: []const StoredItem, level: i32, difficulty: u8, ladder: bool) !?Result {
    if (grid.len == 0 or grid.len > 12) return null;
    const table = &t.cube;
    var types: [12]items.itemtype.TypeSet = @splat(.{});
    defer for (&types) |*set| set.deinit(gpa);
    for (grid, 0..) |it, i| types[i] = try items.itemtype.typesForItem(gpa, t, std.mem.sliceTo(&it.code, 0));
    for (0..table.rowCount()) |row| {
        if (table.int(row, "numinputs") != grid.len or table.int(row, "enabled") != 1) continue;
        if (table.int(row, "min diff") > difficulty or (table.int(row, "ladder") == 1 and !ladder)) continue;
        if (table.str(row, "class").len != 0) continue;
        const first = match(t, table, row, grid, &types) orelse continue;
        const src = grid[first];
        const output = std.mem.trim(u8, table.str(row, "output"), "\" ");
        var parts = std.mem.splitScalar(u8, output, ',');
        const base = parts.first();
        if (eq(base, "Cow Portal")) return .{ .item = src, .portal = .cow };
        if (eq(base, "Pandemonium Portal")) return .{ .item = src, .portal = .keys };
        if (eq(base, "Pandemonium Finale Portal")) return .{ .item = src, .portal = .organs };
        const code = if (eq(base, "usetype") or eq(base, "useitem")) std.mem.sliceTo(&src.code, 0) else base;
        if (code.len > 4 or code.len == 0) return null;
        if (table.str(row, "op").len != 0 and !eq(code, "hst") and !eq(code, "qf2")) return null;
        const ref = t.itemRef(code) orelse return null;
        const tbl = t.itemTable(ref.table);
        const dims = t.itemDims(code) orelse return null;
        if (dims[0] > 3 or dims[1] > 4) return null;
        var result = Result{ .item = src };
        var it = &result.item;
        const keep = eq(base, "useitem");
        if (!keep) {
            var id: [4]u8 = @splat(0);
            @memcpy(id[0..code.len], code);
            const fixed = table.int(row, "lvl");
            const ilvl: i32 = @intCast(if (fixed > 0) fixed else @divTrunc(level * table.int(row, "plvl"), 100) + @divTrunc(src.drop.item_level * table.int(row, "ilvl"), 100));
            it.* = .{ .guid = 0, .code = id, .w = dims[0], .h = dims[1], .x = 0, .y = 0, .drop = .{ .kind = .item, .quality = .normal, .item_code = id, .item_level = std.math.clamp(ilvl, 1, 99) } };
            if (tbl.int(ref.row, "stackable") != 0) it.quantity = @intCast(@max(1, tbl.int(ref.row, "spawnstack")));
        }
        it.x = 0;
        it.y = 0;
        while (parts.next()) |field| {
            if (eq(field, "nor")) continue;
            if (eq(field, "mag") or eq(field, "rar")) {
                result.roll = true;
                it.drop.quality = if (eq(field, "mag")) .magic else .rare;
            } else if (eq(field, "crf")) {
                result.roll = true;
                it.drop.quality = .crafted;
                it.drop.craft_recipe = @intCast(row + 1);
            } else if (std.mem.startsWith(u8, field, "pre=")) {
                result.prefix = try std.fmt.parseInt(u16, field[4..], 10);
            } else if (std.mem.startsWith(u8, field, "suf=")) {
                result.suffix = try std.fmt.parseInt(u16, field[4..], 10);
            } else if (eq(field, "mod")) {
                continue;
            } else if (eq(field, "exc") or eq(field, "eli")) {
                const upgraded = tbl.str(ref.row, if (eq(field, "exc")) "ubercode" else "ultracode");
                const size = t.itemDims(upgraded) orelse return null;
                if (upgraded.len != 3 or size[0] > 3 or size[1] > 4 or eq(upgraded, code)) return null;
                it.code = upgraded[0..3].* ++ [_]u8{0};
                it.drop.item_code = it.code;
                it.w = size[0];
                it.h = size[1];
            } else if (eq(field, "uns")) {
                if (it.drop.filled() == 0) return null;
                it.drop.fillers = @splat(.{});
                it.drop.runeword = 0;
            } else if (eq(field, "rep")) {
                it.wear = 0;
            } else if (eq(field, "rch")) {
                it.drop.recharged = true;
                it.drop.charge_uses = @splat(0);
            } else if (eq(field, "sock=1")) {
                if (tbl.int(ref.row, "gemsockets") < 1) return null;
                it.drop.sockets = 1;
            } else if (eq(field, "qty=255")) {
                if (tbl.int(ref.row, "stackable") != 0) it.quantity = @intCast(@max(1, tbl.int(ref.row, "maxstack")));
            } else return null;
        }
        const mod = table.str(row, "mod 1");
        if (eq(mod, "sock")) {
            const cap = @min(tbl.int(ref.row, "gemsockets"), items.sockets.maxSockForItem(t, code, it.drop.item_level));
            if (cap <= 0) return null;
            result.sockets = @intCast(cap);
        } else if (eq(mod, "levelreq")) {
            it.drop.level_penalty +|= @intCast(table.int(row, "mod 1 min"));
        } else if (mod.len != 0 and it.drop.quality != .crafted) return null;
        return result;
    }
    return null;
}
