//! Per-monster server AI — faithful 1:1 ports of the 1.14d D2Game AI_Function1_* scripts.
//!
//! Pure decision logic: given what a monster perceives this tick plus its LCG seed, it returns the
//! action(s) to take. The HOST gathers the perceptions (target distance, nearby corpses) from the
//! world and applies the result. Each script is ported from the binary's exact roll sequence and
//! its difficulty-indexed MonStats aip columns — no invented numbers.
//!
//! Ported so far:
//!   AI_Function1_Fallen       @0x5f02c0 — flee when a fellow monster's corpse is near.
//!   AI_Function1_FallenShaman @0x5f1440 — flee / summon minion / revive dead fallen / bolt / approach.
//!
//! Seed model: every roll is UNIT_GetModuloFromSeed(100) = the unit LCG advanced once then reduced
//! mod 100 (Seed.pick(100)); rolls happen in the SAME order as the binary so behavior tracks it.

const std = @import("std");
const rng = @import("rng.zig");

pub const Seed = rng.Seed;

/// MonStats.AI selects a decision routine. Families with the same
/// parameter layout can share a routine while retaining their own rolls.
pub const Script = enum {
    andariel,
    izual,
    uber_izual,
    baal_taunt,
    baal_throne,
    baal_stairs,
    maggot_larva,
    flying_scimitar,
    diablo,
    summoner,
    ancient,
    siege_beast,
    siege_tower,
    barbarian,
    trapped_soul,
    smith,
    griswold,
    illusion,
    defiler,
    vile_dog,
    vulture,
    blood_hawk,
    corrupt_rogue,
    corrupt_lancer,
    zealot,
    sand_leaper,
    wisp,
    death_mauler,
    megademon,
    frozen_horror,
    bighead,
    baboon,
    doom_knight,
    abyss_knight,
    pinhead,
    baal_minion,
    fetish,
    bat_demon,
    regurgitator,
    skeleton,
    zombie,
    brute,
    mummy,
    minion,
    single_swing,
    succubus,
    stygian_fury,
    blood_lord,
    thorn_hulk,
    scarab,
    viper,
    horde,
    /// AI_Function1_Fallen @0x5f02c0 — scatter from a fellow monster's corpse.
    fallen,
    /// AI_Function1_FallenShaman @0x5f1440 — flee / summon / revive dead fallen / bolt.
    fallen_shaman,
    /// Skittish ranged: keep distance and shoot rather than close to melee. The binary repositions
    /// (QuillRat WalkRandomOffset when in-range @0x5f1140 / QuillMother @0x5fb2a0) or back-pedals
    /// (SkeletonBow retreat @0x5f6070) once the target is close; all lob their ranged Skill from afar.
    ranged_kite,
    /// Immobile emplacement: never walks — holds position and fires its MonStats skill at any enemy
    /// in range. Towers/turrets/hydras/totems/catapults/traps all sit on this script.
    stationary,
    /// Greater Mummies heal and revive lesser undead.
    raiser,
    /// Fetish Shamans revive the two minion classes assigned to their row.
    fetish_shaman,
    /// An archer with a separate Nest summon sequence.
    blood_raven,
    /// An immobile producer, including eggs which disappear on hatching.
    nest,
    /// A monster that can produce offspring between attacks.
    spawner,
    /// Teleporting boss: blinks next to the target when it is out of reach / behind a wall, then casts
    /// and melees. Mephisto @0x5f78b0 (NM/Hell, wall or dist>30 -> Skill6 teleport) and Baal
    /// @0x5fcfe0 (action 0xe blink ~25 units) both do this; the non-blinking bosses stay generic.
    boss_teleport,
    /// Passive chilling aura: continuously slows every enemy in range (Duriel @0x5f67b0 sets Skill4 =
    /// Holy Freeze on spawn). The monster still melees/casts; the aura is layered on top each think.
    aura_chill,
    /// Burrows: submerges (invulnerable + untargetable) for its burrow duration, then surfaces next to
    /// the target and strikes (SandRaider @0x5f0700 emerge-ambush). Fights normally while surfaced.
    burrower,
    /// Coward: flees from the target while its life is below a threshold, otherwise fights normally.
    /// Vampire @0x5f4a70 (flee <33% life) and PantherWoman @0x5f22b0 (pack-flee) sit here.
    coward,
    /// Priests, knights and overseers select support skills on a separate timer.
    ally_support,
    /// Nihlathak can detonate a corpse or use Overseer Whip on a minion.
    nihlathak,
    /// Suicide rusher: charges the target and DETONATES on contact — a blast that damages everything
    /// nearby and kills the rusher (SuicideMinion @0x5e1d30 arms a fuse then fires skill 0 = death-burst).
    suicide_rush,
    /// Non-combat: town folk and neutral critters with no aggression (Idle/None/Npc*/Towner/Vendor).
    /// The host runs no attack loop for these.
    passive,
    /// Default pursuit and melee or spell rotation.
    generic,

    pub fn fromName(name: []const u8) Script {
        if (eq(name, "Andariel")) return .andariel;
        if (eq(name, "Izual")) return .izual;
        if (eq(name, "UberIzual")) return .uber_izual;
        if (eq(name, "BaalThrone")) return .baal_throne;
        if (eq(name, "BaalToStairs")) return .baal_stairs;
        if (eq(name, "BaalTaunt")) return .baal_taunt;
        if (eq(name, "MaggotLarva")) return .maggot_larva;
        if (eq(name, "FlyingScimitar")) return .flying_scimitar;
        if (eq(name, "Diablo") or eq(name, "UberDiablo")) return .diablo;
        if (eq(name, "Summoner")) return .summoner;
        if (eq(name, "Ancient")) return .ancient;
        if (eq(name, "NpcBarb")) return .barbarian;
        if (eq(name, "SiegeTower")) return .siege_tower;
        if (eq(name, "TrappedSoul")) return .trapped_soul;
        if (eq(name, "Smith")) return .smith;
        if (eq(name, "Griswold")) return .griswold;
        if (eq(name, "7TIllusion")) return .illusion;
        if (eq(name, "SiegeBeast")) return .siege_beast;
        if (eq(name, "PutridDefiler")) return .defiler;
        if (eq(name, "VileDog")) return .vile_dog;
        if (eq(name, "Vulture")) return .vulture;
        if (eq(name, "BloodHawk")) return .blood_hawk;
        if (eq(name, "CorruptRogue")) return .corrupt_rogue;
        if (eq(name, "CorruptLancer")) return .corrupt_lancer;
        if (eq(name, "ZakarumZealot")) return .zealot;
        if (eq(name, "SandLeaper")) return .sand_leaper;
        if (eq(name, "WillOWisp")) return .wisp;
        if (eq(name, "DeathMauler")) return .death_mauler;
        if (eq(name, "Megademon")) return .megademon;
        if (eq(name, "FrozenHorror")) return .frozen_horror;
        if (eq(name, "Bighead")) return .bighead;
        if (eq(name, "Baboon")) return .baboon;
        if (eq(name, "DoomKnight")) return .doom_knight;
        if (eq(name, "AbyssKnight")) return .abyss_knight;
        if (eq(name, "PinHead")) return .pinhead;
        if (eq(name, "BaalMinion")) return .baal_minion;
        if (eq(name, "Fetish")) return .fetish;
        if (eq(name, "BatDemon")) return .bat_demon;
        if (eq(name, "Regurgitator")) return .regurgitator;
        if (eq(name, "Skeleton")) return .skeleton;
        if (eq(name, "Zombie")) return .zombie;
        if (eq(name, "Brute")) return .brute;
        if (eq(name, "Mummy")) return .mummy;
        if (eq(name, "Minion")) return .minion;
        if (inAny(name, &.{ "Goatman", "Wraith", "Swarm" })) return .single_swing;
        if (inAny(name, &.{ "ClawViper", "ClawViperEx" })) return .viper;
        if (eq(name, "ReanimatedHorde")) return .horde;
        if (eq(name, "Succubus")) return .succubus;
        if (eq(name, "SuccubusWitch")) return .stygian_fury;
        if (eq(name, "BloodLord")) return .blood_lord;
        if (eq(name, "ThornHulk")) return .thorn_hulk;
        if (eq(name, "Scarab")) return .scarab;
        if (eq(name, "Fallen")) return .fallen;
        if (eq(name, "FallenShaman")) return .fallen_shaman;
        // Skittish ranged: hold distance and shoot, retreating from melee (RE-confirmed retreat calls).
        if (inAny(name, &.{
            "QuillRat",     "QuillMother", "SkeletonBow",  "CorruptArcher",
            "SkeletonMage", "FingerMage",  "PantherJavelin", "Mosquito",
            "Imp",          "FetishBlowgun",
        })) return .ranged_kite;
        if (eq(name, "GreaterMummy")) return .raiser;
        if (eq(name, "FetishShaman")) return .fetish_shaman;
        if (eq(name, "BloodRaven")) return .blood_raven;
        if (inAny(name, &.{ "FoulCrowNest", "Sarcophagus", "MosquitoNest", "MaggotEgg", "EvilHole", "MinionSpawner", "GenericSpawner" })) return .nest;
        if (inAny(name, &.{ "SandMaggot", "SandMaggotQueen", "VileMother" })) return .spawner;
        // Teleporting bosses + their Pandemonium (Uber) counterparts, which share the base mechanics.
        if (inAny(name, &.{ "Mephisto", "BaalCrab", "BaalCrabClone", "UberMephisto", "UberBaal" })) return .boss_teleport;
        if (eq(name, "Duriel")) return .aura_chill;
        // Submerge/collision-shrink ambushers.
        if (inAny(name, &.{ "SandRaider", "FrogDemon" })) return .burrower;
        // Low-life / pack fleers.
        if (inAny(name, &.{ "Vampire", "PantherWoman", "Arach" })) return .coward;
        if (eq(name, "Nihlathak")) return .nihlathak;
        // Ally supporters (heal/buff/rez fellow monsters).
        if (inAny(name, &.{ "Overseer", "ZakarumPriest", "OblivionKnight", "HighPriest" })) return .ally_support;
        if (eq(name, "SuicideMinion")) return .suicide_rush;
        // Emplacements that never move — they must NOT charge like a generic monster.
        if (inAny(name, &.{
            "Hydra",          "ArcaneTower",   "DesertTurret", "Catapult",     "CatapultSpotter",
            "Totem",          "GargoyleTrap",  "Trap-LeftArrow", "Trap-RightArrow", "Trap-Missile",
            "Trap-Melee",     "Trap-Nova",     "Trap-Poison",  "BoneWall",     "HellMeteor",
            "Vines",          "AncientStatue", "Tentacle",      "TentacleHead", "BaalTentacle",
            "InvisoSpawner",
        })) return .stationary;
        // Town / neutral NPCs, quest-script walkers and harmless critters — no combat AI.
        if (inAny(name, &.{
            "Idle",   "None",  "Npc",      "NpcStationary", "NpcOutOfTown", "Towner",
            "Vendor", "Navi",  "JarJar",   "TownRogue",     "GoodNpcRanged", "Buffy", "Wussie",
            "DarkWanderer",
        })) return .passive;
        return .generic;
    }
};

/// Case-insensitive equality against a MonStats.AI name.
inline fn eq(name: []const u8, lit: []const u8) bool {
    return std.ascii.eqlIgnoreCase(name, lit);
}

/// True when `name` case-insensitively equals any entry in `lits`.
fn inAny(name: []const u8, lits: []const []const u8) bool {
    for (lits) |l| {
        if (std.ascii.eqlIgnoreCase(name, l)) return true;
    }
    return false;
}

/// AI_Function1_Fallen corpse-proximity trigger: GetCollisionDistanceFromXY < 0xF. When a fellow
/// monster's corpse sits within this many subtiles the Fallen sets its flee flag (dwArg0=1) and
/// runs from the threat instead of engaging — the iconic "fallen scatter when one dies" behavior.
pub const FALLEN_CORPSE_FLEE_RANGE: i32 = 15;

/// A Fallen remembers a retreat even after it turns back toward the player.
pub const Scatter = struct {
    death: ?u64 = null,
    active: bool = false,

    pub fn reacts(self: Scatter, frame: u64) bool {
        const previous = self.death orelse return true;
        return frame > previous or (frame == previous and self.active);
    }
};

/// One tick of AI_Function1_FallenShaman, resolved to the ordered set of actions the host applies.
/// Fields are checked by the host in declaration order; a `true` in `flee`/`revive`/`cast_bolt`
/// short-circuits the rest (the binary `return`s there), while `summon_minion` co-occurs with a
/// later revive/bolt (CreateMinion runs inline without returning).
pub const ShamanPlan = struct {
    /// In-combat break-off — CalledOnEndAiFunction1(pGame,pUnit,4,pTarget): stop and flee.
    flee: bool = false,
    /// CreateMinion this tick (a fresh fallen spawns next to the shaman).
    summon_minion: bool = false,
    /// Cast Skill1 on the located revival target (resurrect a dead fallen); then done.
    revive: bool = false,
    /// Cast Skill2 (the shaman's bolt) at the engaged target; then done.
    cast_bolt: bool = false,
    use_alternate: bool = false,
    /// SetCombatStateAndApproachTarget: walk toward the target. False here == PlanNextAiMove (idle).
    approach: bool = false,
};

/// AI_Function1_FallenShaman @0x5f1440, with a separate bolt retry against a second enemy.
///
/// Params (difficulty-resolved MonStats aip columns, verified against the disassembly displacements
/// off TreasureClass@0x86): aip1 (0x56) = summon-minion AND revive-cast chance; aip2 (0x5c) = bolt
/// chance; aip3 (0x62) = in-combat flee chance and the final approach gate; aip5 (0x6e) = the
/// distance under which Skill2 is cast. aip4 (revive scan radius) is applied by the host's corpse
/// scan, so it is not read here. `revival_found`/`revival_valid` are the outcome of that scan plus
/// AI_Monster_ValidateSkillAtPosition. Rolls advance `seed` in the binary's order.
///
/// The host supplies a distinct visible alternate already inside the
/// bolt radius. Retry before the approach roll only when one exists.
pub fn decideFallenShaman(
    seed: *Seed,
    engaged: bool,
    has_target: bool,
    dist: i32,
    aip1: i32,
    aip2: i32,
    aip3: i32,
    aip5: i32,
    revival_found: bool,
    revival_valid: bool,
    has_alternate: bool,
) ShamanPlan {
    var plan = ShamanPlan{};

    if (engaged and roll100(seed) < aip3) {
        plan.flee = true;
        return plan;
    }
    if (roll100(seed) < aip1) plan.summon_minion = true;
    if (revival_found) {
        if (roll100(seed) < aip1 and revival_valid) {
            plan.revive = true;
            return plan;
        }
    }
    if (has_target and dist < aip5 and roll100(seed) < aip2) {
        plan.cast_bolt = true;
        return plan;
    }
    if (has_alternate and roll100(seed) < aip2) {
        plan.cast_bolt = true;
        plan.use_alternate = true;
        return plan;
    }
    if (roll100(seed) < aip3) plan.approach = true;
    return plan;
}

/// UNIT_GetModuloFromSeed(100): advance the unit LCG once and reduce mod 100 (0..99).
inline fn roll100(seed: *Seed) i32 {
    return @intCast(seed.pick(100));
}

// --- Pure per-behavior decision predicates -----------------------------------------------------
//
// These are the exact decisions the host applies for each behavior class, lifted out of the host so
// they can be exhaustively unit-tested here (the host calls these — tested == shipped). Distances are
// SQUARED (matches the host, which never takes a sqrt); ranges are in subtiles.

/// A squared distance is within `radius` subtiles. Shared by stationary/aura/kite/blast checks.
pub fn withinRadius(dist2: i64, radius: i32) bool {
    return dist2 <= @as(i64, radius) * radius;
}

/// A `coward` (Vampire / Panther Woman / Arach) flees when it has a target and its life is under
/// `flee_below_pct` percent of max. maxhp<=0 (unset) never flees (avoids a divide-by-zero).
pub fn cowardFlees(life: i32, maxhp: i32, has_target: bool, flee_below_pct: i32) bool {
    if (!has_target or maxhp <= 0) return false;
    return @as(i64, life) * 100 < @as(i64, maxhp) * flee_below_pct;
}

/// A skittish-ranged monster back-pedals when the target has closed INSIDE the standoff (strictly
/// nearer than `standoff`); at or beyond it, it holds/approaches and shoots.
pub fn kiteBackpedals(target_dist2: i64, standoff: i32) bool {
    return target_dist2 < @as(i64, standoff) * standoff;
}

/// A teleporting boss blinks when the target is strictly BEYOND `blink_range` and the cooldown is ready.
pub fn bossBlinks(target_dist2: i64, blink_range: i32, cooldown_ready: bool) bool {
    return cooldown_ready and target_dist2 > @as(i64, blink_range) * blink_range;
}

/// A suicide rusher detonates once the target is within `contact_range`; otherwise it keeps charging.
pub fn suicideDetonates(target_dist2: i64, contact_range: i32) bool {
    return target_dist2 <= @as(i64, contact_range) * contact_range;
}

/// A producer with an exhausted or missing quota cannot emit another unit.
pub fn spawnerUnderCap(emitted: i32, cap: i32) bool {
    return cap > 0 and emitted < cap;
}

/// A seeded percent-chance gate: advance the LCG once and pass when the 0..99 roll is under `chance_pct`
/// (chance<=0 never passes, chance>=100 always passes). The shared primitive behind every aip roll.
pub fn rollPasses(seed: *Seed, chance_pct: i32) bool {
    return roll100(seed) < chance_pct;
}

/// Nihlathak's corpse-explosion gate (AI_Function1_Nihlathak @0x5ee5d0, step 3): he detonates a
/// nearby monster corpse only when one exists AND a fresh roll < aip3 passes. The roll advances the
/// seed exactly once whether or not a corpse is present is NOT faithful — the binary rolls only after
/// confirming Skill3 is set, so the host passes `has_corpse` (Skill3 presence is implied) and we roll
/// here; callers must not roll again.
pub fn nihlathakCorpseExplodes(has_corpse: bool, seed: *Seed, chance_pct: i32) bool {
    if (!has_corpse) return false;
    return rollPasses(seed, chance_pct);
}

/// One tick of the burrower state machine (SandRaider / FrogDemon).
pub const BurrowAction = enum {
    /// Submerged and the dive timer has not elapsed — stay under (invulnerable, no action).
    stay_submerged,
    /// Submerged and the timer elapsed — surface next to the target and strike.
    surface_and_strike,
    /// Surfaced, the surface window elapsed and a target exists — dive again.
    dive,
    /// Surfaced and not yet time to dive — fight normally this tick.
    fight,
};

/// Decide the burrower's action. `phase_end` is the frame the current phase ends (dive timer while
/// submerged, surface timer while up). A surfaced burrower only dives when it actually has a target.
pub fn burrowDecide(submerged: bool, now: u64, phase_end: u64, has_target: bool) BurrowAction {
    if (submerged) return if (now < phase_end) .stay_submerged else .surface_and_strike;
    if (has_target and now >= phase_end) return .dive;
    return .fight;
}

const testing = std.testing;

test "monai: Script.fromName classifies AI names case-insensitively" {
    try testing.expectEqual(Script.fallen, Script.fromName("Fallen"));
    try testing.expectEqual(Script.fallen, Script.fromName("fallen"));
    try testing.expectEqual(Script.fallen_shaman, Script.fromName("FallenShaman"));
    try testing.expectEqual(Script.ranged_kite, Script.fromName("QuillRat"));
    try testing.expectEqual(Script.ranged_kite, Script.fromName("quillmother"));
    try testing.expectEqual(Script.ranged_kite, Script.fromName("SkeletonBow"));
    // Emplacements never move.
    try testing.expectEqual(Script.stationary, Script.fromName("Hydra"));
    try testing.expectEqual(Script.stationary, Script.fromName("Trap-Nova"));
    try testing.expectEqual(Script.stationary, Script.fromName("totem"));
    // Raise-dead + spawner behaviors.
    try testing.expectEqual(Script.raiser, Script.fromName("GreaterMummy"));
    try testing.expectEqual(Script.spawner, Script.fromName("SandMaggotQueen"));
    try testing.expectEqual(Script.spawner, Script.fromName("sandmaggot"));
    // Teleporting bosses; SuccubusWitch kites.
    try testing.expectEqual(Script.boss_teleport, Script.fromName("Mephisto"));
    try testing.expectEqual(Script.boss_teleport, Script.fromName("BaalCrab"));
    try testing.expectEqual(Script.stygian_fury, Script.fromName("SuccubusWitch"));
    try testing.expectEqual(Script.aura_chill, Script.fromName("Duriel"));
    try testing.expectEqual(Script.burrower, Script.fromName("SandRaider"));
    // Wave-2 reclassifications (RE-verified, not name-guessed).
    try testing.expectEqual(Script.ranged_kite, Script.fromName("CorruptArcher"));
    try testing.expectEqual(Script.ranged_kite, Script.fromName("SkeletonMage"));
    try testing.expectEqual(Script.frozen_horror, Script.fromName("FrozenHorror"));
    try testing.expectEqual(Script.spawner, Script.fromName("VileMother"));
    try testing.expectEqual(Script.vulture, Script.fromName("Vulture"));
    try testing.expectEqual(Script.blood_raven, Script.fromName("BloodRaven"));
    try testing.expectEqual(Script.fetish_shaman, Script.fromName("FetishShaman"));
    try testing.expectEqual(Script.coward, Script.fromName("Vampire"));
    try testing.expectEqual(Script.ally_support, Script.fromName("Overseer"));
    try testing.expectEqual(Script.nihlathak, Script.fromName("Nihlathak"));
    // Wave-2b: more RE-verified reclassifications + suicide rushers.
    try testing.expectEqual(Script.single_swing, Script.fromName("Wraith"));
    try testing.expectEqual(Script.maggot_larva, Script.fromName("MaggotLarva"));
    try testing.expectEqual(Script.ranged_kite, Script.fromName("Imp"));
    try testing.expectEqual(Script.burrower, Script.fromName("FrogDemon"));
    try testing.expectEqual(Script.coward, Script.fromName("Arach"));
    try testing.expectEqual(Script.ally_support, Script.fromName("HighPriest"));
    try testing.expectEqual(Script.passive, Script.fromName("DarkWanderer"));
    try testing.expectEqual(Script.suicide_rush, Script.fromName("SuicideMinion"));
    try testing.expectEqual(Script.generic, Script.fromName("SummonMaster"));
    try testing.expectEqual(Script.nest, Script.fromName("GenericSpawner"));
    try testing.expectEqual(Script.stationary, Script.fromName("BaalTentacle"));
    try testing.expectEqual(Script.flying_scimitar, Script.fromName("FlyingScimitar"));
    try testing.expectEqual(Script.summoner, Script.fromName("Summoner"));
    try testing.expectEqual(Script.diablo, Script.fromName("Diablo"));
    try testing.expectEqual(Script.izual, Script.fromName("Izual"));
    try testing.expectEqual(Script.uber_izual, Script.fromName("UberIzual"));
    try testing.expectEqual(Script.andariel, Script.fromName("Andariel"));
    try testing.expectEqual(Script.succubus, Script.fromName("Succubus"));
    // Town / neutral NPCs have no combat AI.
    try testing.expectEqual(Script.passive, Script.fromName("Towner"));
    try testing.expectEqual(Script.passive, Script.fromName("Vendor"));
    try testing.expectEqual(Script.passive, Script.fromName("Idle"));
    try testing.expectEqual(Script.skeleton, Script.fromName("Skeleton"));
    try testing.expectEqual(Script.zombie, Script.fromName("Zombie"));
    try testing.expectEqual(Script.diablo, Script.fromName("UberDiablo"));
    try testing.expectEqual(Script.generic, Script.fromName(""));
}

test "monai: Fallen finish one retreat per death frame" {
    var scatter = Scatter{};
    try testing.expect(scatter.reacts(0));
    scatter = .{ .death = 8, .active = true };
    try testing.expect(!scatter.reacts(7));
    try testing.expect(scatter.reacts(8));
    scatter.active = false;
    try testing.expect(!scatter.reacts(8));
    try testing.expect(scatter.reacts(9));
}

test "monai: FallenShaman flees in combat when the aip3 roll passes" {
    // aip3 = 100 -> every roll (0..99) is < 100 -> always flee while engaged; nothing else runs.
    var s = Seed.fromValue(0x1234);
    const p = decideFallenShaman(&s, true, true, 3, 50, 50, 100, 8, true, true, false);
    try testing.expect(p.flee);
    try testing.expect(!p.summon_minion and !p.revive and !p.cast_bolt and !p.approach);
}

test "monai: FallenShaman never flees when not engaged, and can summon+revive" {
    // Not engaged so the flee branch is skipped. aip1 = 100 -> summon always, and revive when a
    // valid target was found (the second aip1 roll also always passes).
    var s = Seed.fromValue(0x99);
    const p = decideFallenShaman(&s, false, true, 3, 100, 0, 0, 8, true, true, false);
    try testing.expect(!p.flee);
    try testing.expect(p.summon_minion);
    try testing.expect(p.revive);
    try testing.expect(!p.cast_bolt);
}

test "monai: FallenShaman casts its bolt within aip5 range when the aip2 roll passes" {
    // aip1 = 0 (no summon, no revive), aip2 = 100 (bolt always), target within aip5 = 8.
    var s = Seed.fromValue(0x7);
    const p = decideFallenShaman(&s, false, true, 5, 0, 100, 0, 8, false, false, false);
    try testing.expect(p.cast_bolt);
    try testing.expect(!p.summon_minion and !p.revive);
    // Out of aip5 range -> no bolt; falls to the approach gate (aip3 = 0 -> plan-move, not approach).
    var s2 = Seed.fromValue(0x7);
    const p2 = decideFallenShaman(&s2, false, true, 20, 0, 100, 0, 8, false, false, false);
    try testing.expect(!p2.cast_bolt and !p2.approach);
}

test "monai: FallenShaman revive needs BOTH a found AND valid target" {
    // found but NOT valid -> no revive (falls past to bolt/approach).
    var s = Seed.fromValue(0x55);
    const p = decideFallenShaman(&s, false, true, 3, 100, 0, 0, 8, true, false, false);
    try testing.expect(p.summon_minion and !p.revive);
    // not found at all -> no revive regardless of the roll.
    var s2 = Seed.fromValue(0x55);
    const p2 = decideFallenShaman(&s2, false, true, 3, 100, 0, 0, 8, false, true, false);
    try testing.expect(!p2.revive);
}

test "monai: FallenShaman final gate — aip3 approach vs plan-move" {
    // Nothing else fires (aip1=aip2=0), engaged=false; aip3=100 -> approach; aip3=0 -> idle plan-move.
    var s = Seed.fromValue(0x2);
    const approach = decideFallenShaman(&s, false, false, 3, 0, 0, 100, 8, false, false, false);
    try testing.expect(approach.approach);
    var s2 = Seed.fromValue(0x2);
    const idle = decideFallenShaman(&s2, false, false, 3, 0, 0, 0, 8, false, false, false);
    try testing.expect(!idle.approach);
}

test "monai: withinRadius is inclusive at the boundary" {
    try testing.expect(withinRadius(0, 5));
    try testing.expect(withinRadius(25, 5)); // 5^2 exactly -> inside
    try testing.expect(!withinRadius(26, 5)); // just outside
    try testing.expect(withinRadius(100, 10));
    try testing.expect(!withinRadius(101, 10));
    try testing.expect(!withinRadius(1, 0)); // zero radius: nothing but distance 0
    try testing.expect(withinRadius(0, 0));
}

test "monai: coward flees only when wounded AND it has a target" {
    // 33% threshold: 32/100 flees, 33/100 does not (strict <).
    try testing.expect(cowardFlees(32, 100, true, 33));
    try testing.expect(!cowardFlees(33, 100, true, 33));
    try testing.expect(!cowardFlees(99, 100, true, 33)); // healthy -> fight
    try testing.expect(!cowardFlees(1, 100, false, 33)); // no target -> never flee
    try testing.expect(!cowardFlees(0, 0, true, 33)); // unset maxhp -> no divide-by-zero, no flee
    try testing.expect(cowardFlees(0, 100, true, 33)); // near death -> flee
    // Scales with maxhp, not absolute life.
    try testing.expect(cowardFlees(300, 1000, true, 33)); // 30% -> flee
    try testing.expect(!cowardFlees(400, 1000, true, 33)); // 40% -> fight
}

test "monai: ranged kite back-pedals strictly inside the standoff" {
    // standoff 10 -> radius^2 = 100.
    try testing.expect(kiteBackpedals(0, 10));
    try testing.expect(kiteBackpedals(99, 10));
    try testing.expect(!kiteBackpedals(100, 10)); // exactly at standoff -> hold, don't back-pedal
    try testing.expect(!kiteBackpedals(400, 10)); // far -> approach/shoot
}

test "monai: boss blink requires out-of-range AND cooldown ready" {
    // blink_range 26 -> ^2 = 676.
    try testing.expect(bossBlinks(677, 26, true)); // beyond + ready -> blink
    try testing.expect(!bossBlinks(676, 26, true)); // exactly at range -> no blink (strict >)
    try testing.expect(!bossBlinks(1000, 26, false)); // beyond but on cooldown -> no blink
    try testing.expect(!bossBlinks(100, 26, true)); // in range -> fight, no blink
}

test "monai: suicide detonates inclusively at contact range" {
    // contact 3 -> ^2 = 9.
    try testing.expect(suicideDetonates(0, 3));
    try testing.expect(suicideDetonates(9, 3)); // exactly contact -> detonate
    try testing.expect(!suicideDetonates(10, 3)); // just outside -> keep charging
    try testing.expect(!suicideDetonates(400, 3));
}

test "monai: spawner cap gate" {
    try testing.expect(spawnerUnderCap(0, 3));
    try testing.expect(spawnerUnderCap(2, 3));
    try testing.expect(!spawnerUnderCap(3, 3)); // at cap -> stop
    try testing.expect(!spawnerUnderCap(4, 3));
    try testing.expect(!spawnerUnderCap(0, 0)); // no cap configured -> never spawn
    try testing.expect(!spawnerUnderCap(0, -1));
}

test "monai: rollPasses honors 0 and 100 edge chances deterministically" {
    var s = Seed.fromValue(0xABCD);
    // chance 0 never passes, chance 100 always passes — regardless of the seed state.
    var i: usize = 0;
    while (i < 50) : (i += 1) {
        try testing.expect(!rollPasses(&s, 0));
        try testing.expect(rollPasses(&s, 100));
        try testing.expect(rollPasses(&s, 1000)); // clamps high
    }
}

test "monai: rollPasses ~matches its probability over many samples" {
    var s = Seed.fromValue(0x1);
    var hits: u32 = 0;
    const n: u32 = 10000;
    var i: u32 = 0;
    while (i < n) : (i += 1) {
        if (rollPasses(&s, 25)) hits += 1;
    }
    // 25% of 10000 = 2500; allow generous slack for the LCG distribution.
    try testing.expect(hits > 2000 and hits < 3000);
}

test "monai: Nihlathak corpse-explodes only with a corpse present and a passing aip3 roll" {
    var s = Seed.fromValue(0x5EE5);
    // No corpse -> never fires, and must NOT consume a roll (a later roll still sees the same state).
    var i: usize = 0;
    while (i < 20) : (i += 1) try testing.expect(!nihlathakCorpseExplodes(false, &s, 100));
    // Corpse present with a 100% chance always fires; with 0% never.
    try testing.expect(nihlathakCorpseExplodes(true, &s, 100));
    var s2 = Seed.fromValue(0x5EE5);
    try testing.expect(!nihlathakCorpseExplodes(true, &s2, 0));
}

test "monai: burrow state machine cycles submerge -> surface -> fight -> dive" {
    // Submerged, before the dive timer -> stay under (invulnerable).
    try testing.expectEqual(BurrowAction.stay_submerged, burrowDecide(true, 10, 100, true));
    // Submerged, timer elapsed -> surface and strike.
    try testing.expectEqual(BurrowAction.surface_and_strike, burrowDecide(true, 100, 100, true));
    try testing.expectEqual(BurrowAction.surface_and_strike, burrowDecide(true, 150, 100, false));
    // Surfaced, surface window elapsed, has a target -> dive again.
    try testing.expectEqual(BurrowAction.dive, burrowDecide(false, 200, 100, true));
    // Surfaced, window elapsed but NO target -> just fight (don't dive at nothing).
    try testing.expectEqual(BurrowAction.fight, burrowDecide(false, 200, 100, false));
    // Surfaced, still within the surface window -> fight.
    try testing.expectEqual(BurrowAction.fight, burrowDecide(false, 50, 100, true));
}
