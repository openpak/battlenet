//! Resolving a monster's MonStats skill assignments into something castable. A `MonsterCaster` carries
//! the monster's Skill1..8 as Skills.txt ids + their levels (in a SkillBook), so a monster's casts flow
//! through the SAME table-driven damage path players use (castElemental / cast / castDirectElemental in
//! skill.zig). This file is the resolution half (names/classes -> ids); the execution half (a monster
//! acting -> Outcome) is `skill.monsterCast`, which lives next to the other Outcome producers.

const std = @import("std");
const skill = @import("skill.zig");
const monskill = @import("monskill.zig");
const d2data = @import("d2-data");

const Skills = skill.Skills;
const SkillBook = skill.SkillBook;

/// A monster's castable skills, resolved from its MonStats Skill1..8 assignments to Skills.txt ids
/// + a SkillBook carrying their levels — so monster casts flow through the SAME table-driven path as
/// players (castElemental / cast / castDirectElemental). Built by `resolveMonsterCaster`.
pub const MonsterCaster = struct {
    pub const MeleeSequence = struct {
        length: u16 = 0,
        count: u8 = 0,
        hits: [4]struct { frame: u16, secondary: bool } = undefined,
    };
    pub const Spray = struct { length: u16 = 0, count: u8 = 0, frames: [16]u16 = undefined };
    spray: Spray = .{},
    smite: MeleeSequence = .{},
    charge: MeleeSequence = .{},
    jab: MeleeSequence = .{},
    dig: MeleeSequence = .{},
    leap: MeleeSequence = .{},
    whirlwind: MeleeSequence = .{},
    raise_frames: u16 = 0,

    book: SkillBook = .{},
    ids: [monskill.MAX_SKILLS]u16 = undefined,
    levels: [monskill.MAX_SKILLS]i32 = undefined,
    count: usize = 0,
    // Switch unit-target action selectors. Keep values rather than slices
    // because the source tables are released after building this caster.
    actions: [monskill.MAX_SKILLS]u8 = @splat(10),

    /// The first assigned skill that resolves to a DAMAGING cast (a missile or a direct-elemental
    /// hit) — a minimal AI-selection primitive. Returns its Skills id, or null when the monster has
    /// only non-damaging skills (summon/aura/heal) and should fall back to a melee attack.
    pub fn pickCastable(self: MonsterCaster, skills: *const Skills) ?u16 {
        for (self.ids[0..self.count]) |id| {
            if (id == 291) continue; // Healing Vortex is ally-only.
            const k = (skills.byId(id) orelse continue).kind();
            if (k == .missile or k == .direct) return id;
        }
        return null;
    }

    /// Return the slot so the next search starts after the actual cast,
    /// even when the intervening assignments are passive or utility skills.
    pub fn nextCastSlot(self: *const MonsterCaster, skills: *const Skills, offset: usize) ?usize {
        for (0..self.count) |i| {
            const slot = (offset + i) % self.count;
            const id = self.ids[slot];
            switch (id) {
                66, 72, 87, 91, 309, 310 => return slot, // offensive curses
                170 => return slot, // damage comes from the child missile
                else => {},
            }
            if (id == 291) continue; // Healing Vortex is ally-only.
            const k = (skills.byId(id) orelse continue).kind();
            if (k == .missile or k == .direct) return slot;
        }
        return null;
    }
};

/// Resolve a monster's MonStats `Id` NAME (as a summon skill's `summon` column gives it, e.g.
/// "necroskeleton", "ClayGolem", "valkyrie") to its class id — the MonStats row index. This is what a
/// summon skill needs to actually spawn its pet unit (summonInfo gives the name + count; this maps the
/// name to the class the host instantiates). Loads MonStats each call; null if the name isn't found.
pub fn monClassByName(gpa: std.mem.Allocator, name: []const u8) ?u16 {
    if (name.len == 0) return null;
    var mt = d2data.open(gpa, "MonStats") catch return null;
    defer mt.deinit();
    // Return the ENGINE class id (the "Expansion" divider row removed, matching monpop/montable and
    // pTxtMonStats) so the resolved id lines up with buildMonsterUnit — not the raw file row. Post-
    // divider summons (valkyrie/shadow/druid pets, all expansion monsters) were otherwise off by one.
    // Case-insensitive: the summon column casing (ClayGolem) can differ from the Id (claygolem).
    var class_id: u16 = 0;
    for (0..mt.rowCount()) |r| {
        const id = mt.get(r, "Id");
        if (std.ascii.eqlIgnoreCase(id, "Expansion")) continue;
        if (std.ascii.eqlIgnoreCase(id, name)) return class_id;
        class_id += 1;
    }
    return null;
}

/// Translate an engine class id (MonStats "Expansion" divider REMOVED — the convention monpop, montable
/// and the engine's pTxtMonStats use) into the raw MonStats.txt row (the file still holds the divider).
/// Without this, skills for class ids at/past the divider (410 = the Act5/expansion monsters, incl the
/// act bosses) were read one row high. Returns null when class_id is past the last monster.
fn rawRowForClassId(mt: anytype, class_id: u16) ?usize {
    var removed: u16 = 0;
    var r: usize = 0;
    while (r < mt.rowCount()) : (r += 1) {
        if (std.ascii.eqlIgnoreCase(mt.get(r, "Id"), "Expansion")) continue;
        if (removed == class_id) return r;
        removed += 1;
    }
    return null;
}

/// Build a MonsterCaster for a monster CLASS — its MonStats row index IS the class id (`class_id`),
/// so this loads the monster's Skill1..8 straight off that row and resolves them to Skills ids. Loads
/// the MonStats table each call, so the HOST should cache the returned MonsterCaster per class id
/// (there are only ~40 monster classes in a game). Empty caster on any failure.
pub fn casterForClass(gpa: std.mem.Allocator, skills: *const Skills, class_id: u16) MonsterCaster {
    var mt = d2data.open(gpa, "MonStats") catch return .{};
    defer mt.deinit();
    // class_id is an engine (Expansion-removed) id; map it to the raw MonStats row before reading skills.
    const raw = rawRowForClassId(&mt, class_id) orelse return .{};
    var buf: [monskill.MAX_SKILLS]monskill.MonSkill = undefined;
    const n = monskill.read(&mt, raw, &buf);
    // A sequence can include a walk or run before its attack. Use the
    // first attack with an event, falling back to the first attack frame.
    for (buf[0..n]) |entry| {
        if (!std.ascii.startsWithIgnoreCase(entry.mode, "seq_")) continue;
        var seq = d2data.open(gpa, "MonSeq") catch break;
        defer seq.deinit();
        var smite: MonsterCaster.MeleeSequence = .{};
        var charge: MonsterCaster.MeleeSequence = .{};
        var jab: MonsterCaster.MeleeSequence = .{};
        var dig: MonsterCaster.MeleeSequence = .{};
        var spray = MonsterCaster.Spray{};
        var leap: MonsterCaster.MeleeSequence = .{};
        var raise_frames: u16 = 0;
        var whirlwind: MonsterCaster.MeleeSequence = .{};
        for (buf[0..n]) |*ms| {
            if (!std.ascii.startsWithIgnoreCase(ms.mode, "seq_")) continue;
            const id = skills.idByName(ms.name) orelse 0;
            const timeline = switch (id) {
                97 => &smite,
                107 => &charge,
                10 => &jab,
                308 => &dig,
                132, 143 => &leap,
                151 => &whirlwind,
                else => null,
            };
            var first: ?[]const u8 = null;
            var found_event = false;
            for (0..seq.rowCount()) |row| {
                if (!std.ascii.eqlIgnoreCase(seq.get(row, "sequence"), ms.mode)) continue;
                const mode = seq.get(row, "mode");
                // SkeletonRaise plays the death frames backwards without a hit event.
                if (id == 158) {
                    if (std.mem.eql(u8, mode, "DT")) raise_frames += 1;
                    continue;
                }
                const event = seq.getInt(u8, row, "event") orelse 0;
                const action = actionFor(mode);
                if (id == 164) {
                    if (event == 2 and spray.count < spray.frames.len) {
                        spray.frames[spray.count] = spray.length;
                        spray.count += 1;
                    }
                    spray.length += 1;
                }
                if (timeline) |track| {
                    // Animation frame numbers can skip and restart. Count
                    // sequence rows. Ancient Leap Attack uses S1 throughout.
                    if (event == 1 and (action == 10 or action == 16 or (action == 13 and track == &leap)) and track.count < track.hits.len) {
                        track.hits[track.count] = .{ .frame = track.length, .secondary = action == 16 };
                        track.count += 1;
                    }
                    track.length += 1;
                }
                if (action == null) continue;
                if (first == null) first = mode;
                if (!found_event and event != 0) {
                    first = mode;
                    found_event = true;
                    if (timeline == null and id != 164) break;
                }
            }
            if (first) |mode| ms.mode = mode;
        }
        var caster = resolveMonsterCaster(skills, buf[0..n]);
        caster.spray = spray;
        caster.smite = smite;
        caster.charge = charge;
        caster.jab = jab;
        caster.dig = dig;
        caster.leap = leap;
        caster.whirlwind = whirlwind;
        caster.raise_frames = raise_frames;
        return caster;
    }
    return resolveMonsterCaster(skills, buf[0..n]);
}

fn actionFor(mode: []const u8) ?u8 {
    inline for (.{ "A1", "A2", "SC", "S1", "S2", "S3", "S4" }, .{ 10, 16, 5, 13, 15, 27, 29 }) |name, action| {
        if (std.ascii.eqlIgnoreCase(mode, name)) return action;
    }
    return null;
}

/// Resolve a monster's MonStats skill assignments (from monskill.read) into a MonsterCaster: map
/// each skill NAME to its Skills.txt id and record its level in a SkillBook (skills not in Skills.txt
/// are skipped). No hardcoded ids.
pub fn resolveMonsterCaster(skills: *const Skills, mon_skills: []const monskill.MonSkill) MonsterCaster {
    var mc = MonsterCaster{};
    for (mon_skills) |ms| {
        if (mc.count >= mc.ids.len) break;
        const id = skills.idByName(ms.name) orelse continue;
        mc.ids[mc.count] = id;
        mc.actions[mc.count] = actionFor(ms.mode) orelse 10;
        mc.levels[mc.count] = ms.level;
        mc.book.set(id, @intCast(@max(0, ms.level)));
        mc.count += 1;
    }
    return mc;
}
