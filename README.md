# Battle.net

OpenPak's Battle.net Server.

| | |
| --- | --- |
| Networks | Nintendo Switch |
| Protocol | Battle.net HTTP, BGS RPC over WebSocket, Diablo II game-server TCP |
| Image | `ghcr.io/openpak/battlenet` |
| Licence | AGPL-3.0-only |

## Titles

| Game | Network | Title ID | Module |
| --- | --- | --- | --- |
| [Diablo II: Resurrected](https://openpak.org/titles#t-109) | Nintendo Switch | `0100726014352000` | [D2R protocol](docs/d2r-protocol.md) |

[Manual equipment exchanges](docs/d2r-protocol.md#manual-equipment-exchanges-in-v018267)
can save one displaced item on the cursor when the backpack has no room.
Quick transfers still need space for all displaced items.

[Mounted Imps](docs/d2r-protocol.md#mounted-movement-in-v018268)
follow the Siege Beast’s path and movement timing while retaining
their own attacks.

[Close pursuit](docs/d2r-protocol.md#close-pursuit-in-v018269)
checks for a short path to a reachable melee position when a pack
blocks the usual approach.

[Quest rewards](docs/d2r-protocol.md#quest-item-services-in-v01812)
can return held gear to a free backpack slot. Gear already in the
backpack can reuse part of its original space.

[Pack movement](docs/d2r-protocol.md#pack-movement-in-v018271)
staggered across frames lets each viewer see the front of a line
start moving before the followers enter its space.

[Slow monster walks](docs/d2r-protocol.md#slow-monster-walks-in-v018272)
keep their position checks even when each step needs a new animation.

[Party invitations](docs/d2r-protocol.md#party-invitations-in-v018273)
expire when the recipient joins a party or the inviter leaves it.
A late cancellation keeps the new party intact. When only one member
remains, the party ends and that player can accept a new invitation.

[Player departures](docs/d2r-protocol.md#player-departures-in-v018275)
follow any queued appearance for the same viewer during a load or stash save.

[Live character updates](docs/d2r-protocol.md#live-character-updates-in-v018276)
keep the most recent life, mana and stamina values during saves.
A regular character stays at zero life until the return to town.

[Player animation rates](docs/d2r-protocol.md#player-animation-rates-in-v018277)
track chill and aura changes for the owner and nearby players, including
the return to normal speed when the effect ends.

## Networks

| Network | Reached through |
| --- | --- |
| Nintendo Switch | TLS terminated upstream (Traefik) for `geo.battle.net`, `telemetry-in.battle.net`, `account.battle.net` and `d2gs.battle.net`; the gateway is `us.actual.battle.net:1119` |

## What it serves

| Listener | What | Port |
| --- | --- | --- |
| Web tier | Host-routed HTTP: `geo.battle.net` region answer, `telemetry-in.battle.net` sink, `account.battle.net` login | TCP 21500 |
| Gateway | `v1.rpc.battle.net` WebSocket RPC logon (including `bgs.protocol.leaderboard.v1.client.LeaderboardService`), and D2R-services at `/OSI/v2/rpc/client` (character roster, Game List, GameCreate/Join/Detail, ConvertCharacter, Ladder seasons & leaderboard metadata, site ping list) | TCP 21501 |
| Game server | Diablo II game server (`d2gs.battle.net`): five-act simulation via clean-room `/d2engine` (when `BATTLENET_D2_DATA_DIR` is mounted) with a social Act I town only when game data is unconfigured, roster/party (`5B`/`4F`/`8B`-`8D`), emote shouts (`3D`->`2C`), Personal Stash & item persistence, bidirectional Town Portals (`51`/`60`/`82`), hireable/revivable Mercenaries (`4E`/`4F`/`81`/`9B`), and Postgres character progression | TCP 21503 |

## Hosted gameplay

Deploy the gateway and engine from the same release. The v0.13.0 join
record carries difficulty-specific quest stages, Hardcore status and earned
resistance rewards. The engine handles corpse recovery, spell costs, quest
interactions, lighting, merchant rates and healing-well resets. Version
0.14.0 adds persistent belt slots, rare item modifiers, merchant equipment,
quest items and passive skill effects. See
[gameplay coverage](docs/d2r-protocol.md#gameplay-coverage) for the packet
layout, current limits and integration tests.

## Run

```sh
go run ./cmd/battlenet
```

| Variable | Effect |
| --- | --- |
| `BATTLENET_HTTP_ADDR` / `BATTLENET_GATEWAY_ADDR` / `BATTLENET_GAME_ADDR` | Listener addresses (`:21500` / `:21501` / `:21503`) |
| `ACCOUNT_GRPC_ADDR`, `ACCOUNT_INTERNAL_KEY` | Account-core connection for identity |
| `BATTLENET_D2_DATA_DIR`, `BATTLENET_D2_ENGINE_BIN` | Optional runtime directory holding operator-supplied D2 tables/blobs for `/d2engine` (Acts I–V DRLG, monsters, combat, skills, loot, warps); zero proprietary assets live in this repository or container image. If overriding the engine path, use the matching release. The gateway requires [PONG version 7](docs/d2r-protocol.md#held-loot-in-v018266). |
| `BATTLENET_D2_STARTING_EQUIPMENT` | Unset gives class kits to new Classic and Expansion heroes, including Hardcore and Ladder. Use `trial` for [one-use PostgreSQL trials](docs/d2r-protocol.md#one-use-starter-equipment-trials-in-v018223). Set `0` to disable kits or `1` for all new heroes on an isolated test server. Existing inventories are unchanged. |
| `BATTLENET_CHARACTER_STORE` | Defaults to `/var/lib/battlenet/characters.json`. Mount the parent directory as private writable persistent storage even with PostgreSQL. Drops require the adjacent `.pending` directory to be writable. Failed final saves also use it for [restart recovery](docs/d2r-protocol.md#restart-recovery-in-v01885). |
| `BATTLENET_D2_SHARED_STASH` | Set to `1` only on an isolated test server with disposable expansion characters. With the variable unset, only expansion heroes with an unexpired database trial can use shared storage. Set to `0` to disable trials as well. See [Ladder rollover](docs/d2r-protocol.md#previous-season-withdrawals-in-v01867). |
| `BATTLENET_D2_SEASON` | Positive Ladder season number, default 1. Characters from other seasons play as non-Ladder. See [gameplay coverage](docs/d2r-protocol.md#gameplay-coverage) for limitations. |
| `BATTLENET_D2_CLUBS_FILE`, `BATTLENET_D2_CLUBS_URL`, `BATTLENET_D2_CLUBS_TOKEN` | Optional file or HTTPS override for PostgreSQL club memberships. Only members can view their club rankings. See [deployment](docs/deploy.md). |

The full list of variables is in [docs/deploy.md](docs/deploy.md).

## Docs

- [protocol.md](docs/protocol.md) — hosts, endpoints and the listener behaviour
- [deploy.md](docs/deploy.md) — ports, env vars, image, build and run
- [d2r-protocol.md](docs/d2r-protocol.md) — what the D2R title expects online: bgs logon flow, D2R-services connection, message layouts

PRDs: openpak/prds (private)

## Licence

AGPL-3.0-only. See [LICENSE](LICENSE).
