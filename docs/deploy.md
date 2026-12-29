# Deploy: battlenet

## Image and build

- Image: `ghcr.io/openpak/battlenet`, built for amd64 and arm64.
- Dockerfile: multi-stage build — `golang:1.26-alpine` builds `/battlenet`
  (`CGO_ENABLED=0`), and `alpine:3.21` with SHA-256-verified Zig 0.17.1 compiles
  the static musl `/d2engine` binary from `engine/` (clean-room MIT `libd2` core
  with zero proprietary assets); runtime `gcr.io/distroless/static`,
  `USER nonroot:nonroot`, `ENTRYPOINT ["/battlenet"]`.
- Deploy the gateway and engine together. Since v0.18.201 the gateway
  requires a four-byte little-endian version 4 in the engine's PONG
  response at startup. A custom `BATTLENET_D2_ENGINE_BIN` with a different
  version fails the handshake. See [unpublished drop recovery](d2r-protocol.md#unpublished-drop-recovery-in-v018201).
- `EXPOSE 21500 21501 21503`.
- Plain HTTP inside the pod network. Traefik terminates the guest's TLS for
  the three hostnames, the same arrangement as the among-us front.
- Release: a `v*.*.*` tag publishes `:<version>`, `:<major>.<minor>` and
  `:latest`. Deployed hosts run podman-auto-update against `:latest`.
- Run locally: `go run ./cmd/battlenet` (the short form is in the README).

## Ports and listeners

| Listener | Env | Default |
| --- | --- | --- |
| Web tier | `BATTLENET_HTTP_ADDR` | `:21500` |
| Gateway | `BATTLENET_GATEWAY_ADDR` | `:21501` |
| Diablo II game server | `BATTLENET_GAME_ADDR` | `:21503` |

## The experiment surface

Every behaviour still being pinned against the client is an env knob:
candidate shapes iterate by restarting the unit, not rebuilding it. The
working configuration and its history are kept in the maintainers' private notes.

| Knob | Effect |
| --- | --- |
| `BATTLENET_HTTP_ADDR` / `BATTLENET_GATEWAY_ADDR` | Listener addresses (`:21500` / `:21501`) |
| `BATTLENET_IDENTITY_STUB` | Resolve every token to one subject — local experiment loop only, never a deployment mode |
| `ACCOUNT_GRPC_ADDR`, `ACCOUNT_INTERNAL_KEY` | Account-core connection for identity |
| `BAAS_JWKS_URL`, `BAAS_JWKS_HOST` | Where BAAS verification keys come from |
| `BATTLENET_TLS_CERT`, `BATTLENET_TLS_KEY` | Terminate gateway TLS in-process (local loop; prod terminates upstream) |
| `BATTLENET_SINK_TRACE` | Hex-dump every gateway frame, both directions |
| `GATEWAY_RELAY` | Pipe one session bidirectionally to the real gateway and log both sides |
| `BATTLENET_CR_MODE=replay` | Replay the captured ConnectResponse verbatim instead of generating fresh |
| `BATTLENET_AUTH_CR_STANDARD` | Answer the authenticated Connect with a standard 0xFE ConnectResponse (probed, not part of the dialect — unset in prod) |
| `BATTLENET_PROCESSTASK_DELAY` | Probe: hold the ProcessTask (D2R login) answer this long (Go duration, e.g. `8s`) |
| `BATTLENET_METHOD12_RESULT` | OnLogonQueueUpdate position value, or `skip` to drop the frame |
| `BATTLENET_AUTH_ACK`, `BATTLENET_AUTH_ACK_REQ` | The bare 0xFE status-OK ack and the request id it addresses (`skip` drops it) |
| `BATTLENET_METHOD13` | OnLogonQueueEnd payload hex (empty = empty message), `skip` drops it |
| `BATTLENET_LOGON_RESULT`, `BATTLENET_LOGON_METHODS` | Push a LogonResult payload on the listed methods (default `4`); unknown methods are dropped silently by the client, so fan-outs are safe |
| `BATTLENET_LOGON_SUCCESS` | Push a generated successful LogonResult, then answer every request by name (`cmd/battlenet/bgs_services.go`, generated from the title's descriptor pool): SessionService.CreateSession gets a session id plus a SessionListener.OnSessionCreated push, GenerateWebCredentials a fresh credential, anything else an empty status-OK; oneway methods are never answered |
| `BATTLENET_QUEUE_END` | Push a position-0 queue update one second after the burst |
| `BATTLENET_METHOD5_HEX` | Method-5 payload (default `088a04`, the captured 522 rejection), `skip` drops it |
| `BATTLENET_METHOD7_ECHO` | Answer the client's method-7 with a 0xFE status-OK |
| `BATTLENET_GATEWAY_HOLD` | Skip the logon_timeout + close; the session stays open |
| `BATTLENET_GAME_ADDR`, `BATTLENET_GAME_HOST` | The Diablo II game-server listener (`:21503`, behind Traefik's TLS router) and the name GameJoin hands the title to dial on 443 (`d2gs.battle.net`; the title trusts it only with `../tools/d2r-trust`) |
| `BATTLENET_D2R_SERVICES_URL` | LoginResponse field 1, the D2R-services WebSocket base the title dials when going online (default `wss://us.actual.battle.net:1119`; served on the gateway listener at `/OSI/v2/rpc/client`) |
| `BATTLENET_LOGIN_RESPONSE_HEX` | Override check_token's LoginResponse (protobuf_response) with these bytes |
| `BATTLENET_CHECK_TOKEN_RESULT` | check_token `result` as a raw JSON value (default `0`; the D2 layer reads it as a number) |
| `NX_INTERNAL_URL`, `NX_INTERNAL_KEY` | nx-baas internal API (default `http://openpak-nx-baas:20070`) asked `/internal/title-version` at every gateway login; the verdict is logged as `VERSION ...`, and any failure means allowed |
| `BATTLENET_GAME_UPDATE_PUSH` | Probe: after SetGameVersion, push GameVersion.GameUpdateRequired to a player whose login was outdated (off by default; what the title shows is untested, see `d2r-protocol.md`) |
| `BATTLENET_CHECK_TOKEN_TEMPLATE` | Full check_token JSON template with `${UID}`, overriding the built-in shape |
| `BATTLENET_D2_DATA_DIR`, `BATTLENET_D2_ENGINE_BIN` | Optional runtime data pack directory (`excel/*.txt`, `strings/*.tbl`, `blobs/{ds1_blob.bin,dt1_blob.bin,PresetObjectTable.bin}`) and engine binary path (defaults to `/d2engine`). When set, every D2R game runs the five-act clean-room engine (DRLG room generation, monsters, combat, skills, warps, item drops, XP and progression) translated to D2R Switch v1.0.34.0 wire packets; when unset, the service runs its built-in social Act I town world. With a configured pack, startup failure rejects game creation and the next game creation retries the engine. A process exit or 15-second I/O timeout closes its game connections. A new game uses the last successful character save. Zero proprietary game files are committed to this repository or baked into the container image |
| `BATTLENET_D2_STARTING_EQUIPMENT` | Unset gives class kits to new Classic and Expansion heroes, including Hardcore and Ladder. Use `trial` for [one-use PostgreSQL trials](d2r-protocol.md#one-use-starter-equipment-trials-in-v018223). Set `0` to disable kits or `1` for all new heroes on an isolated test server. Existing inventories are unchanged. |
| `BATTLENET_D2_SHARED_STASH` | Set to `1` only on an isolated test server with disposable expansion characters. This enables both item tabs and shared gold. Startup adds the `gold` JSONB column to `d2r_shared_stash` with a default of `[0,0,0]`. Upgrade the server and engine together. With the variable unset, only expansion heroes with an unexpired database trial can use shared storage. Set to `0` to disable trials as well. See [Ladder rollover](d2r-protocol.md#previous-season-withdrawals-in-v01867). |
| `BATTLENET_D2_SEASON` | Positive ladder season number (default 1). Existing unversioned ladder characters belong to season 1. Use the same value across instances. Drain active games before changing the number. Advance by one to expose the outgoing shared tabs for withdrawals. Skipping a number also skips that recovery window. Back up the character and stash tables together. The new season controls rankings, game admission and Ladder recipes. Older heroes retain their original season and play as non-Ladder. Reusing an earlier season number reactivates that cohort. |
| `BATTLENET_D2_CLUBS_URL`, `BATTLENET_D2_CLUBS_TOKEN` | Optional operator-managed HTTPS membership endpoint. GET returns the same JSON as the file below. The URL takes precedence. Set the optional bearer token via a secret. Requests time out after three seconds. Redirects, invalid responses and payloads over 4 MiB return empty rankings. |
| `BATTLENET_D2_CLUBS_FILE` | Optional mounted JSON object mapping decimal club IDs to arrays of Battle.net account subjects as strings, e.g. `{"42":["1001","1002"]}`. Replace atomically. The server reads it on each club query. Missing, invalid or unknown clubs return no entries. |
| `BATTLENET_DATABASE_URL` | Postgres (pool of 3) holding D2R characters (including persisted stats, level, XP, gold, progression, quests and waypoints), the Battle.net-subject to BAAS-user-id map and the rewards session clock. Unset only for local runs (`BATTLENET_ALLOW_FILE_STORE=1`). The service waits up to a minute for Postgres at boot and exits if it is unreachable |
| `REWARDS_EVENTS_URL`, `REWARDS_EVENTS_KEY` | Rewards events (unset = off). Emits `game_sessions.diablo-ii-resurrected` (3 unbroken minutes seated with another player), `d2r_party_sessions` (forming an active in-game party), `d2r_bosses_slain` (Act bosses defeated online), `d2r_levels_gained` (online character level-ups), and `d2r_acts_cleared` (Acts completed online). Identity is the Switch BAAS user id proven at check_token |

## Club rankings

The server checks the authenticated viewer on every request. With neither
override configured, PostgreSQL supplies memberships from `d2r_club_members`.
Startup creates the table and leaves it empty until an operator provisions
members. Use confirmed Battle.net account subjects and the unsigned decimal
club ID. For example, to grant and later revoke one membership, run the
appropriate statement separately.

```sql
INSERT INTO d2r_club_members (club_id, subject) VALUES (42, '1001')
ON CONFLICT DO NOTHING;

DELETE FROM d2r_club_members WHERE club_id = 42 AND subject = '1001';
```

The next request sees committed changes. Account erasure removes all local
memberships for the linked subjects. Maintain external lists separately.
HTTPS overrides the file, which overrides PostgreSQL. A failed lookup at
the selected source returns an empty page. File-only deployments need a
membership file or HTTPS source to show club rankings.

## Character persistence

In v0.18.55, PostgreSQL checkpoints update a single `d2r_characters` row
by ID and subject. A missing row fails the checkpoint. Character creation
inserts the row and advances `d2r_char_state.next_id` in one transaction.
Deletion also matches both ID and subject. Initial JSON import records
its completion in the import transaction and preserves existing rows.
A conflicting ID fails the import. Resolve conflicting data before retrying.
The local file store still replaces the complete JSON document.
No schema or environment changes are required.

## Account erasure

`DELETE /internal/accounts/{account_id}/data` on `BATTLENET_ERASE_ADDR` (default `:21502`, reach it as
`http://openpak-battlenet:21502` on the container network; never publish it). Header
`Authorization: Bearer <ACCOUNT_ERASE_KEY>`; with the key unset the endpoint answers 503. Needs the same
`ACCOUNT_GRPC_ADDR` / `ACCOUNT_INTERNAL_KEY` as check_token, to list the account's switch and battlenet links.
Answer: `{"service":"battlenet","rows":N}`.

Erased: the account's D2R characters, shared tabs, club memberships, its `baas_map` rows, and any live seat or pending join. Kept: nothing
that identifies the account; the `session_state` clock and `d2r_char_state` counter carry no player rows
(clock keys are per live game and drop out on the next tick). Games are not user content, so none are kept.
The website finaliser step is called `battlenet`.

## Process termination

Use v0.9.4 or newer. Version v0.9.3 exits immediately after starting the listeners.

Send `SIGTERM` or `SIGINT` and allow at least ten seconds before forcing a stop.
Allow active requests up to six seconds to finish. Long-lived connections can close at the deadline.
Check the service logs before retrying interrupted writes.
