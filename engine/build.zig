const std = @import("std");

pub fn build(b: *std.Build) void {
    const target = b.standardTargetOptions(.{});
    const optimize = b.standardOptimizeOption(.{});

    const data_mod = b.createModule(.{
        .root_source_file = b.path("vendor/libd2/packages/data/src/lib.zig"),
        .target = target,
        .optimize = optimize,
    });

    const core_mod = b.createModule(.{
        .root_source_file = b.path("vendor/libd2/packages/core/src/lib.zig"),
        .target = target,
        .optimize = optimize,
    });
    core_mod.addImport("d2-data", data_mod);

    const formats_mod = b.createModule(.{
        .root_source_file = b.path("vendor/libd2/packages/formats/src/lib.zig"),
        .target = target,
        .optimize = optimize,
    });

    const drlg_opts = b.addOptions();
    drlg_opts.addOption(bool, "ds1_disk", false);

    const drlg_mod = b.createModule(.{
        .root_source_file = b.path("vendor/libd2/packages/drlg/src/lib.zig"),
        .target = target,
        .optimize = optimize,
    });
    drlg_mod.addOptions("build_options", drlg_opts);
    drlg_mod.addImport("d2-core", core_mod);
    drlg_mod.addImport("d2-data", data_mod);
    drlg_mod.addImport("d2-formats", formats_mod);

    const world_mod = b.createModule(.{
        .root_source_file = b.path("vendor/libd2/packages/world/src/lib.zig"),
        .target = target,
        .optimize = optimize,
    });
    world_mod.addImport("d2-core", core_mod);
    world_mod.addImport("d2-data", data_mod);
    world_mod.addImport("d2-formats", formats_mod);
    world_mod.addImport("d2-drlg", drlg_mod);

    const pf_mod = b.createModule(.{
        .root_source_file = b.path("vendor/libd2/packages/pathfinding/src/lib.zig"),
        .target = target,
        .optimize = optimize,
    });
    pf_mod.addImport("d2-core", core_mod);
    pf_mod.addImport("d2-data", data_mod);
    pf_mod.addImport("d2-drlg", drlg_mod);
    pf_mod.addImport("d2-world", world_mod);

    const item_mod = b.createModule(.{
        .root_source_file = b.path("vendor/libd2/packages/item/src/lib.zig"),
        .target = target,
        .optimize = optimize,
    });
    item_mod.addImport("d2-core", core_mod);
    item_mod.addImport("d2-data", data_mod);
    item_mod.addImport("d2-formats", formats_mod);

    const net_mod = b.createModule(.{
        .root_source_file = b.path("vendor/libd2/packages/net/src/lib.zig"),
        .target = target,
        .optimize = optimize,
    });

    const game_mod = b.createModule(.{
        .root_source_file = b.path("vendor/libd2/packages/game/src/lib.zig"),
        .target = target,
        .optimize = optimize,
    });
    game_mod.addImport("d2-core", core_mod);
    game_mod.addImport("d2-data", data_mod);
    game_mod.addImport("d2-formats", formats_mod);
    game_mod.addImport("d2-drlg", drlg_mod);
    game_mod.addImport("d2-world", world_mod);
    game_mod.addImport("d2-pathfinding", pf_mod);
    game_mod.addImport("d2-item", item_mod);
    game_mod.addImport("d2-net", net_mod);

    const exe = b.addExecutable(.{
        .name = "d2engine",
        .root_module = b.createModule(.{
            .root_source_file = b.path("src/main.zig"),
            .target = target,
            .optimize = optimize,
            .link_libc = true,
        }),
    });
    exe.root_module.addImport("d2-core", core_mod);
    exe.root_module.addImport("d2-data", data_mod);
    exe.root_module.addImport("d2-formats", formats_mod);
    exe.root_module.addImport("d2-drlg", drlg_mod);
    exe.root_module.addImport("d2-world", world_mod);
    exe.root_module.addImport("d2-item", item_mod);
    exe.root_module.addImport("d2-net", net_mod);
    exe.root_module.addImport("d2-game", game_mod);

    b.installArtifact(exe);

    const world_tests = b.addTest(.{ .root_module = world_mod });
    const path_tests = b.addTest(.{ .root_module = pf_mod });
    const movement = b.step("test-movement", "Run world collision and pathfinding tests");
    movement.dependOn(&b.addRunArtifact(world_tests).step);
    movement.dependOn(&b.addRunArtifact(path_tests).step);

    const game_tests = b.addTest(.{ .root_module = game_mod });
    b.step("test-game", "Run all game simulation tests").dependOn(&b.addRunArtifact(game_tests).step);
    const skill_tests = b.addTest(.{ .root_module = game_mod, .filters = &.{ "calc.test.", "skill.test.", "skills_", "buff.test.", "resolve.test.", "missilespawn.test.", "missile.test." } });
    b.step("test-skills", "Run skill tables, formulas, missile and buff tests").dependOn(&b.addRunArtifact(skill_tests).step);
    const combat_tests = b.addTest(.{ .root_module = game_mod, .filters = &.{ "Poison", "poison", "hostile", "pet", "Cube", "routes", "blocks the cell", "walk sets", "corpse claims", "blocked movement", "suicide rusher", "ranged kiter", "teleport lands", "merchant discounts", "Summit", "weapon combat", "thorns/", "leech", "Find Potion", "hosted casting", "srvmissilea delivery", "srvdofunc coverage" } });
    b.step("test-combat", "Run combat, loot and Cube tests").dependOn(&b.addRunArtifact(combat_tests).step);
}
