# Changelog — battlenet

Generated from git history on 2026-09-15. `git log` stays the source
of truth; this file is the readable summary.

## v0.18.32 — 2026-12-24

- Check thrown weapon stacks before spending mana, keep empty counts
  through reconnects and support repairs and automatic replenishment.
- Resolve thrown attacks, poison trails, potion bursts and lightning
  bolts in flight. Preserve weapon stats and synergy bonuses between hits.
- Check secondary attacks and matching sound events through the gateway
  on two seeded Blood Moor maps.

## v0.18.31 — 2026-12-24

- Let stationary traps and other hostile monsters fire their configured
  projectiles. Respect range, cover, cooldowns and elemental resistance.
- Apply difficulty-specific monster bonuses, including quill rat damage
  reflection, Blunderbore Crushing Blow and Mephisto attack speed.

## v0.18.30 — 2026-12-24

- Resolve bow and crossbow shots, Rogue attacks and monster projectiles
  on impact. Check cover, ammunition, piercing and attack ownership.
- Apply linear skill growth starting at the second rank. Correct volley
  counts, mastery bonuses and buff durations across classes.
- Prevent scarabs from summoning copies of their own pack. Load runtime
  map and monster data for simulation tests and decode v105 item stats.

## v0.18.29 — 2026-12-24

- Award mercenary experience and apply level gains without dropping gear
  bonuses. Use the same capped revival cost for quotes and payment.
- Keep mobile companions near the player when distant monsters are present.

## v0.18.28 — 2026-12-24

- Equip mercenaries through cursor and quick transfers, save their
  equipment through revival and return it safely when hiring a replacement.
- Apply level-based hireling stats, weapon damage and socket bonuses.

## v0.18.27 — 2026-12-24

- Switch weapon sets and save the active pair and skill choices together.
- Check the original grid cell on cursor pickup and handle exchanges
  that displace an incompatible item in the opposite hand.

## v0.18.26 — 2026-12-24

- Track casting delays independently, expire Hydra heads and update
  Amazon skills and the Armageddon prerequisite.
- Preserve low-rank poison damage and fire the selected monster projectile
  at its assigned level.

## v0.18.25 — 2026-12-24

- Apply controller sorting, belt refill and two-handed weapon exchanges
  as complete transactions, including inventory updates and persistence.
- Reject incompatible weapon pairs and mismatched ammunition in both sets.

## v0.18.24 — 2026-12-24

- Keep the lobby responsive while a join waits for another player. Release
  abandoned reservations on disconnect, account change, cancellation,
  character changes, game closure and timeout.
- Preserve the first request when it arrives with the WebSocket upgrade.

## v0.18.23 — 2026-12-24

- Start the Ancients at the altar, reset unfinished fights on a new portal
  or a wipe, award eligible party members once and gate Worldstone Keep.
- Give Kashya's free Rogue and Anya's class-specific rare item on town
  visits. Preserve existing mercenaries and track claims per difficulty.

## v0.18.22 — 2026-12-24

- Check source pages and cells for controller moves, equipment changes and swaps.
- Route quick unequip to the selected personal stash, Cube or backpack grid.

## v0.18.21 — 2026-12-24

- Equip items and move potions from an accessible Cube or personal stash.
- Check attribute requirements without bonuses from displaced or inactive weapons.
- Move excess potions into the backpack when changing belts and reject stale removal requests.

## v0.18.20 — 2026-12-24

- Chain lightning between visible enemies for Phoenix Strike and Sorceress Chain Lightning.
- Apply elemental damage and mastery to projectile spells delivered through srvmissilea.

## v0.18.19 — 2026-12-24

- Check distance for town services and reject expired shop offers.
- Repair individual backpack items and exclude ethereal and indestructible gear from smith charges.
- Apply stock level limits and initial stack quantities to merchant offers.
- Restore class-specific bonuses and transmit rare, crafted, low and superior item details.

## v0.18.18 — 2026-12-24

- Schedule follow-up attacks across game frames and recheck targets before each hit.
- Track Assassin charges independently and release their effects on successful finishers.
- Scale Find Potion health and mana drops using the act and difficulty loot tables.

## v0.18.17 — 2026-12-24

- Resolve controller weapon targets and center curses on the selected unit.
- Roll paired strikes per hand, apply monster blocking and split converted damage before mitigation.
- Apply physical life and mana steal, Life Tap, Iron Maiden, Hunger and Sacrifice on landed hits.

## v0.18.16 — 2026-12-24

- Use equipped weapon damage, attribute scaling and matching masteries in combat.
- Apply critical hits, shield and claw blocking, evasion and melee damage reflection.
- Restore rejuvenation rolls for Find Potion and reject stale corpse targets.

## v0.18.15 — 2026-12-24

- Allow transmuting in a Cube stored in a nearby personal stash.
- Check stash access for item transfers, drops, stack merges and socketing.
- Preserve personalized items by refusing to merge their stacks.

## v0.18.14 — 2026-12-24

- Preserve pending joins when an optional character logon names someone else.
- Validate equipment slots and class restrictions and reject stale unequip requests.
- Support cursor selection and drops from the Cube and nearby personal stash.

## v0.18.13 — 2026-12-23

- Enable travel with Warriv, Meshif and Tyrael after closing their dialogs.
- Check route, proximity, quest completion and expansion eligibility.
- Run the Catacombs warp test with the configured engine binary.

## v0.18.12 — 2026-12-23

- Handle Charsi, Larzuk and Anya item rewards once per difficulty.
- Place the Harrogath merchants at their map markers and show Anya after her rescue.
- Correct socket limits at item levels 25 and 40 and preserve personalized names.
- Reject incomplete inventory loads before changing the character.

## v0.18.11 — 2026-12-23

- Persist personal stash gold, validate transfers and handle ground gold above 65,535.
- Pay town merchants from carried gold and personal savings. Apply equipped vendor discounts.
- Refresh purchased gambling offers and roll eligible exceptional and elite bases in Expansion.

## v0.18.10 — 2026-12-23

- Place monsters on open terrain and pace ranged attacks.
- Stop movement through blocked tiles and remove extra end-of-route jumps.
- Route melee enemies around barriers, handle contact attacks and check landing space for boss teleports.
- Ignore movement after death and keep a monster corpse if raising it fails.

## v0.18.9 — 2026-12-23

- Recheck character ownership, difficulty unlocks, game modes, level limits and capacity on admission.
- Preserve difficulty progress on conversion and count each connected player.
- Cancel unclaimed games and release queued joins on cancellation or replacement.
- Read the complete optional 85-byte logon before the first heartbeat.

## v0.18.8 — 2026-12-23

- Confirm the town position after revival and ignore stale movement from the death site.

## v0.18.7 — 2026-12-23

- Revive regular characters before moving them to town so the client accepts the new position.

## v0.18.6 — 2026-12-23

- Send the Switch actions for monster walking and targeted attacks, player death and return to town.

## v0.18.5 — 2026-12-23

- Initialize player and monster movement and animation rates. Correct byte-sized monster updates on Switch.

## v0.18.4 — 2026-12-23

- Finish the death animation and return regular characters to town after ten seconds if the client never requests revival.
- Keep Hardcore deaths permanent and restore life only on arrival in town.

## v0.18.3 — 2026-12-23

- Use walk mode for moving monsters and send the attacking unit with the player death animation.
- Attribute melee, direct spell and explosion damage to the attacking monster.

## v0.18.2 — 2026-12-23

- Handle the controller Y drop command, validate the source page and position, and reject stale drops.

## v0.18.1 — 2026-12-23

- Preserve full event batches, show current monster health on entry and apply life regeneration to living players.
- Report frames that exceed the 40 ms simulation budget at most once per ten seconds.
- Send socket contents after picking up dropped equipment.
- Support stack merging and direct controller placement onto the Horadric Cube.

## v0.18.0 — 2026-12-23

- Handle controller socket insertion, ordered rune words, jewel modifiers and Cube socket removal.
- Persist socket contents through inventory moves, drops and reconnects. Ship the updated gateway and engine together.
- Refill matching tomes and preserve empty tomes after the last charge.
- Limit owned item records to the Switch packet size.

## v0.17.2 — 2026-12-23

- Coordinate concurrent GameJoin responses, reject stale sockets and recheck seats as the game connection opens.
- Keep one active session per character until the final save finishes. Protect active characters from deletion and conversion.
- Disconnect affected sessions when the simulation exits or stalls. Retry the engine on a fresh game and reject creation when the configured engine is unavailable.

## v0.17.1 — 2026-12-23

- Wait for a complete opening heartbeat before claiming a pending character. Reject unreserved connections and replace stale retries for the same character.

## v0.17.0 — 2026-12-23

- Select loot by monster and difficulty, including Countess, Summoner and Nihlathak keys. Preserve empty drop rolls.
- Add Wirt's Leg, paired Cow and Pandemonium portals, organ drops and a single Hellfire Torch for the final encounter.
- Support crafting, equipment tier upgrades and recharge recipes. Save the modifiers and enforce equipment level requirements.

## v0.16.0 — 2026-12-23

- Validate the Cube grid and transmute supported runtime recipes. Grant staff and flail components and clear them on quest completion.
- Preserve socket counts and ethereal items across saves. Checkpoint inventory, quest state and character stats together before disconnect.

## v0.15.0 — 2026-12-23

- Grant the Horadric Cube from its Act II chest. Support its 3×4 storage grid, controller transfers, full-grid rollback and saved contents.
- Check the requested equipment slot against the worn item before accepting a swap.

## v0.14.3 — 2026-12-23

- Recover a walkable level entry when the act graph starts outside the playable rooms. Keep the Hellforge and its guardian accessible on seed 3689921436.

## v0.14.2 — 2026-12-23

- Preserve poison damage remainders and credit the attacker on damaging ticks. Attribute Static Field and summoned attacks. Keep summoned area and radial spells from hitting allies.
- Load operator-supplied tables and blobs for the Zig combat tests.

## v0.14.1 — 2026-12-23

- Retry empty affix rolls on magic and rare items. Keep quest credit pending if ring generation fails. Cover the missed Cain reward on map seed 65535.

## v0.14.0 — 2026-12-23

- Persist belt contents and rare affixes through travel and reconnects. Validate belt swaps and shift potions in the same column.
- Add equipment offers, affix pricing and table-driven gambling quality. Grant quest rings, runes and gems. Add Baal wave minions.
- Correct utility skill dispatch. Apply learned passives, party healing, mana recovery and Redemption.
- Compress unused level collision grids and support HTTPS club membership lookups.
- Upgrade the gateway and engine together for 49-byte item records.

## v0.13.0 — 2026-12-23

- Track quest steps by difficulty, fill missing campaign encounters, open the selected tomb and trigger Diablo on the fifth seal.
- Suspend regular characters’ equipment on death and restore it on recovery or rejoin.
- Apply learned skill costs, casting delays, mana regeneration and Nihlathak’s own explosion formula.
- Use merchant multipliers, difficulty caps, quest discounts and wear-based repair prices. Rotate gambling offers.
- Send lighting phases, reset healing wells, release idle act maps and suspend distant AI timers.
- Use the selected item ID for controller unequip and limit pickup pursuit.

## v0.12.0 — 2026-12-23

- Persist Hardcore deaths and separate quest, waypoint and act progress by difficulty.
- Handle controller pickup, cursor selection and equipment swaps.
- Apply gradual potion recovery, share party auras and credit more area kills.
- Track two additional Act V objectives and wake idle monsters after movement.
- Support file-backed club leaderboards with continuation.

## v0.11.0 — 2026-12-23

- Send monster movement, attack and sound events and handle player death and revival.
- Restore inventory drops, charge for consumables and hirelings, and support basic vendor transactions and repairs.
- Keep character progress across waypoint travel and reconnects. Validate learned skills and waypoint access.
- Share credited kills with nearby party members, track selected quests and separate ladder seasons.
- Reject failed inventory loads and guard against late sends during disconnect.

## v0.10.6 — 2026-12-21

- **Prevent `d2engine` IPC deadlock on missing game/client or unassociated TCP probes (`openpak/prds#678`):**
  - Always emit a reply frame (`REP_OK`) on missing/failed `OP_ADD_CLIENT`, `OP_REMOVE_CLIENT`, `OP_CLIENT_STAT`, and `OP_QUERY_SNAP` in `engine/src/main.zig` so Go's `readFrameLocked()` can never block forever holding `d2Engine.mu`.
  - Skip `d2engine` world creation when `join.gameID == 0` (unassociated/probe connections) so concurrent probes can never collide on `game_id == 0`.

## v0.10.5 — 2026-12-21

- **D2R UPD `S2C 0x63 WaypointMenu` wire layout (`openpak/prds#678`):** translate 1.14d `[63 | u32 objId | 02 01 | 10B mask]` to UPD `[63 | 02 01 | 10B mask | 00 00 00 00]` (matching D2R `v1.0.35.0` `0x40c670`, which validates `u16@1 == 0x0102` and aborts otherwise).

## v0.10.4 — 2026-12-21

- **Prevent D2R UPD client abort on `0x09`/`0x51` (`openpak/prds#678`):**
  - Emit `S2C 0x09 AssignLevelWarp` with `unit_type = 5` (`UNIT_TILE`) instead of `2` (`UNIT_OBJECT`) and skip synthetic outdoor town seams (`class_id = 0` = `Objects.txt` `Dummy/test data` with zero anim modes, which aborted D2R with `2010-0212`).
  - Guard `S2C 0x09` (`unit_type == 5`) and `S2C 0x51` (`unit_type == 2 && class_id != 0`) in `translateS2C114dToUPD` so non-object missiles or dummy class-0 records never hit D2R's `0x461430` abort path.

## v0.10.3 — 2026-12-21

- **All 5 Acts town NPCs, objects, stash & tick-1 delivery (`openpak/prds#678`):**
  - Spawn passive town NPCs (`MonStats.txt` `maxHP=0`) alive in `d2engine` (`buildMonsterUnit`) so all Acts I–V townfolk (Akara, Charsi, Warriv, Kashya, Gheed, Atma, Drognan, Fara, Ormus, Jamella, Larzuk, Malah, etc.) appear and open dialogs (`0x27`/`0x28`).
  - Attach seeded act objects (`ad.levelObjs`) to preset towns and interior dungeons in `world.zig` (`populated()`) so Stash (`267`), Waypoints (`119`/`156`/`237`/`398`/`429`), lit Bonfires (`39`), doors, chests, shrines, and seals spawn across all 5 Acts and anchor town spawns right beside Stash/Waypoint.
  - Wire `.open_stash` to emit `S2C 0x77` (`0x10`) and buffer pre-ready `d2engine` S2C frames in `d2r_world.go` until `enterTown()` flushes them after `0x04 LoadComplete` so tick-1 NPCs/objects/warps are never dropped.

## v0.10.2 — 2026-12-21

- **D2R Switch UPD S2C wire parity (`openpak/prds#678`):** translate `0x18` Life/Mana/Stamina+regen (15B → 19B), `0x20` PlayerAttribute (10B → 13B), and `0x9E`–`0xA2`/`0xA7`/`0xA9` widened stat/state packets, and strip invalid UPD opcodes (`0x57`, `0x60`, `0x80`–`0x83`, `0xAF`, `0xB0`, `0xB4`) so tick-1 packets never stall the client S2C reassembler.
- **Central town spawn & stamina preservation (`d2engine`):** spawn players in the central hub (near Stash/Waypoint/midpoint) across all 5 Acts instead of outer border Room 0, and preserve real stamina in `0x18` Life updates so running remains active.

## v0.10.1 — 2026-12-21

- **Gateway multi-JWT extraction (`openpak/prds#678`):** scan every length-delimited JWT in BGS authenticated `ConnectRequest` payloads (`extractJWTs`) so Switch clients sending a Nintendo Account OIDC token alongside the BAAS `id_token` authenticate cleanly instead of failing on the first non-BAAS JWT.
- **D2R v1.0.35.0 (`v2293760`) trust patch:** added build ID `721F42EA94FE5F6F1AF00BA3836032A88FB576DC` (`0x1d6c6ce`, 13,093 bytes) to `tools/d2r-trust/make-ips.py`.

## v0.10.0 — 2026-12-21

- **Clean-room 5-act Diablo II engine (`engine/`, `/d2engine`) + D2R Switch v1.0.34.0 wire adapter (`openpak/prds#678`).**
  - Integrates the clean-room MIT `libd2` simulation core (`d2-core`, `d2-formats`, `d2-drlg`, `d2-world`, `d2-pathfinding`, `d2-item`, `d2-net`, `d2-game`) compiled as a static musl `/d2engine` subprocess with zero Blizzard assets in git or the container image; loads tables and blobs at runtime from `BATTLENET_D2_DATA_DIR`, falling back cleanly to the built-in social Act I town when unset.
  - Translates 1.14d S2C/C2S engine streams to exact D2R Switch v1.0.34.0 (`DB0507F3...`) packet layouts (`0x59` 71B, `0x1D`/`0x1E`/`0x1F` u16 stats, `0x95` 17B life/mana, `0xAC` neutral-mode NPCs, full-level `0x07` room reveals on join and level/act transitions, `0x01`/`0x03`/`0x42` movement, `0x05`–`0x11` skills, `0x16` pickup, `0x2F` NPC dialog, `0x40` warps, `0x41` objects).
- **Social town, lobby completeness & Postgres character persistence.**
  - Added full Party/Roster support (`5B` PlayerInGame, `5C` PlayerLeft, `4F` invite/cancel/accept/leave with `8B`/`8D`), emote wheel shouts (`3D` -> `2C` PlaySound), stat/skill allocation (`3A`/`3B`), active skill echo (`3C` -> `23`), quest log (`3E` -> `28`), resurrect (`3F`), and waypoint menu (`63`).
  - Replaced static `GameDetail` with live game elapsed time, creator level, level difference, and seated `GameDetailPlayer` entries; implemented `Character.ConvertCharacter`, `Character.UseCharacter`, `GameManagement.GameCreateCancel`, and `GameManagement.GameGetSitePingList`.
  - Extended Postgres `d2r_characters` JSONB to persist full character progression (level, XP, attributes, HP/mana/stamina, gold, unspent stat/skill points, current act, progression flags, quests, waypoints) and render real level/act/progression on Character Select.
- **Rewards expansion.**
  - Emits `d2r_party_sessions`, `d2r_bosses_slain`, `d2r_levels_gained`, and `d2r_acts_cleared` alongside `game_sessions.diablo-ii-resurrected`.

## v0.9.4 — 2026-12-14

- Keep the process running after startup, restore the region JSON and drain both HTTP listeners. Supersedes v0.9.3.

## v0.9.3 — 2026-12-14

- Handle termination during service restarts. Allow active requests up to six seconds to finish. Long-lived connections can close at the deadline.

## v0.9.0 — 2026-11-04
- **Account erasure (openpak/prds#120).** `DELETE /internal/accounts/{account_id}/data` with `Authorization: Bearer $ACCOUNT_ERASE_KEY` on `BATTLENET_ERASE_ADDR` (default `:21502`, container network only; 503 while the key is unset). Resolves the account's switch and battlenet subjects from the core (`ListAccountLinks`) and deletes: its D2R characters (`d2r_characters`, or `characters.json` in file mode), its `baas_map` rows and cache entries, its seats and pending joins in live games. Kept: the `session_state` reward clock (keys are per live room and self-prune on the next tick once the id map entry is gone) and the `d2r_char_state` id counter (no player data). Idempotent; logs one `account erased` line.

## v0.8.0 — 2026-11-03
- Per-request logging: one slog line per HTTP request (method, path, status, ms) on stderr via internal/httplog. Query strings, headers and bodies are never logged; /healthz and /metrics are skipped.

## v0.7.1 — 2026-11-03

**Rewards events survive a restart.** Bumps rewards-emit to v0.3.0: with `REWARDS_EMIT_DATABASE_URL` set the undelivered reward-event queue lives in Postgres (schema `emit`) instead of memory. Unset, behaviour is unchanged.

## v0.7.0 — 2026-11-03

- **D2R characters live in Postgres** (`d2r_characters`, one row per character, plus `d2r_char_state` for the id counter). `characters.json` is imported once (idempotent) and left in place. The service now refuses to start without `BATTLENET_DATABASE_URL` (local runs: `BATTLENET_ALLOW_FILE_STORE=1`). `character.json` is a research tuning knob, not player state, and stays a file.

## v0.6.0 — 2026-11-03

- **Rewards state is durable.** The Battle.net-subject to BAAS-user-id map and the session clock (who has been seated together since when, who was already counted) live in Postgres (`BATTLENET_DATABASE_URL`, pool of 3) and are reloaded at start. Restart test: `TEST_DATABASE_URL`.

## v0.5.0 — 2026-11-03

- **Rewards sessions.** Sends `game_sessions.diablo-ii-resurrected` through rewards-emit: a player counts once per D2R game after 3 unbroken minutes seated in the game server (d2gs) with another seated player. The Battle.net subject is mapped to the Switch BAAS user id proven at check_token. Off unless `REWARDS_EVENTS_URL` and `REWARDS_EVENTS_KEY` are set.

## v0.4.0 — 2026-11-02

- Release from main; replaces the hand-built production image.

## v0.3.2 — 2026-10-10

- **No personal data in logs.** Battlenet subjects, game names and session addresses appear
  only as short per-process tags (`redact.Tag`, keyed HMAC with a key random per start). The
  web tier logs paths, header names and body sizes, not query strings, header values or
  bodies; frame and packet hex, relay bodies and RPC bodies are off unless
  `BATTLENET_TRACE_BODIES=1` (local debugging only). Net and URL errors are logged without
  their addresses and URLs. `TestLogsCarryNoPersonalData` fails if a known id, token, name
  or address reaches the log.

## v0.3.1 — 2026-10-10

- **The Game List actually lists.** The client reads only GameListResponse field 3; v0.3.0 sent
  its rows as field 1, so the screen still said "No games found". Rows are now GameListInfo
  {2 players, 3 max, 6 name, 8 site, 9 difficulty, 13 desecrated}, recovered from the list screen
  itself (docs/d2r-protocol.md, "CORRECTION 2026-10-10 (v0.3.1)").
- **The request's filters are applied:** difficulty masks (fields 7 and 10), the viewer's
  hardcore/ladder flags (4) and game type (12) against the owner's character, desecrated (11) and
  name search (3); at most 40 rows. Field 8 echoes the viewer's preferred site so the row lands in
  its best ping bucket. The log line names the filters, never the search text.

## v0.3.0 — 2026-10-10

- **Characters belong to accounts.** The character roster was one list for the whole box, so a
  second account (two consoles behind one address, or two emulators on one PC, all arriving
  through Traefik) saw, played and could delete the first account's characters. Rosters are now
  keyed by the battlenet subject the D2R-services session proves in AuthSession; an account with
  no characters gets an empty list. `characters.json` gains an `accounts` map. A v0.2.0 store's
  shared roster is kept but served to nobody until `BATTLENET_CHARACTER_LEGACY_OWNER` names its
  owner's battlenet subject (read once at startup, then written into that account's roster).
- **Signed D2R-services token.** LoginResponse field 2 (echoed in AuthSession) was the bare
  `openpak:<subject>`, so a client could claim any account. It is now
  `openpak:<subject>.<mac>` (HMAC-SHA256; key `BATTLENET_SESSION_KEY`, else derived from
  `ACCOUNT_INTERNAL_KEY`, else random per process). A token that does not verify gives the
  session no account: empty roster, no create, no join. Clients log in again after the deploy.
- **Game List.** GameManagement.GameList (0xa5ea9f6d) was answered empty ("No games found").
  It now returns `GameListResponse {1 repeated GameListInfo {1 players, 2 max, 3 name, 4
  difficulty}}`, layout recovered from the update build (docs/d2r-protocol.md). Listed: live
  games with a free seat, no password, and the viewer's SetGameVersion. A game is seated by
  its game-server connections, closes when the last one drops, and is dropped if nobody reaches
  it within 2 minutes. GameJoin refuses full and closed games; GameCreate no longer lets another
  account take over a live game's name.
- **Game server.** Pending joins queue per account (oldest first, 30 s) instead of one box-wide
  slot, and resolve the character on the joining account's own roster. The 2-minute connection
  deadline is now an idle timeout; it used to end every game at the 2-minute mark.
- **Logs.** D2RSVC names Character and GameManagement methods instead of `unknown`. AuthSession,
  Character and GameCreate/GameJoin bodies, and character names, are no longer logged.

## v0.2.0 — 2026-10-09

- **Version check at login.** Every authenticated gateway login asks nx-baas
  `/internal/title-version` with the id_token's `nintendo.ai`/`nintendo.av` (3 s timeout,
  `NX_INTERNAL_URL`/`NX_INTERNAL_KEY`) and logs the verdict as a `VERSION` line. It fails open:
  no answer, a non-200 or a token without `av` means allowed. Nothing is refused yet. The title
  ignores LoginResponse field 4 (disassembly of both builds), so the LoginResponse bytes are
  unchanged. The game's own path is the GameVersion.GameUpdateRequired push (method
  0x01b1b8b2, GameUpdateRequest {1 string, 5 u64}). It is sent after SetGameVersion only when
  `BATTLENET_GAME_UPDATE_PUSH` is set, until a run shows what the title does with it.
- **Game-server transport.** After GameJoin the title dials field 1 on TCP 443 with its own
  OpenSSL and expects the Diablo II game server to speak first; the peer-hosted model was wrong.
  GameJoin now answers `1 = d2gs.battle.net` (`BATTLENET_GAME_HOST`), `3`/`4` = the game id, no
  field 2 or 6. A listener on `:21503` (`BATTLENET_GAME_ADDR`, behind Traefik's `d2gs.battle.net`
  TLS router) speaks the handshake (`AF 00`, logon, flags, `00`, `02`, pongs) and logs every packet
  after it; the in-game stream is the next piece. The title trusts our certificate only through
  the IPS32 patch in `tools/d2r-trust`. The `:21502` probe sink is gone.

## v0.1.0 — 2026-09-24

First tagged release: `ghcr.io/openpak/battlenet` for amd64 and arm64. Carries the
Battle.net web tier, the native D2R gateway (bgs logon, D2R-services session, character
roster with ID/JSON encoding, GameJoin host/port path), the game probe sink on :21502,
and bans through the core's `Identity.GetAccount` at sign-in.


- Bans (website/docs/ban-lookup.md): sign-in (`/login/check_token` and the gateway's
  authenticated Connect) asks the core's `Identity.GetAccount` for the account behind the
  switch link and refuses anything not ACTIVE (banned, deletion pending, deleted, unknown)
  through the existing refusal (`INVALID_TOKEN` / connection closed). A core that cannot answer
  refuses the login. Sessions already open are not re-checked. No new environment variables.

## History before v0.1.0

- Gateway: auth-listener channel map and logon-completion knobs [e43eb56]
- Battle.net web tier and native D2R gateway [8527c68]

