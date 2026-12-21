//! Runtime TSV reader — pulls values out of loaded d2-data excel tables without an allocator.

const std = @import("std");

pub fn header(txt: []const u8) []const u8 {
    var lines = std.mem.splitScalar(u8, txt, '\n');
    return std.mem.trimEnd(u8, lines.first(), "\r");
}

pub fn findRow(txt: []const u8, key: []const u8) ?[]const u8 {
    var lines = std.mem.splitScalar(u8, txt, '\n');
    _ = lines.first(); // header
    while (lines.next()) |raw| {
        const line = std.mem.trimEnd(u8, raw, "\r");
        if (line.len == 0) continue;
        const first = line[0 .. std.mem.indexOfScalar(u8, line, '\t') orelse line.len];
        if (std.mem.eql(u8, first, key)) return line;
    }
    return null;
}

pub fn columnIndex(hdr: []const u8, col: []const u8) ?usize {
    var fields = std.mem.splitScalar(u8, hdr, '\t');
    var i: usize = 0;
    while (fields.next()) |f| : (i += 1) {
        if (std.mem.eql(u8, std.mem.trim(u8, f, " \r"), col)) return i;
    }
    return null;
}

pub fn cellInt(hdr: []const u8, row: []const u8, col: []const u8) i32 {
    const idx = columnIndex(hdr, col) orelse return 0;
    var fields = std.mem.splitScalar(u8, row, '\t');
    var i: usize = 0;
    while (fields.next()) |f| : (i += 1) {
        if (i == idx) {
            const s = std.mem.trim(u8, f, " \r");
            if (s.len == 0) return 0;
            return std.fmt.parseInt(i32, s, 10) catch 0;
        }
    }
    return 0;
}
