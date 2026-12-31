# D2R online protocol — what the title expects

> **Current Switch client: Harbor**, at
> `~/REPOS/Openpak/emulators/harbor`. Harbor is an independent
> OpenPak project based on Eden. Citron, Ryujinx (desktop and Android), and
> the former OpenPak Eden checkouts have been removed. References to those
> forks below record historical evidence only: do not run their commands,
> reinstall them, or select them for current work. Use Harbor's README and
> current handoff for builds and testing; old results do not establish Harbor parity.

Facts recovered from the Diablo II: Resurrected (Switch, 1.0.34.0) binary and
from our own gateway logs, recorded per the clean-room policy: field numbers,
wire types, flow. Addresses are text VAs in the decompressed NSO; the working
wire types, flow documented from protocol traffic (
the NSO does carry RELA relocations, so vtables resolve exactly).

## Sources

| Fact family | Source |
|---|---|
| bgs services, hashes, method ids, message fields | Descriptor pool embedded in the binary (FULL runtime); service name from option extension 90000 field 1, method id from the method option. Generated into `cmd/battlenet/bgs_services.go`. |
| classic.protocol.v1.d2r_connection message layouts | LITE parse functions (jump-table dispatch), tied to type names by class block order and vtable use; cross-checked against captured LoginRequest bytes. |
| Online flow | Login task callbacks, state machine, connect step, URL builder, AuthSession builder, and result checks. |
| Wire behaviour | Dev-server gateway logs, 2026-09-18. |

## bgs layer (the `*.actual.battle.net:1119` gateway)

- RPC header field 11 (fixed32) is the target service hash: FNV-1a of the
  service's original `bnet.protocol.*` name. Every server push captured from
  Blizzard went to `AuthenticationClient` (0x71240e35).
- Post-logon sequence, as sent by the title on 2026-09-18:
  AuthenticationServer.GenerateWebCredentials (8), SessionService.CreateSession
  (1), GenerateWebCredentials again, GameUtilities.ProcessTask (1),
  Presence.BatchSubscribe (8), ChannelMembership.Subscribe (1) ×2,
  Resources.GetContentHandle (1), Account.GetAccountState (30),
  Presence.BatchSubscribe.
- Header field 5 is the payload size on every frame, pushes and responses
  alike (the captured "timeouts" 13/0/3 and the ConnectResponse's 168 are
  exactly the payload lengths); a frame without it is read with an empty
  body.
- CreateSession (SessionService 0x1e688c05) must be answered with
  CreateSessionResponse {1: session_id} and followed by the push
  SessionListener.OnSessionCreated (0x7fe36b32, method 1)
  {1: identity, 2: reason, 3: session_id, 4: session_key}; without the push
  the post-logon sequence never starts. The handler (CSessionHandler
  0xcf98f8 → 0x1ca438; parser 0xee8b84) with reason 0 stores **field 5
  (client_id)** as the session id — not field 3 — sets OnlineStatus 4 and
  clears the pending flag; non-zero reason → OnlineStatus 5. That id then
  rides as bgs header client_id (13) on ProcessTask and DestroySession.
- A 0xFE response is matched by 0xf564c4 on service_id 254 + token alone,
  per connection (no is_response/object_id/method check). Pushes resolve
  the service by header field 11 and the method by field 2.
- ContentHandle (GetContentHandle's response) has required fields; an empty
  body does not parse.
- AccountService.GetAccountState (method 30, service 0x62da0891) must be
  answered with a populated GetAccountStateResponse {1: AccountState, 2:
  AccountFieldTags} (layouts from the embedded `account_service.proto` /
  `account_types.proto` descriptors): AccountState {1: AccountLevelInfo
  {5: country, 6: preferred_region, 8: battle_tag}, 5: GameLevelInfo
  {8: name, 9: fixed32 program}, 7: GameAccountList {3: region, 4:
  GameAccountHandle {1: fixed32 id, 2: fixed32 program, 3: region}}}, tags
  marking each section present. An empty body parses but the D2R layer logs
  "Failed to retrieve account level session due to reason 4" and never
  starts the game-server stage.
- DestroySession's only sender is the Login state's stop (0x2073fc →
  0x1ca838). It fired 15 s after every logon because the Login state timed
  out (see below), carrying an empty id because our OnSessionCreated push
  had header 5 = 0.

## D2R login (inside GameUtilities.ProcessTask)

ProcessTaskRequest attributes (bgs.protocol.v2.Attribute {1 name, 2 Variant
{4 string, 5 blob}}): `server_instance` = "Release", `client_request` =
"classic.protocol.v1.d2r_connection.LoginRequest", `protobuf_request` =
LoginRequest bytes. The answer is ProcessTaskResponse {1: result attributes}
with `client_response` = "classic.protocol.v1.d2r_connection.LoginResponse"
and `protobuf_response` = the raw LoginResponse bytes, **both as
Variant.string_value (4)**: the callback (0x203d64) reads only that member,
so a blob_value arrives as "" and parses as an empty LoginResponse. A
missing or mismatched client_response fails the logon at once ("Failed to
authenticate"). This is the only place LoginResponse is read — the HTTPS
check_token call belongs to the web/NSA login (0x1eec9c), not to it.

| Message | Fields |
|---|---|
| LoginRequest | 1 rep string, 2 u32 program fourcc ('OSI'), 3 string client version, 4 u32 platform fourcc ('Swch') |
| LoginResponse | 1 string **D2R-services base URL**, 2 string **session token**, 3 bool, 4 GameUpdateRequest {1 string, 5 u64} — only 1 and 2 are read |

## D2R-services connection (going online)

- The online flow runs as NetworkStateObjects (A, B = bgs online, Login,
  Connect), each failed with error 666 if still running after 15 s (driver
  0x1c4224). Login (enter 0x207360 sends LoginRequest; update 0x207490)
  succeeds once LoginResponse fields 1 and 2 are stored; its stop sends
  DestroySession. Connect (enter 0x207b30 → dial 0x204324; update 0x207c7c)
  must see the D2R connection authenticated within 15 s.
- Dial gate 0x204324: OnlineStatus == 4 (bgs logon state 5 = OnLogonComplete
  succeeded, and CreateSession returned status 0), both LoginResponse strings
  non-empty, and the session back-pointer set.
- URL: field 1 with any `v1/rpc/client` removed, `/` ensured, then
  `OSI/v2/rpc/client` appended. Scheme `ws:` is plain (default port 8080),
  anything else TLS (default port 443); the host is the third `/`-separated
  part. `wss://us.actual.battle.net:1119` → `…:1119/OSI/v2/rpc/client`.
- Transport: bgs-sdk `WebsocketRpcClient` (connect at 0x17eb77c).
- First call: D2rServicesConnection.AuthSession — D2rServicesConnection is an
  RPC service (stub 0x16de3e4: AuthSession, SessionUpdate, SessionDestroyed,
  CookieUpdate, ServerPing), not a message. The request carries field 1 =
  LoginResponse field 2 (the token).
- Success needs only RPC status 0 on the AuthSession response; non-zero →
  "Failed to authenticate session with D2R services", no connection →
  "Failed to start session with D2R-Services [Connection Failed]".

| Message | Fields |
|---|---|
| AuthSessionRequest | 1 string token, 2 SessionInfo, 3 u32 ('OSI'), 4 bytes, 5 bytes, 6 u32 (0x30100), 7 u32 ('Swch'), 8 bool, 9 rep string, 10 string |
| AuthSessionResponse | 1 rep string, 3 bytes, 4 varint, 5 varint, 6 varint, 7 OnlineStats, 8 varint, 9 bytes, 10 varint |
| SessionInfo | 1 string, 2 u32, 3 u32, 4 u32 ('Swch'), 5 bytes, 6 AuroraAccountInfo, 7 varint, 8 varint |
| AuroraAccountInfo | 1–4 u64 (1 = 0x0100000000000000, 2–4 account/game-account id words) |
| SessionUpdateRequest | 1 string, 2 AuthSessionResponse |
| OnlineStats | 1–3 varint |
| OfflineCookie / OfflineCookies / CookieUpdateRequest | {1 bytes, 2 string, 3 string, 4 varint} / {5 rep OfflineCookie} / {1 OfflineCookie} |
| SessionDestroyedRequest, ClientPing, ServerPingRequest, ServerPingResponse | {1 varint} |
| classic.protocol.Header | 1 service hash, 2 method hash, 3 request token, 4 client check value, 5 payload size, 6 status (u64, 0 = OK), 9 is_response, 12 trace label (unread) |

Framing and RPC (decoded from the send path 0x17ff050, receive path
0x17fb93c, response match 0x17fc908/0x17fcd80, all high confidence):

- Binary WebSocket messages, one RPC each: `[u16 BE header length]
  [Header][payload]`; the payload is parsed with exactly Header.5 bytes.
- A response is matched on field 3, and its parser is chosen by fields 1+2 —
  so a response echoes 1, 2 and 3, sets 9 = 1 and 5 = body length; status
  omitted means 0. Field 9 = 0 marks a server-initiated request (dispatched
  on 1+2; checked against the client's field 4 when
  `Rpc.WebSocket.UseCheckValue` is on).
- AuthSession: service 0xeeb6ab22, method 0xed028f6e. Success needs status
  0; the client then reads AuthSessionResponse field 9 (string) and field 10
  (u32) into its "session started" event. Empty-token response bytes:
  `0012 08a2d6daf50e 10ee9e8ae80e 1801 2800 4801`.
- Next the client calls GameVersion.SetGameVersion (method 0xd48de460,
  SetGameVersionRequest {1 string}, response classic.protocol.Empty; a
  failure is only logged). SessionUpdate, SessionDestroyed, CookieUpdate and
  ServerPing on D2rServicesConnection are server pushes, as are
  GameVersion's GameUpdateRequired/GameUpdateCanceled.
- Upgrade: most likely no Sec-WebSocket-Protocol from the client (the option
  feeding it is left empty); no extensions should be accepted.

Earlier names corrected by this decode: the layout once called
AuroraAccountInfo is AuthSessionResponse; the parser at 0x16d917c is
SessionUpdateRequest; the {1 string, 5 varint} parser at 0x17155d0 is
game_version.GameUpdateRequest.

## Full RPC surface (static map, 2026-09-20)

Recovered from the Switch 1.0.34.0 binary after the /tmp toolkit was lost
to a reboot: re-extracted with hactool from the surviving program NCA
(ExeFS `main` + NSO0 LZ4 segments, byte-identical to the previous dump),
then enumerated all 167 callers of the method-register function
(`bl 0x1693770`). Each service has one init that stores its hash
(`str w8,[x0,#8]` for classic services, `str w8,[x0]` for external ones)
and registers (service, method, name) descriptors — classic layout
`stp w8,wR,[sp,#0x30]` (method in w9, sometimes w10), external layout
`stp w8,w9,[sp]` with the service reloaded (`ldr w25,[x19]`). Method names
are corroborated by bare Ro strings and inline ASCII tails. Scripts live in
`~/d2r-work/` (`analyze.py`, `sigscan.py`, `enum_methods.py`,
`blockdump.py`, `constscan.py`, `resolve_names.py`, `methods.txt`);
the Ghidra headless full analysis runs from `~/d2r-work/ghidra_proj/`.

| Service | Hash | Method | Hash |
|---|---|---|---|
| D2rServicesConnection (init 0x16de3e4) | 0xeeb6ab22 | AuthSession | 0xed028f6e |
| | | SessionUpdate | 0x6e824a4f |
| | | SessionDestroyed | 0xf0652897 |
| | | CookieUpdate | 0x4ae685fd |
| | | ClientPing | 0xf1127ff6 |
| | | ServerPing | 0x0644b9e5 |
| GameVersion | 0x3d930f0e | SetGameVersion | 0xd48de460 |
| | | GameUpdateRequired (push) | 0x01b1b8b2 |
| | | GameUpdateCanceled (push) | 0xaa1a02d0 |
| Character (init 0x16c31d4) | 0x607fd196 | CreateCharacter | 0x043afeb5 |
| | | DeleteCharacter | 0xa1d52098 |
| | | ReadCharacterList | 0x47821811 |
| | | UseCharacter | 0x6a706ac6 |
| GameManagement (init 0x16fea74) | 0x110f2741 | GameCreate | 0x930fbb99 |
| | | GameJoin | 0xa5cc1951 |
| | | GameList | 0xa5ea9f6d |
| | | GameDetail | 0xb5cd1354 |
| | | GameCreateCancel | 0x38274117 |
| | | GameCreateQueueTime | 0x5f2ddb05 |
| | | GameGetSitePingList | 0xbb6dcaa4 |
| Lobby (init 0x1730a64) | 0x7af1afbf | CreateLobby | 0x346da52d |
| | | DisbandLobby | 0xb45831a2 |
| | | LeaveLobby | 0xe5b584b2 |
| | | KickFromLobby | 0x7203f2bb |
| | | PromoteToLeader | 0x72c4d55f |
| | | InviteToLobby | 0x2e8b08b7 |
| | | NewInvite | 0xb94690de |
| | | LobbyUpdate | 0x031762f8 |
| | | LobbyKicked | 0x5f1c4880 |
| | | SetLobbyMeta | 0xc4ebdab0 |
| | | SetSelfMeta | 0x01e0592e |
| | | SendChatMessage | 0x09733c0c |
| | | ChatMessageRecv | 0x9ac3f052 |

Confirmed along the way: ServerPing really is 0x0644b9e5 (bare
`ServerPing` string referenced at 0x16e0038, inside that method's block),
so 0xf1127ff6 is ClientPing — the pushed ServerPing already deployed in
`d2r_services.go` names the right method. There is no JoinLobby: joining
is GameManagement.GameJoin. The UI `bl 0x92872c` dispatcher hashes command
names with FNV-1a64 (offset basis 0xcbf29ce484222325, prime
0x100000001b3 — both visible as immediates) for the UI CommandDefinition
map (`Could not find ExecuteCommandCallback: Online`); it is NOT the RPC
layer (FNV of names matches no wire hash).

Still open: ConvertCharacter's hash, GameManagement 0xa605d1e4's name,
AcceptLobbyInvite/RejectLobbyInvite hashes, Stats/Network/IGR
method hashes. None is on the solo create/join path; the Ghidra project
will settle them.

## Gateway TLS on hardware (static, 2026-09-30)

The bgs gateway (`*.actual.battle.net:1119`, 443 as the retry port) is opened by the bgs-sdk
SSL transport over `nn::ssl`, not a private OpenSSL: connect routine text 0x3856c, TLS block
0x391d8, sequence `Context::Create(Auto)` -> `Connection::Create` -> `SetSocketDescriptor` ->
`SetHostName` -> `SetIoMode(NonBlocking)` -> `SetSessionCacheMode(SessionTicket)` and nothing
else -- no `SetVerifyOption`, no `SkipDefaultVerify`, no `ImportServerPki` (the emulator log for
`eu.actual.battle.net` shows exactly that pair of calls, while geo/telemetry/account set all
three). Verification is therefore nn::ssl's default (PeerCa|HostName) against the console's
built-in store, where the NRO puts the OpenPak CA (slot 1033). The 32 KB pin JSON at ro
0x253509 (gateways, `*.bgs.battle.net`, 141 root SPKI pins) is parsed at init but its
`ImportServerPki` loop (0xfaaab4) runs zero times in a login and no server chain is ever fetched:
the pins do not gate the gateway. `nn::nsd::Resolve` (0x38828) runs on the FQDN before the dial.
Full trace: `private scratch`.

## The blocker is in the emulator, not the gateway (2026-09-20 night)

The Login-never-succeeds model is **wrong**. The 2026-09-20 15:58 UTC run
(Ryujinx log `..._2026-09-20_16-58-22.log`, gateway session
`10.89.2.14:51974`) lines up exactly:

| emu time | wall (UTC) | event |
|---|---|---|
| 33.60 | 15:59:07.8 | bgs dial `eu.actual:1119`, poll → writable → TLS |
| 33.74 | 15:59:07.9 | ProcessTask answered (149-byte body) |
| 35.22 | 15:59:09.4 | **`us.actual:1119` dialled, fd 8, EINPROGRESS, SO_ERROR 0** |
| 48.95 | 15:59:23.2 | DestroySession (= ProcessTask +15.2 s) |
| 50.09 | 15:59:24.3 | `[D2BackendServices]: error: 666` |

The dial only happens if the dial gate passed, so Login **does** succeed and
stores both LoginResponse strings. What times out is Connect: the socket is
opened and then never driven — no poll, no `ssl::CreateContext`, no
ClientHello (matching the pcap).

Why it is never driven: the D2R-services transport is **`nn::websocket`**
(the Nintendo SDK library, not bgs-sdk's own TCP path that `eu.actual` uses).
Its worker thread is one `select()` loop:

- wakeup eventfd created at text 0x1060fe4 (`nn::socket::EventFd(0, 4)`),
  stored in the global 0x1ea97e8; 22 `EventFdWrite` call sites kick it.
- worker loop 0x106475c: FD_SET(wakeupfd) into readfds, add each connection
  whose "already queued" flag (conn+0x23c) is clear and whose state
  (conn+0x14) is in [3,8], then **`nn::socket::Select` at 0x1064cf8 with a
  1 s timeval** (the constant pair at 0x1b3d800 is {1,0}).
- 0x1064cfc–0x1064d34: only if `FD_ISSET(wakeupfd, readfds)` does it call
  `nn::socket::EventFdRead` — the **only** drain of that fd in the binary.

Ryujinx's `EventFileDescriptorPollManager.Select` is an unimplemented stub
that returns `EOPNOTSUPP` without waiting and without ever setting
`OutputEvents`. So:

1. the wakeup fd is never reported readable → never drained → the worker
   never learns it was woken;
2. a select whose set is *only* the wakeup fd (every round in which the one
   connection is already queued) returns **instantly** instead of sleeping
   1 s, so the worker free-runs.

The signature in the log is unmistakable: **1,050,789 `Write IPC fd=0`
(eventfd) IPCs in ~62 s (~18 k/s), zero `Poll with eventfd`, zero deferred
polls**, starting at the exact instant the `us.actual` socket is created and
stopping when it is disposed. Ryujinx's Bsd service has one server thread, so
that storm also starves every other socket IPC — which is why nothing else
ever touches fd 8.

The fork's existing deferred-poll machinery (`PollDeferRequested`,
`PollInputSnapshot`, `CompleteReadyDeferredPolls`) fixes exactly this class of
bug, but it lives only in `IClient.Poll`. `IClient.Select` has none of it, and
`nn::websocket` uses select. A blocking eventfd select cannot simply be added:
the `EventFdWrite` that would make it ready is an IPC on the same single Bsd
thread, so it would deadlock — the fix has to defer, as Poll does.

Gateway-side nothing is wrong on this path: LogonResult, CreateSession,
ProcessTask (149 bytes) and GetAccountState (109 bytes) are all answered and
accepted.

## Why the D2R-services TLS never completed (2026-09-20 night)

The title puts every other connection through **`nn::ssl`** — geo, telemetry,
account and the bgs gateway all log `ssl::CreateContext` + `SetHostName`, and
OpenPak injects its CA there (`[OpenPak] Supplying the configured CA through
system certificate 1033`), so they all verify.

The D2R-services websocket does **not**: there is no `ssl::CreateContext` for
`us.actual:1119` in any run. bgs-sdk carries **its own OpenSSL** with its own
embedded CA list (`BEGIN CERTIFICATE` ×15 in .rodata, full X509 verify
machinery, `ERROR_NETWORK_MODULE_OPENSSL_X509_*` strings) and does that
handshake in-guest. A certificate signed by `O=OpenPak, CN=OpenPak Network CA`
cannot validate against it, and there is no way to add to that bundle without
patching the title.

Observed exactly, with the Bsd packet tap kept alive past the first frame:

    48.263  BsdTap TX PROD_HOST:1119 (293 bytes)  16030101200100011C0303…  ClientHello
    48.303  BsdTap RX PROD_HOST:1119 (1550 bytes) 160303007A02000076…      ServerHello+Cert+SKE+Done
    48.303→ select r=[0e,7] e=[7] -> ready=0, parked every 100 ms, forever

The client consumes the server's complete flight, never sends
ClientKeyExchange, and never sends an alert — it simply stops. Connect then
times out at +15 s with error 666.

**The fix is ours to make, because we hand the client the URL.** LoginResponse
field 1 selects the scheme, and the URL builder (0x162785c) treats `ws:` as
plain and anything else as TLS. Serving the D2R-services connection over
`ws://` removes the certificate from the path entirely:

- `BATTLENET_D2R_SERVICES_URL=ws://us.actual.battle.net:1119`
- Traefik gains `battlenet-gateway-plain`, a TCP router on the same `gateway`
  entrypoint with `HostSNI(*)` and **no** `tls` block, so it matches only
  non-TLS connections and cannot shadow the SNI router. Both point at the same
  plaintext backend `openpak-battlenet:21501` — the one Traefik already
  forwards to after terminating TLS.
- Port 1119 is reused deliberately: it is the only port already open in the
  host firewall (21081 is not), so no new exposure.

Verified: `HTTP/1.1 101 Web Socket Protocol Handshake` on plain
`http://PROD_HOST:1119/OSI/v2/rpc/client`, and TLS on 1119 still
terminates for the bgs logon.

## First live D2R-services session (2026-09-20 17:22 UTC)

With `ws://`, the connection the project had never reached came up and stayed
up. Gateway log, in order:

    D2rServicesConnection.AuthSession        answered (36-byte body)
    pushed SessionUpdate, CookieUpdate, ServerPing
    GameVersion.SetGameVersion               answered
    unknown 0x44432e9b / 0x7d47c51f          answered (empty)
    D2rServicesConnection.SessionUpdate      client answered our push
    D2rServicesConnection.ServerPing         client answered our push
    unknown 0xeeb6ab22 / 0xa2f2c246          answered (empty)
    GameManagement.GameGetSitePingList       answered EMPTY  <- needs a real body
    Character.ReadCharacterList              answered EMPTY  <- needs a real body
    D2rServicesConnection.CookieUpdate       answered
    ... then a 3 s heartbeat on 0x0b62a8a1 / 0x4b1c3b85, indefinitely

No error 666, no DestroySession, no reconnect: the session holds. The frontier
moved from "the connection never opens" to "the connection is open and every
response body is empty".

Next decodes, in the order the client asks for them:

1. `ReadCharacterListResponse` (Character 0x607fd196 / 0x47821811) — the
   character list; the request body starts `08 0...`.
2. `GameGetSitePingListResponse` (GameManagement 0x110f2741 / 0xbb6dcaa4).
3. The three unnamed hashes. 0x44432e9b has a service init at text 0x1749454
   and 0x7d47c51f is referenced at 0x1687eb8 / 0x168ed24 / 0x17496c4;
   0x0b62a8a1 and 0x4b1c3b85 are not built as MOVZ/MOVK immediates, so they
   come from .rodata — chase them through the register tables, not a constant
   scan.

## Character select and game creation, from live traffic (2026-09-20 19:1x UTC)

With the roster answered, the title walks all the way to game creation. Every
layout below is read off bytes the client actually sent, not inferred.

| RPC | service/method | request bytes | layout |
|---|---|---|---|
| Character.ConvertCharacter | 0x607fd196 / 0xb0a7dad2 | `08 01` | {1 varint character id} |
| GameManagement.GameCreate | 0x110f2741 / 0x930fbb99 | `12 0e "game1628292938" 1a 0e "Game1628292938" 32 00 48 ff01 50 04 58 80…` | {2 string key (lowercased name), 3 string display name, 6 string password (empty), 9 varint 255, 10 varint 4, 11 varint} |
| GameManagement.GameJoin | 0x110f2741 / 0xa5cc1951 | `08 01 12 0e "game…" 1a 0e "Game…" 22 00 28 00 30 00 38 00 40 …` | {1 varint character id, 2 string key, 3 string display name, 4 string password, 5-8 varint} |
| GameManagement.GameDetail | 0x110f2741 / 0xb5cd1354 | `0a 0e "Game1628292938"` | {1 string display name} |

`ConvertCharacter` also confirms the hash the static pass left open:
**0xb0a7dad2**, and its field 1 is the character id we handed out in
`CreateCharacterResponse`.

Sequence on "create private game": GameCreate once, GameJoin once, then
**GameDetail every 3 s forever**. All three are answered with an empty body
today, so the client sits on "creating game" waiting for a game that never
becomes ready. `UseCharacter` (0x6a706ac6) is never called — the title goes
from the roster straight to game creation.

The frontier is no longer the RPC layer. GameDetail has to describe a game
that exists, and a game the client can actually enter means a D2 game server
speaking the in-game protocol — a far bigger piece than any response body
decoded so far. Nothing in this repo serves it yet.

### Character creation and roster metadata consumer (2026-09-21)

The character path is now traced beyond the protobuf parsers and into the
runtime character builder. The wire layouts actually consumed are:

| Message | Fields actually consumed |
|---|---|
| CreateCharacterRequest | 1 name string, 2 class uint32, 3 flags uint32 |
| CreateCharacterResponse | **1 character ID uint64 only**; the generated parser ignores an extra field 2 |
| ReadCharacterListResponse | 1 uint32, 2 repeated CharacterSummary |
| CharacterSummary | **1 character ID uint64, 2 name bytes, 3 character-data UTF-8 string** |

The current server has two material encoding errors: it puts `Level` in
CharacterSummary field 1, although that field becomes the character ID, and
it leaves field 3 empty. The first character masked the ID error because both
its ID and level happened to be 1. Multiple fresh characters would all be
advertised with ID 1. The empty field 3 explains the malformed class, level,
progress text and appearance.

The complete client flow is:

1. NetworkState type 5 reads name at creation-object `+0x48`, class at
   `+0x160`, and flags at `+0x164`, then sends CreateCharacter. Its success
   callback stores response field 1 at result `+0x28` and completes.
2. `OnReadCharacterListSuccess` at `0x1ce27c` copies each CharacterSummary
   into an intermediate record without interpreting it: ID, name, and the
   field-3 data string are all preserved.
3. The type-4 list callback at `0x1cbb50` clones those values into a
   `0x540`-byte roster record: ID at `+0`, name at `+0x8`, and data string at
   `+0x120`.
4. The runtime builder at `0x6a5f08` receives those three values. If the data
   string is shorter than 51 bytes, it treats it as the legacy binary D2
   statstring and reads fixed offsets through byte 30. An empty string
   therefore selects the wrong decoder and yields meaningless defaults.
5. At 51 bytes or longer, field 3 is parsed as JSON. Recognized keys are
   `version`, `appearance`, `class`, `level`, `charflags`, `acts`, `guildTag`,
   `equipment`, and `questRecords`. The basic visible values map directly:
   JSON `class` -> runtime byte `+0x120`, `level` -> `+0x121`, `charflags` ->
   uint16 `+0x122`, and `appearance` -> the byte array beginning at `+0x110`.

A minimal fresh-character metadata body such as
`{"version":0,"appearance":[],"class":4,"level":1,"charflags":0}` is long
enough to select the JSON path and supplies the fields currently rendered
incorrectly. An empty `appearance` is filled with the client's `0xff`
defaults, after which the class-specific appearance builder runs. This needs
a live render check before adding optional act/equipment/progression data.

### Duplicate character labels in v0.18.225

In a Switch 1.0.35.0 client trial with three same-name Barbarians
and a Sorceress, selecting the newest Barbarian moved all three
above the Sorceress. Play returned to the oldest Barbarian even
though the newest had the highest saved rank.

Before ranking the list, label later case-insensitive duplicates
on the response copy with a numeric suffix starting at -2. Skip
labels matching any real name on the account or an earlier label.
Trim the base at UTF-8 boundaries to fit the 15-byte display budget.
Only CharacterSummary field 2 changes. Game entry, checkpoints,
conversion and deletion still use the original ID. The stored and
in-game names stay intact. Labels can change with roster membership.
TestDuplicateHeroLabels covers collisions, multibyte names, rank
changes, account separation and reload.

### Character list order in v0.18.224

ReadCharacterList returns playable characters first, most recently
created or used first. Fallen Hardcore characters remain visible at
the end. Only the response copy is sorted. Characters with no saved
`roster_rank` retain their relative order within each group.

Creation stores the next account-local rank with the new character.
UseCharacter looks up field 1 by account and ID and persists the
preference immediately. A failed write restores the previous order.
The Switch client can skip this call. After a successful world join,
the command worker updates the in-memory rank before taking any
commands. The next checkpoint saves it with the character. The join
still requires an explicit owned ID, even for identical display names.

TestRosterPreference and TestRosterPreferencePostgres exercise
same-name characters, account isolation, reload, death flags and
deletion. The database test also checks a failed preference write.

### Character usability and progression fields (2026-09-22)

The select UI's usability predicate is `FUN_006a8e70` at `0x6a8e70`. It
returns a six-bit mask and enables the character only when the mask is
`0x3f`. The bits cover, in order: level range, progression/difficulty,
ladder match, expansion match, hardcore match, and the online-character
record kind. The progression test compares `charflags >> 8 & 0x1f` against
`4 * difficulty` for classic characters or `5 * difficulty` for expansion
characters. Thus the high five bits of `charflags` are progression, not a
separate flag family.

The badge interpretation is also now exact. The widget is named
`ClassicIcon` and is visible only when `(charflags & 0x20) == 0`. An
expansion character therefore has no classic badge; absence of that icon is
evidence that the expansion bit reached runtime `+0x122`, not evidence that
it was lost.

`acts` is an array of integer bytes. The JSON builder stores each element's
low seven bits in the per-act array at runtime `+0xdd8`; bit 7 marks that
element as the current act and stores its index at `+0xddb`. For a new
character, omitting `acts`, sending `[]`, or sending `[128]` all leave the
effective act/progress state at act zero. Consequently the earlier `acts:[]`
hot probe could not have changed usability.

The live server now has a no-restart diagnostic override in
`/var/lib/battlenet/character.json`:
`{"charflags":7968,"acts":[128]}`. `7968 == 0x1f20` preserves expansion,
softcore and non-ladder while maxing the five-bit progression value. If the
same roster becomes selectable after a fresh `ReadCharacterList`, the failed
mask bit is progression; if it does not, capture the exact warning/highlight
state and gateway log for one select attempt rather than changing more JSON
keys.

## CORRECTION 2026-09-30: the game is server-hosted over TLS 443, and the trust is built in

The "peer-hosted" section below is wrong; it was inferred from strings that belong to a network
diagnostic (0x1685080), not to the join path. Traced end to end (full report with addresses:
`private scratch`):

- After GameJoin the category-2 update (0x1b8b04) calls `GameConnectionObject` slot 0x20 (0x6b2ed4)
  -> the SDK game-server connection 0x1635958. It builds the endpoint `{host = field 1, port = 443}`:
  **field 2 (port) and field 6 are never read**, the port is the constant 0x1bb. The earlier inference that fields 3
  and 4 identify the first packet is superseded by the v0.18.40 observations below. Field 7 is display
  flags, 8/9 the level range, 5 a display string, 10 unread. No self-host, loopback, STUN, UPnP,
  NAT-punch or game_proxy branch exists on this path; the local connect (slot 0x28) is only reached
  from the offline `.d2s` start (0x28f7d0).
- The connection is TCP + TLS done by the game's own OpenSSL ("cross_ssl"), trusting only the PEM
  bundle at ro 0x1b00033 (DigiCert High Assurance EV Root CA + DigiCert SHA2 High Assurance Server
  CA, valid to 2028-10-22) and checking the hostname against field 1; the cert-failure callback
  (0x163b750) returns 0. Neither nn::ssl nor the OpenPak system-store CA is consulted. DigiCert
  stopped issuing under that root in 2023 (G2 hierarchy) and the root is distrusted from April
  2026, so no public CA can issue a certificate the title will accept.
- Early handshake hypothesis, superseded by the admission notes below. The server
  speaks first with `AF 00`. The client may send `68` logon (85 bytes).
  Server `01` game flags (bit 0x4 set, difficulty/expansion/ladder
  bits self-consistent); server `00`; client `6D` ping; server `02`; then pongs `8F` and in-game
  packets. "Creating game" ends only when a complete in-game packet arrives and they keep coming
  every < 15 s: that is a Diablo II game server (world simulation), not a relay.
- GameCreate: an empty body is enough, the client sets it to never time out. No server push is
  needed; 0xa605d1e4 is client-sent `GameMatchmake`.

What this means for OpenPak: a working "create game" needs (1) a certificate the title trusts,
which cannot be bought and can only come from patching the title's bundle (hardware) or
substituting it in the emulator, both against the no-game-patches rule; and (2) a Diablo II game
server. Both are owner decisions, not server-side probes. The GameCreate/GameJoin/GameDetail
answers in this service stay as they are: they are correct up to the point where the game server
would take over.

## The game itself is peer-hosted, not server-hosted (2026-09-20)

This decides how much of a D2R server there is to write, so it is worth being
precise. The title carries, in .rodata:

- `Bind.Success|port=6112` and `Checking binding UDP to port 6112...` — the
  client BINDS the classic Diablo II game port. It listens; it does not only
  dial. `nn::socket::Listen` is an import.
- `Client.GameMaster.NatPunch.Enabled`, `NatPunch.Commencing`,
  `NatPunch.Failure`, `Checking Nat Punch Type 1...` — the host is called the
  GameMaster and peers NAT-punch to it.
- `classic.protocol.local.v1.upnp.UPNPService` / `UPNPAttribute` — the host
  opens its own port via UPnP.
- STUN ("Sending STUN packet...", `Upnp.ExternalIp|address=%s`) — the host
  discovers its external address to publish.
- `classic.protocol.v1.game_proxy.*` — `NewClientRequest`, `DelClientRequest`,
  `DisconnectClientRequest`, `AddressInfo`, `Packet`, `UDPPacket`,
  `NatPacket`, `EchoPacket`: a relay for peers that cannot punch through.
- `ERROR_MATCHMAKING_GAMESERVER_NOT_FOUND` / `_FULL` /
  `_ALREADY_REGISTERED`, `[INTERNAL] Not ready to connect to a game server.`

So a game runs **on the hosting console**. The world simulation, which would
have been the enormous piece, is not ours to write. What a complete D2R server
owes the title is:

1. bgs logon and session — done.
2. D2R-services auth and character persistence — transport works; the roster
   summary still needs the corrected ID and character-data encoding below.
3. Game management: GameCreate / GameJoin / GameDetail / GameList answered
   with real bodies, carrying the host's `AddressInfo` so peers can reach it.
4. `game_proxy` as a relay when NAT punch fails. On a LAN or a single console
   this may never be exercised, but a public deployment needs it.
5. Character persistence — done (roster on disk).

That makes "100% working" a tractable target rather than a rewrite of Diablo
II. The response consumers are now decoded: GameJoin field 1 carries the host,
field 2 the port, and field 4 the active game number/identifier; GameCreate
cannot supply a retained join pair. Remaining work is a live transport probe,
the optional player/list structures, and the corrected character-data body.

## game_management response layouts (static, 2026-09-20)

Recovered the same way as the character messages: find the type-name string,
find its `GetTypeName` xref, bound the class block by the next one, and read
the tag compares out of the parser. Blocks that still show one field number
with two wire types contain more than one function, so those rows are the
less certain ones and are marked. `GameJoinResponse` was later disambiguated
from its merge routine, which copies each presence-bit-selected member to its
known offset (rather than from the noisy parser block).

| Message | GetTypeName xref | Fields |
|---|---|---|
| GameDetailResponse | 0x16f9798 | 1 LEN, 2 LEN, 3 varint, 4 varint, 5 LEN, 6 varint, 7 varint, 8 varint, 9 LEN — no duplicates, high confidence |
| GameDetailPlayer | 0x16f7748 | 1 LEN, 2 varint, 3 varint (a 3 LEN also appears in the block) |
| GameJoinResponse | 0x16f2bfc | **1 bytes, 2 uint32 (consumer narrows to uint16), 3 uint32, 4 uint32, 5 bytes, 6 bool, 7 uint32, 8 uint32, 9 optional uint32, 10 bytes** — high confidence; merge at 0x16f2824 maps presence bits 0–9 to fields 1–10, and the RPC adapter at 0x1649cc0 proves the concrete storage/consumer types |
| GameListInfo | 0x16f5184 | 1 varint, 2 varint, 3 (both), 4 varint, 5 (both), 6 LEN, 7 LEN |
| GameCreateResponse | 0x16f02c4 | parser block is noisy, but the RPC adapter consumes **only field 5 as uint32** and discards every other response field |
| GameAttribute | 0x16ecba4 | 1 LEN, 2 LEN |

### GameJoin field-1 probe (2026-09-20 20:47 UTC)

On a freshly restarted client, GameJoin was answered with the one-field body
`0a 0a "JoinProbe1"`: field 1 was the exact display name requested by that
same GameJoin. The client accepted it and began polling that same name three
seconds later, so the response parsed. It made no visible change: GameDetail
continued at three-second intervals for 58 seconds before the ordinary game
creation timeout closed both connections. Field 1 alone is therefore not the
ready/host payload.

A subsequent headless Ghidra callback trace reached only the generated
GetTypeName wrappers, not the consuming callback: that route is indirect
through the client's RPC/vtable machinery. It adds no field attribution and
is not grounds to send a guessed varint. The local trace artifact is
`~/d2r-work/gamejoin-callback-trace.txt`.

The callback was subsequently found from its diagnostic strings rather than
from parser xrefs. `OnGameJoinSuccess` is at `0x1bb5e4`, and the RPC adapter at
`0x1649cc0` copies every parsed field into the success event. This corrects
one important type detail: field 6 is a boolean, field 2 is narrowed to 16
bits, and field 9 preserves an explicit presence bit. The three LEN fields
use the bytes parser rather than the UTF-8-validating string parser. The
adapter forwards the fields but does not reveal their names.

### GameJoin field-6 probe (2026-09-21)

A fresh client was answered with field 6 = true only (`30 01`). Unlike the
ordinary empty/field-1 attempts, it did not time out after the first minute.
It remained on the same game for more than two minutes and kept requesting
GameDetail, with the cadence changing from about three seconds to about five
seconds after the first minute. Field 6 is therefore strongly identified as
the **pending/queued** flag. True intentionally selects the wait path; false
or absent selects the non-queued path but still needs whatever connection or
token data that path consumes.

### GameJoin non-queued consumer (2026-09-21)

The non-queued path is now traced past the RPC adapter. The UI's type-9
`JoiningGame` request is only an orchestration state: `0x1d7b98` activates and
waits for NetworkState category 2. The category-2 state has vtable
`0x1e2cd18`; its entry method at `0x1b7e94` submits GameJoin through the
GameManagement method at `0x164735c`. Its per-request callback has vtable
`0x1e2cd58`, whose success slot is `0x1b985c`.

That callback proves the following non-queued data flow:

| GameJoin field | Category-2 result | Downstream use |
|---|---:|---|
| 1 bytes | `+0x68` | first argument to the `GameConnectionObject` connect call; endpoint/host string |
| 2 uint32 -> uint16 | `+0x98` | second connect argument; endpoint port |
| 3 uint32 | `+0x9c` | third connect argument; stored at GameMaster `+0xe0`, with no reader found in that class |
| 4 uint32 | `+0xa0` | fourth connect argument; active game number/identifier, stored at `+0xe4`, read by four handshake/error sites, and printed on join failure |
| 5 bytes | transient connection configuration | copied into the session configuration built by `0x1b985c` |
| 6 bool | `+0xd0` | passed to `GameConnectionObject` as its final stack argument; true is also the observed queued/pending path |
| 7 uint32 | transient flags | decoded as bit flags while building the session configuration |
| 8 uint32 | transient value | combined with optional field 9 for range arithmetic |
| 9 optional uint32 | transient optional value | when present, used with field 8 to form a bounded range |
| 10 bytes | `+0xa8` | retained by the category-2 state, but not passed in the immediate connect call |

When the category-2 state reaches result state 2/substate 1, `0x1b8b04`
invokes the global object whose own failure logs are tagged
`GameConnectionObject`. The call loads field 1 as `x1`, field 2 as `w2`, field
3 as `w3`, field 4 as `w4`, and field 6 as the stack argument. This is the
first direct proof of the response's endpoint tuple: **field 1 is the host and
field 2 is the port**. Fields 3 and 4 are passed as adjacent uint32 transport
arguments; they are not readiness flags. The concrete GameMaster connection
routine at `0x1635958` stores field 3 at object `+0xe0` and field 4 at `+0xe4`.
An exhaustive access scan of that concrete class found no reader of `+0xe0`,
while `+0xe4` is read at four handshake/error-dispatch sites (`0x1636cec`,
`0x16378b0`, `0x16386bc`, `0x163ae20`). Thus field 4 is the active game
number/identifier on this Switch build; field 3 is accepted and retained but
is inert in the traced path. This does not establish that servers may omit
field 3, only that it cannot be the missing active handshake identifier here.

### GameCreate success consumer (2026-09-21)

GameCreate cannot mint the GameJoin field-3/field-4 pair. The RPC adapter at
`0x1649b7c` reads only `GameCreateResponse` field 5 and forwards that one
uint32 to `OnGameCreateSuccess` at `0x1baec4`; every other response member is
discarded. The type-8 `CreatingGame` request installs a type-erased callback
whose invocation thunk is `0x1d7534`. The callback receives the field-5 value
but ignores all three success arguments and only removes the outstanding
request by the request ID at object `+0x30`. No GameCreate response value is
retained in the CreatingGame result. Any equality between GameCreate field 5
and GameJoin field 4 would therefore be a server-side convention, not a value
the client carries from the create response into its transport object.

### GameDetail result consumer (2026-09-21)

The GameDetail path is no longer inferred from parser layout. Its concrete
flow is:

1. `OnGameDetailSuccess` at `0x1bed84` builds the RPC success event.
2. `0x1d9460` copies it into the type-11 NetworkState result. It consumes
   fields 1, 2, 3, 4, 6, 7, 8 and the repeated field 9. It does not call the
   field-5 getter at all.
3. The GameFinder request site writes type 11 at `0x9fb938` and registers it
   at `0x9fbcec`. Callback `0x9ffb4c` copies the completed result into the
   browser model consumed by `0x9fa528`.
4. The only numeric detail fields loaded by that browser consumer are field 4
   and fields 6/7. Field 4 is formatted as elapsed time. At
   `0x9fc668`/`0x9fc710`, fields 6/7 produce the displayed level range:
   `lower=max(1, field6-field7)`, `upper=min(99, field6+field7)`; field 7 at
   least 99 displays `LevelRestrictionAny`.

Fields 6 and 7 are narrowed to bytes in the result model, but are level and
level-difference values, not boolean ready flags. Fields 3 and 8 are copied
but never loaded in this path; field 5 is discarded before it reaches the UI.
There is no ready/queue-release branch on any GameDetail field in this
consumer. The repeated GameDetail traffic seen after GameJoin field 6 = true
is details-panel refresh, not a readiness poll that can release the queue.

NSO relocation trap: text RELA addends are raw text offsets and require the
module's `+0x100` text VA bias. Applying addends as code VAs directly resolves
the wrong functions while still looking superficially plausible.

The next bounded live probe should therefore use a textual reachable address
in GameJoin field 1 and its UDP game port in field 2, with field 6 absent or
false and an explicit field-4 game number. Keep field 3 at a fixed conservative
value because it is accepted and stored, but do not treat it as the missing
active half of a pair. GameDetail field 5 is explicitly ignored by the traced
browser path and is no longer a host-address candidate.

## GameCreateRequest / GameJoinRequest, pinned by known inputs (2026-09-20)

A custom game was created with every option chosen deliberately — name
"<user-a>'s game", password "abc123", max 3 players, level difference 8,
Normal difficulty — so these field meanings are read off matching values, not
inferred from wire types.

GameCreate (0x110f2741 / 0x930fbb99):

| field | wire | value sent | meaning |
|---|---|---|---|
| 2 | string | `"<user-a>'s game"` | game name, **lowercased** by the client |
| 3 | string | `"abc123"` | **password** |
| 6 | string | `""` | unknown, empty in both captures |
| 9 | varint | `8` | **level difference** (an auto private game sent 255 = unrestricted) |
| 10 | varint | `3` | **max players** (an auto private game sent 4) |
| 11 | varint | `4325376` | flags/bitfield, same value in both captures |
| 12, 13 | string | `""` | unknown |
| 14 | varint | `0` | **difficulty**, Normal = 0 |
| 15 | varint | `1` | unknown, 1 in both |

GameJoin (0xa5cc1951) reuses the same names: `{1 character id, 2 game name,
3 password, 4 string "", 5-7 varint 0, 8 varint 1, 9 varint 0}` — field 3 is
the password in both messages, which is what makes the mapping safe.

Note on the earlier auto-generated private game: its field 3 was
`"Game1628292938"`, the display-cased game name, where the custom game put the
password. So for a quick private game the client fills the password with the
game name rather than leaving it empty. Field 2 is the lowercased form in both.

This is enough to implement a real lobby: a game record can now be built from
what the client actually asks for — name, password, capacity, level spread and
difficulty — instead of echoing a string back.

## Open

- First live capture of the D2R-services WebSocket (blocked on the dial
  gate below).
- 2026-09-20 pcap verdict: the game-network path is clean — the D2R dial's
  TCP handshake completes, Traefik's 1551-byte TLS ServerHello flight is
  fully delivered and ACKed (one segment reordered; SACK + retransmit fixed
  it in microseconds), and then the client never sends its handshake half
  (60 s idle, server FIN). The stall is the game never driving the socket:
  created non-blocking, never polled, never written, across every run —
  while eu.actual in the same process goes poll → writable → TLS normally.
  Not a socket, emulator-networking, MTU or certificate problem.
- Login never succeeds, so Connect never starts, so nothing pumps the
  socket. Login update 0x207490 (decompiled) needs poll 0x202830()==4 plus
  its session-pointer combination (struct base 0x24E5000: +0x4E2418 /
  +0x4E2448 — Ghidra folds these to absolute `DAT_029c7c18/48`, same
  addresses). The ProcessTask callback consumes our response cleanly (none
  of its four failure strings ever log; URL/token stored at session
  +0xf8/+0x128, flag +0x158 set) yet DestroySession fires at +15 s every
  run. Next: enumerate every writer to Login's poll word and pointer slots
  and find which input only a server push can provide (dial-gate inputs
  +0x100/+0x130/+0xf0 live in the same neighborhood).
- Online still fails after the LoginResponse, size and client_id fixes
  (client_id confirmed live 2026-09-19: the id now rides on ProcessTask and
  DestroySession, which still fires at +15 s): the
  ProcessTask response bytes were walked byte by byte and pass every check
  in the callback (status 0, client_response match, protobuf_response
  present, parse OK → strings stored). A remaining +15 s DestroySession can
  come from Login timing out OR from Connect timing out (both stop Login).
  The client prints its failure reasons to stderr ("Received non-zero game
  util response…", "Failed to find/parse LoginResponse…", "Error %lu: %s|
  account=…" via 0x205224; error 666 = the 15 s state timeout), but the
  Ryujinx guest log does not show them yet — capturing guest stderr would
  settle which state fails.

## Update required (static, 2026-10-09)

Read from the update build (DB0507F3...) and the base dump; both agree. Scripts and
disassembly in `private scratch`.

- **LoginResponse field 4 does nothing.** The ProcessTask callback (update 0x1d4d50, base
  0x203c64 file / 0x203d64 Ghidra) parses LoginResponse into a stack local, copies the two
  string slots (fields 1 and 2) into the session, and destroys the message. The field-4 pointer
  and the field-3 bool are initialised and never read.
- **GameVersion pushes.** Method hashes come from the register blocks of the GameVersion init
  (update 0x19c9f24, `mov w8,#0xb8b2; movk w8,#0x1b1,lsl#16`): GameUpdateRequired 0x01b1b8b2,
  GameUpdateCanceled 0xaa1a02d0. The game-side implementation (ctor 0x17727f0, vtable
  0x2102840) copies the pushed `classic.protocol.v1.game_version.GameUpdateRequest`
  {1 string, 5 u64} into a member, then calls its primary listener and every registered
  listener (`vt+0x10`; GameUpdateCanceled resets the member and calls `vt+0x18`). Its accessors:
  "update required" = field 1 non-empty (vt+0x28), field 1 (vt+0x30), field 5 (vt+0x38).
- **Not traced:** which listener the UI registers and what it shows (dialog, go offline,
  nothing). Field 5's meaning is unknown. The gateway therefore only logs the verdict
  (`VERSION ...` lines) and sends GameUpdateRequired {1: text} after SetGameVersion only with
  `BATTLENET_GAME_UPDATE_PUSH` set. The next step is one run with an outdated build and the knob
  on, watching the title.
- The console's own gate stays first: nx-baas refuses an outdated title at aauth (0111, the
  2124-3001 dialog) before it ever gets an id_token, so this path only sees clients that got
  past aauth.


## GameList, and accounts behind one address (static + server, 2026-10-10)

Recovered from the **update** build (DB0507F3…) with RELA applied, each message from its parser
and its serializer/ByteSizeLong, so field numbers and proto types are certain:

| Message | vtable / routines | Fields |
|---|---|---|
| GameListRequest | 0x1ee2648, parse 0x1702460, serialize 0x1702670 | 1 string, 2 uint32, 3 uint32. Meanings not traced (likely search text, difficulty, game-type/desecrated filter) |
| GameListResponse | 0x1ee2720, parse 0x1702c68, serialize 0x1702d84 | 1 repeated GameListInfo, nothing else |
| GameListInfo | 0x1ee2570, merge 0x1701cc8, parse 0x1701ee8, serialize 0x1702138, size 0x17022c8 | 1 uint32 current players, 2 uint32 max players (row shows cur/max), 3 string game name (shown, and the key handed to GameJoin/GameDetail), 4 uint32 difficulty (medium), 5 string description (medium), 6 and 7 uint32 unknown |

This corrects the base-build row above: fields 3 and 5 are strings, 1/2/4/6/7 are uint32. The
client lists every element and only greys a full one; there is no id field and no gate on any
value. The server answers 1-4 only, from games other accounts created: live, not full, no
password (the quick private game uses the name as its password, so password games are never
listed), and the same SetGameVersion string as the viewer when both sent one. A game closes when
its last game-server connection drops, and one never reached within 2 minutes is dropped.
Before v0.3.0 this method was answered with an empty body ("No games found"); the D2RSVC log
printed every GameManagement and Character call as `unknown` because only the connection and
GameVersion methods were named, which is why the sweep could not tell it apart from the
unnamed 0x0b62a8a1/0x4b1c3b85 heartbeat (still unnamed, still answered empty).

**CORRECTION 2026-10-10 (v0.3.1): the table above names the wrong messages for the Game List
screen.** Read from the screen itself (request builder 0x817aec/0x816900, row builder 0xb3f534
on the update build; decompiles in `private scratch`), the client reads only
GameListResponse **field 3**, so v0.3.0's field-1 rows were dropped and the list stayed empty.

| Message | Fields the screen uses |
|---|---|
| GameListResponse | 3 repeated GameListInfo |
| GameListInfo | 2 uint32 current players; 3 uint32 max players (row hidden if max <= current or max 0); 6 string name (shown, and the GameDetail/GameJoin key); 8 string site (looked up in request field 9 for the ping icon; no match = best bucket, not hidden); 9 uint32 difficulty 0-2; 13 bool desecrated. 1, 4, 7, 10-12 only feed a change hash; 5 is ignored |
| GameListRequest | 3 string name search; 4 uint32 viewer's character flags (hardcore 0x4, ladder 0x40); 6 string preferred site; 7 and 10 uint32 difficulty bitmasks (bit 0 normal, 1 nightmare, 2 hell); 9 repeated GameSiteLatency {1 string site, 2 uint32 latency}; 11 bool desecrated filter (absent all, true only, false none); 12 uint32 game type (1 classic, 2 expansion) |

The client also hides names with 7+ ASCII digits unless they start with `_` (and parses `_%di%d`
names as "<label> | %d"), rows over its ping filter, its local hidden list, and rows past 40.
The server applies the request's filters (difficulty masks intersected, a zero result filters
nothing; hardcore/ladder and game type against the owner's character flags, stamped when the
owner GameJoins its own game; desecrated; case-insensitive name search), caps at 40, never lists
password games and keeps versions apart. Field 8 echoes the viewer's field 6 (else its first
field-9 site). OpenPak games are never desecrated: no GameCreate field is known to carry it.

Accounts: the D2R-services socket carries no identity of its own, and every console arrives
from Traefik's address. Its only link to the bgs logon is LoginResponse field 2, echoed in
AuthSession field 1. That token is now `openpak:<subject>.<mac>` (HMAC-SHA256, key from
`BATTLENET_SESSION_KEY` or derived from `ACCOUNT_INTERNAL_KEY`), and characters, game ownership
and seats are keyed by the subject it proves.

## Game server milestones and the shared town (2026-10-24)

The trust for the game leg is the d2r-trust IPS. It is the documented D2R exception to "no game
patches" (owner, 2026-09-30, confirmed 2026-10-24), for the base build 4DE22400 and the update
DB0507F3 only. Details, and the unused no-patch alternative, are in `tools/d2r-trust/README.md`.
The in-process TLS listener (`BATTLENET_GAME_TLS_CERT`, `BATTLENET_GAME_TLS_KEY`,
`BATTLENET_GAME_TLS_ADDR`, default `:21504`, TLS 1.2 only) exists for that alternative. Without a
certificate it stays off.

The Diablo II world is server-authoritative, so "complete" means a D2 game server. The stages:

1. Town for one player (seed, rooms, stats, townsfolk, NPC dialogs): done.
2. **Shared town (this change):** every connection seated in the same GameJoin game joins one
   world (at most 8). Unit ids are per game (players 1..8, townsfolk 0x101+). The rules:
   - A newcomer gets its own burst first. Then it gets a `59` AssignPlayer for each player already
     in town, at that player's last position, and each of them gets a `59` for the newcomer.
     Remote players get no `0B`.
   - Stick movement `42 | u16 stick | u16 x | u16 y` goes to the others as
     `24 | u8 0 | u32 id | u16 stick | u8 0 | u16 x | u16 y`.
   - Walk/run-to-point `01`/`03` (target @1, current @5) goes to the others as `0F | u8 0 |
     u32 id | u8 mode (01 walk, 17 run) | u16 x | u16 y | u8 0 | u16 curX | u16 curY`.
   - Nothing is echoed to the mover: the client never corrects its local player from these, and a
     command addressed to its own id would drive it.
   - Leaving sends `0A | u8 0 | u32 id` to the rest.
   - Positions outside the revealed town cells are dropped, because a unit outside an active room
     makes the client exit.
3. Social town: roster (`5B`), party actions (`4F`), shouts (`3D`), townsfolk at preset positions,
   the whole town revealed.
4. Persistent characters with items: item bitstream, shops, player trade (`2B`/`2C`), stash, gold.
5. Outdoor levels: server DRLG, monsters, combat, loot. Then the remaining acts, quests, bosses
   and ladder.

## Switch v3.4 (`v1.0.35.0`) wire adapter notes (`v0.10.18`–`v0.10.20`)

- **Controller equipment** uses 0x56 for quick equip and 0x58 for quick unequip.
  At 0x3bc638 the Switch sender writes the item GUID at +1 and packed x/y at
  +17. The host checks the worn GUID before converting to 0x18 with inventory coordinates. 0x43 dispatches by unit type.
- **Multi-act Waypoint tabs (`S2C 0x28`):** D2R's Waypoint UI gates Act II–V tabs on quest
  completion state delivered by `S2C 0x28` (`QuestUpdate`, 103 B) rather than `0x52` alone.
  Sending `0x28` alongside `0x52` in `engineJoinBurst`, `joinBurst`, and `dispatchEngineLevelRooms`
  unlocks earned act tabs immediately upon entering a game or changing acts.
- **Town preset warp skip (`S2C 0x09`):** Multi-room town presets (such as Act II Lut Gholein,
  `level_id == 40`) slice into 8×8 `pRoom2` entries whose preset center has `pRoom2->pRoomTiles == NULL`.
  Emitting `S2C 0x09 AssignLevelWarp` on town levels (`1, 40, 75, 103, 109`) triggers an infinite
  spin in D2R's tile lookup loop (`Game.nss+0xa1a4cc`), so `/d2engine` suppresses `0x09` on town
  levels while continuing to emit dungeon stair/door warps on non-town levels.
- **Full `LoadAct` reloads & peer departure:** On waypoint/stair transitions (`fullReload`), the
  server sends `S2C 0x0A RemoveObject` for the departing player to peers remaining on `prevLevelID`
  and assigns the arriving player to peers on the destination level.
- **`Objects.txt` `Id`-column indexing & lit Waypoints (`v0.10.21`):** `libd2`'s `objects.zig`
  now indexes `Objects.txt` by the `Id` column instead of raw TSV row number (avoiding the 2–3
  row drift after row 250 that shifted Act IV/V waypoints `398`/`429` onto wrong `OperateFn`
  entries), and `/d2engine` spawns/activates Waypoints in `state = 2` (`Selectable2 = 1`, blue
  flames lit).
- **Walkable Waypoint landing & indoor dungeon room retention (`v0.10.22`):** `warpClient`
  resolves Waypoint destinations via `dst.freeNear(o.x, o.y, player_path, 12)` instead of a raw
  `o.y + 2` offset (which clipped into the Waypoint brazier on Catacombs Level 2), and
  `syncRoomWindowLocked` keeps small indoor dungeon floors (`<= 64` rooms) fully active instead
  of evicting rooms on the first move.
- **Monster melee standoff (`v0.10.23`):** `moveUnitToward` stops chasing monsters 4 subtiles
  short of their target instead of snapping onto the player's exact `(x, y)` subtile, preventing
  large `3×3` monsters (Spiders, Tainted) from trapping the client inside `COLLIDE_MONSTER`.

## Gameplay coverage

The Go gateway and Zig engine must ship together. The engine now receives
learned skill ranks, starter grant status and party changes. Saved items use
277-byte records including wear, modifiers, sockets, ethereal status,
the personalization name, skill charge use and individual skill bonuses. A successful load echoes the game and connection
IDs. The gateway rejects a missing acknowledgement and saves inventory, hireling
and character stats together after transactions and on exit.

On Switch v1.0.34.0, ordinary monster steps use 0x67 (22 bytes plus four per
path entry). Position corrections use 0x15. Attack modes use 0x6C.

### Player animation rates in v0.18.277

For each visible player, track movement (67) and attack (68) alongside
the state flags. Send a changed percentage once per viewer. Local 0x1E
sets a word attribute. Targeted 0x20 carries the other player's GUID.
Suppress targeted animation updates for players the viewer has not
been assigned. Shared stash gold uses the same opcode with stat 15
and remains independent of player visibility.

Movement uses 100 plus velocity modifiers and chill, clamped to 25–300.
Stick running and path movement both use the class velocities and chill
when computing step duration. Attack uses 100 plus attackrate and chill,
clamped to 15–250. Equipment attack speed remains a separate input.
Monster 0x9F updates and other animation rate (69) are unchanged.

Live stat sheets reuse the latest local percentages. On an area change,
the destination starts with fresh state. A seamless crossing has no
full sheet, so reset any modified percentages there before the next
visibility pass sends active effects. No persistence changes.

TestPlayerRateDelivery covers the owner, visible and hidden peers,
shared gold, a stat refresh and a seamless crossing. TestPartyAnimationRates
checks rank 1 Fanaticism at 114 and the return to 100 for the caster
and a second connection watching the caster. The Zig game tests
cover effect expiry, hostile auras, chilled movement and repeated updates.

### Live character updates in v0.18.276

Login fills missing starting values and restores regular characters.
Applying the same defaults to a level update after lethal damage could
send a full life orb while the engine still had zero life.

After the first 0x18, use its current life, mana and stamina for live
stat sheets. A delayed inventory checkpoint still supplies base maxima,
attributes and skill ranks. Preserve current values even if equipment
raises them above the saved base maxima. Queue the sheet under the same
lock as combat updates. This covers stat and skill spending, quest
rewards, level changes and travel. No save format changes.

For a regular character, the town transition restores life and mana.
Queue position retries behind the standing pose and reassignment during
a pending stash commit. Hardcore death remains permanent.

TestDeathReturn injects level and quest events after lethal damage and
checks the 0x1F life value before and after both manual and automatic
return. TestResourceUpdate covers stale checkpoints and empty or boosted
pools. TestTownSpawnConfirmation checks retry ordering.

### Player departures in v0.18.275

A viewer can receive a physical player assignment (0x59 and 0xA8) before
either player enters the roster. A shared stash commit can also hold
that assignment. Queue the matching 0x0A removal behind it even when
one client is still loading. Send 0x5C only if both roster entries were
announced. A distant viewer with no assigned unit needs only 0x5C.

The gateway removes a player from its world before the engine finishes
the final checkpoint. Reject assignments for that departing ID until
the engine has finished removal and the ticker has dispatched any
previously captured frame. Forget completed departures before taking
the next frame. This preserves separately assigned corpse IDs, which
do not represent active connections. Suppress duplicate removals and
0x4C or 0x4D player casts for units absent from the viewer's screen.

TestPeerDepartureOrder covers both sides of loading, held updates,
offscreen departures and delayed engine data. TestPeerDepartureFrames
checks the lifetime of those IDs and casts by visible players.
TestCombatRoomDelivery checks separate body assignments and links.

### Party invitations in v0.18.273

For Switch 1.0.35.0, C2S 0x4F carries an action byte and a little-endian
player ID. Invite (4) requires a ready, ungrouped recipient. Cancel (5)
only withdraws an outstanding offer. If the opposite offer is still open,
send 0x8B states 2 and 4 to restore the accept and cancel controls.

Accept (6) requires a current offer. Both newly grouped players clear
their other incoming invitations. Send 0x8D assignments, clear outsiders’
stale relations with 0x8B state 0, and set state 1 between teammates.
Leave (7) withdraws offers made by the departing member. Invitations
from other members remain available while their party exists.

Serialize party actions per game through engine delivery. Write both
initial membership changes under one engine lock so a simulation tick
cannot split them. No engine update is needed for an invitation alone.
TestPartyInvitations checks client relations and engine frames.
TestPartyShoutAndLiveGameDetail covers a socket exchange.

### Last party member in v0.18.274

After a leave action or disconnect, count the remaining members across
the entire game. When only one remains, send 0x8D with that player's ID
and party 0xFFFF to every ready viewer. Withdraw outstanding invitations
from the dissolved party and clear the survivor's engine membership.
A disconnected character leaves the roster through 0x0A and 0x5C before
the survivor's reset. Groups with two or more members keep their ID.

Queue each level-up roster update (0x5B, party ID at +0x4F) under the
same lock used for party changes, so it cannot overwrite a newer 0x8D.
TestPartyInvitations checks fresh invitations across levels, engine
assignments and larger groups. TestPartyShoutAndLiveGameDetail checks
both leave and disconnect ordering on two sockets.

### Fallen in melee range at an area crossing

On v0.18.257 in Harbor, Switch 1.0.35.0, Normal seed 0xbdbda936,
the Sorceress crossed into Blood Moor at (4799,5667). Life changed
from 40 to 39 at sample 40. The first visible Fallen appeared at
sample 41, 71 ms later. A replay showed assignment of monster 61,
its 0x6C and an 0x18 with 39 life in the same simulation tick.

For a player entering an area, hold Fallen melee decisions until two
ticks after the initial visibility update. The 80 ms interval is a
presentation estimate. Recheck the target and distance on each tick.
No attack roll, cooldown or damage is queued while waiting. Pursuit
and attacks against pets or players already in the area continue.
Other AI scripts retain their existing arrival timing.

TestFallenGateArrival checks first assignment, two ticks without a
swing, then one point of damage at 40 and 1 starting life. Only the
latter emits a death. TestFallenGateRetreat crosses back to town
on the next tick and checks that no hit follows. The previous version's
zombie case in TestArrivalCombat still exercises same-tick action order.

### Following a delayed monster through a pack

A follower can become the next leader. When its walk was held for
one visibility update, the level's movement list no longer contained
its departure on the next tick. A third monster could then walk into
its starting footprint in the same update. The client saw two walks
competing for space even though their simulation ticks differed.

During the visibility pass, collect departures from the viewer's last
known coordinates before writing any new positions. Include a monster
with a held step as well as a fresh single-step move. Ignore unchanged
positions and units leaving visibility. Only a fresh scheduled follower
can wait, so each held step still goes out on the following update.
The list is local to the viewer and is released after the pass.

TestBloodMoorApproachPath reproduced this at ticks 78 and 98 on
0x61170b60 from (5804,4830) and (5808,4826), and tick 135 on
0x2781157c from (5735,5741). Each run now reaches four attackers
without sharing a departure footprint. These checks cover packets
and do not measure rendered interpolation.

### Melee after a supplied turn

The engine can send a full 0x67 path when knockback interrupts a
deferred step. The gateway used to discard the viewer's movement record
on receipt of this path, even when it delivered every point. A subsequent
0x6C A1 or A2 against a player then skipped the first-swing 0x15 check.

Record the endpoint after room admission for selectors 1 and 23 when
the final supplied cell matches the destination. Leave the packet
unchanged. A zero step count allows a single matching swing correction
and prevents appending generated steps to the supplied path.
TestMonsterPathDelivery covers both selectors and a second viewer
whose intermediate cell is unavailable.

TestBloodMoorApproachPath includes the gate on Normal seed 0x2500e874.
Start at the observed crossing (5826,4800), then approximate the run
to (5809,4802). Four Fallen attacked in 200 ticks. This replay covers
ordinary pursuit. The two-viewer test exercises the interrupted turn.

### Fallen starting positions in v0.18.255

The first three candidates for an ordinary Fallen's companions used to be
the diagonals around the leader. Each center passed the placement check.
In an open room with three companions the resulting formation blocked
all four cardinal steps for the leader. A diagonal move needs clear
shoulders too. Eight of sixteen pack rolls on seed 1 left no way out
until a companion moved.

When placing companions of an ordinary Fallen, first check the full
monster footprint against other monsters. If this finds no position,
retry the original search. Both searches observe the same eight-subtile
limit, terrain, line of sight and class mask. This preserves pack size
in the five-by-five confined-room test. The open-room test checks all
four first steps for each of the same sixteen rolls. No pursuit timer
or combat collision mask changes.

TestBloodMoorApproachPath now includes the Normal bridge crossing on
seed 0xc57de9a2 from the observed (4600,4642) boundary. The following
run is approximate. Move east at one subtile per two ticks and hold
at (4633,4642). Six distinct attackers reached the player within 200
ticks. This replay checks transmitted paths. Client animation needs
a separate check.

### Monster speed on each walk and run

In the Switch 1.0.35.0 client, the 0x67 handler loads a signed little-endian
halfword at +17 and stores it in the action at +0x20 (0x2e9e70 2810c178,
0x2e9e74 e82300b9). Selectors 1 and 23 share the 0xbd entry in the
jump table at 0x1da79b8 (0x49f828 4c796978, 0x49f82c 6b090c8b).
On the path through 0x4a1a94 (482340b9), zero skips the check
(0x4a1a98 48060034). The client reads stat 67 (0x4a1a9c 61088052,
0x4a1aa8 fa5d0494), skips equal values (0x4a1ab4 60050054) and
otherwise applies the difference (0x4a1b38 0201154b, 0x4a1b48 966a0494).

Send the viewer's effective velocity percentage, including the default
100, on each 0x67. Keep the 0x9F rate changes and reuse the same value
for movement. This gives the client a chance to correct a stale rate
even if the server has no new stat change to send.

TestBloodMoorApproachPath checks the delivered value on four maps.
The simulation test covers successive values 100, 50, 50, 300, 300,
100 and verifies that repeated speeds do not generate redundant stat
updates. A correct wire value alone cannot confirm a client's actual
speed or establish the cause of the remaining jumps.

Engine test captures use enginePacketSize for the same 22 + 4 × count
framing as the gateway. The legacy 16-byte MonsterStop table entry
split 0x67 inside the header. With a nonzero speed, the capture reader
lost track of later health and ground item records. The reader test
checks all truncated lengths of a two-cell turn followed by 0xAB.

### Knockback during a deferred step in v0.18.253

A viewer can still have (20,22) while the simulation has stepped to
(20,21) behind another monster. If a hit pushes the follower sideways
to (21,21) before the next visibility update, the gateway sees adjacent
endpoints and would supply a single diagonal step. That skips the turn.

Remember the deferred cell in the viewer's state until the next diff.
Prepend it to the frame path only when the path begins there and ends
at the monster's current position. This allows one held cell plus up to
eight recorded cells. Teleports still use the existing reassignment.
The two-viewer test checks one 30-byte 0x67 per viewer with (20,21)
followed by (21,21). Without a hit, both viewers still receive a single
run step. This case does not explain jumps during uninterrupted pursuit.

### Pack movement during a step in v0.18.252

On v0.18.251 in Harbor, Normal Blood Moor seed 0xa812b937, a trailing
Fallen paused between corrections while its packmates walked. The
recording alone cannot identify its GUID. Replaying a stationary
target near (5620,5638) exposed a collision in the simulation. On
ticks 5 and 8, Fallen 199 started a step whose footprint overlapped
the cell Fallen 198 had just started leaving. The destination grid
already considered it free.

When two moving monsters are known to the viewer, compare the
follower's next footprint with the leader's departing presence shape
using the follower's collision mask. If they overlap, hold the new
walk for one visibility update (40 ms). Leave its last delivered
coordinates unchanged. The next update compares every monster again,
even after frame movement records clear. Preserve the run selector.
Only an adjacent scheduled step with time remaining qualifies.
Teleports, multi-point paths and knockbacks keep their existing timing.

An earlier experiment held back the simulation until arrival. That
altered pursuit, charge and leap outcomes. The visibility change keeps
AI decisions, combat clocks and collision on the original timeline.

The two-viewer simulation test checks delivery once on the following
frame. TestBloodMoorApproachPath compares every delivered Fallen step
with all other departures in that frame, regardless of packet order.
Each of four maps must produce at least three distinct attackers after
path continuation.

The fourth replay uses seed 0x36b05ff9 and a stationary target near
(6162,5272). It produced three attackers and no same-frame conflicts.
In Harbor on 1.0.35.0 one Fallen still changed position at intervals
of six to seven frames at 15 fps. Both graphics modes showed this
behavior. Passing the packet checks alone cannot establish smooth
animation.

### Slow monster walks in v0.18.272

The 400 ms limit controls only the continuation byte on 0x67. Count
consecutive adjacent steps per viewer across longer gaps when the
source matches the last delivered endpoint. Before the fourth step,
send a flag-zero 0x15 at that endpoint. If the source room cannot be
admitted, deliver the permitted walk and retry the check at the next
matching source. A removed unit or a level change clears the history.

On Normal a Zombie with velocity 1 takes 17–18 frames for an axial
step and 25 for a diagonal at 25 Hz. The old timer reset the count on
every step. TestZombieWallApproach uses Blood Moor seed 0x53b9e534
and a player heading to (4137,5187) at three input cadences. All
three replays on v0.18.271 omitted the check before step four.
Verify fresh one-point walks, checks before steps four and seven,
and the first swing at the last endpoint. TestMonsterPathDelivery
also covers a denied source and a later retry.

The stop points approximate a Harbor encounter. The tests verify
outgoing positions. They cannot establish rendered timing or rule
out a pause while a distant Zombie is deciding whether to approach.

### Position checks during pursuit in v0.18.251

In Harbor on v0.18.250, Normal Blood Moor seed 0x61170b60, four
Fallen appeared at close range during repeated attacks. Earlier in
the recording, one stayed near the left edge while the others ran.
It disappeared there as a fourth appeared beside the player. The
camera was stationary. The recording does not expose unit IDs.

Limit continuous adjacent movement to three steps between position
checks. Before the fourth step, admit its source room and send a
flag-zero 0x15 at the previous endpoint, then a fresh 0x67 to the
next cell. A rejected source suppresses only that correction. Turns
and mode changes still clear continuation but count toward the limit.
A gap over 400 ms starts a new sequence. The interval is an estimate,
costing 11 extra bytes per three steps on a long route. The client
can skip a redundant update if the coordinates already agree.

TestMonsterPathDelivery checks cadence and a rejected source.
TestBloodMoorApproachPath now includes the second seed at an
approximate (5800,4834). Over 200 ticks it produced 20 checks on
68 steps, with four attackers. This measures sent positions only.

### First attack after movement in v0.18.250

On v0.18.249 in Harbor, Normal Blood Moor seed 0x0b87c065, a pack
approached around a rock and killed a regular Sorceress. On her
return two Fallen appeared to swing away from her while two were
close. The captures do not identify which attackers dealt damage.

The Switch 1.0.35.0 handler for 0x15 reads unit type, GUID, x, y
and flags at 0x2e715c–0x2e7178 (03044039, 022040b8, 160c4079,
15104079, 19284039). For a remote unit it compares both coordinates
and exits on equality at 0x2e71cc (c01b0054). With flags zero the
branch at 0x2e71ec (390e0836) leads to the position update at
0x2e73c0 (94e10594), before the usual tolerance check.

For the first player-targeted A1 or A2 after a tracked walk or run,
send 0x15 with monster type 1 and flags zero immediately before 0x6C.
Require a matching endpoint and an admitted room. Consume the walk
even if the action is filtered. Stationary repeats, corpse targets
and unrelated casts get no correction. A1 and A2 can include shots.
This is a server reconciliation policy. A client far behind can
still show a correction when the attack begins.

TestMonsterPathDelivery checks the first swing, stationary repeat,
second viewer, rejected room and other actions. TestBloodMoorApproachPath
checks the transition against real engine packets, including A2.

### Continuing a monster approach in v0.18.249

In Harbor on v0.18.248, Normal Blood Moor seed 0x2781157c, a Fallen
near the left edge appeared to swing while the Sorceress lost life.
Loot labels obscured part of the encounter. The service logged no
rejected rooms or incomplete batches during the game. This does not
identify the attacker or prove why its displayed position differed.

On Switch 1.0.35.0 the inferred 0x6C handler reads x and y at +12 and
+14 (0x2ea238, 21184079 and 0x2ea240, 821e4079) and calls 0x4b63c0
at 0x2ea250 (5c300794). This is a tolerance check. For monsters the
mode lookup at 0x4b6528–0x4b6540 (8d0e40b9, cdd96db8) uses the table
at 0x1da81a8 for modes 3 through 11. The first three entries are 5
and the rest 7. Other modes default to 15 at 0x4b65c8 (ed018052).
The comparisons at 0x4b65dc and 0x4b65f0 (ff010d6b, 3f020d6b) use
absolute per-axis differences. A swing alone need not correct a stale
walk position.

The 0x67 path code reads continuation at 0x4a48bc (28e44039).
Zero clears the old count at 0x4a48d8 (9f020e39). Nonzero calls
0x5a75f0 at 0x4a48cc (490b0494), reads the remaining count at
0x4a48d0 (88024e39) and appends at that offset at 0x4a48fc
(884a288b). Previously every generated step reset the path, even if a
delayed viewer still needed the previous cell to round a corner.

Track adjacent walk and run packets independently for each viewer.
Set continuation only when the previous destination is the new source,
the mode matches and the directions have positive dot product. Limit
chains to eight points and gaps to 400 ms as server estimates. A
reversal, attack, removal, reassignment, area change or rejected step
breaks the chain. Pass explicit paths through unchanged.

TestMonsterPathDelivery covers two viewers, turns, interruptions and
bounds. TestBloodMoorApproachPath uses the recorded seed with an
approximate stationary position near (5731,5737). In 200 frames it
produced 30 fresh paths and 141 continuations. Four Fallen attacked
after continuing a path. Attack origins matched the last delivered
coordinates. These tests check wire delivery, not rendered positions.

### Fallen scatter and return in v0.18.248

On Normal Blood Moor seed 2654435761 a stationary Barbarian at
(5568,5864) killed a Fallen at (5567,5864) on tick 1. Fallen 53
alternated between (5557,5854) and (5556,5853), reversing for the
fourth consecutive time on tick 69. The two cells lie on opposite
sides of the 15-subtile corpse check. The server switched from
retreat to pursuit and immediately back to retreat. Every 0x67
represented an actual adjacent step.

Stamp a monster's body with the frame when the death sweep registers
it. Each Fallen remembers the newest nearby death it reacted to.
Continue retreat while that death is in range and a step is possible.
Once the retreat ends, walking back into range of the same or older
bodies allows ordinary pursuit. A later death can trigger another
retreat even before the first body expires. Simultaneous deaths count
as one event. This grouping is a server approximation.

TestBloodMoorScatter repeats a kill on 14 maps and follows each Fallen
by unit ID for 330 ticks. All 14 previously showed at least four
successive reversals on the same edge. The test also requires a Fallen
that moved away to at least 14 subtiles to attack the player afterward.
The engine fixture checks the return past a body and a renewed retreat
after a second death. These are server movement and action checks.
They do not identify the monsters in the original player recording.

### Multiple steps in one update in v0.18.247

Two knockbacks before the same visibility pass moved a monster from
(20,20) through (21,20) to (22,21). The old 22-byte 0x67 omitted the
turn. The gateway only fills empty paths for adjacent endpoints, so
the client received no path for this move.

Keep up to eight consecutive adjacent steps per unit until all viewers
have received the frame. Only include a multi-point path when its start
matches the viewer's last position and its end matches the unit. A gap
or overflow starts a new sequence. The existing eight-subtile walk
limit and explicit teleport corrections still apply. The new two-hit
engine regression requires both viewers to receive the same 30-byte
packet once, with both points in order.

TestMonsterTurnRooms checks the room at the turn as well as the final
room. Admit the rooms before the walk. If a point lies outside known
rooms, omit that walk and continue parsing the following sound packet.
These tests cover the wire data. They do not establish how the client
plays the turn or identify the cause of the reported jumps.

### Fallen melee decisions in v0.18.210

Before this change a class 19 Fallen in the seeded Blood Moor encounter
sent 80 primary attacks in 1,200 ticks and no secondary attacks. After a
failed or unnecessary retreat the host used the generic melee loop.

Keep pursuit and corpse avoidance. At contact use the monster's own
decision seed and the difficulty column of MonStats. Interpret aip3 as
the attack percentage and aip4 as the conditional secondary percentage
when A2 damage exists. These are inferred from MonAI and the class rows.
For fallen1 on Normal the chances are 50% and 20% respectively. A skipped
swing waits the AI delay without sending 0x6C. Modes 10 and 16 use the
corresponding damage row. Do not use the command parameter as a chase roll.

TestMeleeFamilies checks both modes through the gateway. The engine
test checks 128 decisions per variant and difficulty. These checks do
not establish exact retail probabilities or client audio playback.

### Pursuit in crowded areas in v0.18.125

A Far Oasis hatchling repeatedly spent its entire 2,000-node search
budget trying to reach a player 13 subtiles away. Each failure discarded
the path, so the player saw no movement even though the monster kept
choosing a target.

Monster path requests can now use a partial route after reaching the
node limit or exhausting a search blocked by live occupants. Choose
the visited cell with the lowest remaining distance estimate, breaking
ties by path cost. Require an improvement over the start. Disconnected
terrain still fails the component check. Player path requests still
require a full route. Tests cover a blocked lane, its reopening, and
the first larva's 0x67 walk in a generated area 43 encounter.

### Melee contact in v0.18.124

Melee reach now uses the primary working weapon's Weapons.txt rangeadder
and the two units' sizes. Both hands share that reach. Monsters use
MonStats2.MeleeRng. The controller cursor search still spans 14 subtiles,
but a candidate must pass the same contact test as an entity cast before
any cost. Follow-up strikes retest contact. Whirlwind checks from the
nearest projected point on its path. Throws, bows and closing attacks
keep their separate targeting rules.

Switch 1.0.35.0 reads the 8 by 8 distance table at 0x1dae53c
(0x5c6f80 4af11491, 0x5c6f88 497969b8). Size adjustments follow
at 0x5c6fa0 (29010a4b) and 0x5c6fb8 (2001080b). The player path
loads the item byte at +0x115 at 0x5ce494 (08554439). The check at
0x5cf42c (16050011) adds one to the sum of reach and the caller's
bonus. A positive gap within reach uses the 0x804 trace mask at
0x5cf45c (82008152). Version 0.18.124 used zero extra bonus.
The special base IDs 258 and 261 use the extended threshold for
tentacle targets. See the [controller targeting analysis](https://github.com/Ali-Bueno/d2r-access/blob/main/docs/controller-targeting.md)
and [primary weapon rules](https://theamazonbasin.com/wiki/index.php/Melee).

TestWeaponReach compares a dirk and a long sword on the same Fallen.
The engine tests cover diagonal distance, secondary targets, broken
gear, barriers and rejected cast costs.

### Approaching melee targets in v0.18.126

On Switch 1.0.35.0 the calls at 0x4aa48c (59940494) and 0x4aa52c
(31940494) compute a bonus via 0x5cf5f0. The first call moves the
result to w2 at 0x4aa490 (e203002a) for 0x5cf310. On the player
path the movement check at 0x5cf63c (9dffff97) gates the calculation.
The subtractions at 0x5cf760 and 0x5cf768 and signed loads at
0x5cf764 and 0x5cf76c feed a dot product. The comparison at 0x5cf784
(0820201e) and conditional set at 0x5cf788 (e0579f1a) indicate one
extra unit when the target moves toward the attacker.

The host uses the current step direction and committed destination
until the scheduled step ends. This approximates continuous movement.
Regular player strikes recheck the direction for each target. The
bonus does not extend the tentacle exception or bypass barriers.
TestMovingTargetReach checks the same dirk and Fallen as TestWeaponReach
during a walk from five cells to four. The engine also checks retreat,
sideways motion, stun, teleport and expiry. Whirlwind timing and the
nonplayer attack path still need separate comparisons.

### Monster pursuit and companion movement in v0.18.123

Mobile summons and mercenaries use MonStats.Velocity, including chill
and movement bonuses. A walk advances one path cell at most. Preserve
fractional timing between consecutive steps at the same speed. Idle
frames, teleportation and speed changes clear the rounding error. For
example, eleven axial Rogue steps at velocity 7 take 28 frames. A
mixed ten-axial and ten-diagonal walk at velocity 5 takes 85 frames.
The one-cell-per-tick limit still applies at high speeds.

The [melee range rules](https://theamazonbasin.com/wiki/index.php/Melee)
use MonStatsEx to look up MonStats2.MeleeRng and SizeX. Hostile units
add their own size to MeleeRng. Companions add their target's size.
The same reach now controls pursuit, blind awareness, the melee
decision and a mercenary's follow-up Jab. A zombie closes from four
subtiles to two before swinging. Ranged skills retain their own range.
The circular distance check was replaced in v0.18.124. Walk versus
run selection and animation hit frames remain unverified.

### Corpse skills and blast damage in v0.18.122

Raise Skeleton, Raise Skeletal Mage, Corpse Explosion, Poison Explosion,
Revive and Grim Ward resolve a registered body before paying mana, using
an item charge or starting a cooldown. A stale nonzero GUID fails. Only
coordinate casts search nearby. Necromancer casts check MonStatsEx
against MonStats2.corpseSel. Revive also checks the revive flag and
excludes bosses, Champions and Uniques. It uses petmax, calc2 for expiry
(4500 frames), calc1 and aurastatcalc1 for life and damage, and Param5
for movement. Skeletons spawn at the consumed body's position.

Player Corpse Explosion and Nihlathak use their own Skills rows. The
damage roll uses the mean ordinary life at the corpse's level when
available. We use the [documented Corpse Explosion radii](https://theamazonbasin.com/wiki/index.php/Corpse_Explosion)
for the player skill. Divide aurarangecalc by two, rounding down for
physical damage and up for fire. We infer the same units for Nihlathak
from the shared server function. His exact boundaries still need a
retail comparison. Suicide minion blasts now apply physical damage
reduction after shield redirection.

### Monster healing and Council Hydras in v0.18.121

Priests and overseers select visible wounded allies on their decision
interval. Successful support actions use a separate cooldown. ZakarumHeal
uses Skills.txt calc1 and calc2 for the percentage of maximum life to
restore. MonAI assigns the priest timer and range to aip5 and aip6.
Council Members share aip3 between heals and Hydra, with aip8 as range.
Overseers use Healing Vortex as a travelling ally-only missile. Its
MinDam and MaxDam values supply the healing roll. Nihlathak no longer
passively heals nearby units. Overseer Whip on a Minion rolls for timed
Bloodlust (state 141) or replaces it with the skill's suicide minion.

A Council Hydra creates three hostile units with a shared expiry time.
Each head fires HydraMissile using the summoning skill's rank and fire
damage. Temporary heads grant no kill rewards and do not hold up the
next throne wave. The Travincal integration test looks for three class
351 assignments and an attack by a visible head.

The exact support priorities, Overseer targeting distance and timer,
and Oblivion Knight use of Bestow remain approximations. The checks
cover server behavior and outgoing actions. They do not establish
client animation or retail timing parity.

### Monster summons and support in v0.18.120

Blood Raven uses the archer retreat logic and can use Nest without
a corpse. The spawn class comes from MonStats.spawn (zombie2).
A visible enemy within 24 subtiles starts the timer. The 20-frame
seq_bloodravencast sequence emits 0x6C action 13 targeting the caster.
Her AI parameters are empty, so the four-attack delay and use of
PartyMax for nearby and total summons are estimates. Failed placements
do not spend quota. The encounter test watches for an arrow attack,
the cast and a new zombie assignment in the Burial Grounds.

Greater Mummies use aip2 for resurrection chance and aip5 for range.
Bestow uses aip3 to attempt a heal on a visible wounded lesser undead.
It uses the existing 1/32 maximum life heal. Fetish Shamans use aip1
and aip3 for a resurrection attempt on either minion class in their
MonStats row. These support choices and heal size still need retail
timing comparisons. Successful raises consume the body and suppress
repeat rewards. Pets, bosses, champions and unique leaders are excluded.

### Idle encounters in v0.18.119

After 110 idle frames, an empty area can leave the active simulation.
The game keeps one encounter per visited area until the game ends.
This replaces the v0.18.118 kill record. Restoring the original unit
IDs and AI state preserves pack membership, wounded survivors, spawned
enemies, bodies and consumed rewards without rolling another population.
The snapshot also retains object states and replays operated door
collision after terrain loads.

The engine frees navigation caches and stores only nonzero entries of
each unit's 512-stat array. It parks terrain if another level in the
act remains active and releases the act otherwise. Terrain and occupancy
are rebuilt on demand. No player save or deployment setting changes.

Movement pauses during suspension. On return, advance fractional
regeneration through eligible frames, expire corpses and timed summons,
and apply overdue shrine and well resets once. Unresolved damage,
missiles, curses and active scripted encounters keep their level live.
Player companions travel with their owner. Stationary player traps are
removed on departure. Starting a new game resets encounters.

Tests cover repeated returns with another area active, full act release,
same-seed new games, fractional healing after a delay, a runtime spawn,
corpse expiry, object timers, occupancy and teardown while suspended.

### Controller position confirmation in v0.18.117

The gateway now requires engine PONG version 7. C2S 0x42 sends CLIENT_POS
(0x06) with game and connection IDs (u32), X, Y, expected level
and packed stick input (u16 each). The 14-byte OK reply contains the two IDs followed by the
actual level, X and Y. Level zero indicates no live matching player
or a stale request. Legacy 12-byte input still checks terrain and
has no reply. Legacy 14-byte requests get a reply with no run intent.
A room event before OK stays queued for the next tick.

The engine checks the destination against the level's static player
path mask (0x1c09). Moving units do not invalidate a reported position.
A blocked report preserves the last position, occupancy, path and
pending pickup. Only accepted reports reach peers as 0x24. A rejected
report can send the local player 0x15 with flag 1 after ensuring the
room is loaded. A level change uses the room event instead. Void
coordinates must land on a walkable cell in a connected outdoor
neighbor. Restore its terrain after idle eviction before testing
the landing. Travel uses the requested position for moving companions.

The regression uses Far Oasis seed 0x01403123, open ground (4788,4717)
and a wall at (4806,4717). It also checks stale level input, extreme
coordinates, peer delivery and recovery. This checks the reported
endpoint only. It does not reconstruct the path between samples or
prove that every generated collision grid matches the Switch.

### Mobile enemies and nest behavior in v0.18.116

MonAI.txt lists approach and attack decisions for Wraith, MaggotLarva
and FrozenHorror. All three now use mobile pursuit. The former stationary
path could only fire a skill or projectile, so melee enemies could stay
idle even beside a player. Movement tests start all three beyond cast
range and require both a position change and a timed walk.

The host reads the spawn class from MonStats.spawn. Pack followers
listed under minion1 no longer cause Fetish shamans to generate new
Fetishes. Spawn timers and counts belong to each parent. A blocked
placement spends no quota. Crow nests and sarcophagi use aip1 as the
interval and aip3 as the total. Mosquito nests use aip1 for the total,
aip2 for activation range and aip3 for delay. Sand maggots use aip1
for lay chance and aip3 for egg count. Eggs wait aip1 frames before
rolling aip2 for hatching. A successful hatch removes the egg without
a kill, corpse or drop. The larva receives its own AI and regen timers.

The Normal crow nest test checks six children at 100-frame intervals,
independent quotas on two nests, and 0x6C action 13 for seq_nestlay
with a known parent. Skill animation timing, hatch retry cadence,
family-specific tactics, Vile Mother and GenericSpawner parameters
remain approximations. The checks do not confirm client playback.

### Monster group markers in v0.18.115

After placing density packs, the host resolves MonPlace indices from
the live level before adding missing quest targets. The first index
follows MonStats and SuperUniques (800 in the Switch tables). Marker
coordinates are local subtiles. Each successful spawn claims space
and starts AI and regeneration. Re-entering a loaded level reuses its
units. Towns skip hostile group placement.

| MonPlace index | Handling |
| --- | --- |
| 2, 3 | Force a Unique or Champion pack respectively. Use the Normal unique pool or the higher difficulty region roster. |
| 5 | Place Blood Raven once in the Burial Grounds before quest fallback. |
| 17, 18, 22, 23 | Place individual Fallen, shamans, Fetishes or Fetish shamans. |
| 19–21, 24–28 | Resolve maggots, eggs, nests and Act V families from the difficulty pool with a base class fallback. Indices 24 and 26 roll groups. |
| 33–36 | Roll 25%, 50%, 75% or 100% and choose a type from the seeded density roster. |

The marker seed, family fallback and group sizes are approximations.
Special water encounters, nest scripts, NPC markers and dead-body
markers still need separate handling. Ordinary monsters on a preset
retain normal rank so Fallen can be revived. With seed 0x01403123,
the Stony Field gateway test checks seven distinct ordinary Fallen
and four shamans via 0xAC. Neither class is in the Normal density pool
there. Engine tests cover all difficulties, Cold Plains re-entry and
Blood Raven uniqueness. Client animation and audio require separate checks.

### Named encounter markers in v0.18.114

Both indoor and outdoor maps expose level-local preset units. The
monster namespace starts with 734 MonStats rows, then 66 SuperUniques
rows, then MonPlace groups. Divider rows do not consume an ID.
The game converts codes 734–799 to SuperUniques.hcIdx and resolves
Class through MonStats.Id. Each identity spawns once per level.
Seal bosses, the Ancients and Baal waves keep their scripted triggers.
The Summoner uses an ordinary class marker. Missing quest markers
use walkable fallback positions. A displaced Hellforge keeps its
guardian nearby.

SuperUniques supplies fixed modifiers, MinGrp/MaxGrp and the three
difficulty-specific treasure classes. Ordinary named packs with a
nonzero group size add one follower in Nightmare and two in Hell.
Followers use MonStats minion1 where available. Leader rolls preserve
up to three fixed modifiers plus one or two additional rolls on higher
difficulties. Pack placement, random sequence and special-case
minion composition remain approximations. Resolving a table row
does not guarantee that its map marker exists or every modifier
has a gameplay implementation.

Quest credit for the Countess and Shenk requires the matching named
identity. Travincal uses 26, 27 and 29. Two leaders share class 345.
The Durance uses 28, 30 and 31. See the [Council Member reference](https://theamazonbasin.com/wiki/index.php/Council_Member).
Tests check assignments on the gateway, fixed and random modifier
slots, ordinary versus named loot selection, repeat population and
the Hellforge fallback. Client presentation remains unverified.

### Elite and hireling assignments in v0.18.113

S2C 0xAC keeps the 13-byte header. Byte 12 counts the entire record.
The gateway rejects lengths below 13. For ordinary units without extra
data it still appends 0x01 for neutral mode. For extended records the
engine writes the Switch body directly. The gateway preserves it before
appending three 0x9F rate updates.

The Switch 1.0.35.0 handler loads length at 0x2efe18 (08304039),
starts at +13 at 0x2efe2c (1c340091) and masks the low nibble at
0x2efe3c (080d0012). The branches at 0x2eff28 (e9030034) and
0x2f003c (69040034) skip the optional component and type blocks.
The inferred LSB-first body for an elite or hireling is

- Mode 1 in four bits, components absent, type block present.
- Champion, Unique, SuperUnique, Minion, Ghostly and two zero bits.
  The last two flags map to 0x200 and 0x400 at 0x2f03e4 (0a408052)
  and 0x2f0480 (09808052). Their gameplay meaning is unconfirmed.
- Optional SuperUniques.hcIdx (16 bits), nonzero MonUMod bytes,
  a zero terminator, then a stable 16-bit name seed. See 0x2f04c0
  (0b028052), 0x2f05e8 (ec692d38) and 0x2f06a4 (0b028052).
- Owner bit and, for hirelings, the 32-bit player GUID at 0x2f07cc
  (0b048052). Three remaining optional blocks are absent.

The name seed derives from game seed and GUID so returning viewers
do not change combat or loot rolls. Fixed identities cover seal leaders,
Baal waves, the Ancients and selected quest encounters. See v0.18.114
for map markers. Random names and component variations remain approximate. Packet tests verify framing and decoded fields.
Rendering, client effects and gameplay sound remain unverified.

### Controller running in v0.18.197

Deploy the gateway and engine together. Version 2 would ignore a
16-byte request and leave the gateway waiting for a reply.

In Switch 1.0.35.0 the call at 0x2b3110 (`e8680894`) returns the
packed stick word. The sender selects 0x42 at 0x2b3118 (`40088052`)
and writes the word at offset one at 0x4b8d0c (`f5130478`).
The encoder scales magnitude by 31 at 0x4cd5a8 and 0x4cd5c0
(`01f0271e`, `0508211e`). At 0x4cd5d0–d8 (`29751e53 09250833 69621933`)
it packs the high byte with two angle bits, five magnitude bits
and one flag. The decoder writes that flag at 0x4cd7f4 (`69000039`).
For nonzero magnitude the client checks it at 0x4b6e0c–14
(`e8034039 a8010034 75008052`). The set branch selects mode 3.
Other selections include 6 at 0x4b6e74 (`d5008052`) and 2 at
0x4b6eb8 (`55008052`). We interpret mode 3 as running.

Preserve all bits for peers. Charge at most once per simulation tick
with a committed step outside town, bit 15 set and bits 10–14 nonzero.
A held stick with no position change and a blocked step cost nothing.
TestAnalogRunFlag covers these cases, full walking deflection, a stop
with angle bits set, minimum and maximum running deflection, multiple
steps per tick and the peer packet. The server does not extrapolate
running between reports or change client speed at exhaustion.

### Time between controller steps in v0.18.241

On v0.18.240 a character running one subtile every two ticks could
regenerate the entire step cost on the intervening tick. The player
also regained full defense and blocking during that tick.

An accepted 0x42 running step now covers the time to traverse one
subtile, rounded up to whole frames at 25 Hz. Use CharStats RunVelocity
plus WalkVelocity times the unit's velocity percentage bonus. At base
speed this gives two frames for a straight step and three for a
diagonal. See [movement and stamina](https://d2r.org/mechanics/run-walk).
The timer counts down after combat. A new step replaces the timer.
A duplicate position cannot extend it. A stop restores defense
immediately and preserves any cost already incurred that frame.
Path movement continues to count its own committed steps.

The estimate never advances the player's coordinates or multiplies
a charge by a position correction's distance. Longer gaps, partial
stick deflection and the client's exact animation phase remain
unverified. The existing armor and shield calculation is unchanged.
Base drain per frame outside town is twice CharStats RunDrain in
256ths. TestSpacedAnalogRun alternates adjacent cells every two
ticks for 32 frames. A Sorceress goes from 128 to 123 stamina and
an Assassin to 125. Both recover to 128 after stopping.

### Running defense and shield blocking in v0.18.240

A player who moves on a running path or reports an accepted running
stick step is a running defender for that simulation tick. Ordinary
melee attacks within reach and missiles that collide skip the accuracy
roll. The projectile still has to reach the player. Apply one third
of the final shield block chance after the 75% cap, rounding down.
A 44% chance becomes 14% and 75% becomes 25%. Retain evasion,
damage reduction and resistance checks. Monster blocking is unchanged.
See the Arreat Summit guides to [running](https://classic.battle.net/Diablo2exp/basics/controls.shtml)
and [blocking](https://classic.battle.net/diablo2exp/basics/characters.shtml).

The final path step counts even after the path is removed. An explicit
stop cancels the running defense penalty without refunding the step's
stamina. A stationary stick report alone, a blocked move and a teleport
do not initiate a run. Crossing an outdoor seam carries the step onto
the new level. The flag expires after combat. The server does not
extrapolate movement between position reports. Exact timing relative
to the client's intermediate animation frames remains unverified.

The hostile running step test covers stick and path inputs, a
stationary report, stopping, shield caps, a high-defense target and
both attack resolvers. The analog position test covers blocked terrain
and outdoor transitions. TestAnalogRunFlag covers the gateway inputs
and stamina accounting.

### Combat and death across room boundaries in v0.18.264

Check the monster action coordinates at 0x69 offsets 6 and 8 and
player pose coordinates at 0x0D offsets 7 and 9 before delivery.
Prepend 0x07 when the room exists but is inactive. Skip an action
outside known rooms and keep parsing the batch, including any 0x2C
sound that follows. A rejected body assignment cannot supply a pose
or an existing-body link (0x74 with flag zero).

The owner's admitted action 8 records the lethal position. Previously
the delayed action 9 could use the previous movement report instead.
Queue the final pose for the owner even during loading. Observers
need a visible assignment, a position within the 90-subtile radius
and a room covering the death site. The 0x18 life update still starts
the timer. The manual and automatic return rules are unchanged.

TestCombatRoomDelivery checks room ordering, removal of walk history,
sound framing, observer visibility and body links. TestDeathReturn
uses a generated Blood Moor encounter with a stale movement report
and checks that both return paths preserve the initial death position
through action 9. These are server delivery checks.

### Peer visibility in v0.18.263

The game-wide roster is independent of the visible player units. For
engine games the gateway now limits initial 0x59 assignments and
direct 0x24 stick reports to the same circular 90-subtile radius as
the engine. At offsets (54,72) a peer is in range. At (55,72) it is
outside. Engine visibility events can arrive before local position
echoes, so the engine decides range for its own assignments.

The viewer must have the destination room before a peer assignment
or stick report. Prefix 0x07 when the room exists but is inactive.
Discard an unknown destination. After removal, wait for a new assignment
before delivering 0x24, 0x0F or peer 0x15. On a warp, check which
screen still has the departing unit before sending its removal.

TestPeerVisibilityWindow uses a generated town and simulated observers
to exercise the boundary, re-entry, room ordering and same-level warp.
It checks outgoing packets. Rendering after separation remains unverified.

### Peer assignment in v0.18.262

The first engine visibility update and the gateway's town roster can
arrive in either order. Both used to emit 0x59 for the same peer.
A replay on seed 0xf376e714 confirmed that each client receives a
peer assignment on the first tick even after the gateway introduced
both characters.

Track assigned peer IDs per viewer under worldsMu. The first source
sends 0x59 with 0xA8 alignment. Suppress further assignments until
0x0A removal, disconnect or a level transition. A same-level warp
refreshes both sides at the new positions. The local character and
shared stash registrations use separate paths. TestPeerAssignmentOrder
covers both join orders and disappearance followed by re-entry.
TestOutdoorPeerTransition checks old and new neighbors across a border.

### Queued movement seen by other players in v0.18.261

In engine games, the gateway no longer announces a requested point or
moves its own position tracker to the destination on receipt. The
engine sends a known peer one 16-byte 0x0F for each committed player
step, including a final step, an entity approach or an automatic
pickup walk. A stationary or blocked path emits no step. Forced
relocations still use 0x15. Direct stick reports still use 0x24.

On Switch 1.0.35.0 the handler at 0x2e6f40 reads halfwords at offsets
9 and 7 (0x2e6f54 28904078 and 0x2e6f60 29704078). It passes offsets
12 and 14 (0x2e6f6c 21184079 and 0x2e6f74 821e4079) to the position
routine at 0x4b63c0 (0x2e6f98 0a3d0794). It then reads the action at
6 (0x2e6f9c 801a4039) and calls 0x4b6ad0 (0x2e6fb0 c83e0794).
Selectors 1 and 23 read the first two arguments at 0x4aa90c and
0x4aa914 (d30240b9 d60a40b9) and 0x4aa648 and 0x4aa64c
(d30240b9 d60a40b9). We interpret 7/9 as the walk or run destination
and 12/14 as the starting position. Both cells require room admission.

The owner's 0x15 flag-zero echo updates gateway coordinates and the
active room window without sending a position correction back to the
client. TestPeerPlayerSteps checks both movement modes with two clients
on a generated town map. TestPeerStepRooms and TestLocalWalkRoomWindow
cover boundaries, unknown cells and the following sound packet.

On 2026-12-30 a Harbor host running Switch 1.0.35.0 on firmware
23.0.1 observed a second, lightweight client in a private Normal game
on v0.18.261. In Rogue Encampment (seed 0xf376e714), the guest walked
from (3992,4947) to (4000,4939) across a room boundary and ran back.
The host saw about 1.33 s of walking and 0.85 s of running. A replay
of the same seed produced eight diagonal steps each way, spanning
30 and 20 ticks respectively from first to last step at 25 Hz.

In five further trials the guest reversed from walk to run after
720 ms. The host saw a turn short of the goal and a stop on return
each time. The guest also followed the moving host with 0x02 and
0x04 and stopped nearby. TestPeerRoomReversal checks the peer's
step origins, destinations, modes, turn and stop on that seed.

These observations cover one receiving screen in town. An earlier
trial had a delayed start, and some disk captures had gaps up to
720 ms. The five repeats used in-memory sampling. They do not establish
behavior under network stalls, in combat or on physical hardware.

### Entity approaches in v0.18.260

The 214-byte Switch walk and run requests (0x02 and 0x04) keep the
32-bit unit type and GUID in the nine-byte engine command. A queued
entity approach resolves both fields in the current level before
each step. An invalid initial selection leaves the prior path and
pending pickup intact. A point command still has a fixed destination.

For a player or monster, stop at zero melee distance with line of
sight. For an object, ground item or level warp, stop within one
cell. Movement alone never operates a device, collects loot or uses
a warp. A dead, removed or out-of-view target ends the approach.
Turning preserves the time owed for the previous step.

TestEntityApproach moves a second player back into contact on a
generated town map. Both commands must stop without an extra step.
Engine tests cover turns, target loss, mismatched types and timers.

### Running and stick movement in v0.18.196

The point and entity paths retain the walk or run choice from 0x01–04.
Only a successful run step outside town charges stamina. Mark the frame
before removing a completed path so the last step counts. A 0x42 stick
report carries a direction and position without an explicit run opcode.
Count an accepted position change as movement for recovery. Do not infer
running from the distance between reports. At zero stamina, movement
prevents recovery until the character stops.

The frame cost uses the [Arreat Summit armor and shield rule](https://classic.battle.net/Diablo2exp/basics/characters.shtml)
with speed penalties from Armor.txt for intact equipped gear and
ItemStatCost 154. The [Basin drain reference](https://d2.lc/AB/wiki/indexdd2c.html)
describes the one-unit minimum in 1/256 stamina and the potion, town
and shrine exceptions. See also [running controls](https://classic.battle.net/Diablo2exp/basics/controls.shtml).
The signed fraction carries across movement and recovery. Version 0.18.196 treated all
stick reports as position only. See v0.18.197 above for the run flag.

TestRunningStamina exercises consecutive single-step paths, stick reports,
exhaustion and recovery after stopping. The Zig test covers armor and
shield weight, drain reduction and temporary protection.

### Character resources and starter skills in v0.18.195

A positive saved maximum means the corresponding mana or stamina pool
was initialized. Preserve zero through roster load, difficulty selection
and AddClient. Without a saved maximum, use the class default and fill
an unspecified current value. Clamp excess to the maximum. Health and
death handling are unchanged. TestResourceRejoin checks a level-one
Sorceress before the first regeneration tick, including a file reload.

The opt-in starter kit stores CharStats StartSkill on the equipped
weapon. Fire Bolt (36) on the Sorceress short staff and Raise Skeleton
(70) on the Necromancer wand use rank one in the existing StaffMods
format. TestStartingWeaponSkills checks selection and removal, then
queries the backpack item. The default portal tome and existing saves
are unchanged. See the v0.18.223 trial results below for client coverage.

### Repeated cursor cancellations in v0.18.194

TestControllerCursorTravel interrupts a backpack key pickup on the
outbound warp and a rune pickup on the return warp. On v0.18.193 the
second cancellation displaced the first GUID, letting a delayed five-byte
0x17 drop the key stack. Each restored StoredItem now carries its own
session-only flag. Grid moves retain it. A matching held cursor or a
validated explicit cell can still drop the item. The flag is absent from
saves and ground records. The test checks both late requests, an explicit
rune drop, the saved key count and a fresh held drop.

### Interrupted inventory moves in v0.18.193

In a private Harbor game on v0.18.192, a regular character died while
holding a full Tome of Town Portal. After returning to camp and closing
inventory, the tome appeared on the ground without pressing Y. Picking
it up restored all 20 scrolls. The exact client request was not captured.

The first death tick now cancels the cursor reservation and sends the
original private grid cell with action 4. Travel still uses LoadAct for
private grids. Shared selections return through their stash owner.
The client record remembers the most recently cancelled GUID. A five-byte
0x17 for that GUID with no selection is ambiguous and ignored. Selecting
the item again or dropping it from its explicit cell remains valid.

TestDeathReturn and TestControllerCursorTravel reproduced a remove and
ground spawn on the old engine after a delayed five-byte release. They
check restoration, stale cursor and GUID-only requests, and deliberate
drops by cell or after a fresh selection.

### Shared cursor with full private storage in v0.18.192

When no private grid had room for the held item, the server skipped the
local action 4 that ends selection. A removal and a shared owner insert
alone had previously left a cursor image on Switch. Keep the existing
free-space path. Otherwise choose the first personal stash rectangle
overlapping the fewest items. Send 0x0A for those items, the local
0x9D action 4 for the held item, its removal, then the original personal
items and their socket attachments. Reserve packet space before committing
the operation. This sequence changes only the owner's display. It never
moves the covered items in the engine or the saved character.

TestSharedCursorFull fills all private grids. It checks returning an item
to the shared tab, changing areas and dropping the item through the staged
save path. It checks Switch translation, stable socket and host GUIDs,
the original private cells, engine snapshots and saved ownership counts.
The full-grid display still needs client confirmation. Shared tabs remain
experimental and disabled by default.

### Cursor reservations after travel in v0.18.191

LoadAct replayed a held item in its original grid while the server
still reserved the cursor. A subsequent Y drop of another item failed,
and a delayed 0x5C with page 255 and position 0 could drop the old
selection, even from a personal stash in another area.

After all destination landings succeed, release the cursor before
transferring the player. Keep the saved grid, stack and GUID unchanged.
The private grids replay during LoadAct. For shared tabs, close the
local selection, retire the local representation and restore action 4
under the original tab owner. Recalculate carried charm effects before
copying the player. Rejected transitions keep the reservation intact.

TestControllerCursorTravel covers a quest-locked transition followed by
successful travel from each grid, stale release, dropping another item
and checking the saved stack. TestDeathReturn checks a selected starter
tome through death and town revival. TestCarriedCharms checks the skill
cost after a selected charm returns to the backpack. These are server
and packet checks. The shared-tab cursor graphic with no room in any
private grid remains unverified on the client.

### Player displacement in v0.18.190

Keep movement flags until all viewers have received the frame. Clearing
them at timer dispatch lost pre-tick skill movement for nearby players.
The caster already had a queued 0x15 with flag 1. The gateway suppresses
the local flag 0 echo and forwards the peer update with flag 1.
TestPeerTeleport casts skill 54 in Blood Moor and checks the translated
landing for the caster and a nearby observer, no duplicate in the next
two frames and no update to a third player in town.

Player knockback lifts the old occupancy stamp and checks terrain across
the entire footprint plus both axial steps for diagonal movement. Live
unit presence blocks the center as in player pathfinding. A shoulder can
overlap a monster when Smite pushes the player away from a pack.
Blocked hits keep the previous position, pickup and path. A clear push
lands exactly one cell away and cancels pursuit of the item. The hostile
knockback fixture exercises blocked and successful pushes with a pending
movement timer. Teleport still searches for a free landing near its target.

### Monster displacement in v0.18.189

A command can push a monster before the simulation advances. Pursuit
previously reversed the push before either client saw a coordinate change.
After a clear step, discard the charge and path, synchronize the rider and
reserve the normal step time, preserving any longer movement deadline.
The next visibility pass must see the displaced position even at high
speed. Each viewer gets one 0x67 walk from its last known position.
Forced movement gives no pursuit direction or fractional time credit.

Player and hireling Bash (126) now share the weapon hit path. MonStats2
mKB gates Bash and equipment knockback. Stat 81 rolls once on eligible
hits using small (100%), large (25%) or default (50%) flags. Exclude the
inactive weapon and capture the modifier at missile launch. Multiple Shot
uses its existing central-arrow trigger mask. Smite and Grizzly retain
their own push. A Sand Leaper cannot recoil twice from one Bash.

The hostile knockback tests cover the pre-tick reversal with two viewers,
resumed pursuit, a blocked hit, size flags, immunity, hand choice and
missile snapshots. TestPsychicHammer checks both target modes for an
unexpected second movement. The one-cell walk and its timing are server
approximations. Exact retail animation and displacement remain unverified.

### Telekinesis and Barbarian searches in v0.18.188

Skill 43 now receives type 2 entity commands before the ordinary object
interaction branch. It checks the skill radius, sight and target eligibility
before billing. Supported objects use the existing interaction handlers,
including their lock and state checks. Type 4 requires a known, unexpired
gold pile or belt-eligible item. Monster casts use Skills.txt lightning
damage and Param2 knockback. A location command can select a nearby enemy.
The knockback uses the existing one-step displacement rule. Exact hit
recovery and object animations have not been compared with the client.

Skills 131 and 142 validate a selectable corpse within eight subtiles
before paying mana. Ground aim ranks reachable bodies by distance to the
cursor. Both outcomes retire the body and its collision. Find Item adds
one percentage point per hard Find Potion point to classic calc1 and
passes bypass_no_drop through RollOpts to the treasure resolver. Ordinary
kills retain their NoDrop rolls.

The skill coverage test now has no name exceptions for active class skills.
The utility searches tests check Council drops, denial, single consumption,
object commands, damage and knockback. TestUtilityPickup checks the
ground removal, sound event and saved inventory for repeated pickup commands.

### Decoy and bone barriers in v0.18.187

Skill 28 creates a stationary, targetable class 356 at the requested
position. Its life uses the caster’s maximum life, calc3 and calc1.
Resistances use aurastatcalc1–4 and the deadline uses calc2. A successful
cast replaces only that player’s previous Decoy.

Skills 78 and 88 create destructible class 344 sections with the normal
monster collision footprint so both players and enemies must path around
them. Bone Wall extends from the cursor perpendicular to the cast direction,
stopping each side independently. Bone Prison accepts a hostile unit or
searches within six subtiles of the cursor. Sections use difficulty-specific
base life, calc1 synergies and a 600-frame lifetime. The first successful
placement pays once for the cast. Neither skill creates usable corpses.
All three skills reject town casts and clean up on owner death or travel.

The stationary barriers simulation covers targeting, billing, blocked
terrain, life, removal and collision cleanup. TestStationaryBarriers checks
0xAC placement for coordinate and unit casts. The eight-section ring,
search radius and simultaneous wall placement are implementation choices.
Retail spacing, growth timing and visual effects remain unverified.

### Skeletons and Valkyries in v0.18.186

Raise Skeletal Mage (80) snapshots a seeded element and the sumsk1calc
rank (minimum 1) on class 364. Its A1 launches one of necromage1–4 from
the pet with owner credit, friendly filtering and skill 338 flight.
Poison uses the missile duration. Both skeleton types evaluate their
aurastat columns with the summoner’s skill book, including Skeleton Mastery.
The skeletons and Valkyrie take their attack delays from MonStats.

Valkyrie (32, class 357) scales life and resistances with Decoy, uses
the owner's level and inherits hard points in Dodge, Avoid, Evade and
Critical Strike. The temporary MonEquip loadout uses calc2 for item
level and the highest eligible row for each slot. Only the pet receives
the resulting stats and weapon. No gear goes through player saves.

The hostile summoned companion test exercises a corpse cast, four
missile types, mastery bonuses and gear thresholds. TestSummonedCompanionValkyrie
covers recasting and inventory isolation. Exact retail random selection,
visual matching of mage hands to missiles and animation timing remain
unverified.

### Necromancer summons in v0.18.185

The existing single golem slot covers skills 75, 85, 90 and 94. Direct
casts now place at the selected point. Replacement and billing follow
successful placement. Summon life uses calc1, with Golem Mastery and
synergies from the summoner's book. Skeletons and skeletal mages also
apply their life multipliers and Summon Resist.

Clay melee contact reduces attack and movement rates for 750 frames.
Blood drains physical damage actually dealt and shares the recovery
with the owner. Healing potions and rejuvenation transfer a fraction
of actual healing back. Iron applies thorns and material modifiers.
Fire absorbs incoming fire through the direct damage path and pulses
Holy Fire against hostiles with summoner credit.

Iron requires an entity cast (0x06 or 0x0D, unit type 4) against a
known, visible ground item within 40 subtiles. Weapons and armor need
bit 0x02 of bitfield1 and no quest flag. Removal cancels pending pickup
and sends 0x0A to observers without a pickup sound. The private save
record uses container 255, BodyLoc for the cast rank and the existing
item fields for the material. The engine restores after equipment
bonuses and retries blocked placements. Death, unsummon and replacement
clear the record. Older builds cannot load this new container.

TestGolemCompanion covers casting, rejoin and replacement through the
engine. TestGolemCompanionPrivateSave checks shared stash separation.
The hostile golem companion simulations check rejection, damage,
ownership and expiry. Slow duration, cast range and absorption order
are estimates. Item-triggered skills and all healing sources have
not been verified for parity.

### Assassin shadow combat in v0.18.184

Summons 268 and 279 use MonEquip rows for classes 417 and 418.
The first unlocked row per slot supplies the quality and base choices.
Empty head and torso codes use the summoner's equipped base type.
Rolls use an independent seed, with item level from skill parameters
5 and 6. The owner holds transient claw data and a separate charge
array keyed to the current shadow. Replacement clears both. No shadow
items enter inventory or character saves.

Warrior checks both selected hands on each decision. Master chooses
independently. The Switch gateway forwards monster 0x4D casts for the
six named MonStats attacks. Fists of Fire (259), Claws of Thunder (269)
and Blades of Ice (274) build charges on hits. Finishers reuse the
martial arts release code with owner credit. Dragon Claw (260) checks
the original target and contact again before the second strike. Dragon
Flight (275) requires a free landing and observes a cooldown. Blade
Fury (266) launches missile 506 with weapon stats captured at launch.

The shadow companion simulations cover rank thresholds, isolation from
loot rolls, charge expiry, target changes, projectile damage and flight.
TestShadowCompanion checks both summons through player commands in the
Blood Moor. Skill weights, rank scaling, attack timing and exact affix
distributions remain estimates. Support for copying other Assassin
skills and client animation fidelity remains unverified.

### Druid wolf and bear companions in v0.18.183

Skills 227, 237 and 247 use the caster level and skill damage tiers.
The Dire Wolf life bonus and Grizzly damage bonus use the summon-time
skill book. Elemental resistances rise by five points per rank after
the first, capped at 85 from the summon skill. Life uses the upper
MonStats bound. The separate limits remain five, three and one.

Spirit Wolf converts physical damage to cold before resistance and
applies a resist-adjusted chill. A Dire Wolf outside melee can pursue
a visible selectable corpse. Feeding removes it once and starts skill
314 for 500 ticks (+100 damage percentage points). State 138 uses the
first additional bit of the widened internal visibility mask. The wire
layout for state add and removal stays unchanged. Grizzly can select
rank-one BearSmite (326) and apply displacement and stun to non-boss,
non-quest targets. The Switch gateway forwards monster 0x4D casts for
292, 314 and 326. Idle wolves use a checked landing near their owner.

The hostile wolf companion simulation covers scaling, recall, corpse
eligibility, state expiry, physical immunity and stun. TestWolfCompanion
checks command-driven replacement across all three pools and cast
translation. Recall distance, feeding cadence, Smite selection and
50-frame base chill are estimates. Client rendering and retail timing
remain unverified.

### Summon families and Druid support in v0.18.182

Carry the skill ID through summon resolution. Apply passivestat entries
to the created unit and convert Skeleton Mastery life from 1/256 HP
to whole points. Exclude summon rows from player passive adjustments.
Apply the shadow skill’s attack, defense and attribute entries to the
shadow. Classes 417–418, 422–424 and 425–427 form three separate
one-slot families per player. Place the replacement before eviction.

Spirits refresh skills 296–298 on nearby party members and their mobile
pets. The strongest rank of each skill applies. Track Oak Sage’s extra
maximum life as a reversible buff delta so equipment changes update the
bonus and character snapshots omit it. Send recipient states 147–149
and source states 163–161 respectively.

Vines cast through 0x4D. Skill 294 slows the target with state 24 and
launches radial missile 474 with poison patches from 475. Skills 307
and 325 use the 45-frame activation in missiles 498 and 540. Recheck
corpse availability, range, line of sight and missing life or mana at
activation. Clear pending corpse targets during area transfer.

TestSummonFamily and TestDruidSupport cover controller commands,
replacement, spirit state changes, base life snapshots and the poison
cast. Simulation tests cover party and range changes, resource caps,
corpse contention and poison attribution. Vine movement, targeting
and trail geometry are approximations. Shadow equipment and full
skill selection remain unverified.

### Assassin traps in v0.18.181

Group classes 410–413, 415 and 416 by the owner's assassintrap pet
type. Use the placement skill's petmax (5). Evict the oldest active
trap only after the replacement has been placed. Store the skill book
at placement, including the effective rank and hard points used for
synergies. Exclude these pets from enemy targeting and generic casts.
Remove them on owner death, departure or expiry. Projectiles already
in flight retain the player's GUID and can still earn kill credit.

Read calc4 on attack skills 281, 306, 311, 312 and 313 for firing
limits. Each successful attack spends one shot, including all bolts
in a fan or pulses in a single Inferno burst. Use AIParam4 for sight
range and AIParam3 for reload. Death Sentry uses 312 only when a
selectable corpse can hit a visible hostile. Use its split physical
and fire damage, consume the corpse once and use 324 as the lightning
fallback. The Switch gateway forwards 0x4D for all six attacks.
Blade Sentinel uses skill 257 duration and base physical damage,
SrcDam for weapon contribution and missile 392 for radius and NextDelay.

TestAssassinTrapEncounter places all six traps through client commands.
Simulation tests cover mixed caps, owner isolation, charges, returning
blades, corpse exclusion and projectile attribution after expiry.
Fan geometry, Inferno pulses, blade speed and targeting cadence are
approximations. Packet tests do not verify client visuals or sound.

### Act V catapult fire in v0.18.180

In areas 110, 111, 112 and 117, spawn destructible catapults (497–500)
at assembled map markers. Bind each observation point (516–519) to
the closest launcher with matching orientation within 128 subtiles.
Keep the binding when the launcher dies so another launcher cannot
inherit its targets. Observation points have no combat unit or collision.

For each ready launcher, pick the living player closest to one of its
points within spotter AIParam2. The launcher uses 0x6C action 10.
At the original target cell, send a temporary 0xAC spotter and a single
0x4D cast with identical origin and destination. Remove the spotter
when the shell expires. A late viewer does not restart the warning.
Apply the difficulty bonus to the spotter skill rank. The shell
continues for its 25-frame missile range even if the launcher dies.

Skills 287 and 288 emit charged bolts and airborne spikes that leave
one-use fire traps. Skill 303 chills in a three-subtile radius. Skill
304 emits poison clouds. Skill 305 deals impact damage and leaves
burning ground. Keep hit tracking alive when the last parent expires
and its children enter the missile queue in the same frame.

The launcher pairing, targeting, equal skill weights, reload interval
(launcher AIParam1 plus spotter AIParam3), dispersion and bolt damage
scale are inferred. TestCatapultEncounter checks cast coordinates, ranks
and removal in four generated areas. Simulation tests exercise the five
payloads, dodging, death during flight and spotter ownership. Client
rendering and timing relative to retail remain unverified.

### Baal’s throne and chamber in v0.18.179

In area 131, use seated Baal (543) as the encounter origin. The
entrance can be over 200 subtiles away. Check for a living player
and blocking hostiles within 40 subtiles at the interval in AIParam1.
Exclude the seated actor, allies and stationary scenery. Spawn the five
named groups in front of the throne. While enemies remain, Baal can
consume a nearby corpse (285) or curse a visible player with Decrepify
(87), Defense Curse (309) or Blood Mana (310). Forward these casts
through 0x4D. Skill 285 uses the percentages in Param1 and Param2.

After the last group, replace 543 with the departing actor (559).
Open object 563 in mode 2 when the actor reaches the stairs or after
50 frames if blocked. Gate all transfers to area 132 on that transition
and the existing Keep eligibility check. Object 569 leads back to 563.
Use Objects.txt Id for population metadata and Switch 0x51 visibility
and mode checks. The Expansion divider shifts row numbers and previously
caused the gateway to discard the chamber portal and frozen Anya.

Generated area tests exercise both directions on all three difficulties
with seed 0x01403123, clearing nearby enemies programmatically between
waves. TestThroneEncounter checks the closed portal and Baal’s cast on
approach. TestExpansionObjectIDs checks the gateway against the data
table. Room radius, cast priorities, pack positions and departure timing
are approximations. These tests do not establish client animation timing.

### Outdoor siege markers and field allies in v0.18.178

Use the assembled level's monster markers in areas 110, 111, 112 and
117 for barricade doors (432–433), towers (435), field barbarians
(522–523), walls (524–525) and Imp huts (528). Reserve their footprints
after the prisoner pens and before density packs. Skip duplicate
interior presets. A blocked marker can move to a nearby clear footprint.
Start these areas asleep so preloading neighboring terrain cannot launch
offscreen fights. The usual 128-subtile wake check arms nearby actors.

Field barbarians have Align=1 and fight hostile monsters independently
of pet ownership. They can draw hostile attacks, stay in the area and
leave no loot or usable corpse. Towers check for an eligible Imp every
40 frames. Mounted Imps can cast Inferno and dismount on destruction.
Doors, walls and towers resist forced movement. Prison doors retain
their separate rescue rules.

Griswold, the Smith and Hephasto pursue and use primary melee damage.
Trapped Soul monsters (403–404) can use either attack in contact and
stay rooted. This does not change Trapped Soul scenery objects. The
Seven Tombs illusion is noncombat scenery without an NPC menu.

TestSiegeEncounters and TestActGuard cover area assignments and attack
packets. TestSummitEncounter follows 0x67 movement and 0x15 landing
coordinates when attacking the Ancients after a portal reset. Engine
tests check initial sleep and wake, both allied classes, tower rider release
and Trapped Soul contact. On seed 0x01403123 room sampling found all
25 field barbarians in 110 and 24 towers in 111 after the change,
up from zero of either. Barbarian decision parameters, Griswold's
run threshold, secondary attack probability and tower rider search
radius are inferred. Client presentation remains unverified.

### Diablo combat in v0.18.177

Diablo (243), Diablo Clone (333) and Uber Diablo (705) use their
MonStats skill ranks and a shared decision loop. MonAI has no weights
for these rows. The engine cycles eligible skills in table order and
allows melee attacks at contact. Skill selection, the melee probability,
charge timing, prison placement and duration are approximations.

- DiabLight (193) launches missile 172 every two frames for 40 frames
  after windup, with physical and lightning components. Losing the
  target or sight interrupts the stream.
- DiabCold (194) applies magic damage at contact and a 200-frame
  chill before resistance. DiabFire (195) shares a single hit ledger
  across 64 radial missiles and reads fire damage from missile 176.
- DiabWall (197) leaves hostile physical and fire damage along the
  flight path. Player-triggered trails retain their original targeting.
  PrimeFirewall (188) uses the perpendicular flame makers.
- DiabRun (198) checks the lane before starting and collision at each
  step. Its physical damage comes from the skill on contact.
- DiabPrison (199) attempts eight destructible sections (340–343)
  without displacing blocked sections. Sections expire after 250 frames
  or caster death and leave no loot or corpses. Recast delay is 500 frames.
- Diablogeddon (349) uses state 145 and schedules delayed impacts (670)
  and flames (674) around the moving caster every eight frames.

The gateway accepts room-checked 0x4D monster casts for these skills.
TestDiabloCombat checks Uber Tristram casts and projectile counts. Engine
tests cover all three classes, hostile damage, prison removal, charge,
chill, Prime Firewall and falling rocks. Switch rendering and sound
for these attacks remain unverified.

### Arcane Sanctuary and Act II melee in v0.18.176

The Summoner (250) uses MonAI attack, curse, element and retreat rolls,
distance thresholds and separate timers for Frost Nova (40 frames) and
VampireFirewall (120/100/80). The gateway forwards monster 0x4D casts
for skills 44, 47, 55, 72 and 170 with nonzero rank and room checks.
Nova targets the caster. Weaken uses the existing area curse path.
Fire Wall starts at the target. Two makers (130) travel perpendicular
to the cast, stop at cover and lay stationary flames (131) for 90 frames
each. Fire resistance and fractional damage apply per overlapping flame.
Vampires can also use skill 170 in their rotation.

MaggotLarva (180–184, 680) uses separate approach, circle, stall, attack
and recovery parameters. FlyingScimitar (234) uses its own approach,
circle, stall and attack parameters. Charge uses the A1 event from
seq_pinheadsmite and rechecks contact at impact.

TestSummonerCombat checks the Arcane Sanctuary encounter and Switch
translation. TestMaggotPursuit covers hatchling movement. Engine tests
cover the three difficulties, wall orientation, expiry, resistance,
curse application, cooldowns, recovery and avoiding a scimitar swing.
Decision order, element preference, flame overlap and the use of
Charge on contact are inferred. Client effects and sound remain unverified
for these encounters.

### Andariel and Izual combat in v0.18.175

Andariel (156) and Lilith (707) use the four difficulty-specific AI
parameters for melee spray, hesitation, ranged combat and spray choice.
The server reads the SC events of seq_andarielspray. One 0x6C action
with selector 5 starts the sequence. At base speed the nine event 2
rows release missile 32 on frames 4–12. The aim stays fixed during the
sweep. Stun, freeze, loss of the target and relocation cancel pending
releases. The single bolt (201, A1) uses missile 203. Both attacks
read physical damage and poison rate and duration from Missiles.
At rank one the spray deals 7–10 physical damage per hit plus poison
over 400 frames. The bolt deals 5–7 plus poison over 800 frames.

Izual (256) and Uber Izual (706) use the melee and ranged Frost Nova
chances separately. A nova emits 64 rays with one hit per victim.
After the attack delay and aip5 recovery, aip6 determines the melee
burst length. A target that stays out of reach can trigger another
nova after one pursuit interval per outstanding swing. Uber Izual
casts Chilling Armor (60, state 20), gains 140 percent defense for
6,450 frames at rank 20 and fires missile 264 back at a visible
attacker after a damaging missile hit. The response is queued until
the active missile list has been compacted. MonTeleport (184) uses
the existing boss cooldown and checked landing search.

TestActBossCombat checks the cast action and server missile timing
in areas 37, 105, 133 and 135. Combat tests cover poison, interruption,
nova range and recovery, cold retaliation, armor expiry and teleport
cooldown. Spray angle, hesitation timing, pursuit timeout, retaliation
conditions and teleport thresholds are estimates. Client rendering,
audio and frame parity remain unverified.

### Worldstone Keep idle attacks in v0.18.174

BaalTaunt (545) is a remote cast origin. The server excludes it from
ordinary spawns, including the area 123 umon entry. It occupies no
cell, has no combat target, and leaves no corpse or loot. In levels
128–130, each living player has an independent stationary timer.
Position changes, death and level transitions reset it. A cast locks
the player's current position. It continues there if the player leaves.

The server resolves skill 284 and its missile chain from the tables.
Controller 546 lasts 75 frames. After 25 frames it releases either
lightning via 654 to 547 every three frames or poison via 655 to 549
every 45 frames. Bolts share a ten-frame NextDelay. Drifting clouds
share a hit set per pulse and apply poison over 50 frames. Hostile
collision, line of sight, resistance and damage handling still apply.

Nearby viewers receive a transient monster assignment (0xAC), a
coordinate cast (0x4D) and removal (0x0A). The translator requires
matching source and destination and a valid room for the cast.
An observer arriving after launch does not replay the warning.
TestBaalTaunt checks the three Keep floors with ranks 1, 4 and 8.
Combat tests exercise the independent timers, both attack types on
all difficulties, moving out of danger and cleanup.

The interpretation of aip2 and aip3 as a 10–20 second idle window,
equal attack odds and projectile geometry are estimates. Client-side
visual selection, audio and exact timing need in-game comparison.

### Arreat Summit combat in v0.18.173

The altar in area 120 starts the existing guardian encounter. MonStats
AI Ancient now dispatches by skill. Each guardian uses a local decision
seed and the difficulty bonus from the monster skill book.

* Class 540 uses Whirlwind (151, state 174). The server checks a straight
  path past either shoulder, then rechecks each step for new obstructions.
  While moving it repeats the eight-row MonSeq sequence with hit checks
  at offsets 3 and 7 against a visible enemy in weapon reach.
* Class 541 uses the A1 throwing axe (525) and Shout (138, state 26).
  Normal rank 5 adds 140 percent defense for 1,500 frames. The bonus
  applies to nearby living guardians and expires independently of the
  caster. Expiry preserves other skill defense modifiers.
* Class 542 uses Leap Attack (143). The server reads S1 sequence events,
  checks the landing again at offset 11 and resolves one swing at offset
  13 if the original target is still in reach. A blocked landing cancels
  the hit. Offsets scale with attack speed.

The Switch translator accepts monster 0x4D coordinate casts for 132,
143 and 151 with positive rank. Both origin and destination must pass
the room guard. TestSummitRooms covers rejection and stream alignment.
TestSummitAttacks activates the altar and checks translated casts,
states and the axe action. TestSummitEncounter checks the party reward
and reset on all three difficulties. Combat tests cover stat expiry,
missile damage, obstruction and dodging.

The MonAI columns are unlabeled for Ancient. Decision probabilities,
Shout radius, lateral offsets, Whirlwind targeting and the meaning of
the individual leap events are estimates. Client rendering and exact
retail timing remain unverified.

### Pack movement in v0.18.271

When three monsters in line move together, a single frame of delay
can still release both followers at once. Check outstanding departures
against each viewer’s last known positions even after the simulation
clears its movement list. Retry only the same destination with the
original step direction. Preserve the 0x67 run selector 23 across
delayed frames and release by the last frame before the next action.
A changed path still uses the original turn and knockback handling.

The three-monster regression checks that two viewers with different
starting positions each get one 22-byte movement per frame until they
catch up. It also checks the unchanged simulation deadline and the
release limit. Client rendering during network stalls remains unverified.

### Mounted movement in v0.18.268

A mounted Imp keeps its own GUID, attached state 143, attack events and
last position per viewer. For a live, reciprocal mount at the same cell,
use the beast’s movement rate, departure check, run selector and recorded
path for both units. A short relocation of the beast sends 0x15 for both.
The Imp’s initial boarding still relocates only the rider. A stale link
during a blocked dismount cannot supply movement.

The two-viewer pack test checks that a follower and rider wait for the
same occupied footprint, then receive matching 0x67 run steps or the
same two-cell turn after a sideways hit. It also checks a short relocation.
TestMountedEncounter uses the Frigid Highlands on Normal. On seed 10,
v0.18.267 moved the rider at tick 155 and the beast at 156. Require both
moves on the same tick with matching payloads after the GUID. On seed 5,
boarding coincides with a step. Require the rider’s landing to match the
beast’s destination. This verifies engine packets. Client interpolation
remains unverified.

### Siege Beasts and Imp riders in v0.18.172

SiegeBeast uses MonStats aip2 for melee chance, aip4 for delay,
aip3/aip5 for close and distant stomp, and aip6/aip7 for Charge
chance and velocity bonus. Charge (107) follows the checked straight
lane and finishes on A2 (0x6C selector 16). The sequence has an A2
event but no corresponding weapon damage row, so the server applies
the skill to A1 weapon damage. Stomp (301) rolls the skill's physical
damage for each visible enemy within aurarangecalc, including pets.
The physical resistance and hit recovery paths apply.

An ordinary Imp with Imp Teleport (330) can answer a call within aip1.
The nearest visible eligible Imp wins, with ties broken by GUID.
The rider gets attached state 143, shares the beast's position and
movement rate, occupies no separate cell and cannot be targeted.
Imp Inferno (282) uses Skills fire damage, a 100–120 frame duration
and missile 398. Death or loss of the mount stops the channel and
returns the rider to a checked cell. Blocked landings retry.

TestMonsterCharge/111 checks translated speed changes, movement
and impact in the Frigid Highlands. Combat tests cover five beast
classes on three difficulties, the stomp boundary and line of sight,
weapon damage on contact, rider selection, fire and dismount.
The AI parameter interpretation, charge reach, A1 fallback, instant
stomp timing, rider selection and three-frame flame spacing are
estimates. Client rendering and exact retail timing remain unverified.

### Defiler infections and resource updates in v0.18.171

PutridDefiler resolves Impregnate (300, srvdofunc 133) from MonStats
and the Pain Worm base from Skills.summon. We pair classes 546–550
with 551–555 by family offset and verify the resulting BaseId. The
Defiler selects the closest visible ordinary spawn, breaking ties by
GUID. It excludes other Defilers, Pain Worms, pets, bosses, inactive
units and infected hosts. In melee it uses A1. The target receives
state 110 after the S1 action (0x6C selector 13). The host record
survives the caster and dormant level eviction. Viewers that saw 0xA7
receive 0xA9 before the host death (0x69).

The death sweep settles the corpse and credits the kill before spawning
a separate hostile unit. Blocked placement retries on 25-frame boundaries
while the corpse remains. Dynamic hostile spawns reserve AI and both
timer slots before inserting the unit. Pain Worms and Vile Children use
VileDog attack chance, melee delay and approach chance. TestDefilerInfection
covers the translated cast, marker, host kill and worm assignment in area
123. Combat tests cover all five family pairs and three difficulties.
The mapping by family, eligible hosts and interpretation of aip1/aip2
as radius and cooldown in decision intervals still need retail comparison.

Life updates (0x18) clamp HP, MP and stamina to 0–32767 before narrowing
to the three unsigned 15-bit fields. This avoids overflow on large stats
and leaves the character and saved values unchanged.

### Vulture flight and targeting in v0.18.170

Vulture classes 110–113 and 608 approach in high flight, land before
attacking and can lift off again after taking damage below the wounded
threshold. MonAI aip1–5 control attack chance, stall time, wounded
threshold, circling and movement chance. High flight excludes new melee,
direct skill, pet, projectile and barrel hits. Existing damage over time
can continue. The ground footprint stays reserved during flight, which
limits routes to legal landing cells. Losing the target ends flight.
Blood Hawks remain reachable throughout their approach.

On Switch 1.0.35.0 the dispatch at 0x49f824 (8b000010 4c796978
6b090c8b 60011fd6) uses jump entries at 0x1da79d2 and 0x1da79d6
(both 8c00) leading to 0x49fa64 (fa1b40f9). The corresponding rows
at 0x1da7cb4 and 0x1da7cc4 contain 0800000001000000 and
0900000001000000. MonStats2 enables S1 and S2 movement. We infer
0x6C selectors 13 and 15 for takeoff and landing, targeting the bird
itself. A viewer entering mid-flight receives mode 8 in 0xAC. Steps
still use 0x67 selector 1. The animation mapping, three-decision
flight window and wounded retreat distance need client comparison.

TestVultureLanding checks the translated sequence in Rocky Waste.
Combat tests exercise all five classes on all difficulties, the eight
frame landing delay, target loss, re-entry and hit eligibility.

### Blood Hawks and spawn clearance in v0.18.169

Random population runs before final terrain is available. Random leaders
and their companions now check MonStats2 spawnCol in addition to the live
path mask at placement. Blood Hawks use 0x3c01 for spawning and retain
0x1804 for movement. Preset and summoned units keep their own placement
rules. In generated Stony Field seeds 3 and 5, the first crow previously
started beyond a barrier at x=5300. Both now close on the player, strike
and fly away.

BloodHawk uses MonAI aip1–5 for charge, wandering, contact attack,
cruising speed and swoop speed. MonStats2 supplies WL and A1 without RN,
so the server sends selector 1 on 0x67 and 10 on 0x6C. The step clock
and 0x9F stat 67 now share a percentage of the modified base rate. This
also fixes Corrupt Rogue runs that previously rounded the base velocity
and omitted the factor from viewer updates. The scale expires at the end
of the step and resets on relocation.

TestBloodHawk covers all three generated encounters (3, 5 and 6),
including Extra Fast and gateway stat widening. Combat tests cover
classes 15–18 and 590–593 across all difficulties. The decision order,
duration of each swoop and six-step retreat are estimates. Client
animation and sound still need observation.

### Zakarum Zealots in v0.18.168

ZakarumZealot uses difficulty-specific MonStats aip1–4 for attack,
secondary swing, wounded threshold and pursuit run chance. The health
comparison uses 64-bit products to avoid overflow on large life pools.
The A2 choice requires a secondary damage row. Retreat uses the same
footprint, diagonal clearance and movement schedule as other checked
steps, with run velocity and selector 23 on 0x67.

Act III checks the target player's slot 18 (Compelling Orb), resolving
companions through their owner. A freed Zealot waits when cornered and
retries the escape. A wounded Zealot can fight when trapped before the
Orb breaks. Target-specific quest handling follows the existing Orb
object and Durance checks. Mixed-progress party behavior and the exact
decision order have not been compared against retail.

TestZealotOrb checks Lower Kurast pursuit and attack before completion,
then escape with no attack after completion from two approach directions.
The combat test exercises classes 235–237 on all difficulties, including
both swing modes, healing, companion ownership and differing quest flags.

### Sand Leapers in v0.18.167

Classes 78–82, 629 and 630 use the Sand Leaper decisions for jumping,
closing, circling and melee. Leap (132) uses the difficulty-adjusted skill
rank, aurarangecalc and seq_leaperleap. The server locks a clear endpoint,
allows intervening units, suspends walking and checks sight and the full
footprint again at the second action marker (frame 9 at normal speed).
A late blocker cancels the landing. The server sends a 0x15 correction even
when the monster stays at takeoff. Surviving unfrozen leapers recoil from
weapon hits. Smite handles its own knockback.

On Switch 1.0.35.0 the 0x4D handler checks unit type at 0x2e915c and
0x2e9168 (1f050071, 28010054). The comparison and branch at 0x2e91b8
(1f050071, a0010054) send type 1 to 0x2e91f0. It loads 21 (a0028052)
and calls 0x49f590 at 0x2e9200 (e4d80694). The selector entry at
0x1da79e2 (9802) and dispatch at 0x49f824 lead to 0x4a0294. The value
14 at 0x1da7cf4 suggests sequence mode. The gateway admits monster
ground casts only for ranked Leap, checking the origin room (offsets
15/17) and destination room (11/13) before dispatch.

TestSandLeaper exercises both a cancelled and a successful jump in Rocky
Waste. TestSandLeaperRooms covers room gating. Combat tests cover all
difficulties, interruptions, walls and pursuit. Decision priorities, recoil
and the interpretation of the landing marker remain estimates. Packet
tests cannot confirm client animation or audio.

### Gloams and Burning Souls in v0.18.166

WillOWisp uses MonAI aip1 for Chain Lightning, aip2 for melee and
aip3 for pursuit. State 146 leaves the monster targetable. Queue its
removal before the 0x6C attack for each viewer who saw the state.
A1 uses the existing El1 mana drain. See the [monster guide](https://classic.battle.net/diablo2exp/monsters/act3-willowisp.shtml)
for visibility and attacks. Decision order and time spent visible are
estimates. Client rendering and sound remain unverified.

Monster casts of skill 53 now share the player calc1 hit budget and
Param1 jump radius. Each jump checks sight and the original caster's
side, retains the original owner and any shared volley cooldown, and
excludes previous victims. A lethal hit can still start a jump.
TestWispEncounter checks the reveal and cast order for class 118 in
area 90 with seed 2. Engine tests cover all difficulties, resistance,
players, pets, cover, owner death, mana drain and state removal.

### Death Mauler ground spikes in v0.18.165

DeathMauler reads attack, approach, shoot distance and shoot chance
from aip1–4. DeathMaul (308) uses seq_deathmaulerdig, with an A2
event at index 13 of 35. Attack speed scales both deadlines.
Recheck sight and range on release. The target cell is fixed from
that point and the shot survives the caster. The client receives the
0x6C action. The gateway filters the internal type 3 assignment as
it does for other missiles.

Missile 502 has no velocity. Check its radius at the release location
after activation, including units that move into the area. Keep one
hit per victim per missile and enforce NextDelay across overlapping
spikes. Physical damage comes from the skill at the difficulty-adjusted
rank. The [data guide](https://wolfieeiflow.github.io/diabloiidatafileguide/)
describes distance-dependent range for server function 136. The extra
delay uses floor(distance × trail Param2 / Param1) on top of Activate
and Range. This formula and hit window are estimates. Client rendering
and sound are unverified.

TestDeathMauler checks three attackers in area 115 with seed 1.
Engine tests cover interruption, cover at release, dodging, replacement
targets, overlapping spikes, damage and expiry across difficulties.

### Monster breath attacks in v0.18.164

Megademon and FrozenHorror use separate MonAI parameters for casting,
closing, melee and waiting. Megademon also uses aip5 to circle and
aip6 to delay recasts. Fetish Shamans check revival before breathing
fire. Skills 178, 319 and 323 use srvdofunc 95. Each monster sends
one attack action and a state 12 interval. The server schedules
projectiles from srvmissilea with damage, HitShift and cold duration
from Missiles. Difficulty bonuses apply to the assigned skill rank.
Each pulse can hit a given victim once.

The [data guide](https://wolfieeiflow.github.io/diabloiidatafileguide/)
describes calc3 as the missile density control. This implementation uses
it as a frame interval during calc2 frames, starting at InfernoAnim.
The first Frozen Horror release matches the A2 event at sequence frame 9.
Initial delay, tracking and recast timing remain estimates. A stun,
freeze, loss of sight or movement out of range cancels further releases.
Shots already in flight continue. An expired release is never replayed.

TestMonsterBreath checks the action and state deadlines for class 501
in area 113 and class 362 in area 108. Engine tests cover all three
difficulties, hit effects, interruption and missed deadlines. Client
animation, sound and exact retail timings remain unverified.

### Afflicted and Dune Beasts in v0.18.163

Bighead compares life with MonStats aip1 and uses aip3 while healthy
or aip4 while wounded. Only a clear shot inside missile reach can
select A2. A failed roll allows an A1 strike at contact, or a circle
step (aip2) and continued pursuit. The decision uses the monster's
own seed. Walking out of range during recovery preserves the deadline.

Baboon uses aip2 for circling, aip3 for melee and aip4 for choosing
A2. A hit below the aip1 threshold can start a retreat. The aip5
bonus adds to DamageRegen during recovery and ends on contact or
injury. Both scripts check occupancy on lateral steps. The circle
length, A2 weighting, six-step retreat and two-interval recovery are
estimates. Client animation and sound remain unverified.

TestRangedPursuit uses area 36 class 10 on Normal (seed 0x01403123)
and Hell (seed 7). The latter checks A2 at 8–21 subtiles. Engine tests
cover both health branches on all difficulties, flight limits,
recovery, melee choices and interruption.

### Random elemental attacks and Bone Armor in v0.18.162

MonStats rows 310, 311, 579, 699, 700 and 726 use El1Type rand.
Apply El1Pct and MonLvl scaling for A1, then choose fire, lightning,
cold or poison per [MonStats](https://diablo2.org/kb/file-guides/monstats-txt).
Arrows retain the launch roll. Cold and poison use El1Dur.

DoomKnight uses the four attack, stall and approach parameters.
AbyssKnight checks its active range and uses MonBoneArmor below its
health threshold. It closes for melee inside the no-fire distance
and checks line of sight before firing. Missiles 323–326 use the
DoomKnightMissile rank and 329 uses the MonBoneSpirit rank. The
[monster reference](https://classic.battle.net/diablo2exp/monsters/act4-undeadhorror.shtml)
describes blockable ranged attacks. Homing uses the shooter's side.
The five-way distribution, armor recast timing and recovery delay
are estimates. TestKnightEncounter checks S1 in area 107 with seed 3.

Player skill 68 and monster skill 210 store aurastatcalc1 in 1/256
life units. [Bone Armor](https://www.theamazonbasin.com/wiki/index.php?title=Bone_Armor)
absorbs physical hits before Energy Shield and resistance. Elemental
components remain separate. Recasting replaces the remaining pool.
State 14 is sent on activation and removed on depletion. The player
test checks mana use and translated state. Engine tests cover learned
synergies, recasts, mixed damage, depletion, death and all five Knight
projectiles. These tests do not verify client effects or stacking with
other armor skills.

### Corrupt Rogue and Lancer pursuit in v0.18.161

MonStats2 mRN gates running. The server uses MonStats Run for a run
and Velocity for a walk, with the same fractional timing, collision
checks and one-cell limit. CorruptRogue uses parameters 1–5 for approach,
stall, attack, run velocity percentage and run chance. Only the Countess
keeps the spell path on her shared class row. CorruptLancer uses approach,
attack, stall, run chance and a distance threshold. The interpretation
of the threshold as a minimum distance for guaranteed running, the
percentage scale and the duration of a pursuit decision are estimates.

Switch 1.0.35.0 main 7e0f7c70e61b, module-relative offsets. The table
lookup at 0x49f80c (49c80090 29313191 2fcd388b) selects eight-byte rows.
Selector 1 at 0x1da7c54 contains 0200000000000000 and selector 23 at
0x1da7d04 contains 0f00000000000000. MonMode identifies 2 as WL and
15 as RN. Both jump entries at 0x1da79ba and 0x1da79e6 contain bd00.
The dispatch at 0x49f828 (4c796978 6b090c8b 60011fd6) reaches
0x49fb28 (fa1b40f9). We infer that both accept the same coordinates
in 0x67. The area 5 test verifies both selectors and movement bounds
through the gateway. Client playback still needs observation.

Rows 615–617 and 723 assign Jab. We interpret aip6 as its selection
chance. MonSeq seq_crlancerjab has 23 rows with A1 impacts at zero-based
rows 7, 11 and 15. Each impact checks reach against the original target.
Tests cover the four sequences and pursuit for all 15 Rogue and Lancer
rows at three difficulties.

### Monster Smite and Duriel Jab in v0.18.160

PinHead uses MonAI parameters 1–5 for attack, melee stall, approach,
idle stall and Smite selection. The server reads event 1 from MonSeq
in sequence order. Blunderbore Smite hits on row 8 (A1), Duriel Smite
on row 7 (A2), and Duriel Jab on rows 3, 9 and 12 (A1, A2, A2).
Rows start at zero. The server announces the opening action with 0x6C,
keeps the original target and rechecks reach at each hit. Stun, freeze,
loss of hostility or a missed deadline cancels the remaining sequence.
BaalMinion uses its direct A2 Smite without a MonSeq delay.

[Monster Smite](https://theamazonbasin.com/wiki/index.php/Smite)
checks accuracy and block and omits the Paladin damage bonus. Skill
97 calc2 sets stun length. State 21 and 0x15 report stun and player
knockback. Tests cover six Blunderbores, three Minions of Destruction
and both Duriels at all three difficulties. The area 51 test observes
stun and displacement eight ticks after the attack. BaalMinion
parameter meanings, the sequence speed cap and client animation
timing still need direct comparisons. This does not change player Smite.

### Fetish and Bat Demon combat in v0.18.159

Fetish uses MonAI attack chance, stall time, attack loop and weak
threshold. Most melee variants break away after four or five swings.
Wounded ones can retreat sooner. Class 407 retains ordinary melee
when its attack chance is zero. Blowgun and shaman scripts stay separate.

BatDemon uses the hurt threshold and disengage roll after losing life.
Attack selection uses aip3 and aip4. A2 alone rolls the lightning
component. Injured bats that finish retreating can roost, using aip5
in place of DamageRegen while active. Poison, wounds and healing
suppression still apply. Taking damage or melee contact ends the rest.

The six-step retreat, two decision intervals of rest, life comparison
between decisions and regeneration units are estimates. A blocked exit
returns control to combat. Tests exercise all 23 rows at three
difficulties and inspect movement and attack packets in areas 34 and 56.

### Regurgitator feeding in v0.18.158

Classes 307–309 and 694 use MonStats AI parameters 1–6 for melee,
eating under pressure, pursuit, two search chances and smell radius.
They pursue visible selectable corpses, rechecking eligibility after
each step. A blocked or stale target gives way to combat. Skill 214
uses calc1 to heal 33% of the body's maximum life, capped at the
eater's maximum. Removing the body also cancels resurrection.

The 0x6C action targets the body in S1 (13) and the enemy in A2
(16). Only a launched volley spends the stored corpse. Missile 341
uses base physical damage and checks block without an accuracy roll.
Without food these monsters close for A1 (10). The decision order,
healing basis and missile scaling are approximations. The
[Regurgitator reference](https://diablo2.diablowiki.net/Regurgitator)
describes corpse consumption and blocking.

### Monster pursuit and melee selection in v0.18.157

Skeleton, Zombie, Brute, Mummy, Minion, Wraith, Goatman and Swarm use
their MonAI parameter layouts and difficulty-specific MonStats values.
Each monster rolls its own decisions independently of combat damage.
A successful pursuit decision lasts one AI interval. Movement continues
through the ordinary one-cell collision and velocity checks. A failed
roll schedules a retry after the stall time. Zombie and Mummy awareness
distances bypass the approach roll at close range.

The 0x6C selector matches the attack resolved on the server (10 for A1,
16 for A2). The second swing uses its own attack rating and damage.
Do not select it when the difficulty has no A2 damage, including Mummies
on Nightmare and Hell. El1Mode now distinguishes both swings for damage
and stun. Examples include skeleton5 lightning on A2 and snowyeti1–4
stun on A1. The interpretation of the attack probabilities, awareness
and decision timing remains approximate.

The engine tests exercise 64 classes on three difficulties with 64
attacks per class and difficulty, plus deterministic effect and retry
checks. TestMeleeFamilies checks both selectors and attack spacing in
areas 2, 4 and 8.

### Player hit recovery in v0.18.156

Surviving players can enter hit recovery after monster strikes, missiles
with GetHit enabled, explosive barrels and monster explosions. Recovery
uses life lost after mitigation. For ordinary hits the thresholds are
1/16, 1/8 and 1/4 of maximum life for chances of 3/8, 6/8 and 8/8.
Missile HitClass 2, 6 and 10 double those thresholds. Stun forces
recovery on a qualifying strike. Poison ticks and Blood Mana costs
do not initiate recovery. The [hit recovery mechanics reference](https://www.mannm.org/d2library/faqtoids/fhr_eng.html)
describes the probability bands and animation speed calculation.

Stat 99 changes the frame count with diminishing returns. The server
accounts for class, Werewolf, Werebear and human Druid and Paladin
weapon animations. Interruptible sequences stop, while skills with
an empty interrupt field finish. Movement and manual attacks and casts
resume at the deadline. Recovery leaves inventory commands and triggered
skills available. Death and area transfer clear the timer.

For Switch 1.0.35.0, 0x0D action 6 selects the inferred player hit mode.
The jump at 0x4aa448 (40011fd6) uses table entry a301 for action 6,
landing at 0x4aaad8. The mode argument is 4 at 0x4aaaec and 0x4aab18
(81008052). The packet includes the current position and remaining life
on a scale of 128. TestPlayerHitRecovery checks the translated packet
and the server position during a Blood Moor hit. Exact client animation
timing, unusual transformations and every missile exception remain
unverified.

### Succubus and Stygian Fury attacks in v0.18.155

Succubus and SuccubusWitch no longer cycle through incompatible curses.
Both compare maximum mana with maximum life before selecting Blood Mana
(310, state 114) or Defense Curse (309, state 113). They leave existing
curses in place. Regular Succubi use the difficulty-specific curse chance,
range and stalls before closing for melee. Stygian Furies can select
Amplify Damage for wounded targets or Weaken when hurt and fire
SuccubusBolt (345, missile 665). Casts use the assigned S2 selector (15).
See [Blizzard's Stygian Fury guide](https://classic.battle.net/diablo2exp/monsters/act5-stygianfury.shtml).

The order of decisions, threshold priorities and retreat timing are
inferred from MonAI and MonStats. Tests exercise all 17 variants, the
life cost of casts, defense restoration, melee damage and missile impact.
The gateway encounter tests cover areas 113 and 128.

### Monster Frenzy in v0.18.154

Blood Lords and Thorned Hulks use melee A2 for BloodLordFrenzy (328)
and MonFrenzy (215). A successful unblocked hit refreshes state 103
using Skills.txt auralencalc and aurastatcalc1. Movement and attack
clocks use the bonus, and viewers receive stat changes 67, 68 and 69
on activation and expiry. Thorned Hulk A2 also applies the MonStats
stun timer. A player stun marker does not itself lock movement.

Monster caster ranks include DifficultyLevels.MonsterSkillBonus
(0/3/7), except the event rows 704–733. Rank-one Blood Lords gain
42/65/79 percent for 200/275/375 frames. Attack selection and the
spacing of repeated Hulk swings are approximations using the AI
parameters. Player hit recovery and exact client animation timing
remain unverified.

### Monster charges in v0.18.153

ClawViper and ClawViperEx use MonAI aip1/2 for charge chance and range.
ReanimatedHorde uses aip4/3. Read the actual MonStats skill and rank,
including SerpentCharge (352) on classes 73–77 and Charge (107) on
classes 594–598, 436–440 and 698. Both MonSeq sequences end on A2.
Skills Param1 adds 150 to movement rate. The contact swing uses scaled
A2 damage and attack rating with ToHit, LevToHit and calc1. A successful
hit can displace the player one subtile if the landing is clear.

Check the full footprint along the original line up to melee contact,
then recheck each step against current occupancy. The line stays fixed
when the target moves. Both simulation and 0x9F stat 67 use the same
rate with chill and gear modifiers. Each 0x67 advances one cell, with
0x6C selector 16 on contact. Aborted charges restore the normal rate.
Interrupted or stale steps never catch up in a burst.

The AI decision interval, fixed line, impact timing and knockback are
estimates. The server uses accelerated walk packets. Client animation
and audio still need verification.

### Choosing a body with space to revive in v0.18.246

Fallen Shamans, Fetish Shamans and Greater Mummies previously picked
the closest eligible body in sight before checking whether a living
monster would fit. A blocked body could take every revival attempt
while another ally lay on clear ground.

Check each candidate that would improve the nearest distance using
its living class collision footprint and the same five-subtile search
as the spawn. Keep the original corpse GUID as the cast target. Check
the destination again on spawn, and consume only the body that was
successfully raised. A blocked body stays eligible for a later attempt.

The shaman regression places two bodies in sight at distances eight
and eleven. The nearer one has no legal placement. The first decision
raises the farther Fallen. After clearing the ground, the next decision
raises the remaining one. This tests server selection and placement.
The separate Cold Plains replay checks the cast, removal, rise and
attack packets.

### Monster detection distance in v0.18.244

Use MonStats aidist, aidist(N) or aidist(H) for the shared pursuit
radius, according to difficulty. The [MonStats guide](https://diablo2.org/kb/file-guides/monstats-txt)
and [data file guide](https://wolfieeiflow.github.io/diabloiidatafileguide/)
give a default of 35 for blank or zero values. All 735 rows in the
tested tables use the default. The server previously used 80 subtiles.
Use the same distance when looking for a visible alternative to a
blocked target. Preserve independent skill ranges and checked detours
for an existing pursuit.

TestBloodMoorDetection follows seed 0x0981eddf from camp to (4799,5664)
and holds there. In the first 100 ticks the earlier build sent 0x67
for ten monsters, five starting outside 35 subtiles. With the new
default only three Zombies started walking. All three kept approaching
after 500 ticks. The replay ended in player death after 45 attack
packets. The test checks the first movement of each monster, an attack
and death. It allows variation in attack count and timing.

The crowd, Quill Rat detour, blocked leap and hireling pulse tests
set aidist to 80 in temporary Normal tables to keep their long-range
encounters reproducible. The 64 Blood Moor movement seeds, five
crossings and detection replay use the original tables.

### Switch 1.0.35.0 observations in Harbor on v0.18.243

In remastered mode a level-one Sorceress fell from 1/40 to 0/40
on consecutive samples and returned to town at 40/40. In another
session she dropped a Scroll of Identify in town, picked it up
and reopened inventory with both scrolls present.

With other sound categories muted, three 17-second Blood Moor
encounters on seed 0x01392e80 used Monsters at 100, 0 and 100.
Of 340 consecutive 50 ms windows per run, 249, 0 and 229 exceeded
-85 dBFS on the isolated output. All three showed approaching Fallen
and lethal attacks. This confirms category audio in those encounters.
It cannot identify a particular attack sound.

The client also reached the Cold Plains at (4696,5319) on seed
0x0981eddf. Death interrupted observation of the shaman encounter.
These samples do not settle intermittent jumps or resurrection
playback.

### Placement around a corpse in v0.18.243

Previously shaman and mummy revivals, Horde self-resurrection and
Pain Worm hatches used the ordinary 32-subtile placement search.
When the corpse was covered, that search could skip across a solid
divider or place a replacement far from its body.

Try the body first and then search rings up to one map tile (five
subtiles) from it. Check the full destination footprint, including
closed doors even for monsters that normally open them. Trace from
the body to the candidate against walls, objects and doors. Occupants
can block the destination without blocking that trace. The radius
is a server estimate. Ordinary roster placement remains unchanged.

With no valid spot, keep the body. The caster can try again on a
later decision. The Horde and Pain Worm retain their existing retry
timers. Engine tests cover a closed door with a more distant legal
alternative, distant floor beyond the search limit, a hatch blocked
by a wall and successful retries. These fixtures demonstrate a server
placement error. They do not establish the cause of jumps in a recording.

### Reanimated Horde action delivery in v0.18.242

Previously a viewer who knew the body received 0x6C selector 13 on
the dead actor immediately before removal. A viewer entering range
could miss the action altogether. The replacement could already charge.

MonStats 436–440 use Skill1 Self-resurrect with Sk1mode S1 even though
MonStats2 lists NU for an external resurrection. After a successful
self-resurrection, remove the old body from viewers who knew it, assign
the live replacement with 0xAC and queue a single self-targeted S1 at
its actual spawn coordinates. Delay movement and attacks for one
MonStats aidel interval (15/14/13 ticks by difficulty). This is an
estimate of the rise time. The pre-spawn countdown remains separate.

The hostile Horde test checks both viewers' outgoing bytes and the
Normal movement and attack deadlines. The repeated reanimation test
checks all three returns, actor and target IDs, kill credit and loot.
Client animation and sound playback still need confirmation.

### Self-resurrection and corpse visibility in v0.18.152

MonStats 436–440 have Self-resurrect (293). We interpret aip8 as a
30/22/15 percent roll on each eligible death. Row 698 has no aip8.
The [Horde table](https://diablo2.diablowiki.net/Reanimated_Horde)
gives the 1/1/2/2/3 limits and five to ten second delay. The roll
interpretation, elite exclusions and 90-subtile living-player radius
are estimates. Pending timers and corpse age pause out of range and
during idle eviction. A consumed body cancels its own timer.

A successful placement creates
a fresh ordinary monster with full life and the incremented return count.
It can award [experience and loot again](https://classic.battle.net/diablo2exp/monsters/act5-reanimatedhorde.shtml).
Caster-raised monsters retain their existing reward exclusion.

Returning viewers receive a selectable body via 0xAC with zero HP
and MonMode DD (12). The viewer cache suppresses a duplicate death.
Frozen deaths and [Rest in Peace](https://theamazonbasin.com/wiki/index.php/Slain_Monsters_Rest_in_Peace)
(stat 108 on lethal weapon hits and direct elemental missile hits)
retain only the death transition. Indirect kills, other spell paths,
chilled shattering and client presentation need further verification.

### Scarab Demons in v0.18.151

All eight MonStats rows with AI Scarab have an innate strike reaction.
[Blizzard's monster guide](https://classic.battle.net/diablo2exp/monsters/act5g-scarabdemon.shtml)
describes the lightning response. We use one lightunique volley per
damaging strike, including on ordinary scarabs. This shares the deferred
queue below and grants no Unique resistances. Converted and player-owned
scarabs cannot fire hostile volleys. Bolt count, damage and overlap
with Lightning Enchanted use the existing Unique model as an estimate.

MonAI labels aip1–4 as attack, A1/A2, stall time and Jab. The order of
the rolls is inferred. Jab uses the class's Skill1 rank and Skills damage
and accuracy bonuses. MonSeq seq_scarabjab has two attack events six
rows apart. We use six ticks at base speed, scaling for attack speed
and chill. The server sends 0x6C actions 10 and 16 and checks contact
with the original target again on the second strike. Only A1 gets the
MonStats lightning roll. Client animation and audio remain unverified.

### Elemental Unique reactions in v0.18.112

[Lightning Enchanted](https://d2runewizard.com/articles/mechanics/monster-modifiers/lightning-enchanted)
queues eight lightunique bolts per strike. The queue drains after
missile traversal so appending a volley cannot invalidate the active
iterator. Blocked weapon attacks, poison ticks and Open Wounds ticks
do not count. A landed arrow and its elemental component count once.
Bolts travel during the initial Activate frames without hitting units.
Multiple Shots does not duplicate them.

[Cold Enchanted](https://d2runewizard.com/articles/mechanics/monster-modifiers/cold-enchanted)
releases a 64-ray coldunique wave on death. One hit set covers the
whole ring. Both missile types use half monster level rounded down,
minimum one, and the Missiles damage tiers. Allegiance survives the
source's removal. Minions inherit attack bonuses only.

[Fire Enchanted](https://d2runewizard.com/articles/mechanics/monster-modifiers/fire-enchanted)
checks players within 4/5/6 subtiles at death. The damage estimate
uses 11.25–18.75%, 7.5–12.5% or 1.95–3.25% of normal maximum life
at the leader's level. Avoidance and shield block precede the critical
roll. Physical and fire halves pass through Energy Shield and mitigation
separately. Sanctuary seal cleanup does not trigger death bursts.

Exact blast timing, damage ranges, missile trajectories and activation
timing need comparison with the Switch build. Reactions use the server
simulation. Visual effects and sound playback remain unverified.

### Chaos Sanctuary in v0.18.111

In area 108, seals 392, 394 and 396 summon Infector of Souls,
[Lord De Seis](https://theamazonbasin.com/wiki/index.php/Lord_De_Seis)
and Grand Vizier of Chaos respectively. Seals 393 and 395 only set
bits. A repeated interaction cannot add a second pack. Placement uses
the seal offsets with a nearby walkable fallback. The three leaders
use SuperUniques modifiers and treasure classes. Normal followers
number 9, 5 and 9. Nightmare adds one per pack and Hell adds two.
De Seis leads Doom Knights and supplies rank 4/7/11 Fanaticism.

The level retains the three leader GUIDs through corpse removal.
Only matching deaths set bits in the kill mask. With both masks
complete, surviving hostile monsters die without kill credit.
Active enemies can drop loot. Sleeping enemies are excluded as an
approximation of room activation. After 250 simulation frames Diablo
appears at marker 255, falling back to a walkable objective position.
Failed placement retries. The clock, location on fallback maps,
extra random modifiers and client presentation still need comparison
with retail. Tests use three generated maps, both completion orders,
an unrelated kill, duplicate activation, a pet and the spawn boundary.

### Aura Enchanted in v0.18.110

[Monster auras](https://www.theamazonbasin.com/wiki/index.php/Aura_Enchanted)
use MonUMod 30. The game seed and unit ID select a skill without advancing
loot or combat rolls. Divide monster level by six for Might or Holy Fire,
five for Blessed Aim, seven for Holy Freeze and eight for Fanaticism,
Conviction or Holy Shock. Round down with a minimum rank of one.
Holy Shock requires monster level 20. Uber Mephisto uses rank 20 Conviction.
The Lord De Seis override now applies to the seal leader in area 108.

Nearby monsters receive attack, damage or speed bonuses. Conviction
and Holy Freeze affect players and companions. Elemental pulses use
Skills perdelay and aurarangecalc, with resistance and shield handling.
The linear falloff from double damage within two subtiles to base damage
at the edge is an estimate. Pulse timing follows the world clock.
The strongest active copy of a stat bonus wins. A departing source
stops refreshing its bonus and a weaker source can take over.
Paladin elemental weapon bonuses now follow the selected aura.

Gateway tests cover 0xA7 and 0xA9 transitions and Uber Mephisto's
Conviction on both source and target. Exact retail random selection,
pulse phase, animation and sound playback remain unverified.

### Unique volleys and escapes in v0.18.109

[Multiple Shots](https://theamazonbasin.com/wiki/index.php/Multiple_Shots)
uses MonUMod 29. Both MonStats isMelee and nomultishot must be clear.
Missiles NoMultiShot excludes individual projectiles. Basic ranged attacks,
aimed spells, fans and traveling waves release two flanking missiles per
eligible shot. Each gets its own GUID and collision trace. The volley
retains NextDelay and wave hit tracking. A single 0x6C action still
drives the client. The side shots have server collision coverage, but
their rendering depends on client modifier flags and remains unverified.

[Teleportation](https://www.theamazonbasin.com/wiki/index.php/Teleportation)
uses MonUMod 26. Moving classes need MonStats2 mA1, resolved via
MonStatsEx. Below 30% life, or within four subtiles for rangedtype,
the leader can retreat. Landings check the footprint, occupants,
line of sight and distance. Failed attempts allow normal AI actions.
A successful teleport sends 0x15 with flag 1 even inside the usual
eight-subtile 0x67 walk threshold. The next ordinary step again uses 0x67.

The fan angle (about 14 degrees per side), escape distances and timing
are estimates. The server checks at most once per 25 frames, with a
50% escape roll and eight frames of recovery. Injured leaders have a
50% chance to regain 10% of maximum life on escape, subject to healing
blocks. These values still need retail comparison.

### Unique attacks and monster movement in v0.18.108

Random Unique leaders roll one, two or three different bonuses in
Normal, Nightmare or Hell. Selection uses difficulty-specific MonUMod
weights from the implemented pool and a copy of the pack seed.
Baal waves reserve the first slot for SuperUniques Mod1. The supported
rolls are Extra Strong, Extra Fast, Cursed, Magic Resistant, Fire
Enchanted, Lightning Enchanted, Cold Enchanted, Mana Burn, Spectral Hit
and Stone Skin. Achmel has a fixed poison bonus.

[Extra Strong](https://theamazonbasin.com/wiki/index.php/Extra_Strong)
and Extra Fast affect followers. Elemental and mana bonuses transfer
in Nightmare and Hell. Basic projectiles retain rolls after the shooter
dies. Cursed checks for Amplify Damage after a hit. Mana Burn uses
MonLvl DM and difficulty penalties without a critical multiplier.
Resistance increases apply in roll order and cannot grant a third
immunity. See [Magic Resistant](https://www.theamazonbasin.com/wiki/index.php/Magic_Resistant)
and [Spectral Hit](https://theamazonbasin.com/wiki/index.php/Spectral_Hit).

After 0xAC, 0x9F updates monster velocity (67) and attack rate (68)
when they differ from the gateway defaults of 100 or the last value
sent to that viewer. The gateway widens the stat ID to 16 bits.
Chill expiry restores the effective rates before subsequent walks.

Versions 0.18.109 and 0.18.110 add Multiple Shots, Teleportation and Aura Enchanted.
Version 0.18.112 adds elemental death effects and lightning retaliation.
Version 0.18.113 adds elite assignments. Spell-specific bonuses and exact
retail roll order remain open.
The packet tests verify rates and state changes, not rendering.

### Energy Shield in v0.18.107

Skill 58 snapshots Skills.txt calc1, calc2 and auralencalc on cast.
The shield uses state 30 in 0xA7 and 0xA9. Recasting refreshes the
duration. Death, expiry and zero mana remove it. Only purchased ranks
of Telekinesis reduce the cost per absorbed point.

Monster strikes and projectiles redirect damage after hit checks and
before resistance. Poison bypasses the shield. Resource damage uses the
shield before difficulty penalties and Damage Taken Goes to Mana.
Mana charges accumulate in 1/4096 units. Physical monster strikes
carry fractional life damage between shielded hits. Whole-point
elemental and resource inputs still round per component. Mixed damage
consumes available mana in component order. Exact retail rounding and
ordering on simultaneous damage remain unverified.

### Resource damage and shrine bonuses in v0.18.106

MonStats El1Mode A1 now distinguishes mana and stamina damage from
life damage. The attack uses El1Pct, the damage range and MonLvl DM.
Nightmare and Hell apply the expansion or classic penalty, plus
1/16 per additional Ladder player before that penalty. Critical hits
do not double either drain. Mana loss heals the monster up to its life
cap. Damage Taken Goes to Mana restores mana from direct attack damage
before the drain. The gateway now tracks all three 15-bit pools in 0x18.

Stamina recovers in 1/256 units per frame with half the base recovery
while moving. Stamina potions and Stamina Shrines prevent stamina damage.
Timed shrines read Shrines.txt bonuses and durations for armor, combat,
four resistances, skills, mana recovery, stamina and experience. A new
timed shrine replaces the previous one and clears curses. Monster curses
can replace the shrine. Fade reduces its initial duration. State changes
use 0xA7 and 0xA9 with states 128–137 and 180. Equipment recalculation
includes the Skill Shrine without changing purchased ranks. Temporary
bonuses are excluded from character snapshots.

References include [mana damage](https://theamazonbasin.com/wiki/index.php/Mana_damage),
[stamina damage](https://theamazonbasin.com/wiki/index.php/Stamina_damage),
[recovery](https://theamazonbasin.com/wiki/index.php/Heal_Stamina) and
[shrine effects](https://theamazonbasin.com/wiki/index.php/Shrine).
Energy Shield interactions, continuous running costs, scripted special
shrines and exact animation timing remain outside this coverage.
No new database or configuration changes are required.

### Repeated turns in a moving pack in v0.18.221

On Blood Moor seeds 4055616904, 3689921436, 3894350619 and 2014468692,
other monsters changed the shortest path to a stationary player between
walk decisions. A zombie, two Fallen and a Quill Rat each crossed the
same edge at least four times in succession.

After a continuous walk reverses, retain at most one more cell from
the short search. Inside the eight-cell goal search radius, allow a
newly available attack position to win on the first reversal. Existing
long routes and their extended-search cooldown take precedence. Check
the destination, current cell, live collision and any newly opened
direct approach before following the extra step. Walk timing and the
0x67 packet layout are unchanged.

`TestBloodMoorCrowdPursuit` tracks each monster by spawn position and
unit ID, checks for three consecutive reversals and requires a subsequent
attack. For the Fallen blocked behind a full pack, the player steps
aside at tick 400. A 192-seed sample of the first 300 ticks per map
had 100,934 walks, no three-reversal sequences and no discontinuities.
Individual turns still occur as other units move.

### Following a pursuit route outside detection range in v0.18.220

In Blood Moor seed 2014468692, a Quill Rat starting at (4638,5754)
pursued a stationary player at (4712,5772). At (4649,5722) the distance
squared reached 6469, above the 6400 detection limit. The AI dropped
the pursuit with 177 steps left on a 227-point route. A second monster
briefly occupied the next part of the passage beyond the 90-subtile
visibility radius.

Ordinary pursuit and melee scripts can now continue an existing detour
outside detection range for the same target at the original destination.
Each step still checks the current position and the live collision grid.
A blocked step can wait up to 25 ticks. No new path search or target
acquisition is allowed through this exception. Pet follow rules and
client visibility are unchanged.

`TestQuillRatDetour` follows the same unit through removal (0x0a),
reassignment (0xac), walking (0x67) and a ranged attack (0x6c).
Simulation tests cover a zombie walking around a barrier, a changed
target or destination, a blocked step and a missing route. These are
server regressions. They do not establish client animation or audio parity.

### Releasing a silent game after disconnect in v0.18.219

The services WebSocket that requested the seat and the game TCP
connection can close independently. If the title returns to the roster
without sending 0x69 or closing TCP, the character can stay busy until
the idle read expires.

Keep the two-minute game read window while the original services
connection is open. When it closes, limit the current and subsequent
reads to 30 seconds of inactivity (six normal heartbeat intervals).
Apply the new deadline to a blocked read using the original start time.
A complete game packet renews the window. A partial packet does not.
The load barrier and write deadlines are unchanged. Normal disconnect
cleanup drains accepted commands and checkpoints the character before
releasing it or handing off a pending save for retry.

TestAbandonedGame covers early and late services loss, a partial ping,
continued heartbeats after services loss and the original timeout with
services connected. Each case checks that a new session can reserve
the same character after cleanup.

### Ranged retreat near cover in v0.18.218

A Quill Rat with a clear shot could retreat behind cover, lose line
of sight and walk straight back before firing. On a mapped level,
shooters retreating with a basic shot in range keep the usual path
when the next step preserves a clear missile trace. Otherwise rank
adjacent retreat cells by separation and check the footprint, diagonal
clearance and line of sight. If none qualify, continue the attack
decision from the current position. Other retreat scripts keep their
existing movement rules.

TestQuillRatRetreat uses Blood Moor seed 3415649835. The rat starting
at (5052, 4672) used to step from (5049, 4687) to (5048, 4686) and
return before each shot. The test requires retreat and multiple
secondary attacks without retracing a step between shots.

### Close pursuit through groups in v0.18.217

On Blood Moor seed 2802362286 the Fallen starting at (4700, 4800)
repeatedly walked between (4726, 4817) and (4725, 4818). The player
stood at (4732, 4818). A one-cell standoff rounded to zero off-axis
and one on-axis. The two search goals selected opposite routes
around nearby monsters, reversing the next walk every five frames.

For one-cell steps on a mapped level with one-cell reach, keep the
search goal on the target. Recheck reach and collision on each step.
Longer steps and larger standoff distances retain the projected goal.
The Fallen now gets around the group and swings at the player.

TestBloodMoorMovement follows each assigned monster for up to 300
ticks on 64 seeds. It checks each 0x67 source against the previous
destination or 0xAC assignment, rejects empty walks and monster
0x15 relocations in these encounters, and requires that specific
Fallen to attack. This checks engine output before client rendering.

### Adjacent monster paths in v0.18.234

On Switch 1.0.35.0 the 0x67 handler reads the count at +20
(0x2e9e88, 28504039) and continuation at +21 (0x2e9e90, 29544039).
It advances to +22 and scales the count by four (0x2e9e94,
21580091 02f57ed3). On a fresh path the client clears the old count
(0x4a48d8, 9f020e39). Zero points skip the copy at 0x4a4910
(cc455b94) and return before the path flag at 0x4a4a1c (88060e39).
The movement code checks that flag at 0x59fb20 (68064e39).

After room admission, the gateway appends one little-endian x,y pair
copied from +6 for adjacent walk and run actions (1 and 23) with
no supplied path or continuation. For a single step the engine emits 22 bytes.
The client receives 26. Never infer intermediate cells for larger
moves. TestMonsterStepPath checks room ordering, rejection and the
following 0x6c attack. TestMovementBatch covers an existing path.

TestBloodMoorCrossings uses seed 0x1d996eb8 and five recorded town
boundary positions with approximate movement after entry. The baseline
had 833 Fallen steps with empty paths and no 0x15 corrections. Check
each source against the previous position, each translated point against
the destination and each encounter for attacks and death. This replay
cannot identify which monster appeared to jump in a client recording.

On 2026-12-29 in Harbor, a regular level 1 Sorceress crossed the bridge
twice on the deployed v0.18.234, first in legacy graphics and then in
remastered graphics. Both captures show pursuit, swings, loss of life
from 40 to zero and the death prompt. Both automatic returns ended at
the town waypoint at 40/40. During the second return the life orb filled
before the area changed. Isolated game output exceeded −85 dBFS RMS in
236 and 167 of 360 successive 50 ms windows respectively. This measures
audio activity only. Neither run showed a shaman raising a Fallen.

For a coarse check of the earlier discontinuity, sample at 640×380 every
75 ms. In columns 80–559 and rows 60–305, count red pixels (R > 35,
R > 2G and R > 2B) with no red pixel within 30 columns in the adjacent
frame. Check both directions from sample 60 onward. The smaller of the
two counts peaked at 50 on the previous legacy recording (71 to 72),
zero on the new legacy recording and one in remastered. This check can
miss movement in a crowd or along the vertical axis. The encounters
differ and this does not establish that all jumps are gone.

After Save and Exit a second private game showed the equipped staff,
four belt potions and two scrolls. Tapping Y separately on a Minor
Healing Potion and a backpack Scroll of Identify produced ground
labels. A picked each up and inventory showed both items again.

### Fallen Shaman spacing in v0.18.239

On Normal Cold Plains seed 2563011894, place a stationary character
at (5700,5376). The shaman starting at (5700,5377) backed away to
(5703,5379), then alternated between there and (5702,5378) eight times
from ticks 91 through 135. Each 0x67 started where the last one ended.
The shaman kept choosing an approach that put it back in melee range
and triggered another retreat.

When the player is visible and within bolt range, check the proposed
path cell with the same size, reach and collision rules as melee AI.
If that step would enter melee, hold position for a decision interval.
The shaman can still retreat, resurrect a Fallen, approach a distant
target or move to regain sight. This changes AI decisions only.

TestShamanSpacing checks for three consecutive reversals between
actions and requires movement and attacks. On the fixed seed the
shaman took three steps and sent ten actions in 300 ticks. A separate
96-seed replay checked for four repetitions of routes two to six
cells long, including repetitions separated by attacks. It found
38 sequences across 23 layouts before the change and zero after.
These are server observations. They do not establish that the same
behavior caused the reported jumps on screen.

### Skeleton and Fetish resurrection in v0.18.238

The 31 MonStats2 rows with ResurrectSkill SkeletonRaise select a
sequence through the monster's MonStats skill slot. MonSeq plays DT
backwards for 11 frames on skeletons and skeletal mages and 18 frames
on Fetishes and blowgun fighters. Count the rows in the selected
sequence, including frame zero. No hit event occurs during the rise.

After assigning the replacement monster, send skill 158 at its own
coordinates with its difficulty-adjusted rank. The Switch gateway
accepts the monster's 0x4D only with a positive rank, matching source
and destination, and a valid room. Hold movement and attacks for one
server tick per sequence row. The original raiser's action still
targets the old corpse.

The hostile SkeletonRaise test checks assignment order and both
timers for classes 0, 274, 141 and 396. TestSkeletonRaiseCast checks
the room guard and packet boundaries. Client playback, sound and the
mapping from sequence frames to elapsed time still need visual and
audio confirmation.

### Resurrection animation in v0.18.237

MonStatsEx links a monster to its MonStats2 row. When ResurrectMode
is S1 and mS1 is enabled, queue a self-targeted 0x6C selector 13
on the new monster. The supplied tables mark fallen1–5 and mummy1–5
this way. Do not apply S1 to rows that name a separate ResurrectSkill
instead. The shaman's own selector 16 still targets the old body.
The arrival pass sends the new action only after the viewer has a live
assignment for its actor. Reserve one difficulty-specific aidel interval
before the raised monster can walk or attack. This is an estimate of
the animation duration.

The first-sight engine test checks assignment before S1 when both the
caster and replacement are new. TestShamanRevivalCombat checks one
self-targeted rise at the assigned coordinates and rejects an early
walk or swing. These tests establish action delivery. The Harbor
Blood Moor run on v0.18.236 ended before the Cold Plains and did
not show the shaman sequence. Client playback remains unverified.

### First attack after a Fallen revival in v0.18.236

The immediate AI timer can run again before the server sends the
current frame. In TestShamanRevivalCombat (Normal Cold Plains, seed 2),
a melee hit killed the Fallen at (5251, 5763) on frame 1. On frame 10
a shaman targeted its body with 0x6C selector 16. The server removed the
body, assigned a fresh Fallen one cell away and sent that Fallen's first
melee action in the same frame. The earlier forced-raise test stopped
before that AI decision.

Start the replacement's melee cooldown at spawn. Use one ordinary
MonStats aidel interval for its class and difficulty. For fallen1 this
is 15, 14 and 13 frames on Normal, Nightmare and Hell. This is a timing
estimate. Movement and regeneration still start normally. In the same
Normal encounter the first attack now occurs on frame 25, 600 ms after
assignment. The regression checks the caster, target, removal and
replacement IDs, room admission for the actions and a subsequent attack
on the player. It does not verify client animation or individual sounds.

### First sight of a resurrection in v0.18.232

A raised Fallen gets a new unit ID. The ordinary visibility pass could
assign that ID while the viewer still saw the old body and before a
newly visible shaman cast. When a pending cast consumes a body the
viewer already knows, process the caster before ordinary assignments.
Check that the caster is alive and visible, assign it once, send the
targeted action and retire the old body. A viewer who loses sight of
the caster still gets the removal.

The table-backed test calls raiseMonster with a Fallen Shaman and a
Fallen corpse. It checks 0xAC for the caster, 0x6C targeting the old
body, 0x0A for that body and 0xAC for the replacement, in order.
The test for a consumed body alone did not spawn a replacement.
TestBloodMoorMovement also checks that each 0x6C source matches that
viewer's last assignment or walk destination over 64 seeds. These
checks cover packet order and coordinates. Client interpolation,
casting animation and the timing of individual cues need observation.

### Corpse targets on first sight in v0.18.231

An arriving caster can use a body the viewer already sees. The engine
used to retire the body in the exit pass, so the subsequent visibility
check discarded the 0x6C action. For a known dead monster consumed in
that frame, keep its ID through the caster's 0xAC assignment and the
pending action. Send 0x0A and clear both visibility caches afterward.
The exception applies only to a corpse the viewer knew at action time.
An area reload cannot carry the reference across maps.

The arrival regression checks the order for three viewers. A nearby
viewer who saw the body gets assignment, action and removal. A nearby
viewer who never saw the body gets only the assignment. A viewer who
left range gets only the removal. These are engine packet checks.
Client animation and sound playback still need observation.

### First-frame combat after travel in v0.18.216

AI can act before a viewer receives the first unit assignments. The
previous visibility check discarded the swing or cast but applied
damage. A lethal hit before the local player returned to the known
unit map could also skip the death transition.

Hold 0x6C and 0x4D for viewers missing an assignment or loading the
destination. Check the viewer, area, visibility and range at flush.
Assign the required units before the action in that same update.
Register the local player even when dead on arrival so the ordinary
0x0D mode 8 and 0x18 life update follow the attack. The gateway still
suppresses local 0x59. Clear held actions after all viewers have been
processed. There is no replay on a later visit.

TestArrivalCombat places a player at (5675, 5764) in area 2 on seed
0x01403123 before the first tick after warp. At 40 life, two zombies
swing and the player has 39 life left. At 1 life, one swing precedes
one death. The engine test checks cast visibility for two viewers.
These packet checks do not establish client animation or audio playback.

### Close pursuit in v0.18.269

An occupied goal can leave the nearest open cell outside melee range.
If pursuit makes no progress within eight subtiles on each axis, check
for a reachable attack position. Search up to 16 steps in the 17 by 17
square centered on the target. Each candidate uses the live collision
map for the mover’s footprint and the normal melee contact check.
Store a successful route as a detour and take just the first checked
step. Recheck occupancy before each subsequent step. No client packet
or configuration changes are required.

TestZombieStop moves a character around Zombies in the Blood Moor on
Normal seeds 46 and 48, then stops at tick 180. The earlier engine
sent no Zombie swings after the stop on either map, even though other
enemies caused damage. Check adjacent steps from each last position,
attack origins and player life over 650 ticks. The engine fixture also
checks a sealed target and a blocker entering a planned route. These
tests exercise server behavior. They cannot establish client rendering
or identify the cause of an individual recording.

### Pursuit around moving obstacles in v0.18.215

A small target movement used to discard an extended route. A fresh
short search could reverse the previous step or leave the monster
waiting on the 25-frame retry timer. Reuse the route while the new
goal is within eight subtiles on each axis of the original goal,
matching the existing goal search radius. A changed goal forces a
new search for the final eight steps. Displacement and new occupants
still invalidate the route. Probe the intervening cells with the
mover's collision footprint and resume normal pathfinding when a
direct approach opens. The probe never authorizes a step by itself.

The solo zombie regression checks the second step at frame 19 after
a one-subtile target movement, then removes the obstacle and checks
for melee contact. A second regression alternates goals for 60 frames
and checks that only one extended search is needed. The drift limit
is a server tuning choice. No client or configuration changes.

### Mobile target selection near walls in v0.18.214

When multiple enemies are within the mobile AI’s aggression radius,
check sight to the nearest. If blocked, prefer the nearest visible
enemy within that radius. Equal distances favor the lower unit ID.
Keep the original pursuit target when no alternative is visible so
monsters can still route around obstacles. Single-target encounters
skip the extra trace. Fixed attackers and forced Taunt targets use
their own selection paths.

The mobile pursuit regression wakes a sleeping zombie on a divided
map, dispatches AI timers, and checks movement and the 0x6C target.
The nearer player is on the other side of a solid wall. The test
also checks the fallback after the visible player dies. This is a
synthetic multiplayer case, without client rendering or audio.

### Delayed stash commands in v0.18.213

Personal and Shared both use page 4. A gear transfer can preserve the
GUID and packed cell across owners. Resolve the owner at +5 for quick
equip (0x56) and +9 for swap (0x57) before searching either grid.
A controller drop (0x5C, hosted 0x17) with an explicit tab ID at +5
cannot fall through to personal gear after leaving that tab. Personal
requests still accept the player GUID, zero and 0xffffffff. Quick move
(0x54) has no owner field and continues to use local storage.

TestSharedGearStaleOwner moves a cap from Shared through the head slot
into the same Personal cell. It checks the saved item and absence of
item updates after a delayed request, then repeats the action with the
current owner. These are synthetic controller commands.

### Belt removal and replacement in v0.18.212

When the waist slot loses capacity, send each overflow potion’s belt
removal and backpack placement (engine actions 15 and 4) before removing
the worn belt. Work from the highest slot down so a lower removal cannot
shift another pending potion in the same column. Reserve the old belt’s
backpack rectangle during placement, including when a swap reuses the
incoming belt’s cells. The ground drop and Shared paths use the same
ordering without reserving a backpack rectangle for the belt.

TestBeltResize checks packet order, repeated commands, full backpacks,
retained rows, placement and reload. Switch rendering remains unverified.

### Movement during inventory saves in v0.18.211

The socket worker previously waited for a full inventory checkpoint
after ordinary pickups and backpack moves. The heartbeat and simulation
could keep running while the player's following stick reports waited.

Keep gameplay commands in order. Schedule ordinary inventory saves on
the connection's existing save worker. Adjacent inventory requests and
pickup notifications share a pending read of the latest engine state.
The worker takes saveMu before reading that state and holds it through
the write. Leave drains accepted jobs before the final snapshot. An
abrupt process failure can still lose changes since the last durable
write. Ground drops and Shared transfers keep their synchronous commit
checks. Skill allocation waits for pending saves because it reads the
cached point balance, which a Book of Skill can change.

TestSlowInventoryKeepsMovement holds charMu across a controller pickup,
two moves and a stick report. A peer receives 0x24 before the write
resumes. Reloading the file finds one cap at the final cell.
TestInventoryBeforeSkillSpend consumes a book and immediately spends
its point on Fire Bolt. No protocol, configuration or database changes.

### Storage waits and multiplayer frames in v0.18.105

The 25 Hz dispatcher previously waited for character saves. A slow
checkpoint for one player could delay monster movement, combat and
item updates in every hosted game. Pickup, death, level, quest, act,
waypoint and Hardcore saves now run in order on a worker for the
affected connection. Repeated adjacent pickup or identical death
requests can share one pending checkpoint. Kill XP still goes directly
to the player. The existing per-character save lock orders engine
reads and durable writes with commands. Death gold remains private
until the debit succeeds.

Disconnect stops accepting tick work and drains accepted events before
the final snapshot. The character and shared tabs remain reserved until
the write completes or the retry journal takes ownership. Automatic
town returns retry a busy game on the next frame.

Restore shared tabs before taking the join gate. A tab transfer still
excludes ticks between the command and its snapshot. During storage,
queue the owner's engine updates in order and release them only on
success. A failed transfer closes the session and leaves the final save
to disconnect. At 512 buffered packets a further packet closes a slow
connection. A slow store can still delay the affected player and other
storage operations. No wire or database changes are required.

TestSlowProgressKeepsWorldMoving holds the roster lock while another
player earns experience. TestSlowStashKeepsEngineTicking checks a real
deposit and the single balance update after commit. These tests reproduce
server stalls without identifying the cause of any particular disconnect.

### Basic monster damage and chill timing in v0.18.104

The host reads MonStats Crit and coldeffect for each class. After
accuracy and block checks, one critical roll doubles physical and
elemental attack damage before mitigation. A basic missile retains the
chance when launched. Critical hits do not double Crushing Blow or
extend poison and cold durations.

El1Mode A1 now selects the melee element independently of MissA1
and MissA2. Fire, lightning, magic, cold and poison use the difficulty's
El1Pct and damage columns with MonLvl DM unless noRatio is set.
Poison uses the existing timed damage path. The elemental roll and
Ghostly bonus share the attack's critical result.

[Chill effectiveness](https://theamazonbasin.com/wiki/index.php/Chill_effectiveness)
modifies monster walking speed and ordinary attack rate. For example,
zombie1 on Hell loses 25 percent. Its axial step at velocity 1 takes
24 frames instead of 18, and an attack interval of 13 becomes 17.
Player bow, throw and sequence spacing uses a 50 percent penalty.
Hireling weapon attacks also slow. Spell casting uses its own rate.

These changes do not cover every secondary attack, special AI timer,
pet critical, resource drain or player animation breakpoint. The
protocol and database schema are unchanged.

### Cold attacks and state changes in v0.18.103

Ghostly Champions roll additional cold damage from the promoted level's
MonLvl DM and difficulty-specific MonUMod constants 22–27. The base
chill lasts 150 frames at 25 Hz. Basic shots retain the roll at launch
alongside their native damage, even if the shooter disappears. Cold
damage does not increase Thorns or Iron Maiden returns.

Basic cold projectiles, Ghostly attacks and timed cold spells use the
target's effective cold resistance for duration. Half Freeze Duration
and Cannot Be Frozen affect the timer independently of damage.
Shorter chills preserve the later deadline. Visible units receive
0xA7 and 0xA9 transitions for cold (11) and freeze (1), including
expiry while standing still. The gateway widens each state to 16 bits.

See the [Ghostly bonuses](https://www.theamazonbasin.com/wiki/index.php/Ghostly)
and [cold damage mechanics](https://theamazonbasin.com/wiki/index.php/Cold_Damage).
Basic monster criticals and chill timing are covered in v0.18.104.
Switch presentation remains unverified. No schema changes.

### Random Unique and Champion packs in v0.18.102

The host now distinguishes randomly selected elite groups from fixed
map presets. A MonUMod chance roll selects two to four Champions or
one Unique with three to six minions. Terrain can reduce these counts.
One Champion slot can become a Berserker, Fanatic, Ghostly or Possessed
monster. Fixed map presets do not receive random packs. Baal's five
waves keep their own SuperUniques counts and use the leader and minion
stat adjustments.

The host applies MonUMod life multipliers to base life, recalculates
regeneration, and looks up attack stats at the promoted level. Defense
keeps its base level. Fanatics have reduced defense, Ghostly monsters
have 80 physical resistance and Possessed monsters reject area curses.
The gateway receives the scaled experience before party division and
hireling credit. Uniques, their minions and Berserkers use five times
base experience. Other Champions use three times base experience.
Champion loot uses TreasureClass2. Ordinary minions keep TreasureClass1.

See the [Unique](https://theamazonbasin.com/wiki/index.php/Unique_%28monster%29)
and [Champion](https://www.theamazonbasin.com/wiki/index.php/Champion)
mechanics tables. The pack seed and nearby placement are approximations.
Some random and fixed boss modifiers remain incomplete. See v0.18.113
for elite names and appearance limitations. No new
data files, configuration or database migration are required.

### Monster groups and targets behind cover in v0.18.101

For normal encounters the level generator supplies a class and minimum
group count. The host now places the remaining members after all leaders
have claimed their cells. Group size includes the leader and can reach
MaxGrp, with the single-leader exceptions for Fallen and scarabs. The
leader can also have PartyMin through PartyMax companions of its minion
classes. Presets, unique encounters, passive NPCs and spawned companions
do not expand into further packs.

The group roll uses the game seed, level and spawn index. This keeps it
independent of room and loot rolls. The host probes nearby rings up to
eight subtiles from the leader, skipping occupied or blocked positions.
Crowded terrain can yield fewer companions. This radius, the per-leader
seed and selection between two minion classes are approximations. The
initial group is distinct from replenishing a pack during combat.

Fixed traps and summoned sentries check line of sight before choosing
the nearest enemy in range. A Fallen Shaman can retry its bolt decision
against a second visible enemy inside the difficulty-specific range.
A successful first roll, a resurrection or a retreat preempts the retry.
Tests check the 0x6C target GUID, timing, actual trap damage behind and
beside cover, and placement on open and obstructed maps.

A Cube portal prefers a walkable arrival within 12 subtiles of the
entry, in sight of that entry and outside the default melee radius
of visible hostiles. In crowded rooms the ordinary entrance remains
available. This does not grant damage immunity. The round-trip test
covers return to Harrogath after opening a key portal in Hell.

### Fallen Shaman and Greater Mummy encounters in v0.18.100

Fallen Shamans now use the difficulty-specific MonStats decision gates
in the level simulation. At melee distance they can retreat one legal
step, with a spell fallback when cornered. At the bolt range boundary
they can approach instead of firing. A successful raise or bolt starts
the attack delay. In the Normal Cold Plains fixture, two 0x6C actions
for the same shaman must be at least 15 frames apart.

A shaman looks for Fallen and a Greater Mummy looks for lesser undead
(MonStats lUndead). Both skip pets, bosses, quest uniques and bodies
behind walls. Resurrection can relocate the unit and AI maps, so the
caster and body are identified by GUID. A raised monster can die and
leave another corpse, but its death skips the treasure roll and the
gateway callback for player, party and hireling rewards. The first
death still rolls treasure and reports the kill.

The simulation uses the shared combat random stream and one target.
The summon roll does not independently create new minions. Retail
pack replenishment and alternate target selection remain unverified.
The packet fixture checks action timing and translation. It does not
verify sound playback on the client.

### Heartbeat backlogs in v0.18.129

During a Switch 1.0.35.0 Harbor session a heartbeat arrived 17.58 s
after its predecessor while the client tick advanced 5.034 s. After
one more ping the server received no further commands and hit its
two-minute read deadline. This establishes a gap in server reads.
The available logs cannot separate network delay from a blocked reader.

The socket reader now queues up to 512 gameplay commands for the
single ordered worker. It handles no-op notifications and logs only
the sizes of unhandled 0x2B and 0x2C packets directly. These two forms
have 16-bit lengths. Their bodies never accumulate in the worker queue.
A full command queue still applies backpressure. Failed transactional
drops still stop execution of later commands.

After the join burst the sole socket writer checks a separate bounded
queue of 512 heartbeat replies between whole updates. When both queues
stay busy, alternate replies and updates. Preserve FIFO within each
queue, including 0x6D tick echoes in 0x8F. A full outbound queue ends
the session. The two-minute read and write deadlines advance separately.
The original load deadline remains in effect until the join completes.

The ping log records the elapsed interval, time waiting to queue gameplay
since the last heartbeat and both gameplay queue depths. Replies taking
at least one second from read to completed write log the elapsed time.
A successful write only establishes delivery to the local transport.

TestHeartbeatBehindMovement holds the world lock across 250 stick
reports, a dialog and a ping. TestHeartbeatBeforeQueuedUpdates holds
a write midway through an update and verifies two tick echoes interleaved
with 100 ordered updates. An in-flight write, a saturated reader or an
interrupted link can still delay a reply.

### Live heartbeat handling in v0.18.99

After the join burst the socket reader can answer 0x6D while gameplay
waits for the world lock, a save or an engine reply. It queues up to 32
commands for a single worker per player. Gameplay stays in order. A full
command queue applies backpressure to the reader, and pongs still share
the ordered outbound stream. Either queue can therefore delay a pong.

On EOF or 0x69 the worker finishes accepted commands before the final
checkpoint. A failed transactional inventory command stops the worker
and closes the connection without applying later commands. If the
outbound queue fills, further sends stop immediately and transport
shutdown runs outside the world lock.

The pipe tests hold the world lock across two NPC requests and a ping,
verify delivery of the last movement before peer removal, and hold a
slow connection open during outbound queue overflow. These tests cover
specific server stalls. They cannot establish why the earlier Harbor
session disconnected.

### Monster audio comparison on v0.18.232

In a private Normal game on Switch 1.0.35.0 in Harbor, send the same
6.4-second stick input from the Rogue Encampment bridge into the Blood
Moor three times. Keep Sound and Sound Effects at 100. Set music,
voices, UI, items, skills, ambient and combat to zero. Set Monsters
to 100, then 0, then 100. Use an isolated SDL3 output and count
50 ms stereo windows above −85 dBFS RMS. Between samples 40 and 65
at approximately ten screenshots per second, the counts were 39/50,
0/50 and 50/50 respectively. The character was alive during each
interval. The first two seconds on the bridge were quiet in all runs.

In the first pass, consecutive samples showed several Fallen closing
the gap after the player stopped, then a zombie lifting its arms and
swinging. Sound rose above −50 dBFS during that exchange. Multiple
enemies were present. The comparison isolates the Monsters setting
without identifying a specific cue or proving frame-perfect playback.
The Blood Moor sample did not include a shaman.

### Harbor encounter check on 2026-12-29

On v0.18.231, a level 1 regular Sorceress entered a private Normal
game with Switch 1.0.35.0 on a local Linux Harbor build with the
graphics fix. Two trips from the Rogue Encampment into the Blood Moor
ended with the death prompt and automatic return to the town waypoint
at 40/40 life. On the second trip, successive frames showed Fallen
approaching, surrounding the player and swinging. Sampled life values
included 40, 37, 36, 34, 24, 16, 10, 6 and 0.

Away from the waypoint, tapping Y on a belt Minor Healing Potion and
then separately on a backpack Scroll of Identify produced ground labels
after closing inventory. A recovered each item. After both deaths, Save
and Exit and a new private game, the staff, four belt potions and both
backpack scrolls were present. In the new game, pressing A on the
Identify scroll, moving the cursor one cell left and tapping Y also
dropped it. A picked it up again. Remastered graphics remained usable
through both game exits.

For this check Harbor used SDL3 on an isolated output. The null engine
discards audio. With Sound Effects, Monsters and Items at 100 and
music, voices, UI, skills, combat and ambient volume at zero, no idle
town window exceeded −85 dBFS RMS in seven seconds. Each direct drop
produced 11 active 100 ms windows and each pickup produced one.
The second crossing and encounter produced 81 active windows out of
110. These samples cannot identify individual cues, rule out brief
movement corrections or establish exact hit timing. No shaman raising
a Fallen was observed.

### Harbor encounter check on 2026-12-27

Tested v0.18.98 with Harbor 507422b057 on Linux, firmware 23.0.1 and
Switch game 1.0.35.0. In a private Normal game, a level 1 regular
Barbarian crossed the bridge into the Blood Moor. Fallen pursued and
swung at the player. A zombie advanced across successive frames. Life
fell from 55 to 0, the death prompt appeared and the character returned
to the town waypoint at 55/55.

For audio checks use an isolated output with music, ambient, combat
and skill volume at zero. Keep Monsters, Items and Sound Effects at
100. The idle town sample was silent. During the encounter there was
audio activity, but the measurement cannot identify each sound or
establish timing for each attack. The shaman sequence was not observed.

In town away from the waypoint, highlight the Tome of Town Portal,
tap Y, close inventory, select the label near the player and press A.
Across three cycles, each drop produced nine active 100 ms windows and
each pickup produced one (RMS above −85 dBFS). The label disappeared
and the inventory showed 20/20 after each cycle and after Save and Exit
followed by a new private game.

The first session ended unexpectedly after distorted geometry appeared.
The server read EOF. Cause unknown. The rendering problem also appeared
on character selection. In the next game **ZL + Minus** switched to
legacy graphics, which made the encounter visible. This run does not
verify remastered rendering stability, extended play or physical hardware.

### Player attack recovery and visibility in v0.18.134

Melee attacks share the weapon recovery deadline with shots and throws.
Check reach (including left-hand swings) and recovery before spending
mana or charges. Scheduled follow-ups extend recovery through the last
strike. The existing sequence model uses five frames at base speed,
adjusted for attack rate and chill. Exact weapon and class animation
breakpoints are unverified.

An accepted melee action uses the same 0x4C observer rules as targeted
projectiles. Basic attacks use rank one. Emit one action per sequence,
including strikes that also launch missiles. TestPeerMelee checks normal
attacks and Zeal with a nearby player and another player in town.
Delivery alone does not establish client animation or sound playback.

### Remote projectile casts in v0.18.133

When a player skill launches one or more player-owned missiles, queue
one action for each nearby observer who knows the caster and any target.
Exclude the caster, clients changing levels and automatic triggers. A
failed cast cannot reuse a missile from an earlier volley. The gateway
checks the caster's room before forwarding the action. It still drops
type 3 object assignments. No client or schema changes are required.

The engine emits the Switch layouts directly. The first six bytes are
the opcode, player unit type 0 and caster GUID. All integers below are
little-endian. Both layouts end with the caster's two u16 coordinates
and two reserved bytes sent as zero.

| Opcode | Size | Fields after caster GUID and before caster position |
|---|---|---|
| 0x4C | 20 | skill u16, rank u8, target type u8, target GUID u32 |
| 0x4D | 21 | skill u32, rank u8, target X u16, target Y u16 |

Switch 1.0.35.0 main 7e0f7c70e61b has dispatch rows at 0x2082348
and 0x2082360 with sizes 20 and 21. For unit casts, 0x2e9064
(360c4079) and 0x2e906c (35a040b8) read offsets 6 and 10. The
byte reads at 0x2e90b0 (89264039) and 0x2e90bc (89224039)
use offsets 9 and 8. The ground handler at 0x2e9158 (356040b8)
reads a word at offset 6, followed by coordinate reads at 0x2e9160
(36b04078 37d04078) and a byte at 0x2e91ac (892a4039).
The respective action selectors at 0x2e90d4 (c0028052) and
0x2e91c4 (a0028052) are 22 and 21. We infer the skill rank field
from the action payload. TestPeerProjectileCast exercises both layouts
with Charged Bolt and three players. TestPeerCastRooms checks room
admission, local echo suppression and framing. Client animation and
audio playback remain unverified.

### Monster cast animations in v0.18.98

The Switch 1.0.35.0 0x2C handler reads an event selector at 0x2e8568
(020c4079). At 0x4bd760–0x4bd76c (c82a0051 f30300aa 1f790171
68120054), selectors outside 10–104 take the default path. At 0x4bd9b8
(680240b9 88000035) non-player units skip the call at 0x4bd9c8
(defbff97). This explains why sending raw monster Sounds indices such
as 1866 did not request playback. Retain player pickup event 1.

Use the unit-target 0x6C branch instead. The action rows at 0x1da7c4c
plus eight times the selector map 5, 10, 13, 15, 16, 27 and 29 to
SC, A1, S1, S2, A2, S3 and S4 respectively. For example, 0x1da7c74
contains 0700000001000000. Each matching jump entry at 0x1da79b8
plus twice the selector contains 8c00, reaching 0x49fa64 (fa1b40f9).

Keep the MonStats SkNmode alongside the resolved skill. For a named
MonSeq, use the first attack frame with an event, or the first attack
frame if none has an event. Unmapped modes fall back to A1. This
approximates multi-stage animations. Successful casts send one action
to viewers who know both units, including casts outside the normal
attack loop. A raise targets the original corpse before its removal.
TestShamanCastMode checks a Cold Plains shaman using A2 on seed 2.
These automated checks establish packet delivery only. Individual cast
sounds and animation timing still need client observation.

### Switch action selectors (v0.18.6)

The dispatch at 0x4b6ad0 takes an action selector. The monster table at
0x1da7c4c maps selector 1 (destination coordinates) to walk mode 2,
and selector 10 (unit type and GUID) to attack mode 4. Use these at
offset 5 of 0x67 and 0x6C respectively. Selector 2 falls through the
monster switch and selector 4 treats its arguments as coordinates.

Player action 0 targets a unit for movement. Action 8 at 0x4aa71c
reads coordinates (0x4ab32c) and starts mode 0. Action 9 at 0x4aa974
sets mode 17. Action 7 returns the player to neutral after revival.
Send all three via 0x0D with the action at 6 and u16 x and y at 7
and 9. On v0.18.5 Harbor displayed 1 HP without a death prompt
until automatic recovery. The gateway sends action 9 once after
one second. A regular character
can request revival with C2S 0x3F. After ten seconds without that
request the gateway initiates the same town return. Both paths check
the live connection and Hardcore flag under the game lifecycle lock.
The engine heals on town entry. The gateway waits for destination
rooms to send action 7 and resume input. Harbor on v0.18.6 showed
the death prompt and restored full life but left the player at the
death site. The 0x15 handler calls 0x45fa10 and 0x4b63c0, which
skip position updates for modes 0 and 17 at 0x45fc70 and 0x4b645c.
From v0.18.7, same-act recovery adds town rooms, sends action 7,
reassigns the local player with 0x15 and then removes old rooms.
Harbor still reported the old coordinates after this sequence. Starting
in v0.18.8 the gateway repeats the assignment after 500 ms unless movement
already confirmed arrival. While waiting it discards movement originating
more than 32 subtiles away on either axis and schedules one more assignment
after 250 ms if needed. A new area or engine teleport cancels the retry.

In v0.18.235 a nearby field report can no longer confirm arrival.
TestTownSpawnConfirmation places the old position six subtiles from the
town spawn across the boundary. The first movement report must originate
within 32 subtiles per axis in a room marked with the destination town's
area. Until then, retry the same assignment at 80 ms (two simulation
frames) and retain the original 500 ms fallback. If both deadlines have
passed, issue one assignment. Subsequent stale reports still schedule
a retry after 250 ms. A confirmed move cancels both deadlines.

TestDeathReturn runs manual and automatic recovery separately. Deliver
the engine messages immediately after the room update, as the live
ticker does. Check movement before the first retry and between retries,
duplicate requests, Hardcore exclusion and the restored inventory.
The client can still display restored life while loading town. These
checks do not measure screen timing.

Harbor on 2026-12-29, deployed v0.18.235, Switch 1.0.35.0, remastered
graphics, private Normal game. A level 1 regular Sorceress returned from
the Blood Moor to the Rogue Encampment three times. The server recorded
three area 2 to 1 transitions. With no input, 40/40 first appeared
9.96 seconds after the first death prompt sample. With Plus pressed
1.00 second after the prompt, 40/40 appeared 0.34 seconds after input.
Both captures still showed the death site for two samples at full life.
Loading appeared about 0.18 seconds after the refill and the waypoint
about 0.47 seconds after it. These are capture intervals, not exact
client frame timings. Holding the stick from 0.3 seconds after Plus
through loading moved the character away from the waypoint in town.
No return to combat occurred. This does not isolate which assignment
the client accepted or establish retail timing.

The controller Y action sends 17-byte C2S 0x5C. Two presses over a
Tome of Town Portal in Harbor produced two unhandled 0x5C messages
on v0.18.0. The Switch sender at 0x3b9e1c writes the GUID at 1, an
auxiliary field at 5, source page at 9 and packed position at 13.
Stored items pack u16 x and y. Equipment uses page 255 and a body slot.
Normalize to the hosted 0x17 command with the source fields preserved.
The short 5-byte 0x17 command still releases inventory items by GUID. A repeated
request cannot create a second copy. Vendor actions use 0x38 with buy, sell
and repair on 0x32, 0x33 and 0x35. Prices and repair costs are approximate.
Gambling offers fourteen items. Health and mana potions use the recovery amount and frame count from Misc.txt. Rejuvenation applies immediately.

Party XP requires a living nearby member and a credited kill. Some indirect
damage sources still lack attribution. Quest handling includes the Den clear
check and selected boss rewards. Quest chains, environmental effects and
controller inventory operations remain incomplete. Club rankings use the configured membership file or HTTPS feed. Unknown command layouts
are unsupported. The social fallback cannot simulate combat.

For integration tests, point BATTLENET_D2_ENGINE_BIN at the matching build
and BATTLENET_D2_DATA_DIR at the runtime data directory, then run
`GOWORK=off go test -race -count=1 ./...`. These tests check packet contents
and state. Verify motion, audio, death, return to town and inventory actions
on a Switch as a separate step.

### Cube and character saves in v0.16.0

The Switch Cube panel selects the box and enumerates storage page 3.
The sender sets opcode 0x20 at 0x3a8914 (0b048052), stores the count
minus one at +7 at 0x3a8938 (e81f0439), then sends at 0x3a89e4
(3398fc97). Bytes 1–4 hold the Cube GUID, followed by its page and
packed position. Each ingredient from +8 occupies five bytes, a u32
GUID and X in the low nibble with Y in the high nibble. The server
requires a complete one-to-one match with the occupied grid.

CubeMain rows use item codes, equivalent item types, qualities, quantities,
difficulty and the Ladder join flag (bit 5). Supported outputs include
gem and rune upgrades, rejuvenation potions, magic and rare rerolls,
repairs, socket rolls and the two campaign assemblies. Version 0.17.0
adds crafting, equipment tier upgrades, charge restoration and portals.
Unrecognized recipes leave the grid intact. Act II and III objectives
supply ingredients. Stage credit still allows the final interaction for
characters that progressed without physical ingredients.

Item record byte 49 stores socket count in bits 0–2 and ethereal in bit 3.
Bit 4 requests full charges when reconstructing stat 204. Bytes 50–51
hold the one-based CubeMain recipe row in little endian. Byte 52 holds
the cumulative level penalty. Deploy the host and engine together and keep
CubeMain row ordering stable for saved crafts. The engine rolls fixed
modifiers after the affixes using the saved seed. Equip checks include the
base type, quality, affixes, crafting, socket contents and tier penalties.

### Unit speeds (v0.18.5)

Send the base percentages for ItemStatCost 67, 68 and 69 (movement,
attack and other animation rates) as 100 on character initialization
and after 0xAC monster assignment. Local 0x1E carries stat, value and
parameter as u16 fields. For monsters 0x9F uses u16 stat at 1, GUID at 3
and u16 value at 7. Byte variants 0x9E and 0xA1 put the value at 1,
u16 stat at 2 and GUID at 4 (0x2eeaa8 and 0x2eead4). Only send these
updates after the room guard has accepted the assignment.

### Frame delivery and life updates (v0.18.1)

Pass queued events to the host before the visibility update in a separate
IPC message. The old combined frame could truncate a packet at 64 KiB or
leave insufficient space for visibility changes. Keep both messages in
order. The gateway reports simulation and dispatch time above 40 ms with
a ten-second rate limit. S2C 0xAC byte 11 uses the current 128-scale life
fraction, including when a viewer enters an ongoing fight. S2C 0xAB uses
the same calculation. Apply player hpregen at 1/256 HP per point per frame
in the living player loop. Monster regeneration stays on the timer queue.

### Individual skill bonuses in v0.18.150

Eligible bases use the StaffMods class in ItemTypes. Drops, shop inventory
and newly generated cube items roll up to three distinct skill IDs from
the class's six groups. Charsi adds the item level to the count roll and
half the item level to each rank roll. Imbuing retains ethereal status.
[Staffmod rules](https://www.mannm.org/d2library/faqtoids/staffmods_eng.html)
describe the thresholds. Retry order and the random sequence remain
approximate for Switch 1.0.35.0.

Each entry becomes stat 107 with the skill ID as its parameter. The skill's
required level contributes to the equip check. The gateway and engine
append three little-endian u16 entries at offset 271. Bits 0–8 hold the
skill ID and bits 9–10 hold rank 1–3. Zero ends the list. Older JSON
saves without `staff_mods` keep their existing stats. Restore rejects
duplicates, holes, invalid ranks and mismatched item classes.

### Tools of the Trade in v0.18.149

In the Barracks (28), place the Malus stand at the type 2 preset 108
near the Smith (superunique 20). Operating the stand at level 8 or
higher drops hdm once and sets mode 2. The Smith can still be alive.
Pickup checks the character level, difficulty and personal inventory,
including equipment, stash and cube. Only pickup sets slot 3 mask 33.
An older save with just mask 1 can still turn in its pre-item credit.

Charsi (154) consumes the backpack item and records completion and
mask 37 before the next tick. A held item is still on the cursor and
cannot be submitted. Eligible level 8 party members can receive credit
outside town. A separate Malus remains available for its owner to
return. Service 1 on 0x2e spends the deferred imbue via mask 128.

TestCampaignStages and two alternate campaign seeds check ground
pickup and hand-in. TestMalusReturn checks immediate save, older
progress and ineligible items. Engine tests cover four maps, level
gating, repeat operation, cursor and party credit. Party eligibility
and exact rare item skill bonuses have not been compared in the client.

### Prison of Ice in v0.18.148

Place Frozen Anya (558) at the Frozen River marker (460) near
Frozenstein (superunique 59). A first interaction sets slot 37 bit
mask 1. Malah (513) gives the quest potion (ice) and sets mask 2.
Returning with it in the backpack consumes the potion and sets mask 4.
A cursor reservation, stash or cube copy cannot thaw Anya. The server
uses item levels 1, 2 and 3 to distinguish difficulties. Characters
with an older mask of 3 can get the missing potion from Malah.

Living party members in area 114 within 80 subtiles share credit and
lose redundant potions of that difficulty. Only those credited see
mode 2 on object 558. On return, Malah gives the scroll (tr2). A full
pack places either gift on the ground. Repeated conversations check the
current session’s ground item and personal grids before issuing another.
Nihlathak (514) offers gambling before Crystalline Passage. Entering
113 or 114 records mask 64 to hide him in town. Anya takes over after
turn-in. Earlier dialogue-dependent departure timing remains unverified.

TestFrozenRiverRescue exercises the round trip, rejoin and repeated
interaction. TestMalahPotionRecovery and TestNihlathakGamble check
replacement and town service availability. Engine tests cover four
layouts, party distance and full-pack handling. The party range is an
approximation. Client dialogue and thaw animation remain unverified.

### Prisoner evacuation in v0.18.147

Reserve Frigid Highlands doors before placing random packs. Each
destroyed door creates a temporary object 189 at the opening. It has
no player travel destination or ownership. Send 0x51 in mode 1,
0x0e for modes 2 and 3, then 0x0a when closing finishes. The opening
and closing intervals use the frame counts and deltas in Objects.txt.

Each surviving prisoner walks toward the portal at class 534 velocity
using the live collision grid. Arrival requires a completed step,
line of sight and a distance of at most three subtiles. A prisoner can
still die en route. Only the fifteenth arrival grants slot 36 credit.
Eligibility uses the last door opener and living party members within
80 subtiles at that time, even if a different group arrives last.
This replaces the instant release and synthetic kill event in v0.18.146.

TestPrisonRescue checks one-cell movement, portal states and delayed
credit. Engine tests cover casualties before and after release, staggered
arrivals and party eligibility. Exact portal placement, arrival distance,
party limits and client rendering remain unverified.

### Rescue on Mount Arreat in v0.18.146

In area 111, pair each type 1 preset 434 with the nearby type 2
marker 473. Each pen has one stationary breakable door and five
class 534 prisoners. Hostiles can target them. A door releases its
survivors once. Neither doors nor prisoners leave loot or usable
corpses. The level retains the rescue count through idle eviction.

Only the fifteenth escape sets slot 36 bits 0–2 together for the
killer and eligible nearby party members. Individual doors no longer
advance the saved quest. An old mask of 7 still allows turn-in.
Qual-Kehk (515) gives r09, r08 and r07 once, with ground overflow,
and unlocks paid Barbarian recruitment. Revival remains available
for an existing dead hireling. The server checks hire requests even
if the client retains an earlier list.

TestPrisonRescue checks assignments and melee destruction in one
generated area. TestPrisonReward covers partial, ready and completed
saves. The engine tests eight layouts, duplicate release and a casualty.
Placement within pens is approximate. Survivors disappear when freed.
Escape movement, portal presentation and exact party range remain open.

### Kurast quest items in v0.18.145

In area 94, bookstand 193 drops Lam Esen's Tome (`bbb`). In area 78,
Objects.txt marks the Gidbinn decoy (252) selectable and the altar
(251) nonselectable. The decoy spawns a Champion or Unique Rat Man
(class 141). Only that guardian's death drops `g33`. The two object
timers use FrameCnt1 (3 and 8 frames). The guardian roll, timing and
fallback position approximate retail behavior.

Quest slots 17 and 19 use 0x20 for physical items. Pickup sets 0x01 for
the tome or 0x03 for the blade. Activating the decoy alone sets 0x01 in
slot 19. Hand-in checks backpack ownership and difficulty, removes the
item, and sets 0x04. Previously earned flags without 0x20 still work.
Party members in Kurast Docks without their own copy share hand-in
credit. Exact party boundaries remain unverified.

Alkor awards five attribute points immediately. A partial save cannot
persist spent points before the inventory checkpoint. After Ormus accepts
the Gidbinn, Asheara supplies a free Iron Wolf only if no living or dead
hireling is owned and sets 0x08. Returning to Ormus grants a ring at
item level 21, 35 or 75 by difficulty. Placed Iron Wolves in Kurast
Docks have no hostile AI. Recruited Iron Wolves keep their owner and AI.

### Golden Bird in v0.18.144

Act III areas 76–102 select the first Champion, Unique or Super Unique
assigned to a viewer. A qualifying death before the first assignment
can also supply the drop. This approximates spawn order because the
server populates whole levels. One Jade Figurine (`j34`) can drop per
game. Completed characters cannot pick it up. Pickup requires backpack
space and the original difficulty. Meshif (264) exchanges it for the
Golden Bird (`g34`) in the same 1×2 space. Alkor (254) takes the bird
and credits party members in Kurast Docks who have no bird or figurine
of their own. The exact retail party boundary remains unverified.

Slot 20 tracks pickup (1), exchange (2), hand-in (4), eligibility for
the Potion of Life (8), use (16) and physical item tracking (32).
Legacy unfinished saves with stages 1 or 3 can recover their missing
object at the matching NPC. Completed legacy saves retain their old
bonus. Speaking to Alkor again issues or replaces the unused potion
(`xyz`). Inventory use adds 20 current and maximum life once per
difficulty. A progress-only write excludes the bonus until a full
inventory checkpoint records consumption. The difficulty marker uses
the same item level convention as Radament and Malah.

### Radament and Malah consumables in v0.18.143

Only SuperUniques row 10 in area 49 grants Radament credit. Eligible
players receive the Book of Skill (`ass`) in inventory. Talking to Malah
after the rescue gives the Scroll of Resistance (`tr2`). Use the item
from the backpack with 0x20 for one unspent skill point or +10 to fire,
cold, lightning and poison resistance. The rescue still unlocks Anya's
independent class reward. The server delivers the book directly to each
eligible player. Retail ground-drop placement is unverified.

Quest slots 9 and 37 use stage bit 0x08 for entitlement and 0x10 for
consumption. Completion without 0x08 keeps the old automatic award.
Anya's class item uses 0x80 independently. Item level 1, 2 or 3 records
the originating difficulty in the existing inventory snapshot. This is
a server convention. Atma and Malah can replace a missing unused item
after checking the backpack, personal stash and cube. A full pack leaves
the entitlement pending. An unearned, spent or wrong-difficulty item
grants nothing. Skill-only saves defer changes when the persisted book
consumption bit differs from the engine snapshot.

### Knockback and companion travel in v0.18.142

Monster knockback checks the unit's collision shape against the destination
and both side cells of a diagonal, just like retreat. On success it clears
the previous pursuit route and walk delta. A blocked push preserves the
unit's occupancy and does not send a movement update.

On a level change with terrain loaded, resolve the player landing near the
requested location, waypoint or entry. Reserve the player's position and
then mobile companions, large first. Each companion checks up to 32
subtiles from the preferred offset (+2, +2), including live monsters,
players and earlier arrivals. If any reservation fails, release all
reservations and keep the original group, timers and effects in place.
Stationary traps are removed only after successful travel.

A synthetic group of eight companions crossed levels 2, 4, 18, 25, 43,
113 and 1 on each of four Normal seeds (0x01403123, 1, 3, 7). After
lifting each companion, 224 of 224 footprints conflicted with terrain or
other units on v0.18.141 and zero of 224 on v0.18.142. This checks
landing clearance. It does not measure subsequent movement or establish
retail landing order or search radius.

### Monster movement clearance in v0.18.141

Monster and pet paths use the same collision shape as placement. The
navigation cache keys terrain by mask and size and checks live occupants
after lifting the mover. Player path requests keep their existing point
check. When a blocked pursuit goal snaps across a wall, try a passable tile
in the start component within the same goal radius. An open goal in a
disconnected component still fails. Retreat checks both sides of a
diagonal step with the full footprint. Large units also check for small
monsters and pets whose footprints would overlap in the reverse direction.

When the 2,000-node search has no closer partial step and reaches its
limit, one monster per game frame can retry with a 20,000-node budget.
Each monster waits at least 25 ticks between extended searches. A cached
detour checks each new step against live occupants and is discarded on
obstruction or displacement. See v0.18.215 for destination changes.

Run `zig build test-game test-movement` from `engine/` with
`BATTLENET_D2_DATA_DIR` pointing to the extracted game data.

Pet placement checks terrain and occupancy before the AI can run. Passive
NPCs remain interactable and are excluded from hostile selection. Boss
teleports, burrow attacks and companion catch-up check the whole landing
area. A failed blink leaves the unit in place and does not start the boss
cooldown. Baal's action weights now use the actual line of sight.

The movement diagnostic requested a first step toward points ten subtiles
away in each cardinal direction from mobile AI units in the same 24 normal
area and seed combinations used below. It checked the returned destination
with the mover lifted. Of 14,552 requests, v0.18.140 returned 13,835 moves,
including 7,143 with a blocked footprint. With extended retries eligible, the
updated sample had 14,548 requests and returned 11,390 moves
with zero blocked footprints. This synthetic check covers
first steps. It does not measure continuous pursuit or client playback.

### Monster spawn footprints in v0.18.140

Initial spawns, pack members and newly summoned hostiles use the monster's
collision shape when searching within 32 subtiles of the requested position.
A small shape checks the center and four cardinal neighbors. A large one
checks the entire 3 by 3 square. Zero-size shapes retain the point check.
The server uses the same footprint conversion for monster escape teleports.
Flying and door-opening masks remain specific to the monster. Passive NPCs
keep their preset positions.

Companions check the whole footprint and line of sight during the initial
search. The search stays within eight subtiles for ordinary packs, twelve
for named packs and five for spawner children. Checking only the center
here could push the final placement across a wall during a second search.

A diagnostic sampled successful placements before settling each unit on normal
difficulty with seeds 0x01403123, 1, 3 and 7 in areas 2, 4, 18, 25, 43 and
113. In v0.18.139 every center was clear, but 1,303 of 3,557 placements had
a blocked footprint. Repeating the sample with the new check found zero of
3,663. Placement totals can change when pack positions change. This measures
spawn clearance only. It cannot establish client animation or later movement.

### Barrel placement in v0.18.139

The act object pass generates candidate positions before the collision map
exists. Once terrain is loaded, reserve fixed objects and accepted scattered
barrels before retrying rejected candidates. Classes 7 and 11 require a room,
a unique tile and a clear placement and player path mask. Preserve authored
preset positions. Retry within the original room using the two-subtile spacing
from both Objects.txt rows, then two bounded room rolls. Omit a candidate if
no attempt succeeds. A separate seed keeps retries out of combat, loot and
other object rolls. This approximates cluster placement. Exact retail cluster
counts, spacing order and random draw order remain unverified.

For normal Crypt seed 0x01403123, the original 30 rolls included 15 wall
cells and six preset markers. The regression checks every resulting barrel
against the terrain before stamping collision. TestBarrelEncounter checks
two clients observing the relocated ordinary barrel at (10150, 5131) and
the original explosive barrel at (10145, 5086), including movement onto both
tiles after destruction.

### Barrel interactions in v0.18.138

Direct object interaction and targeted attacks on unit type 2 share a single
transition for classes 7 and 11. Intact barrels reserve one tile. Mode 1
releases object collision immediately. Mode 2 follows after 11 frames for
ordinary barrels or 10 for explosive ones. Rebuilding a dormant level restores
the collision appropriate to the saved mode and preserves underlying terrain.

The following offsets are relative to the Switch 1.0.35.0 main module.
The inferred OperateFn table at 0x20a3460 maps entries 5 and 7 to 0x6ad370
and 0x6ad590. In the latter, 0x6ad6b0 (1f080071) compares distance with 2
before the recursive call at 0x6ad6c0 (b4ffff97). We queue adjacent explosive
barrels once each. The living target check at 0x6ad6ec (1f250071) limits
squared distance to 9 before 0x6ad700 (5c1b0094) calls 0x6b4470.
The frame count load and increment at 0x6ad764 (089d40b9) and 0x6ad770
(03050011) agree with FrameCnt1 + 1 in Objects.txt.

We interpret stat 6 at 0x6b4548 (c1008052), shifts at 0x6b455c (087c0513)
and 0x6b4568 (087c0313), and 0x6b4660 (6c010411) as a current-life roll
from 1/32 to 1/8 with an extra 256 fixed-point units in the draw width.
The hit chance floor is 65 at 0x6b4610 (29088052). The selector at 0x6ad6fc
and store at 0x6b47a0 (ea2300b9) suggest physical damage.

For ordinary barrels, 0x6ad458 (1f094071) and 0x6ad45c (c3000054) support
a monster roll of at least 8192 in 10000. The separate loot comparison at
0x6ad4a4 (1f510071) and branch at 0x6ad4a8 (88000054) accept 0 through 20
in 100. Monster selection uses the level pool as an approximation of the
active roster. Exact random draw order and cluster placement remain unverified.

### Ordinary chest locks in v0.18.137

Only the 43 Objects.txt rows with Lockable set, InitFn 3 and OperateFn
4 enter the lock roll. Quest chests and portals keep their own handlers.
Use 8 plus half the area's Levels.txt MonLvl1, rounded down, as the
percentage. The game seed, area and coordinates determine the roll.
This keeps locks stable across visits without claiming retail RNG order.

The 1.0.35.0 object handler reads packet byte 13 at 0x2e9408 (09344039),
stores it at 0x2e9410 (e9030039) and calls 0x4603f0 at 0x2e9418
(f6db0594). The interpretation of bit 7 as locked and the normal chest
drop rules follow the [classic object analysis](https://github.com/IgorKonovalov/diablo-2-recompilation/blob/main/docs/specs/objects/README.md).
On success clear the lock, broadcast 0x0E mode 2 once and roll the
treasure class twice. An unlocked ordinary chest skips the roll 25%
of the time. Individual treasure rolls can still return no items.

Follow the [key rules](https://classic.battle.net/diablo2exp/items/basics.shtml)
for Assassins and backpack keys. Decrement the stack or remove its last
key and request an inventory checkpoint through event 7. A cursor-held
stack is reserved. TestLockedChest checks two players, replay, saving
and re-entry in the Blood Moor. Client display remains unverified.

### Controller stack and Cube targets (v0.18.1)

Both 21-byte commands carry the source GUID at offset 1 and target GUID at
5. C2S 0x21 (sender 0x3b48e0) shares the slot, page and packed cell fields
of 0x28. For plain matching stacks, transfer only up to the base item's
maxstack value. Leave excess on the source. C2S 0x2A (sender 0x3b5150)
uses the Cube page at 9, Cube cell at 13 and requested destination at 17.
Each cell packs x and y as little-endian u16 values. Verify the Cube GUID
and position before placing the item. Reject replays from inside the Cube.
After a ground pickup, follow the inventory placement with child records
for occupied sockets, just as on reload.

### Private storage ingredients in v0.18.136

Resolve the source GUID of 0x21, 0x28 and 0x29 against the backpack,
Cube and personal stash. Use the same access checks and cursor reservation
as a private drop. Keep shared pages out of these single-owner commands.
When consuming a held item, restore the original page and cell locally
before removing the item or attaching its GUID to a socket. A partial
merge updates the remainder on its original page.

An explicit scroll transfer checks the destination page, GUID and cell.
Ground pickup and merchant purchase still search only the backpack.
TestStorageCursorActions covers both storage pages, stale requests,
replay, cursor updates and checkpoint contents. The client display
remains unverified for these actions.

### Controller sockets and tomes (v0.18.0)

On Switch v1.0.34.0 both commands are 21 bytes. Offsets include the opcode.
The four-byte fields are little endian.

- C2S 0x28 sends the filler and host GUIDs at 1 and 5, body slot at 9,
  page at 13 and two u16 grid coordinates at 17 and 19. The grid sender
  at 0x3b4860 sets slot zero. Equipment uses page 255 at 0x3d766c.
  The check at 0x3bfbe4 uses ItemTypes row 53. Check ownership, cursor,
  slot or cell, free sockets and level before consuming a gem, rune or jewel.
- C2S 0x29 sends scroll and tome GUIDs at 1 and 5, then page, x and y
  at 9, 13 and 17 (0x3bfb3c). The checks at 0x3bf9f4 and 0x3bfa58
  distinguish scrolls and books and require matching subtypes. Inventory
  tomes keep zero charges after use. Pickups and purchases can refill them.
- S2C 0x9D action 0x13 dispatches at 0x2ee9fc to 0x472b80, which looks
  up the owner using bytes 8–12 and attaches the item at 0x47302c.
  Send a separate mode-6 child per occupied socket with owner type 4
  and the host GUID. Regenerate child GUIDs on join. The 252-byte packet
  limit leaves 239 bytes for the body. The engine includes word bonuses
  in the host stats. Client rendering and localized word names are unverified.
- Bytes 53–54 of the engine record store a one-based Runes row. Keep its
  order stable. Bytes 55–246 store six ordered 32-byte records with code,
  quality, level, padding, seed, prefix, suffix, unique ID, six rare affixes
  and two name IDs. Old JSON defaults to empty sockets. Roll effects by
  equipment type and seed. The Cube unsocket recipe destroys all contents
  and clears the word while preserving the number of sockets.

The 108-byte snapshot extends the 54-byte stats prefix with 48 stage bytes
and a six-byte quest completion bitset. Inventory and snapshot requests
hold one engine lock across both replies and verify the game and connection
IDs. On leave, a complete checkpoint survives loss of the removal reply.
TestLeaveCheckpoint simulates this failure. TestTransmute covers stale,
duplicate and reordered IDs, unsupported recipes, replay and reconnects.

### Storage in v0.15.0

Object 354 in area 60 grants one 2×2 `box` before advancing the staff
quest. A full inventory leaves the chest available for another attempt.
Inventory.txt defines a 3×4 Transmogrify Box grid. C2S 0x18 and 0x54
target container 3, saved as container 3 and serialized as raw page 4.
The Cube cannot contain itself or be discarded while holding items.

### Timed spell impacts in v0.18.39

The host resolves 0x0D unit targets to their position at cast time.
Falling spells retain that location, the launch side, damage credit,
rank, synergies and mastery. Each timer advances with its own missile.
Child missiles enter the simulation after the active list is compacted.
The Switch translator still suppresses type 3 CreateObject packets.

| Skill | Server behavior |
| --- | --- |
| Meteor (56), VampireMeteor (171), Phoenix Strike (280) first charge | Impact after 60 frames. Apply the blast once, then accumulate resisted fire in 1/256 HP for Param3 + rank × Param4 frames. |
| Blizzard (59) | Emit a shard every four frames for 100 frames. Each shard lands nine frames after emission. Blocked sites are skipped. |
| MonBlizzard (205) | Use the monster missile's physical and cold damage, level-scaled duration and shard interval. |
| HellMeteor (213) | Use the missile's 225-frame fall time, fire damage and five-subtile radius. |
| Frozen Orb (64) | Advance at Vel 10, emit one rotating bolt per frame and release 16 shards on frame 30 or at the last clear cell before an obstacle. |

Claws of Thunder and Phoenix Strike rings use traveling shots and
per-release hit tracking. Chaos ice bolts can freeze ordinary enemies.
Storm scatter, monster interval scaling, flame coverage and chaos ice
paths remain approximations. The simulation tests cover moving targets,
resistance, pets, cast snapshots, walls and expiry. TestTimedSpells
checks server missile IDs and timing on Blood Moor seeds 1 and 3.
These checks do not establish client animation or audible playback.
No new configuration or save format changes are required.

### Spell travel and collision in v0.18.38

The hosted simulation uses the same fixed-point movement as weapon
shots for moving Nova rings, Howl, elemental fans and ordinary moving
spell missiles with pSrvDoFunc 1. Each frame adds Vel in sixteenths of
a subtile and tests the crossed cells against the map. Range limits the
number of frames. A wall can stop a shot before impact.

Nova, Frost Nova, Poison Nova and Howl launch 64 rays. Howl reads the
rank velocity bonus in calc1 and checks the level threshold at contact.
The fear origin stays at the cast location. Monster Nova casts expand
from the caster and the tower ring uses eight directions at the target.
A per-cast hit set prevents adjacent rays and penetrating spells such
as Lightning and Bone Spear from hitting a unit repeatedly. Separate
casts have independent sets. The level releases them on expiry.

Fire Ball uses sHitPar1 for its splash radius. Glacial Spike uses
aurarangecalc and auralencalc. Each affected enemy needs line of sight
from impact. Ice Blast and Glacial Spike freeze ordinary monsters.
Bosses, quest uniques and players receive chill instead. The fan for
Teeth and Charged Bolt uses the selected unit's coordinates when aimed
by GUID. Fan spacing, missile velocity changes, cold durations and the
paths of special missiles remain approximations.

TestSpellArrival sends 0x3C and 0x0D on a seeded Blood Moor map, then
checks mana and the first XP award at a distance of 12 subtiles.
Simulation tests cover walls, stacked units, overlapping casts, monster
Frost Nova, piercing, cold effects, splash and allied units. No new
client commands, deployment settings or save format changes are needed.

### Monster targeting and temporary conversion in v0.18.37

Control skills use the selected unit's current position or the ground
coordinates in the request. The game loop applies the following states.
As in v0.18.36, visibility changes use 0xA7 and 0xA9.

| Skill ID | State ID | Behavior |
| --- | --- | --- |
| 77 Terror | 56 | Flee away from the caster |
| 81 [Confuse](https://www.theamazonbasin.com/wiki/index.php/Confuse) | 59 | Area curse, fight the nearest unit on either side |
| 86 [Attract](https://www.theamazonbasin.com/wiki/index.php/Attract) | 57 | One target, protected against curse replacement |
| 137 [Taunt](https://theamazonbasin.com/wiki/index.php/Taunt) | 27 | Approach the caster for basic melee with reduced attack rating and damage |
| 116 [Conversion](https://www.theamazonbasin.com/wiki/index.php/Conversion) | 53 | Roll after a landed, unblocked melee strike, 400 frames |
| 273 [Mind Blast](https://www.theamazonbasin.com/wiki/index.php/Mind_Blast) | 21 or 53 | Staged physical damage, knockback, independent conversion or stun per survivor |

Confuse, Attract and Terror use the Skills.txt duration with Nightmare
and Hell reductions. Taunt uses the caster as the forced target until
replaced or the caster dies or leaves. MonStats.switchai, boss and
quest-unique flags restrict these effects. A conversion leaves the unit
on its own map, keeps current life and temporarily scales combat stats
down when the caster is lower level. The ordinary pet roster is separate.
Missiles retain the firing side and damage credit across effect expiry.
Converted and confused victims yield no kill XP. Their kills credit the
controller. An attracted victim can grant credit to the caster.

Terror, Howl and Grim Ward use the same retreat movement even within
melee range. Movement ends on expiry or after the configured number of
steps. Howl reads the level threshold and duration from Skills.txt.
Howl still uses a fixed 12-subtile area. Grim Ward requires a corpse
before spending mana, consumes it and pulses from that location every
25 frames until the table duration expires or the caster dies or leaves.
The pulse interval is an approximation.

TestMonsterControl checks the six skills in the table against populated levels.
Simulation cases cover target changes, curse replacement, flight across
expiry and conversion recovery. Flee paths, knockback distance, monster
skill priorities and visual presentation still need client comparison.

### Blindness, shadow skills and monster curses in v0.18.36

Dim Vision (71), Raven (221) and Hit Blinds Target share a single
target curse. An existing higher rank wins. Nightmare halves Dim Vision
duration and Hell quarters it. MonStats.switchai, boss and quest-unique
flags limit AI changes. Blinded monsters can make basic attacks in melee
range with clear sight. They cannot chase, kite, cast, resurrect or fire
a projectile from range. Raven has a rank-based strike budget, damage,
synergies and attack rating and cannot be selected as an enemy.
See [Raven](https://www.theamazonbasin.com/wiki/index.php?title=Raven)
and [Hit Blinds Target](https://www.theamazonbasin.com/wiki/index.php/Hit_Blinds_Target).

[Cloak of Shadows](https://theamazonbasin.com/wiki/index.php/Cloak_of_Shadows)
(264) uses the caster position for visibility. Its temporary caster bonus
uses passivecalc1. Enemy defense uses aurastatcalc1. Recasting during
the effect costs no mana and has no effect. [Fade](https://www.theamazonbasin.com/wiki/index.php/Fade)
(267) and Burst of Speed (258) replace each other. Curse resistance
shortens incoming curses at application time. Stats revert on expiry,
death or cure and are excluded from character checkpoints.

Monster rotation now includes Amplify Damage, Weaken, Decrepify, Lower
Resist, Defense Curse and [Blood Mana](https://classic.battle.net/diablo2exp/monsters/act5p-succubus.shtml).
For maximum mana at least maximum life, Blood Mana redirects the cast
cost to life after checking available mana, including Teleport. Ongoing
aura pulses are separate. The rotation and cast timing are approximations.

A viewer receives 0xA7 on entry and 0xA9 on removal with unit type,
little-endian GUID and state ID widened from one byte to two by the
gateway. TestShadowStateChanges checks ordering, duplicate suppression
and field widths. TestRavenBlindness checks 0xAC, 0x6C and Dim Vision
state 23. MonProp fade requests state 159. Exact opacity and overlay
rendering still require client observation.

### Weapon poison and launch stats in v0.18.35

Hits use ItemStatCost 57/58 as rates in 1/256 life per frame, 59 as
duration and 326 as the source count. Prefix and suffix on a base item
count together. Each socket filler counts separately. Exclude the
inactive weapon when resolving paired attacks. Bows, throwing weapons
and hireling shots snapshot attack stats on launch. Defense and poison
resistance come from the victim at impact.

Poison Dagger requires a knife before mana is spent. The stab rolls
attack rating and block, then applies physical damage immediately.
For the stab and direct Poison Javelin or Plague Javelin hits, combine
the skill and item rates and divide their summed durations by the
number of item sources (minimum one). Clouds keep the skill alone.
The simulation still rounds skill totals to whole life and uses the
standard duration average for reduced weapon damage. See the
[poison mechanics reference](https://www.theamazonbasin.com/wiki/index.php?title=Poison_Damage).

TestPoisonPartyCredit uses a Stony Field target that survives two
stabs and checks delayed kill credit. The socket test fires with two
perfect emeralds, removes the bow, checks the resisted damage over 179
frames and repeats against an immune target.

### Poison ownership, remedies and companions in v0.18.34

Flat missile damage now assigns the projectile owner before death processing.
Zero damage leaves the previous attacker intact. Poison Dagger, area attacks,
elemental bolts, thrown weapons, clouds and monster projectiles share a
per-target poison record. Compare resisted damage rates with 64-bit cross
products. A weaker direct strike can occupy one damage frame. The stronger
effect then continues with its original source. Equal or higher direct
rates replace the effect. Repeated cloud contact cannot restart an equal
rate. Fractional progress carries over when the duration changes.
Overlapping attacks within one server frame still use one poison tick.
See [poison damage](https://theamazonbasin.com/wiki/index.php/Poison_Damage).

Ongoing poison stops at one life for players. Fresh hits and ordinary damage
can kill. Mercenaries, other pets and monsters can die from ongoing poison.
Life regeneration pauses during poison. Wells and healer interactions clear
poison, chill and freeze. Antidote (yps), Thawing (wms) and Stamina (vps)
read duration and bonuses from Misc.txt. Repeated doses extend duration.
Resistance bonuses are removed on expiry or death. The player elemental
cap is 75 plus the corresponding maximum-resistance bonus up to 95. Monster
resistances stay uncapped. Stamina-only changes now produce a life update
and the snapshot reads the live amount. Timed bonuses stay in the session.
See Blizzard’s [potion reference](https://classic.battle.net/diablo2exp/items/potions.shtml)
and [resistances](https://classic.battle.net/diablo2exp/basics/resistances.shtml).

A level change moves living mobile pets with their owner, preserving
poison progress, AI cooldowns and regeneration. Old timers and stationary
pets are removed. A disconnect clears the departing player's units,
projectiles, ground effects and poison across loaded maps. The gateway
handles the player exit notification. TestPoisonPartyCredit checks the
caster, a nearby ally and an unrelated caster. TestControllerRemedies covers
36-byte Switch 0x26 requests, duplicate use and saved stamina. No new
configuration or persistence format is required.

### Monster movement and attack pacing in v0.18.33

In a private Switch v1.0.35.0 session on v0.18.32, the first life
loss after crossing the bridge into Blood Moor preceded the visible
zombie approach. Ranged attacks can also hit from off screen. The
simulation allowed walking monsters to move five subtiles in one frame,
then swing from eight subtiles away.

For hostile walkers with positive MonStats.Velocity, advance one
path cell per walk action (0x67, selector 1). Wait for the step to
finish before another AI action, including an attack (0x6C). At 25 Hz
the estimate uses one yard for a diagonal and 0.707 for an axial step,
following the [walk distance convention](https://www.theamazonbasin.com/wiki/index.php/Walk/run_speed).
Chill now uses the class and difficulty modifier described in v0.18.104.
Idle time cannot accumulate into a burst.
Before v0.18.123, melee reach used a four-subtile stopping distance. Round the distance
up when projecting a stop point so a monster at offset (4,1) keeps
approaching. Pets retain their separate follow behavior.

Use positive aidel, aidel(N) or aidel(H) for the base attack interval
before speed modifiers. This approximates attack timing. Per-animation
hit frames, individual weapon reach and separate running speeds still
need calibration. TestQuillRatAttackMode checks the 15-frame minimum
on Normal and rejects raw monster sound indexes. The zombie test covers diagonal
and axial steps, chill, melee reach and Normal and Hell attack timing.
No client update, schema or service configuration changes are required.

### Throwing weapons and lightning in v0.18.32

Throw (2), Left Hand Throw (4), Double Throw (140) and the four Amazon
javelin throws (15, 20, 25 and 35) use moving projectiles. Each throw
checks the target, hand, base type, quantity and cooldown before spending
mana. Double Throw checks both hands before committing either round.
The missile keeps its hand's weapon and attack modifiers through equipment
swaps. Potion throws consume the last item. A depleted weapon retains its
identity and zero count in the v105 quantity field, the 0x9D equipment
update and the signed quantity at offset 8 of the engine item record.
The engine resolves missing counts on nonstackable items from the base type.

A smith can refill a non-ethereal throwing weapon for one gold.
Replenishing equipment uses ItemStatCost 253 and 254. Each active game
frame adds the rolled rate toward 2500 for one unit. This also applies
to the alternate set. Fractional progress resets on reconnect.
Melee hits can wear down one weapon in a stack. Throwing Mastery
adds conservation, critical replenishment and piercing. See
[the expansion changes](https://news.blizzard.com/en-us/article/23788293/diablo-ii-resurrected-patch-2-4-ladder-now-live),
[rank values](https://d2rdrops.com/wiki/skills/throwing-mastery/),
[replenishment](https://theamazonbasin.com/wiki/index.php/Replenishes_Quantity)
and [durability](https://theamazonbasin.com/wiki/index.php/Durability).

Poison Javelin leaves a trail and Plague Javelin creates a cloud on
impact or expiry. Lightning Bolt converts physical damage to lightning.
Lightning Fury emits piercing secondary bolts. Charged Strike releases
bolts in a fan. Lightning Strike, Chain Lightning and Phoenix Strike's
second charge now propagate one projectile at a time. Children inherit
the cast's synergies and resolve resistance, cover and kill credit on
impact. We still approximate cloud shapes, projectile paths and target
selection. Each chain visits a target at most once. See
[Plague Javelin](https://theamazonbasin.com/wiki/index.php?title=Plague_Javelin),
[Lightning Bolt](https://www.theamazonbasin.com/wiki/index.php/Lightning_Bolt),
[Lightning Fury](https://www.theamazonbasin.com/wiki/index.php/Lightning_Fury),
[Charged Strike](https://theamazonbasin.com/wiki/index.php/Charged_Strike)
and [Lightning Strike](https://theamazonbasin.com/wiki/index.php/Lightning_Strike).

TestThrowingWeapons covers the launch and save paths. TestThrowRepair
checks the smith transaction and ethereal exclusion. TestQuillRatAttackMode
uses Blood Moor seeds 1 and 3 to compare class 63 attack packets
frame by frame through the translator. This cannot confirm client playback.

### Stationary attacks and monster properties in v0.18.31

Hostile stationary units try their configured skills first. A sentry with
a MissA1 or MissA2 fallback can now launch it without moving. Passive NPCs
stay excluded. Other hostile AI scripts can use their basic projectiles too.
A launch requires line of sight and a target within the shorter of 24
subtiles or the estimated travel distance plus collision radius.
Missiles without SrcDamage can carry their own base physical and elemental
damage. Poison uses HitShift and ELen before rounding the total.
ToHit controls the attack rating check. Basic shots use the same 0x6C
notification as mobile archers.

MonStats.MonProp selects the difficulty row on spawn. Ranges roll from
the game seed and unit ID without advancing loot or attack rolls.
Quill rat retaliation applies to physical melee hits only. Blunderbore
[Crushing Blow](https://www.theamazonbasin.com/wiki/index.php/Crushing_Blow)
uses current life before ordinary damage and positive physical resistance.
Mephisto's attack and casting bonuses scale the simulation cooldown.
Council fire bonuses apply to fire casts. Blood Raven's Hell knockback
uses a one-cell landing check and 0x15 position update. The cooldown,
knockback and projectile travel are approximations. See v0.18.36 for fade
state notifications and Raven blindness.
Static clouds and projectiles requiring a special server function still
need their own handlers.

### Ranged combat and skill ranks in v0.18.30

Weapon missiles advance in fixed point using Missiles.txt velocity
(16 units per subtile) and frame range. The server checks crossed cells
for cover and hostile units. It keeps attacker identity for leech and
kill credit, including Rogue kills. MonStats MissA1 and MissA2 select
basic projectiles. Damage uses attack stats, SrcDamage and the missile
range of damage values. El1 effects follow the corresponding attack mode.
Before scheduling an attack, the host checks basic missile reach using
`min(24, floor(Vel * Range / 16) + max(1, Size))` in subtiles. For
example, bighead1 can shoot at 21. At 22–24 it walks on its movement
timer unless another attack is available. If a target moves out of
reach during recovery the shooter can pursue, but must still wait for
the original deadline to fire again. A rejected ranged action does
not start a new attack interval.
A monster that cannot launch must close to melee range to land a blow.

Aimed flights retain 16 fractional bits per subtile. Launch and re-aim
keep the fractional part of each velocity component so shallow and
diagonal shots do not accumulate a full cell of drift. Diagonal flight checks
the crossed cells up to the nearest cell center, keeping the previous
cell on a tie. Axial flight keeps its whole-cell timing. Wall checks
still precede unit collision. Normal shots
do not track moving targets. Collision alone does not guarantee damage.

The 1.0.35.0 flight regression uses 74 distinct moving, colliding basic
projectiles from MonStats. It covers 116,176 stationary target positions
across all octants from three subtiles through the attack limit. Separate
checks cover wall interception, target movement, expiry and re-aiming.
This checks simulated flight geometry, not client rendering or exact
retail impact frames.

Normal shots and Amazon bow attacks check the active weapon and aqv or
cqv before charging mana. Magic Arrow needs no quiver. Multiple Shot and
Strafe each spend one round per volley. The server sends 0x9D updates
for changed or exhausted stacks. Guided Arrow steers toward its target.
The linear skill expression lnAB adds ParamB for each rank after the
first. See [skill calculations](https://www.theamazonbasin.com/wiki/index.php/User%3ATrang_Oul/Utils),
[Multiple Shot](https://theamazonbasin.com/wiki/index.php/Multiple_Shot)
and [missile fields](https://diablo2.org/kb/file-guides/missiles-txt).

Switch main 7e0f7c70e61b, module-relative offsets and original bytes.
The selector bound at 0x49f800 (1f770071) precedes the row lookup at
0x49f80c (49c80090 29313191 2fcd388b). Rows 10 and 16 at 0x1da7c9c
and 0x1da7ccc contain 0400000001000000 and 0500000001000000.
Both halfword entries at 0x1da79b8 + 2 * selector are 8c00. Dispatch
at 0x49f828 (4c796978 6b090c8b 60011fd6) reaches 0x49fa64 (fa1b40f9).
We interpret these as 0x6C unit-target attacks in modes 4 and 5.
The gateway omits type 3 movement and removal for server missiles that
have no matching 0x51 spawn. Flight timing is approximate. Client
animation, projectile display and playback of secondary sounds remain
unconfirmed.

With BATTLENET_D2_DATA_DIR pointing to the runtime excel and blobs
directory, run `zig build test-game` from engine for the full suite or
`zig build test-skills` for formula, missile and buff coverage.
The v105 decoder reads the quantity flag and eight-bit personalization
characters separately from legacy item and character save formats.

### Party aura targets in v0.18.43

Friendly auras check the companion's position against the caster's radius
and look up its owner in the current party on the same level. Skills.txt
filter 0x12003 includes living summons and mercenaries. Meditation
(0x12001) only targets players. Prayer charges the Paladin once per
healing pulse across all injured targets. A Desert Guard's Prayer
does not consume player mana. TestHirelingPartyPrayer changes party
membership across three players and checks 0xA7 and 0xA9 for Prayer
state 34 on players and their assigned mercenaries.

### Mercenary offers and skills in v0.18.42

The server uses the same seed for a candidate in 0x4E and for the hire
on 0x36. The Switch list reader loads a halfword at +1 and a word at +3
(0x2e9234 `08104078`, 0x2e9238 `093040b8`). The hire UI passes the seed
at 0xc58518 (`020540b9`) to the call at 0xc58520 (`1c10e597`).
The inferred selection at 0x59c590 filters Act, Difficulty and Version
(0x59c628 `8c0c40b9`, 0x59c634 `8c1040b9`, 0x59c640 `8c004079`).
The iterator compares the starting level at 0x51768c (`0d1c40b9`).
Use the low word of seed × 0x6ac690c5 + 666 modulo the number of matching
first-tier profiles (0x59c684 `a87eb69b`, 0x59c688 `17690a91`,
0x59c69c `08dd191b`, 0x59c6c4 `0801170a`). The selected row supplies
the descriptor at +4 (0x59c6d0 `a80640b9`).

The second roll uses HiringMaxLevelDifference (0x516f20 `890f8052`,
0x59c6e8 `a97e40b9`). Without that column the server uses the player's
level with a floor of two. Price increases by 15 percent of the first
row's Gold per level above that row's Level, rounding down once and
keeping the base as a minimum (0x59c794 `6b01094b`, 0x59c798 `6b910111`,
0x59c7c4 `6ac18a1a`). The Blood Raven reward remains free.

The optional merc.profile field stores descriptor + 1 in Expansion or
descriptor + 31 in Classic. Zero keeps the former default expansion
profile for existing saves. The 16-byte engine record stores this index
in bits 1–7 of byte 15 and the alive flag in bit 0. Check the profile
against the class before loading equipment. Internal 0x81 uses the high
half of the name word for descriptor + 1 and preserves the low name
half. The gateway expands these into independent words at +12 and +20,
leaving the seed at +16. The client reads these at 0x2ec10c
(`09a84129`) and 0x2ec114 (`0b1440b9`). Deploy both binaries together.

Hireling.txt drives stats, XP, skill ranks and relative attack weights.
The engine uses rank growth in 32nds and weight growth in quarters.
Rogues use Inner Sight and elemental arrows. Iron Wolves select spells
from their element and can use Frozen Armor. Desert Guards use Jab and
project their aura from their own position. Barbarians can Bash and Stun.
Auras, Inner Sight and Frozen Armor emit 0xA7 and 0xA9 state changes.
Guard auras activate immediately. Jab resolves two hits on one tick.
The exact attack cadence, spell presentation and profile availability
with other data packs still need comparison with the update client.

### Attract and mercenary kills in v0.18.198

Attract (86) falls back to the curse caster for a kill by a hostile
monster. For a direct player kill or a pet with a living player owner
in the area, keep the attacker's ID. The death callback resolves the
owner for party and quest credit. A mercenary's own ID is needed for
direct mercenary XP and its Magic Find and Gold Find bonuses.

TestAttractHirelingCredit runs two unpartied players in the Cold Plains.
Both receive state 57 for the same target at frame 49 and see it die
to Holy Freeze at frame 50. On v0.18.197 each player ended with 31 XP.
The fixed checkpoints show 62 XP for the owner, zero for the caster
and 26352002 for the Desert Guard, up from 26352000 over two kills.
The engine test covers a direct player and a hostile monster landing
the final hit as well. This verifies hosted credit routing. Exact retail
reward amounts and loot distribution remain unverified.

### Indirect kill attribution in v0.18.127

The Desert Guard's Holy Freeze pulse now records the caster GUID.
Reflected melee damage and spells triggered by hireling gear also
preserve the hireling GUID. The death callback resolves that GUID to
the player for party and quest rewards. The hireling receives the direct
experience rate and its Magic Find and Gold Find add to the owner's
when rolling treasure. Ordinary summons use the player GUID at launch,
including Charged Bolt fans that can outlive the summon. Hostile missiles
still keep conversion credit separate from collision ownership.

TestHirelingAuraCredit uses seed 0x01403123 in area 3 with a level 60
profile 11 guard. With v0.18.161 pursuit the player and guard have
31 and 1 XP of credit before the first pulse. The pulse kills one
enemy at frame 50 and two more at frame 100. The checkpoint must
contain 124 XP for the player and 4 XP gained by the guard in that version.
With v0.18.214 pursuit, class 43 unit 218 also reaches the second pulse.
The five kills now give 155 XP to the player and 5 XP to the guard.
The engine tests also check reflected damage,
triggered Frost Nova and Meteor, and Charged Bolt ownership. These tests
exercise the hosted reward formula. Exact retail XP rounding and item
roll order still need comparison.

### Mercenary progression and following in v0.18.29

Only the killer's living mercenary receives credit, up to the owner's
level. A hireling's weapon kill retains its GUID through the death
callback so party and quest credit still resolve to the player. The
host scales base experience by the level gap and Experience.ExpRatio,
caps it at 1/64 of the level interval and applies a factor of 86/256
for indirect kills. It uses Hireling.Exp/Lvl × L² × (L+1) as the
cumulative floor at level L. Older saves with zero XP start at that
floor. These rules model the classic game and still need comparison
with the update client. Missiles attributed to the owner count as
indirect kills.

As of v0.18.135, retirement or death transfers existing poison,
Open Wounds and ground effects from the hireling GUID to the player
across loaded areas. Clear the attacking hand on transferred poison
and wounds to avoid firing the player's equipment effects. The normal
same-area and living-player checks still apply at death. Disconnect
clears both sources, retaining a pending one-frame hit from another
player when the departing player owned the stronger poison. These are
server attribution rules, pending comparison with retail.

The server sends the owner 0x9e (level, stat 12) and 0xa0 (experience,
stat 13) after assignment and on gains. A level change applies base
stat differences in place to preserve equipment and temporary effects.
The quoted and charged revival price is 15 × level² capped at 50,000.

Mobile pets follow when no enemy is within engagement range. They
return when more than half a view radius away in combat and regroup
near the owner outside visibility. Stationary sentries stay in place.
These distances are server tuning choices.

### Mercenary equipment in v0.18.28

The update client checks pet subtype 7 at 0x3bedd8 (5f1d0071), compares
the owner at 0x3bede4 (5f01096b), checks state at 0x3bedf0 (eafeff35)
and loads the hireling GUID at 0x3bedf4 (140940b9). It reads the item
in the requested slot at 0x3bf168–70 (185977f8, 1b0b40b9) or uses the
empty sentinel at 0x3bf184 (1b008012).

The inferred C2S layout uses little-endian u32 fields at offsets 1, 5,
9 and 13 for incoming item, hireling, displaced item and body slot.
Empty item references use 0xffffffff.

- Cursor 0x51 (17 bytes) comes from 0x3bf220–24 (290a8052 21028052)
  and stores at 0x3bf230–3c (fb9301b8 f7d301b8 e81301b8 f45301b8).
- Quick transfer 0x5b (25 bytes) comes from 0x3bf2cc–d0
  (6b0b8052 21038052) and stores at 0x3bf2dc–e8
  (e91301b8 f45301b8 fb9301b8 f7d301b8). Offsets 17 and 21 hold
  source and destination as pairs of u16 coordinates, based on
  0x3bf2c4 (0a3d1033) and 0x3bf2ec–f0 (ea1302b8 e85302b8).
  Removal sends an empty incoming GUID and zero source at
  0x3bf6d0 (16008012), 0x3bf724 (f61301b8) and 0x3bf730–34
  (ff1302b8 ea5302b8).

The engine checks ownership, life, slot contents, item requirements
and the requested backpack cell for quick transfers. A manual removal
or swap can leave the old item held. Replacement hires return the
old gear to the backpack or leave the hire and gold unchanged.
Saved container 5 uses body slots 1, 3, 4 and 5. On assignment or
revival, the server sends 0x81 before 0x9d with monster owner type 1.
The packet order is covered by synthetic tests. The resulting equipment
display still needs client observation.

Base combat stats use the normal expansion Hireling rows for the four
advertised descriptors (0, 6, 15, 24). See v0.18.42 for variant support.
For experience progression see v0.18.29. Rogue bow attacks gained travel time in v0.18.30.

### Weapon sets and hand displacement in v0.18.27

The hosted engine handles the 30-byte Switch C2S 0x50 request. The
following layout is inferred from the update client. Offsets include
the opcode. All multi-byte fields are little-endian.

| Offset | Value |
| --- | --- |
| 1, 5, 9, 13 | u32 item GUIDs in slots 5, 4, 12, 11 respectively. Empty slots use 0xffffffff. |
| 17, 21, 25, 27 | Two u32 and two u16 fields associated with skill selection. The server uses its own selections. |
| 29 | Current set bit before the change. |

The sender loads the four slot pointers at 0x41dea4 (161540f9),
0x41dd08 (151140f9), 0x41df1c (013140f9) and 0x41dee0 (182d40f9).
It stores their GUIDs at 0x41dda8–ac (ea1300b8 eb5300b8) and
0x41ddb8–bc (ec9300b8 edd300b8), using empty values at 0x41de28
(0a008012) and following. See 0x41dda0 (c1038052), 0x41ddb4
(0b0a8052), 0x41ddc4 (ea770039) and 0x41ddd8 (36c3fa97) for the
length, ID, flag and send. The local path maps slots 5 to 12, 12 to 5,
4 to 11 and 11 to 4 at 0x3c3a64 (e4071eb2), 0x3c3a74 (a40080d2),
0x3c3a98 (640180d2) and 0x3c3acc (e4031eb2).

The client reads its set flag at 0x36a004 (08014039) and passes the
boolean at 0x36a00c (e0079f1a). The S2C 0x97 handler checks the opcode
at 0x2ee530 (1f5d0271) and toggles the same setting at 0x2ee5bc
(08010052). Both paths reference key 0xf2d7cf8e9cc08212 at 0x369fc4
(494290d2) and 0x2ee55c (414290d2) plus the next three instructions.

Check all four GUIDs, set bit, cursor, life, corpse and incoming gear
requirements before moving either hand. Remove old placements before
sending new ones. Follow with one 0x97 and two 0x23 skill updates.
The active pair always occupies 4/5. A switch cancels pending strikes
and exchanges hand skills and aura selection. Only learned or basic
skills can be restored. The optional JSON weapon_sets record is saved
with the item list. Engine snapshots append the set bit and four u16
skill IDs (active left/right, reserve left/right) at offset 112.
AddClient uses 0xffff after the rank triples to introduce those nine
bytes. Older saves default to set I.

C2S 0x19 supplies u32 GUID, x, y and page at +1/+5/+9/+13. The sender
loads x and y at 0x3b5a20 (891140b9) and 0x3b5a40 (6b1540b9), reads
the page at 0x3b5a54 (4a554139) and writes all three at 0x3b5ac8–d0
(e9d300b8 eb1301b8 ea5301b8). Reject stale cursor requests.

For an empty target hand and an incompatible occupied opposite hand,
C2S 0x1B supplies cursor GUID, body slot and opposite GUID. See the
opposite slot lookup at 0x3bb3ec (19597bf8), GUID reads at 0x3bbde4
(880b40b9) and 0x3bbdec (290b40b9), and writes at 0x3bc2a4–ac
(a81200b8 b75200b8 a99200b8). The displaced item goes to the cursor
with a reserved grid cell. The quick 0x57 variant places it at the
packed destination at +25, written at 0x3bc3f4 (ac9201b8).

TestSwitchWeaponSet and TestOppositeHandExchange exercise constructed
requests. Client rendering and the initial set flag on rejoin still
need observation.

### Casting and monster skills in v0.18.26

The hosted engine applies [Resurrected 2.4 changes](https://news.blizzard.com/en-us/article/23788293/diablo-ii-resurrected-patch-2-4-ladder-now-live)
over the classic skill data. Each player tracks the next allowed game
frame per skill. A rejected repeat leaves both mana and the deadline
unchanged. At 25 frames per second the overrides are

| Skill IDs | Frames |
| --- | ---: |
| 25, 229, 257 | 25 |
| 27, 32, 268, 279 | 15 |
| 121 | 10 |
| 62, 249, 250, 275 | 0 |

Other delays come from Skills.txt. These deadlines do not model animation
breakpoints. Hydra heads expire after Param1 frames (250). The engine
retains at most 18 live heads per owner per level. Armageddon requires
Volcano and drops the Hurricane prerequisite.

Strafe uses full source damage and applies attack rating and physical
synergies on each arrow. Fire Arrow costs three mana. Exploding Arrow,
Immolation Arrow and Freezing Arrow gain one quarter mana per rank,
rounded down after scaling. Poison uses the fixed-point rate over the
rank-dependent duration before converting to whole damage.

Monster casts advance past the chosen skill slot, skipping utility
assignments. The projectile uses that slot's skill and rank. The combat
test suite checks projectile IDs, poison totals, Hydra expiry and active
skill effects using the runtime data directory. An observed effect alone
does not establish the exact animation or damage of every skill.

### Controller inventory batches in v0.18.25

The gateway forwards these Switch commands intact to the hosted engine
and checkpoints the resulting inventory. A failed validation leaves the
entire batch untouched. The layouts below are inferred from the update
client's senders. Offsets include the command byte.

- **0x4E grid arrangement** uses page +1, owner GUID +2, count minus one
  +6 and five-byte rows from +7. Each row has an item GUID and a cell
  packed as x | y << 4. The sender writes the count at 0x3c2acc
  (6b070051) and 0x3c2ae0 (ebdb0039), the page and owner at 0x3c2ae8
  (f7c70039) and 0x3c2aec (ea2303b8), and packs each destination at
  0x3c2b0c (ac110e0b). The engine checks the complete final grid,
  including unmoved items. Send all removals before any placements.
  Only the player's backpack, accessible Cube and personal stash qualify.
- **0x5D belt refill** has a fixed length of 98, count +1 and up to
  16 six-byte rows from +2. Each row contains an item GUID, packed
  backpack source cell and belt index. See 0x3913c4 (a90b8052),
  0x3913f8 (2dc11fb8), 0x391408 (ad110e0b), 0x391414 (2d050039)
  and 0x391420 (410c8052). Check unique sources, belt eligibility,
  capacity and empty destinations before the first move.
- **0x5A two-hand exchange** has three GUIDs at +1/+5/+9 for the
  incoming item, target hand and opposite hand. Owner +13, page +17,
  source cell +21, hand +25 and displaced cells +29/+33 are 32-bit
  words. Cell coordinates use two little-endian 16-bit components.
  The opposite slot selection at 0x3bb3b0 (ff120071) through
  0x3bb3c4 (5b01891a) maps hands 4 and 5 to one another. The sender
  writes the two cells at 0x3bc964 (add201b8) and 0x3bc968 (a81202b8).
  **0x1E** uses the three GUIDs, hand +13 and opposite cell +17
  (0x3bc9c0 b7d200b8, 0x3bc9c4 ab1201b8). It requires a selected
  incoming item. Save the displaced item on the cursor if no cell fits.
  Neither outgoing item contributes to the replacement's requirements.

Single-hand requests check the remaining weapon, shield or ammunition
in the same set. TestControllerBatch covers framing, collisions, stale
requests, item identity, hand pairing, access checks and reloads. These
are synthetic requests. Visual confirmation of the controller UI and
the separate weapon-set toggle remain outstanding. No schema or
deployment settings changed.

### Join cancellation in v0.18.24

GameManagement.GameJoin enqueues on the D2R-services reader. A request
behind another player waits up to eight seconds off the reader so the same
socket can cancel, retry or close. Responses retain the original RPC token.
Only the head publishes an endpoint. Its 30-second timer runs even if no
further requests arrive. GameJoin still returns fields 1, 3 and 4.

A reservation belongs to its requesting services connection. Closing that
connection, switching accounts or cancelling clears its outstanding request.
A successful retry replaces a previous request on that connection or for
that account and character. Removing a character or converting it from Classic
invalidates outstanding requests using its old state. Closing a game releases
its queue entries and wakes the next player. These changes do not evict an
already seated player. The listener also retains frames coalesced with the
WebSocket upgrade. TestJoinSocketLifecycle exercises admission over the
gateway socket and TestLastSeatReleasesQueue covers unrelated games.

The 0x6D heartbeat still carries no verified account identifier. A fresh
connection opened late after a different response is advertised remains
ambiguous. No ports, deployment settings or storage formats changed.

### Arreat Summit and town rewards in v0.18.23

In level 120, C2S 0x13 on altar 546 starts one encounter per game.
Guardians 540–542 spawn together on the statues or near the altar.
Activation closes Summit portals at both ends. Opening another Town
Portal, a party wipe or an empty Summit resets the unfinished fight.
Only the final kill triggers party credit. The guardians grant no
individual XP, corpses or loot. Eligible living party members in range
need level 20/40/60. The one-time bonus of 1,400,000/20,000,000/40,000,000
XP is capped at one level and the level 99 ceiling. Quest 39, or prior
Baal completion in slot 40, unlocks door 547, levels 128–132 and the
Worldstone Keep waypoint in that difficulty.

Switch talk 0x2F maps to 0x13. Kashya (150) grants a Rogue Scout after
Blood Raven if the character has no mercenary. Dead hires remain available
for revival. Paid Rogue recruitment requires quest 2 or level 9. Anya (512)
rolls a rare class item after rescue. A full pack sends the reward to the
ground. Stage bit 0x80 in slots 2 and 37 records collection separately
from personalization in slot 38. The stage event checkpoints items and
the mercenary. Class bases are sampled uniformly from spawnable rows up
to character level. Exact selection weights and encounter timing remain
unverified. No new configuration or schema changes are required.

### Controller source and destination grids in v0.18.22

Preserve the complete 0x54, 0x56, 0x57 and 0x58 packets through the
gateway. Check ownership and access in the engine before moving anything.
Check the source page and packed cell (x in the low half) for quick move,
quick equip and swap. Swap also requires the expected worn GUID and slot.
The gateway checkpoints successful inventory state using these opcodes.

| Action | Source page and cell | Destination |
| --- | --- | --- |
| 0x54 move | +5, +9 | page +13, cell +17 |
| 0x56 equip | +9, +13 | body slot +17 |
| 0x57 swap | +13, +17 | body slot +21 |
| 0x58 unequip | worn GUID +1, slot +9 | owner +5, page +13, cell +17 |

The 0x54 sender stores the packed source at 0x3bdf3c (e89301b8)
and the destination at 0x3bdf50 and 0x3bdf54 (e8d301b8 ea1302b8).
For 0x56 see 0x3bbc70–78 (a99200b8 aad200b8 b71201b8).
For 0x57 see 0x3bc3ec–f4 (aad200b8 ab1201b8 b75201b8).
The 0x58 stores at 0x3bc62c (749100b8) and 0x3bc630 (7bd100b8)
carry the slot and destination page respectively, confirmed in v0.18.208.
TestQuickGearLocation exercises all four paths with
synthetic requests. Shared storage uses a separate owner transaction.

### Equipment and belt changes in v0.18.21

Equipping gear or putting a potion on the belt resolves its GUID in the
backpack, Cube or personal stash. The existing storage access rules apply.
A selected item can leave its reserved cells after the player walks away.
In that case displaced items need room in the backpack. With storage open,
the displaced gear can return to the source grid.

Equipping checks Strength, Dexterity, level and the existing class and slot
rules. Apply item_req_percent to the base requirement and subtract ten for
ethereal gear. Exclude the outgoing gear from this calculation. Slots 11
and 12 hold the alternate weapons. Their bonuses stay out of active stats
and base attribute snapshots. For switching weapon sets see v0.18.27.

The 24-byte Switch 0x24 carries the belt index at +5. Check it against
the GUID before dispatching the internal five-byte command. Removing,
dropping or replacing a belt reserves backpack cells for items above
the new capacity before publishing any change. Occupied lower slots
stay in place. If there is insufficient room, the operation fails without
dropping the belt or moving potions. Death retains the existing extra rows
until corpse recovery.

### Lightning propagation in v0.18.20

Sorceress Chain Lightning uses the elemental cast for the projectile
listed in srvmissilea. The first collision consumes one of the calc1 hits.
Phoenix Strike's second charge starts at the melee target and allows
Param6 jumps. Both skills read their own Param1 radius for each jump.

Each jump selects the nearest visible living hostile outside the cast's
hit list, breaking distance ties by GUID. Damage rolls, resistance and
credit resolve per target. Even a lethal impact can start a chain.
Before v0.18.32 follow-up hits resolved in the same frame. Exact travel times
and retail target selection are unverified.

### Town services and item identity in v0.18.19

Opening a conversation requires a living player within 24 subtiles on
each axis. Trade, repair, hire and revival recheck the active NPC in the
current town. An out-of-range request invalidates the dialog and offers.
A fresh shop menu issues new offer GUIDs.

Switch 0x35 selects a carried or equipped item by GUID. The all-ones
sentinel selects equipped items only. Charsi, Fara, Hratli, Halbu and
Larzuk skip ethereal, indestructible and unworn items. The engine prices
the eligible set before charging and refreshes only that set. An empty
selection or failed payment returns 0x2a with result 0x0c.

Normal equipment offers cap item level at 12, 20, 28, 36 and 45 by act.
Magic offers check the merchant's MagicLvl column. Stackable stock uses
spawnstack. The shop still samples at most five weapons and five armor
pieces in addition to the six supplies.

The saved automagic ID indexes AutoMagic.txt for generation, stats and
valuation. The item writer emits the optional 11-bit automagic ID, the
three rare or crafted prefix and suffix pairs, and the zero-based subtype
for low and superior quality. Existing save field positions are unchanged.

### Follow-up strikes and finishers in v0.18.18

Multi-hit casts charge mana once. The initial hit resolves immediately.
Follow-up hits run during player timer dispatch on the 25 Hz game loop.
The default spacing is five frames, adjusted by attack rate and increased
attack speed. Repeated attack commands cannot restart an active sequence.
A change of level, death or a different weapon GUID cancels pending hits.

The selected target comes first. Additional candidates are ordered by
distance and GUID and checked for range, hostility and visibility on each
strike. Fend visits each target once. Zeal and Fury cycle over surviving
targets. Strafe reads Skills.txt calc1, calc3, Param5 and SrcDam for the
shot cap, minimum shots, range and weapon contribution. Dragon Talon uses
its kick count. TestZealSequence exercises a repeated command and checks
for a delayed kill through the engine connection.

Assassin charges stack independently to three and expire using auralencalc.
Normal attacks and Dragon finishers spend one of each active charge on a
landed hit. Tiger and Cobra modify damage and recovery. Elemental releases
use Skills.txt and Missiles.txt, including MinELev and MaxELev, with
per-target resistance, cooldowns for rings and fractional fire damage.
Attack animation breakpoints and bolt counts are approximate. See
v0.18.20 for the second Phoenix Strike release.

Find Potion keeps the Skills.txt family chances. For health and mana, the
host samples matching entries by weight from the act's Potion treasure
class in Normal and Potion 6 in Nightmare and Hell. This follows the act
loot tables. Exact retail corpse-tier selection is unverified.

### Weapon skills and recovery in v0.18.17

C2S 0x05 and 0x0C resolve weapon strikes to a living hostile near the
aim point. Entity casts (0x06 and 0x0D) carry the selected unit's current
position into area effects, including curses. Both weapon paths check
reach and line of sight before charging mana. Adjacent units have no
intervening cell. The original 14-subtile melee allowance was replaced in v0.18.124.
The 40-subtile allowance for ranged or closing attacks is approximate.

Double Swing, Frenzy, Double Throw and Dragon Claw require a suitable pair
and roll each weapon separately. Weapon damage, attack rating and drain
modifiers on the opposite hand are excluded from that strike. Multi-hit
attacks stop at death. Monster block uses MonStats ToBlock by difficulty.
Berserk, Concentrate and Frenzy split magic damage before physical
mitigation. Vengeance adds three independently resisted elements.
Power Strike and Fire Claws add their elemental hit on contact.

Only physical damage up to remaining life counts toward ordinary life and
mana steal. Apply DifficultyLevels divisors and the target's MonStats Drain
column. Life Tap adds its own recovery while active. Iron Maiden returns
melee damage until expiry or replacement. Hunger uses calc2 and calc3 for
recovery. Sacrifice charges calc2 percent of the physical damage dealt.
Tests cover immunity, expiry, weapon swaps, a socketed Amn rune, adjacent
ground casts and entity-targeted Life Tap. Attack animation timing,
multi-target distribution and finisher sequencing still need comparison.

### Hosted weapon combat in v0.18.16

Hosted attacks read the active weapon from body slots 4 and 5. Weapons.txt
supplies the one-handed, two-handed or throwing base and the Strength and
Dexterity factors. Ethereal bases gain half their damage before flat damage
modifiers. An empty hand without another weapon or equipment left on a corpse
uses 1–2 unarmed damage. The standalone sample character retains its own
defaults. Physical projectiles retain the launch weapon and mastery values.
Other modifiers are read at impact. Dual-wield attack sequencing and skill
damage conversion still need separate verification.

Skills.txt passiveitype and ItemTypes.txt ancestry select the applicable
mastery. Mastery critical hits, Critical Strike and Deadly Strike can double
physical damage once per hit before mitigation. Elemental damage is separate.
Shields provide base block on monster melee and physical missile attacks.
Weapon Block requires two claws and a stationary defender. Dodge and Avoid
use stationary melee and missile checks. Evade uses a walk target or the
frame following an analog position change. Melee Thorns damage goes through
physical mitigation and records the defender or pet owner for kill credit.

Find Potion uses Param3 and Param4 for mana and rejuvenation chances. The
remaining rolls yield healing potions. Healing and mana tiers use the
act’s Potion treasure class on Normal and Potion 6 on Nightmare and Hell. An explicit
stale corpse GUID no longer consumes another corpse. TestWeaponCombat compares
the same seeded encounter with and without a loaded great axe. Run
`zig build test-combat` with BATTLENET_D2_DATA_DIR set for the table tests.

### Personal stash and stored Cube in v0.18.15

The Switch transmute sender reads the page at 0x3a88d8 (`29554139`),
packs the cell at 0x3a8924 (`ac6d1c33`) and writes bytes 5 and 6 at
0x3a8930 and 0x3a8934 (`e9170439 ec1b0439`). C2S 0x20 now resolves
the Cube GUID on page 0 or 4 and checks that cell and each ingredient.
Page 4 requires a town stash (object 267) within interaction range and
line of sight. The same rule applies to page 3 while the Cube is stashed.

Cursor selection, direct drops, buffer moves, socket targets and stack
targets check storage access. A selected item can still leave its reserved
cell after walking away. Personalized stacks cannot merge. TestStashedCube
covers remote requests, stale locations, recipe replay and a nearby merge.
These pages represent personal storage only. Shared tab transactions
(0x63) still require independent owner resolution.

### Optional logon and equipment in v0.18.14

For an optional 85-byte 0x68 logon, require a nonempty NUL-terminated
name in bytes 24–84 matching the advertised character. Check under the
reservation lock before consuming the seat. A mismatched or truncated
connection leaves the queue intact. A matching name cannot authenticate
a player. Heartbeat-only openings still lack an identity.

The 0x1C sender at 0x3bbe08 loads the all-ones sentinel (`08008012`).
At 0x3bbe1c and 0x3bbe20 (`481100b8 5b5100b8`) it stores that value
at +1 and a slot at +5. Keep the 9-byte form until the host checks the
slot. Allow the sentinel and reject other values unless they match the
worn GUID. At 0x3bc614 (`681100b8`) and 0x3bc634 (`691101b8`), 0x58
stores the GUID at +1 and packed destination at +17. Only a currently
equipped GUID can reach the movement path. Hosted equip checks Body,
BodyLoc1, BodyLoc2 and Class from ItemTypes before displacing gear.

0x19 reserves an owned item in the backpack, Cube or nearby personal
stash. Keep its original grid cells until placement or drop succeeds.
A short 0x17 can release a storage item only with the same cursor GUID.
The separate 0x5C controller path still checks the source page and cell.

### NPC travel in v0.18.13

The Switch calls 0x4320d0 to close the NPC dialog with 0x30, then
0x42cda0 sends the travel request. At 0x42cec4 (`e9068052`) and
0x42ced4 (`21018052`) it selects 0x37 and length 9. The stores at
0x42cedc and 0x42cee0 (`e85300b8 e91300b8`) write the destination
level at +5 and NPC GUID at +1. Both fields are little-endian u32.
The destination is at offset 12 in the 28-byte rows at 0x2097fa8.

| NPC class | Source | Destination | Required completed quest slot |
| --- | --- | --- | --- |
| 155 Warriv | 1 | 40 | 6 |
| 175 Warriv | 40 | 1 | None |
| 210 Meshif | 40 | 75 | 14 |
| 264 Meshif | 75 | 40 | None |
| 367 Tyrael | 103 | 109 | 26 and Expansion |

Keep the closed NPC GUID for one request within 50 game frames.
This server-side window allows the two packets to arrive separately.
Reject remote requests, dead players, occupied cursors, mismatched
destinations and expired dialogs. Use the existing cross-act room
reload and snapshot paths. The original 1.14d packet size table
does not apply to the hosted 0x37.

### Quest item services in v0.18.12

The Switch panel at 0x3ae530 submits through 0x431600. The 28-byte
rows at 0x2097fa8 map NPC class (u16 at 0) to service (byte 11).
Charsi 154 selects 1, Larzuk 511 selects 2 and Anya 512 selects 3.
At 0x4317c4 the sender selects 0x2e and length 21 (`cc058052 a1028052`).
The stores at 0x4317ac and 0x4317d4–0x4317e4 write five little-endian
u32s at 1, 5, 9, 13 and 17. They carry the service, active NPC GUID,
item GUID, placement flag and packed inventory x/y. The original slot
stays reserved when no free rectangle is available.

As of v0.18.270, the return rectangle may overlap the submitted
item’s own backpack cells. Other items still block placement.
Gear held without a backpack reservation (save container 254)
requires placement flag 1 and a free rectangle fully inside the bag.
An invalid destination leaves the gear on the cursor and the reward
unspent. Success clears the cursor and sends one 0x9d action 4
with the same item GUID. The next checkpoint stores the modified
item in the backpack.

Only a living nearby player with the matching active NPC may use an
earned reward on an owned inventory weapon or armor piece. Charsi
requires level 8 and rolls a rare at character level plus four, capped
at 99. Larzuk applies the 1–25, 26–40 and 41+ item level bands and
limits sockets by base type and dimensions. Magic gear rolls one or two
within that limit. Rare, crafted, set and unique gear get one.
See the [imbue rules](https://www.mannm.org/d2library/faqtoids/imbue_eng.html)
and [socket rules](https://d2runewizard.com/articles/mechanics/how-to-socket-an-item).

The client passes version 0x69 at 0x469f00. At 0x57dc0c the item
reader selects eight bits per character for versions at least 0x62
(`1f890171 e8008052 0835889a`). Set flag 0x01000000 and include the
NUL-terminated name after quality and runeword data. The internal
item record appends 16 bytes at offset 247. Upgrade both processes
together. The engine rejects mismatched lengths before restoring gear.
Existing JSON records default to an empty name.

Store the objective completion separately from stage bit 7 in slots
3, 35 and 38. Expose reward pending (2) until the item and spent bit
are checkpointed together for this difficulty. Earlier completions
without a spent bit can claim once. Harrogath uses Objects.txt anchors
543, 459 and 461. Each player sees Nihlathak until rescuing Anya and
Anya afterwards. Engine tests cover the requests and item updates.
The console panel transitions still need a client trace.

### Personal gold and shops in v0.18.11

- C2S 0x47 is nine bytes. At 0xc55760 (`e8088052`) the sender selects
  0x47. Stores at 0xc55764 (`e01301b8`) and 0xc55774 (`f55301b8`)
  put the current carried gold and requested drop at offsets 1 and 5.
  Reserve space for the ground pile before charging. Encode large gold
  amounts with all 32 bits.
- C2S 0x27 uses 17 bytes. The stores at 0xc55b74 (`e81301b8`),
  0xc55b6c (`f85301b8`) and 0xc55b84 (`fa9301b8`) correspond to
  player GUID, stash balance and carried balance at offsets 1, 5 and 9.
  The conditional negation at 0xc55b78 (`48159b5a`) and final store at
  0xc55b88 (`e8d301b8`) encode deposits as negative amounts and withdrawals
  as amount minus one. This interpretation comes from the client sender
  and engine tests. Require the current balances and a nearby town bank
  (object 267). Shared owners use the same command starting in v0.18.66.
- ADD_CLIENT flag 128 adds u32 stash gold after stages and before skill
  records. CLIENT_SNAP adds the balance at offset 108. Old 54 and 108 byte
  snapshots leave the saved stash balance unchanged. Send absolute stat
  14 and 15 updates and checkpoint both balances together.
- Spending uses carried gold first. Stat 87 reduces buying, repair and
  gambling costs separately from quest discounts. Gambling renews the
  purchased offer with a fresh GUID. Expansion equipment uses the
  [gambling formulas](https://classic.battle.net/Diablo2exp/basics/gambling.shtml)
  and GambleUber and GambleUltra in DifficultyLevels.txt. The engine
  allocates exceptional and elite chances to adjacent ranges of one roll.
  Exact roll order and retail prices remain unverified. See also
  [vendor discounts](https://theamazonbasin.com/wiki/index.php/Reduces_All_Vendor_Prices).

### Blessed Hammer in v0.18.132

Skill 112 emits one projectile (Missiles 92) at every rank. Each cast
owns a hit set, so stacked enemies can take damage from the same
hammer, each at most once. Movement after launch does not recenter
the spiral. The server checks walls before contact and retires the
hammer at the end of its path or its frame limit. The internal 0x51
count is a simulation check only. The Switch gateway still filters
missile units out of object assignments.

Switch main 7e0f7c70e61b at 0x59fbe8 (09b08452) and 0x59fbf0
(08128052) initializes the radius increment and phase. At 0x59fc28
(08410011 ad01090b 1f340171) the loop increments phase and radius
and compares the output count to 77. The mask at 0x59fc3c (10111c12)
and quarter-turn subtraction at 0x59fc48 (11010251) select paired
directions. The duplicate-cell checks at 0x59fc68 (5f424e6b) and
0x59fc74 (21020f4a 3f404071) skip repeated points. The resulting
path is consistent with Blessed Hammer. For a centered origin it
starts at offset (0,1) and ends at (13,-5). The time between points
is an estimate using Vel and MaxVel in sixteenths of a subtile per
frame and Accel in 16.16 units. Exact impact frames and Switch
playback remain unverified.

Vigor and Blessed Aim use learned ranks. The active Concentration
bonus uses Skills Param1 in eighths of the aura damage percentage.
Missiles dParam1 and dParam2 increase magic damage against undead
and demons before resistance. See the Basin references for
[Blessed Hammer](https://www.theamazonbasin.com/wiki/index.php/Blessed_Hammer)
and [Concentration](https://www.theamazonbasin.com/wiki/index.php/Concentration).
TestBlessedHammer covers ground and unit commands, mana, kill credit
and a single emitted hammer at rank 20.

### Paladin shield skills in v0.18.97

Player Smite (97) and Holy Shield (117) require an intact shield in the active
hands before the server spends mana or charges. Smite uses Armor.txt
mindam/maxdam. For exports with both fields zero the fallback covers 24
standard and 15 Paladin shield bases, using the Arreat Summit ranges.
It adds active Holy Shield damage and item_normaldamage before scaling by
Strength, skill damage and non-weapon enhanced damage. The attack skips
attack rating, block, ordinary leech, critical hits and elemental weapon
damage. Physical resistance, Life Tap, hit effects and weapon wear still
use the combat path. Surviving ordinary monsters receive the Skills.txt
calc2 stun and a collision-checked push. Bosses and quest uniques are
excluded from this control path. Special monster exceptions and timing
on the console have not been compared across the full roster.

Holy Shield applies its calc1 defense bonus alongside blocking and
removes both on expiry. The name for the second aura stat is blank in
the local data. The combat tests check invalid gear, a fixed-damage
Zakarum Shield, Holy Shield, resistance and immunity. TestSmite sends a
selected-skill command to the engine with and without a loaded shield.

### Melee weapon wear in v0.18.95

Resolve [weapon durability](https://theamazonbasin.com/wiki/index.php/Durability)
on the striking hand after a successful unblocked melee hit, including
its leech and retaliation. Ordinary melee weapons roll 4% for a point.
Throwing weapons used in melee roll 10% against the current unit in the
stack. Impale uses Skills.txt calc2 for either type and takes one whole
javelin on success. Missile hits, kicks, indestructible gear and hireling
attacks do not wear the player's weapon.

The same wear byte, 0x100 flag, repair handling and stat 252 timer used
for armor now apply to nonstacking melee weapons. Stop queued strikes
on breakage. Keep the broken item in its slot but omit it from damage,
blocking, skill charges, mastery and set membership. A surviving weapon
can still make ordinary attacks. With neither weapon available the hero
uses unarmed damage. Preserve the broken state on a new join.

TestBrokenWeaponRepair loads an ordinary axe and an ethereal alternate
hand axe, then checks the 0x9D updates and snapshot after Repair All.
TestWeaponCombat compares the same encounter unarmed and with a working
or broken great axe. The engine tests cover every ordinary wear roll,
hand selection, Impale ranks 1 and 20 and self-repair timing.

### Armor wear in v0.18.94

After an unblocked monster melee hit that passes evasion, roll once
for the 10% [armor wear chance](https://theamazonbasin.com/wiki/index.php/Durability).
Pick one eligible slot with weight 3 for torso, 2 for head or shield,
and 1 for belt, boots or gloves. Exclude weapons, indestructible gear,
broken pieces and inactive hands. Missile hits do not enter this path.

The saved wear byte at offset 26 counts points lost. The item stream
carries base maximum durability (73), current durability (72) and
flag 0x100 at zero. Use Armor.txt durability, halve and add one for
ethereal armor, and include rolled percentage bonuses in current life.
Remove the last active modifiers before increasing wear to the limit.
Rebuild set membership, skill bonuses and triggers. Skip broken armor
when deriving block, resolving charges or subtracting gear on save.
Keep belt contents accessible while worn. A successful paid repair
restores equipped modifiers once. Ethereal items skip smith repairs.

[Self-repair](https://www.theamazonbasin.com/wiki/index.php/Repairs_Durability)
uses stat 252 per active piece, accumulating 2500 units per point at
25 Hz. No offline progress or automatic recovery from zero. The timer
fraction is session-local. Weapon wear is a separate path. Tests cover
a broken shield on the wire, repair payment, mixed ethereal gear,
self-repair and socketed Zod protection.

### Close-range retreats in v0.18.93

The four-subtile chase stop previously cancelled an escape from a
threat within four subtiles. Fallen near a corpse and wounded monsters
using the coward script then spent every decision on a zero-length move.

For these scripts and fear effects, consider
the eight adjacent cells with the moving unit lifted from occupancy.
Reject blocked cells, diagonals through blocked sides and steps toward
the threat. Rank the rest by projection away from the source, weighting
diagonals by 0.71. A perpendicular step can increase separation along
a wall. Restore occupancy even when no step succeeds. Record movement
and the velocity and chill delay through the same path as a chase.
A cornered Fallen or wounded monster can reach the normal attack
decision. A feared monster remains subject to its control effect.

The regression uses real MonStats rows at two subtiles on an open map,
against a wall, in a dead end and with another monster blocking the exit.
TestTerrorRetreat checks 24 Stony Field layouts. On 21 ordinary targets
the first three 0x67 walks after state 56 must each increase distance
from the caster. Three unique targets must stay immune.
The direction ranking is a server approximation. Exact retail retreat
angles and probabilities remain unverified.

### Movement and attacks in v0.18.10

Resolve hostile spawns against terrain and occupied cells before sending
the first position. Search within 32 subtiles and retry misplaced unique
encounters near the entry. Skip spawns with no valid cell. Respect attack
cooldowns for retreating and stationary casters.

For levels with collision data, stop a failed route and let the next AI
decision retry. Consume at most the configured number of path cells per
frame, including an adjacent start correction. Never append an unchecked
step to the original destination. Only mapless fixtures use straight
movement. Check line of sight before generic melee attacks, targeted
monster casts and contact detonation. Contact attackers need a shorter
stopping distance than ordinary melee units. Abort a boss blink without
a free landing. Ignore dead players' position messages and retire their
queued movement.

The Blood Moor integration test checks the previous and current coordinates
of each 0x67 walk against the five-subtile budget. Run `zig build test-combat`
from engine for fixed wall, detour, occupancy and movement tests.

### Game admission in v0.18.9

GameJoin requires an owned, playable character. Recheck the roster at seat
claim and after taking the character lock. Direct joins enforce matching
versions when both are supplied. The first seat fixes Classic or Expansion,
Hardcore and Ladder. Once the creator seats, field 9 limits the absolute
level difference from their starting level for guests (zero disables it).
GameDetail field 6 retains that starting level. Count connections up to
field 10 or eight, whichever is smaller. Zero uses eight.

Difficulty 0–2 requires four cleared acts per prior Classic difficulty or
five per Expansion difficulty. Preserve recorded higher-difficulty play
on legacy saves. Conversion maps each completed four-act block to five
once. GameCreateCancel removes only the creating session's latest game
if still current and never seated. Replacing or cancelling it releases
its queued joins.

### Abandoned lobbies and reconnects in v0.18.245

Before the first seat, tie a GameCreate record to the creating gateway
connection. Closing that connection or changing its account removes
all its unoccupied games and cancels outstanding joins, including
guests waiting on those games. Previously they could stay visible
for the two-minute fallback lifetime with a displayed player count
of one. Check the creator's close signal during lookup and seat claim,
including the interval before the reader finishes deferred cleanup.

Keep an occupied game until its last seat leaves. A fresh connection
for the same account has a distinct lifetime, so a delayed close cannot
remove its replacement record. Refreshing the same account on the same
connection preserves pending games. Explicit GameCreateCancel continues
to target only the latest creation.

TestJoinSocketLifecycle covers disconnect, account change and refresh
through the WebSocket reader. TestCreatorGoneBeforeSeat checks a guest
dial during teardown. TestAbandonedGame reconnects through AuthSession,
GameCreate and GameJoin using the previous character ID without an
intervening ReadCharacterList or UseCharacter. This checks server
admission. It does not explain the empty character screen observed
after a connection loss in Harbor.

The optional 0x68 sender at 0x2cdb50 starts the name buffer at offset 24
and limits the copy to 60 bytes. The end pointer at 0x2cdcdc and length
increment at 0x2cdcfc both use 0x55 (85 bytes). The old 45-byte estimate
could split the name into commands. Wait for the complete optional frame
and 13-byte heartbeat even if TCP splits them. Ordinary observed joins
send the heartbeat alone. No heartbeat field has been verified as a
character identifier. An old dial beginning after another reservation
is advertised remains ambiguous.

### Held sales and quest items in v0.18.229

A successful sale of a held backpack item now queues the local 0x9D
action 4 at its reserved position before 0x0A removes the GUID. The insert
clears the controller cursor. It does not create another saved item or
publish a ground drop. A sale without a cursor still sends only the
removal for that item. Quest cleanup uses the same ordering for held
items in the backpack, Cube and personal stash (source pages 0, 3 and 4).

TestVendorHeldSale selects three keys with 0x19 and sends the 0x33
sale twice. It checks one placement, one removal, an empty inventory
and 66 gold. TestCampaignStages checks the held Horadric Staff during
turn-in and travel to level 73. These tests inspect packets and engine
state. They do not check the cursor graphic on the client.

### Merchant inventory in v0.18.41

Opening a shop with 0x38 action 1 selects supplies from the merchant's
Max column in Misc.txt. Permanent entries survive repeat 0x32 purchases.
Quivers and tomes use spawnstack. A key purchase adds one key to an
available backpack stack up to maxstack, skipping the cursor item. A
full backpack can still accept a key in an existing stack. The engine
charges only after finding a destination. Scrolls still refill tomes.

Weapons and armor roll separate Min to Max and MagicMin to MagicMax
counts at the merchant's MagicLvl threshold. Source rows select the
merchant and count. NightmareUpgrade and HellUpgrade select the final
base, dimensions, cost and affix eligibility. Multiple potion tiers that
resolve to the same supply share a single offer. The game server packs
up to 48 offers into a 10 by 10 grid, interleaving equipment categories.
The grid can cut rolls short. Exact retail layout, sale valuations and
repair costs remain unverified. Gambling keeps its separate six offers.

Telekinesis now checks the Misc.txt belt flag for potions and scrolls.
Matching a two-letter prefix also admitted the Military Pick (mpi).
Gold retains its separate pickup path.

### Death penalties and recovery in v0.18.87

On the first dead frame outside town, apply the
[online character death rules](https://classic.battle.net/Diablo2exp/basics/characters.shtml)
to a regular character. Debit min(level, 20)% of carried and personal
bank gold, taking carried gold first. Exclude shared balances. Hold any
remaining carried gold for publication at the death location.

Event 8 carries total XP and a pending gold token (zero for no pile).
The gateway checkpoints inventory and progression together, sends
the current XP as stat 13 and acknowledges a saved pile via opcode
0x12 with game, connection and token as little-endian u32 values.
A token can publish only once. Unconfirmed tokens repeat every 25
frames. The private pile remains session-local. A disconnect before
publication can still forfeit the gold. Up to 16 simultaneous outstanding
piles are retained. At capacity, leave the excess on the character.

Use the current level interval in Experience.txt for Nightmare (5%)
and Hell (10%). Never subtract earned levels. Level 99 has no further
interval. Expansion characters can recover 75% of each actual loss
rounded down, including on an unequipped character. Keep up to 16 sites
per session. Only the original geared body restores equipment. Each
site requires proximity and line of sight. A refund runs the normal
level-up path. Leaving the game forfeits unclaimed refunds. Hardcore
continues to use the permanent death path. PvP is outside this handling.

TestDeathCosts uses monster attacks and verifies the dead snapshot,
failed save, withheld drop, retry, duplicate rejection, return to town,
same-game recovery and reload. The engine suite also checks level 98
and 99, the gold percentage cap, shared storage and repeated deaths.

### Picking up loose items in v0.18.91

A direct pickup on the offline 1.0.35.0 client produced the same short
audio cue for a minor healing potion and a scroll of identify. Online
v0.18.90 was silent with the same sound settings. Send 0x2C only to the
successful picker with player type 0, player GUID and event 1. Gold uses
its own update. The event is a selector, not the Sounds.txt index.

Switch 1.0.35.0 reads the selector at 0x2e8568 (020c4079). For a player,
0x4bd9c8 (defbff97) calls 0x4bc940. At 0x4bcafc–0x4bcb14 the first
entry of the table at 0x1da8238 (0202) jumps to 0x4bd320, retaining
0xeb from 0x4bcb0c (751d8052). Sounds.txt names index 235 item_pickup.

Apply [belt stacking](https://classic.battle.net/diablo2exp/basics/)
before reserving backpack space. A matching tome gets first choice.
Use Misc.txt belt and autobelt to distinguish eligible items and those
that can start a column. Match potion types across grades and scrolls
by code. Retire a visible ground GUID before reusing it for the belt
(0x9C action 13 on Switch). For loose scrolls scan upwards from the
bottom right. New class kits put the town portal scroll at (9,3) and
the identify scroll at (9,2). Existing saved positions stay unchanged.

TestBeltGroundPickup and TestBeltGroundPickupFullBag cover repeated
commands, full bags, pickup rejection, recipients, event counts, belt
framing and saved destinations. TestStartingItems checks all seven kits.

### Ground item effects in v0.18.90

On Switch 1.0.35.0 the first 0x9C dispatch table byte at 0x1da332a
is 0x14. Action 0 calls 0x468cc0 at 0x2ee88c (0de90594). The client
checks mode 3 at 0x468eec (1f0d0071) and unit type 4 at 0x468ef8
(1f110071). At 0x468f08–0x468f0c (08654039 28052836), bit 5 of
the byte at item data +0x19 gates the transition to mode 5
(0x468f10, a1008052). This matches the NEW flag (0x2000).

Keep destination 3. Set NEW in the outgoing item flags for the first
visibility pass after publication, including compact gold and rolled
equipment. Clear freshness after all viewers and before processing
monster deaths that may generate the next frame’s drops. Never store
NEW on the owned item. TestMultiplayerDropVisibility checks three
viewers and a delayed publish. The simulation also clears the known
item set and checks that rediscovery omits NEW.

To check audio, use a real audio backend with only Items and Monsters
enabled under Sound Effects. Mute music, voices, interface, ambient,
skills and combat. Compare idle town, a cursor move, a fresh drop and
a nearby attack. In Harbor with v0.18.89 the cursor move and monster
encounters produced audio but two fresh chipped emerald drops were
silent. A packet count alone cannot verify playback.

### Opening heartbeat in v0.18.89

After validating the optional logon, reading the entire 13-byte 0x6D and
claiming a reservation, echo its tick in 0x8F before entering joinWorld.
The parser still consumes the buffered opening once to start the load.
The unsolicited pong at connect is unchanged. Subsequent pings use the
player writer. A failed echo releases the seat and retains the remaining
dial window. Neither opening pong counts toward load completion.

The join timings log separates accept_to_ping_ms (including TLS),
ping_to_reply_ms (including admission) and world_ms (joinWorld only).
It does not measure when the client finishes loading. TestOpeningHeartbeatBeforeWorld
holds the lifecycle lock through the echo, then checks the next packet.
TestOpeningHeartbeatDisconnect closes the reader during the echo.

In a Harbor reconnect across a service update, AuthSession and GameJoin
succeeded without an intervening ReadCharacterList. The socket closed
after the initial load. A fresh launch requested the roster and stayed
connected. The missing request and the disconnect remain under investigation.

### Recovery body presentation in v0.18.233

On v0.18.232, Harbor showed a standing Sorceress at the previous
death site while the living Sorceress moved past her. Between 0x59
and 0x74 send a player 0x0D action 9 at the body's coordinates. Use
the body's ID and zero life. The living owner's ID belongs only in
the link. The body already exists, so skip the initial death action.

When a body leaves view, send 0x0A once and keep its location, gear
and experience refund. On re-entry repeat the assignment, pose and
link. TestRecoverGear checks the translated action, owner link and
single recovery. The engine visibility test checks two entries and
one exit without consuming the refund.

On the deployed v0.18.233, a regular Sorceress returned to the
Blood Moor in Harbor after dying. In two remastered passes the
standing duplicate was gone and the staff reappeared in hand and
in inventory on approach. The life orb stayed above zero during
recovery. The ground showed blood, but the body model was unclear.
On a legacy pass a pack stopped the player short of recovery.

In that legacy pass, with the camera still, a Fallen near x=133
disappeared and one near x=385 appeared in consecutive 640-pixel
wide samples 72 ms apart. This is a visible discontinuity. The
samples do not expose unit IDs. Correlate client observations with
assignment, movement, action and removal IDs before attributing
this to a single monster or ruling it out using the seeded tests.

### Existing bodies in v0.18.88

After respawn, announce each visible body with 0x59 then 0x74.
Byte 1 of 0x74 is zero so the client skips the owner's death transition.
Offsets 2 and 6 hold the owner and body GUIDs respectively (little-endian
u32). TestRecoverGear checks order, IDs, visibility and single recovery.

### Party gold in v0.18.86

For a successful pickup, divide the pile among party members with player
units in the same level. Give the remainder to the picker. This uses the
[party gold rule](https://classic.battle.net/diablo2exp/basics/parties.shtml)
and applies to player drops too. The experience distance check does not apply.
Each recipient can carry 10,000 gold per character level. The host puts
any excess at the recipient's position under a fresh item ID. If nobody
can accept a share, the original pile remains. Exact Switch behavior at
the carry limit still needs comparison.

Send each recipient 0x19 with the gain below 255 or 0x1F with the new
gold total otherwise. Event 7 requests a checkpoint for each credited
teammate and for a picker who completes an indirect pickup. Detect a
successful pickup when removing its original ID, since overflow can leave
the number of piles unchanged. Each character saves independently.

TestPartyGold covers five clients, two areas, an outsider, a replayed
request, small and large shares, walk completion, partial and full carry
limits, packet amounts, overflow and reloaded balances.

### Restart recovery in v0.18.85

A failed final inventory checkpoint now writes a private recovery file
beside the character store, including when PostgreSQL is the primary store.
Keep the directory writable on persistent storage. The default directory
is `/var/lib/battlenet/characters.json.pending`. The gateway writes a
0600 temporary file, syncs it, renames it to `<character ID>.json` and
syncs the directory. The file contains gameplay data. Restrict access
and include it in account data handling. Account deletion removes the file.

Before opening listeners the gateway verifies the payload checksum,
original character and owner fingerprint, and original tab versions.
It restores the original mode leases even after a season or trial change.
A successful retry or a superseded save removes the file. The checksum
detects accidental corruption. Invalid records are logged and skipped.
An unreadable journal directory or file stops startup. Local file mode
also refuses to replace a missing roster while recovery files remain.

A failure before the journal is written, loss of the volume or simultaneous
primary and journal write failures can still lose progress. Look for
`inventory retry memory only` before restarting. This mechanism covers
failed final saves. Version 0.18.201 also protects unpublished drops.

TestFinalInventoryRestart checks two fresh processes per scenario,
including replay after a completed write, changed owner, changed tab,
newer character data, deletion, truncation and altered valid JSON.
Set CHECK_GATEWAY to an absolute gateway executable path to exercise
production startup against temporary local rosters on loopback.
TestFinalInventoryPostgres checks lease restoration during an outage.

### Recovering a failed final inventory save in v0.18.84

Failed full inventory writes retain the most recent snapshot, including
the mercenary and attached shared tabs. A later successful full save
supersedes it. A new ground drop first settles any outstanding write.
The gateway never retries a debit for a drop it discarded.

When the final save fails, the gateway releases the game and socket but
keeps the character and stash leases until the write succeeds or the
account is erased. A separate worker checks once per second and retries
after 2, 4, 8, 16, 32 and then 60 seconds between failures. Shared saves
retain the original version checks. Review repeated checkpoint errors
before restarting the service. In v0.18.84 pending snapshots lived only in
gateway memory. See restart recovery above for v0.18.85 and later. Persistent storage or version conflicts
can keep a character unavailable.

TestMultiplayerDropSave exercises a failed pickup and failed re-drop
through logout, retry and reload for carried gold, backpack and belt
drops. TestFinalInventoryPostgres forces the stash write to fail after
the character update, checks transaction rollback and verifies a single
commit after recovery. TestFinalInventoryErasure covers account deletion.

### Belt rows during corpse recovery in v0.18.203

On death, send 0x0A type 4 for each upper-row item before removing
the equipped belt. Preserve the items and their original slots in
snapshots. While the gear is on the corpse, compute column shifts
within slots 0 through 3. Reject moves and drops from higher slots.
Reannounce those items once after re-equipping the recovered gear.

On load, validate belt eligibility and capacity against the entire
batch before installing items. Invalid belt contents reject the load
without rewriting the roster. A snapshot can list potions before the
waist slot. Send belt placements after the equipment on restore and
level changes, skipping any rows that are still on the corpse.

TestRecoverGear covers a two-row belt, death, return to town, moving
a bottom potion, stale upper-row move and drop commands and recovery.
TestInventoryRestore checks that a ring in a belt slot or an extra
row without a belt rejects the whole batch. These are engine and
packet checks. Client display during recovery still needs confirmation.

### Drop publication and simulation in v0.18.202

The gateway takes charMu before the engine lock. It releases the engine
lock as soon as the undo file is unlinked. Other games can advance and
players can claim the pile during the directory sync. Character saves
still wait for that sync. A slow unlink can still delay simulation.

An uncertain publish reply or failed unlink still requires retraction.
After unlink, the gateway retries a failed directory sync once. It logs
a second failure and leaves the drop released because another player may
already have it. A host power loss could restore a stale undo file if
the deletion did not reach disk.

TestMultiplayerDropSlowSync pauses the flush, checks Blood Moor movement
and attacks in a second game and checks that two pickup attempts credit
75 gold once. TestMultiplayerDropRestart covers repeated sync errors
without refunding the owner on process restart.

### Death recovery in v0.18.230

The gateway requires a little-endian u32 value of 5 in the engine PONG.
Deploy the gateway and engine together. Ordinary CLIENT_WARP (0x08)
still takes game ID, connection ID and destination. The engine rejects
travel, healing and point allocation for a dead unit even if the command
was queued before the gateway received the death update. Rejected
allocations return REP_OK with the game ID instead of a character snapshot.

RETURN_TOWN (0x14) carries only the two little-endian u32 IDs. The engine
accepts it once for a dead non-Hardcore hero, chooses the town from the
current level, then reports rooms and restores life and mana. The gateway
uses this for the death prompt and ten-second fallback. A living hero
cannot use a replay to travel or heal.

TestDeathTravelRace uses a lethal Blood Moor encounter for both modes.
It checks delayed travel to another field and to town, healing, vitality
and skill requests, explicit recovery and replay. TestDeathReturn checks
the gateway timing, standing animation and town position.

### Unpublished drop recovery in v0.18.201

Deploy both binaries together. Drop recovery introduced PONG version 4.
Death recovery introduced version 5. Ground selection introduced version 6. Held loot requires version 7.
Keep the character store parent writable even with PostgreSQL. An item,
belt or gold drop requires a synced recovery file before the roster debit.
The file holds the earlier inventory and matches the expected post-debit
character fingerprint and tab versions. A failed journal write stops the
drop before the debit. A restart after the debit and before release
restores the earlier inventory through the existing retry worker. Past
tabs may only reverse the single missing item at the matching version,
with unchanged balances and all remaining items intact.

PUBLISH_DROP appends the pile. In v0.18.201 the gateway kept the engine lock until
it removed the journal and synced the directory. No tick or pickup could
observe the append in between. RETRACT_DROP (0x13, same IDs and reply
as 0x11) can undo only the immediately preceding append for those IDs.
Every request consumes this opportunity. An uncertain reply or cleanup
failure triggers retraction. If retraction cannot be confirmed the
gateway stops the engine to prevent a duplicate. The character retry
retains the original inventory. Slow directory sync can delay ticks.

TestMultiplayerDropRestart checks interruption after debit, after append,
after release and after a newer save. It also checks failed journal setup
and removal. TestMultiplayerDropPastRecovery checks the withdrawal-only
exception with file and PostgreSQL rosters. Both tests replay recovery
twice. This is process restart recovery on intact storage. A released
pile is transient even if the server stops before the next visible frame.
Loss of the journal volume, host power failure and simultaneous storage
failures remain outside this guarantee.

### Recovering a pickup before a failed drop in v0.18.200

A walk pickup can complete before the tick worker takes the character
save lock. The socket can then attempt another drop while the roster
still lacks the pickup. An empty retry queue does not prove the engine
and roster match.

Read QUERY_STATE and QUERY_SNAP under the same engine lock as STAGE_DROP.
Prepare the private inventory, mercenary, gold and attached tab writes
before staging. Release the engine lock before storage. On a stage reply
failure or failed debit save, discard the private pile and retain that
earlier checkpoint for the final inventory journal. Version 0.18.201 also protects
the interval between the debit and release.
A successful drop still needs only one primary write in the normal case.

While a drop is staged, defer completing that player's walk pickup and
extend its deadline one tick per deferred frame. Other players can still
take the item. TestMultiplayerDropInFlight checks that pickup resumes
exactly once after publication. TestMultiplayerDropSave delays the pickup
worker, forces a failed second drop, runs a late checkpoint, and checks
conservation of items and gold after retry or journal recovery.

This covers pickups completed before staging and walk pickups during
the write. It does not journal active ground items, guarantee recovery
if both stores fail or persist items already released for pickup.

### Multiplayer drop visibility in v0.18.83

The gateway stages item drops (0x17, including translated 0x5C), carried
gold (0x47) and quick belt drops (33-byte 0x5E with page 255) regardless
of shared stash access. STAGE_DROP (0x10) takes little-endian u32 game
and connection IDs followed by the command. The engine validates the move
and removes the new ground entry from the level in the same dispatch.
It holds the entry privately with its original level until PUBLISH_DROP
(0x11, both IDs only). Both operations reply with OK (0x82), the same
IDs and a byte indicating success (1), a stage with no change (2) or
failure (0). Deploy the gateway and engine together.

The gateway serializes the character save, including attached shared tabs,
before publishing once. Other worlds can tick during the write. A failed
save disconnects the owner and discards the private entry. See
v0.18.200 above for recovery of earlier pickups. Released items remain transient.
Pickup persistence is a separate save.

TestMultiplayerDropSave covers accepted and failed saves with a second
player and a store reload. TestMultiplayerDropVisibility checks early pickup
by GUID, publication replay and two competing pickups before the next tick.

### Private cursor drops in v0.18.128

A held backpack, Cube or personal stash item can use the same C2S
0x5C page 255 and position 0 form as a held shared item. The Switch
1.0.35.0 sender loads the body slot at 0x3b9cd8 (15514139) or packs
the cell at 0x3b9cb8 (553d1033). It loads the page at 0x3b9e10
(08554139) or takes the 255 fallback at 0x3b9e18 (e81f8052).
The cursor interpretation is inferred from the existing shared path.
No new client capture establishes which menus send this combination.

After translation to 0x17, require a matching cursor reservation for
slot zero. Resolve the saved page and cell by GUID, accepting the
local player or an unset source (0 or 0xffffffff). Explicit private
grid requests still require the original page and packed cell.
Shared items keep their tab owner and proximity checks. Equipment
still requires slots 1 through 12. A nonempty Cube cannot be dropped.

TestControllerCursorDrop checks rejection, replay, local placement
before removal, ground publication and stack quantity after pickup.
TestMultiplayerDropSave also exercises the staged cursor release,
owner save failure, pickup failure and a second drop during an outage.

### Cursor drops in v0.18.82

On v0.18.81 the Switch client displayed the dropped scroll on the
ground and removed it from the shared page. After a cursor drop, an
extra scroll image still followed the pointer. Ground pickup restored
one copy. A direct drop from the grid left the pointer clear.

A held item now gets a local container update before removal and
ground visibility. Use the original private cell or, for a shared
item, a free cell in the backpack, personal stash or Cube. This update
does not add the item to any saved grid. With all three grids full,
the item still drops, but the cursor image may remain. Direct drops
keep the removal and ground sequence. See TestCursorAndControllerPickup
and TestSharedStashEngine.

### Shared item drops in v0.18.81

In a Switch 1.0.35.0 expansion trial on v0.18.80, tapping Y on a
shared scroll failed both in the grid and on the cursor. The engine
only searched personal grids. It now resolves shared GUIDs against the
current player's six possible tab owners within stash range.

The 0x5C sender writes the source field at +5 (0x3b9e2c `f45200b8`),
page at +9 and packed position at +13 (0x3b9e30 `e89200b8 f5d200b8`).
Check the source owner when supplied and the original cell on page 4.
A short 0x17 release requires a matching cursor reservation. Checkpoint
drops with the character and attached tabs before publishing the pile. TestSharedStashEngine checks distance, stale cells, wrong owners,
duplicate releases, ground visibility and pickup.

A separate v0.18.80 Harbor test picked up five gold from a Blood Moor
kill. Shared showed five after deposit and rejoin. Withdrawal restored
five carried gold and zero shared. The database matched both displays.
This covers one balance, not a transfer spanning multiple tabs.

### Shared cursor ownership in v0.18.80

The v0.18.79 manual deposit saved one item in the requested shared
cell, but an extra image followed the cursor. In a fresh game, picking
up that item hid it without enabling Place. The reservation persisted.

A manual deposit closes the local cursor with a local container insert
before removing the item and assigning it to the shared owner. For moves
between shared pages, use a free backpack or personal stash cell for that
display update when available. The only persisted change is the final move.

On manual pickup, retire the tab instance and send 0x9C action 1 with
destination 4 for the local cursor. The previous 0x9D action 5 addressed
the shared owner. Keep the reservation until placement. The packet order,
destination bits and ownership transitions are checked in
`TestSharedStashEngine`. Quick transfers still use the separate 0x55 path.

### Manual shared stash transfers in v0.18.79

In Switch 1.0.35.0, pressing A to place an item in Shared sent C2S 0x45
with 12 more bytes. The old gateway disconnected on the unknown opcode.
Both manual commands are 13 bytes. They carry the item GUID, tab owner GUID
and two little-endian u16 grid coordinates.

- Place (0x45). The sender loads the item at 0x3be284 (`680a40b9`),
  sets the opcode and size at 0x3be2f8 (`ab088052 a1018052`) and stores
  the three words at 0x3be308, 0x3be30c and 0x3be314
  (`e81301b8 e25301b8 e99301b8`).
- Pick up (0x46). The sender at 0x3b598c (`cc088052 a1018052`) stores
  item, owner and source cell at 0x3b5998–0x3b59a0
  (`e99300b8 e8d300b8 ea1301b8`).

Reserve the original item through pickup. A successful placement commits
the hero and attached tabs together, including 0x18 returns to a personal
grid. Check the exact cell, owner, living player and town stash proximity.
A Past page only allows cancellation in the original cell or withdrawal.
Remaining Past items must match their entire saved records, including
quantity, seed and socket contents. See `TestSharedStashEngine`,
`TestPastStashEngine` and `TestPastStashRollover`. Trials remain opt-in.

### Session replies and skill checkpoints in v0.18.78

The gateway consumes packets marked as responses (header field 9) without
dispatching them or sending a second reply. Server push tokens advance per
socket across repeated sign-ins. Client requests have their own token space.
`TestResumeSessionFrames` covers both sign-ins, acknowledgements and roster
reads. A client that never requests its roster can still show an empty list.

For clients with a skill book, CLIENT_SNAP sets bit 7 of byte 112 and appends
512 one-byte base ranks after any shared balances. Bit 0 selects the alternate
weapon set. Bits 1–2 count groups of three balances (0, 1 or 2), giving exact
frame sizes of 633, 645 or 657 bytes. Bits 3–6 are reserved. Gear bonuses
are excluded. Older frames without ranks leave stored ranks unchanged.
Deploy the gateway and engine together.

Skill allocation saves the full learned set and remaining points together.
If that write fails, a later successful checkpoint can recover both, including
on exit in fallback mode. This requires the session to survive until storage
recovers. See `TestSkillCheckpointRecovery` and `TestSkillSnapshotFraming`.

### Psychic Hammer and monster movement in v0.18.77

Skill 253 accepts entity and location casts. The controller path uses
the existing 14-subtile aim search and 40-subtile ranged reach. Reject
town, NPCs, non-hostile targets, dead casters and obstructed casts before
spending mana or charges. Roll physical MinDam/MaxDam and magic EMin/EMax
separately with their level increments and HitShift, then apply their own
resistances. The caster receives credit when the target loses life.

Use Skills.txt par1 for ordinary monsters, dm34 for quest uniques and
dm56 for bosses. The host models a successful push as one subtile away
from the caster. Mind Blast shares the collision check. Neither effect
routes around a blocked destination. The exact retail displacement and
animation timing have not been verified.

Monster visibility compares the current position with each viewer's last
sent position. Timer dispatch clears the movement set after command
processing, which previously suppressed some pushes. TestPsychicHammer
checks the 0x67 displacement and 0xAB health update after both Switch
0x0C and 0x0D casts. The simulation tests isolate immunity, obstruction,
mana and lethal damage. No save or configuration changes are required.

### Scroll and tome labels in v0.18.76

The normal-quality item body includes a five-bit Books.txt row after
the quality header. Send row 1 for Identify (isc and ibk) and row 0
for Town Portal (tsc and tbk). The decoder retains the row in file_index.
The previous constant zero showed an Identify scroll as Town Portal in
both inventory and the ground label in 1.0.35.0. Saved item codes were
correct. No character migration is needed. The round-trip test covers
both destinations and checks that the tome charge count survives.

### Drops and monster deaths in v0.18.75

For an item leaving local ownership, queue 0x0A type 4 before the
ground visibility pass reuses the GUID. Clear the matching cursor
reservation. A 0x9D action 5 is a cursor pickup and leaves an extra
icon when no local insert follows. Use removal for consumed items,
quest turn-ins, sales, shared deposits and transmutation inputs.
Keep the pickup action for actual cursor moves. Nearby players only
need the ground addition on a first drop.

For an in-range hostile monster already known to the viewer, send
one 12-byte 0x69 death action before the corpse timer starts. Keep
the unit until it leaves range, decays or a skill consumes it.
If a live unit reuses the corpse ID, remove the old instance before
assignment. The player death and pet removal paths are separate.

On Switch 1.0.35.0 the loads at 0x2ea03c (`2a0c4079`) and 0x2ea030
(`29104079`) read x and y at +6 and +8. The selector load at
0x2ea084 (`20144039`) reads +5 before the 0x4b6ad0 dispatch.
The monster lookup at 0x49f814 (`2fcd388b`) indexes eight-byte rows.
Row 8 at 0x1da7c8c is zero, consistent with death mode 0.
The jump-table entry at 0x1da79c8 (`6502`) selects 0x4a01c8.
The three-client regression checks one action per viewer while
experience remains limited to eligible party members.

### Belt action numbers in v0.18.74

After the v0.18.73 header change, the character with two saved belt
items could enter town again but the slots looked empty. The short
header is necessary. It also needs the Switch action numbers.

Map the engine's put (14) and remove (15) to 0x9C actions 13 and 14.
The call at 0x2ee8c8 (`42050694`) reaches 0x46fdd0, which can create
a missing item and insert it into the belt. The handler at 0x470220
requires an existing item and removes it. Action 15 uses the swap path.
Preserve slot and item bits and leave other actions unchanged.

### Belt updates in v0.18.73

The same eight items that closed the game at join loaded with all
potions in the backpack. Holding the right stick to fill the belt then
closed the client. Two potions had reached the belt in the saved snapshot.

Switch 1.0.35.0 dispatches 0x9C actions 14 and 15 at 0x2ee8d4
(`53060694`, call 0x470220) and 0x2ee8e0 (`48070694`, call 0x470600).
The 0x9D action switch after 0x2ee97c (`1f650071`) routes actions
10 through 15 and 17 to the fatal path at 0x2eea64 instead.
Convert those local player actions to 0x9C at the Switch boundary.
Remove the five owner bytes and adjust the length while retaining
the action, component, GUID and item bits. Reject foreign owners and
truncated records. The engine's internal 0x9D events remain unchanged.
No database conversion is needed. The same translation covers initial
inventory restore, belt refills and belt removal.

### Explicit Classic creation in v0.18.228

Switch 1.0.35.0 selected Classic with field 4 equal to 1. Accept
that value alongside the earlier omitted field for Classic classes
0 through 4. Preserve the original value on disk. Existing characters
keep their previous inventories and grant status. TestStartingItems
now covers both Classic encodings and Expansion in 68 cases across
48 class and mode combinations.

### Classic, Hardcore and Ladder starting equipment in v0.18.227

With `BATTLENET_D2_STARTING_EQUIPMENT` unset, CreateCharacter accepts
the kit for Classic classes 0 through 4 (field 4 absent or zero) and
Expansion classes 0 through 6 (field 4 equal to 2). The allowed flags
are 0, Hardcore (0x04), Ladder (0x40) and both (0x44). Other mode
values retain the tome fallback. No migration is required. The
`trial` setting remains limited to Standard non-Ladder Expansion.

Reject incomplete values, incorrect wire types for known fields and
missing or invalid UTF-8 names before allocating an ID. A truncated
Expansion request must never receive a Classic kit.

TestStartingItems covers 48 combinations through creation, reload,
engine restore and belt packet translation. TestStarterSeasonAndConversion
checks a Classic Hardcore Ladder hero with an emptied inventory after
season rollover and conversion to Expansion. The hero keeps Hardcore
status and receives neither a replacement kit nor a portal tome.

### Standard expansion starting equipment in v0.18.226

With `BATTLENET_D2_STARTING_EQUIPMENT` unset, CreateCharacter grants
the kit only for flags 0 and field 4 equal to 2. Store the items and
StarterReceived with the new character in the same write. Loading,
conversion and season rollover never grant a kit. Other modes keep
the one-time portal tome fallback. Set `0` to keep that fallback for
all new heroes, or `trial` to retain the v0.18.223 PostgreSQL workflow.
Reserve `1` for testing all modes. Existing inventories are unchanged.

Switch 1.0.35.0 client tests in Harbor on v0.18.223 and v0.18.225
covered private joins and saves for the seven original classes. All
had four belt potions and two scrolls. The Sorceress and Necromancer
kept their weapon bonuses of one rank in Fire Bolt and Raise Skeleton.
The other five classes had a buckler. Dropping, recovering and
re-equipping the Amazon's javelins preserved one stack of 60.

TestStartingItems exercises the default for all seven classes through
file reload and engine restore. TestDefaultStarterGrant covers the
mode boundaries. TestDisabledStarterGrant checks the tome fallback.

### One-use starter equipment trials in v0.18.223

To check a class kit without enabling kits for all standard expansion heroes,
set `BATTLENET_D2_STARTING_EQUIPMENT=trial` as of v0.18.226. Startup adds the nullable
`next_starter_until` timestamp to `d2r_characters`. Use a disposable
test account and bind its verified subject and the ID of an existing
character of the desired class. Check that exactly one row changed.

```sql
UPDATE d2r_characters SET next_starter_until = now() + interval '10 minutes'
WHERE subject = $1 AND id = $2 AND subject <> ''
RETURNING next_starter_until;
```

Only the next Standard non-Ladder expansion creation (flags 0,
field 4 equal to 2) for that account and class receives a kit.
Creation clears all matching active grants in the transaction that
inserts the hero and advances the ID counter. Failure rolls back
the grant consumption. Expiry uses database time. To cancel, set
the timestamp to NULL on the same row. The original hero's save and
the account's shared storage permissions are unaffected.

`0` disables grants. Reserve `1` for isolated test servers. File-backed
rosters do not support individual grants. TestStartingEquipmentTrial
checks expiry, isolation, mode, rollback, one-time use and reload.
See the historical compatibility issue below before enabling a test.

On v0.18.223 a standard expansion Barbarian joined a private game
in Harbor with the axe, buckler, four belt potions and two scrolls.
A portal scroll from shared storage replaced a belt potion. Closing
the menu returned the potion to the backpack. Both positions survived
rejoining without shared access. After reversing the swap, dying,
returning to town and rejoining, all eight items were present.

### Starter compatibility in v0.18.72

In v0.18.72 new online heroes reverted to a one-time portal tome grant.
At that time the v0.18.70 class kit was
available only with an explicit value of `1` on an isolated test server.
Repeated Switch 1.0.35.0 private joins with the eight-item Barbarian kit
exited just after the join burst. Moving the weapon and buckler into
the backpack alone did not resolve the exit. A successful engine inventory
query does not establish that the Switch client can load those records.
The setting affects only creation. Never clear a player's save to retry.

### Shared deposit cursor in v0.18.71

On v0.18.69, a Switch 1.0.35.0 expansion hero in a private game saw
Move to Shared on page 1. Holding Y moved a tome into the account row.
After a save and rejoin it appeared once on that page. Holding Y returned
it to the backpack and cleared the account row. The deposit also left a
second icon following the cursor, including after closing the stash.

On deposit, remove the local item with 0x0A type 4 before sending 0x9D
action 4 for the shared owner with the same item ID. Local action 5
picks the item up onto the cursor, which the other owner's insert does
not clear. Keep the existing withdrawal order. The packet regression
asserts exactly one removal and one insert in that order. This does not
verify other pages, previous seasons, gold or simultaneous transfers.

### New online characters in v0.18.70

CreateCharacter persists the base kit and starter flag with the character.
Use CharStats class order without the Expansion separator. The right-hand
codes are `jav`, `sst`, `wnd`, `ssd`, `hax`, `clb` and `ktr`. The javelin
quantity is the Weapons spawn stack of 60. All except Sorceress and
Necromancer equip a buckler in the left hand. Belt slots 0 through 3
each contain one minor healing potion. The backpack contains one town
portal scroll and one identify scroll. Class IDs outside 0 through 6
are rejected before insertion.

No inventory migration is needed. Old saves retain their original
starter flag and the engine fallback for unclaimed portal tomes.
The base kit test covers creation, file reload and engine inventory
snapshots for each class. It does not verify staff or wand skill bonuses.

### Ordinary shared pages in v0.18.69

The Switch 1.0.35.0 client shows Shared and a three-page counter even
without registered owners. In a private expansion game on v0.18.68,
both a held Y transfer and an A placement of a town portal tome on
Shared page 1 wrote personal container 4. The account row remained
empty. Confirm transfers in the saved account row and again on rejoin.

The 0x83 handler stores the type at node +10 (0x2ec6a0 `18280039`).
The current page loop reads it at 0x55ee84 (`09294039`) and skips
type 1 at 0x55ee8c (`00feff54`). The Past loop performs the same
comparison at 0x55f220 (`3f050071`) and branch at 0x55f224
(`20ffff54`). Send type 0 at packet +23 for ordinary pages. Keep
the current or Past selector at +17 and the page index at +19.
Registration alone does not establish support for all transfers.

### Individual shared stash trials in v0.18.68

Startup adds a nullable `shared_stash_until timestamptz` column to
`d2r_characters`. Leave `BATTLENET_D2_SHARED_STASH` unset for individual
trials. With no grant, no database, or a failed lookup, the hero uses
personal storage only. Set the variable to `0` to deny every trial.
Reserve `1` for isolated test servers.

Use a disposable expansion hero on a dedicated test account. Other heroes
on that account can share the same stash if also enrolled. Confirm the
account and character first, then bind their identifiers as $1 and $2.

```sql
UPDATE d2r_characters SET shared_stash_until = now() + interval '30 minutes'
WHERE subject = $1 AND id = $2 RETURNING shared_stash_until;
```

Check for one affected row. The server checks ownership and database time
at game entry, before locking the world. Expiry or setting the column to
NULL prevents the next admission. An active game retains its lease until
exit so it can save pending transfers. Withdraw test items and gold before
leaving. Expiry does not delete the stored contents.

### Previous-season withdrawals in v0.18.67

Shared storage remains experimental and defaults off. The intended recovery
window follows [Blizzard's Ladder rollover rules](https://news.blizzard.com/en-us/article/24208340/diablo-ii-resurrected-ladder-season-11-has-concluded).
For season N greater than 1, non-Ladder expansion heroes can withdraw from
the same account's N−1 stash in the matching Hardcore mode. Current Ladder
heroes see only their own season. Empty and older sets are hidden. The
server retains old rows so operators can recover from a configuration
mistake. Account erasure removes all seasons.

On Switch 1.0.35.0 the 0x83 handler loads byte +17 at 0x2ec644
(`bb464039`) and stores it at node +8 at 0x2ec698 (`1b200039`).
The selectors read this byte at 0x652734 and 0x652864 (`09214039`).
One skips nonzero values at 0x652738 (`49ffff35`), the other skips
zero at 0x652868 (`49ffff34`). We interpret 1 as Past, with the
same three indices as the current tabs. Display and selection still
need verification in the client.

- The server acquires both account rows at join and keeps them through
  the final save. If an outgoing session still holds the old row the
  new session cannot see it. Rejoin after that session ends.
- LOAD_STATE bit 5 requires bits 6 and 7. It adds three more u32 balances
  and three more u32 owner IDs in the reply. A six-tab CLIENT_SNAP is
  145 bytes. Ordinary and three-tab snapshots remain 121 and 133 bytes.
  Up to 800 records accommodate all 600 shared cells and character gear.
  Engine containers 9 through 11 map back to 6 through 8 in the old row.
- C2S 0x55 and 0x27 reject deposits into previous tabs. The save path
  also checks for new item cells or increasing balances in those tabs.
  Persist both versioned rows and the character in one transaction or
  one file replacement. A stale version rolls back all three writes.

### Shared stash gold in v0.18.66

The experimental expansion stash can hold 2,500,000 gold per tab.
Keep `BATTLENET_D2_SHARED_STASH` off on production until client registration
and display have been verified. Gold transfers require a living player
near a town stash. Shops and hirelings cannot spend shared gold.

On Switch 1.0.35.0 the multi-owner sender reads the unit ID at +8
(0xc55d1c `480b40b9`, 0xc55e30 `080b40b9`). It stores this at +1 in
each 17-byte 0x27 request (0xc55d3c `e89302b8`, 0xc55e4c `e89302b8`).
The withdrawal subtracts one from the amount (0xc55d28 `89070051`).
The deposit negates it (0xc55e34 `e903194b`). The next request adjusts
carried gold at 0xc55c98 (`9503190b`) or 0xc55e64 (`b502194b`).
Treat each request as a separate transfer with independent balance
checks. Only accept the local hero or one of its three registered IDs.
Never trust a client-supplied amount to select an account or tab.

S2C 0x20 updates a specific player unit. The client reads the stat and
parameter at +1 and +3 (0x2e7aa4 `96124078`, 0x2e7aac `83324078`),
the unit ID at +5 (0x2e7a80 `025040b8`) and the value at +9
(0x2e7a8c `139040b8`). Use stat 15 on the tab owner. Keep local
0x1F updates for carried and personal gold.

LOAD_STATE bit 6 requires bit 7 and appends three little-endian u32
balances after the item records. Shared CLIENT_SNAP frames use 133
bytes with balances at offsets 121, 125 and 129. Ordinary frames stay
at 121 bytes. Shared saves commit the character and the versioned
account row together. Progress-only snapshots cannot commit one side
of a transfer. Existing account rows start with three zero balances.

### Storage and state updates in v0.18.65

The 1.0.35.0 client reads S2C 0xA7 and 0xA9 as opcode, unit type,
u16 state and u32 unit ID. The loads at 0x2ef118 and 0x2ef648
(`020440b9`) read the ID at +4. The loads at 0x2ef130 and 0x2ef660
(`73064079`) read the state at +2. Keep the original seven-byte engine
format until translation. This applies to effects on players and monsters
regardless of the shared stash setting.

Failed character writes roll back roster changes for inventory, progress,
skills, quests and waypoints. Hardcore death remains latched in memory.
A failed file erase restores the affected rosters and tabs and returns
an error. Keep backups of both the character and stash tables together.

#### Experimental expansion storage

`BATTLENET_D2_SHARED_STASH=1` enables three item tabs for isolated tests.
Leave this off on live servers. Only one session per subject, Hardcore
mode and active season can use the tabs. Other sessions retain personal
storage. The mode stays fixed through the last save. Season zero means
non-Ladder. Use a single server process and drain games before rollover.

- The engine load flags byte uses bit 7 to request shared tabs. A successful
  load returns three additional u32 owner IDs. Containers 6 through 8
  exist only in the engine snapshot and account stash. A character record
  containing one of these containers fails restore.
- The Switch 0x83 handler loads IDs at +1 and +5 (0x2ec2ac `021040b8`,
  0x2ec2d0 `a25240b8`), tests bit 2 at +0xb47 (0x2ec3ec `081d6d39`,
  0x2ec3f0 `c8021036`) and reads the type at +23 (0x2ec3f4 `b75e4039`).
  Assign a player unit per tab, set state 186 and send a zero-based
  index at +19. See the v0.18.69 correction to the type field above.
- C2S 0x55 is 29 bytes. The stores at 0x3bde70 (`ec1301b8`) and
  0x3bde68 (`e25301b8`) supply the item and owner. Validate source page,
  packed x/y, destination page, packed x/y and withdrawal flag at offsets
  9, 13, 17, 21 and 25. Require an accessible backpack or Cube, a nearby
  stash and an empty destination. Reject quest items and duplicate unique
  charm withdrawals. Use manual pickup and placement for tab-to-tab moves (v0.18.79).
- File storage uses the optional `shared` map in characters.json. PostgreSQL
  imports it once into `d2r_shared_stash(subject, mode, version, items)`.
  The character and version-checked tab writes commit together. A failed
  transfer checkpoint ends the session and leave retries the save. Erasing
  the account removes all modes. Deleting a character preserves its tabs.

### Two-handed weapons from Shared in v0.18.209

For a page 4 quick exchange (0x5A), resolve the tab owner at +13 and
check the source cell at +21. Require both equipped IDs to match.
Reserve both requested cells on the current tab for shareable items.
For Past tabs, use the backpack. For a held exchange (0x1E), reserve
the opposite item’s backpack cell and leave the target on the cursor.
When no second cell fits, save the target in container 254.
Save the character and tabs together before releasing item updates.
On failure restore the original grid order and remove any partial
placement. Opposite-hand quick swaps (0x57) keep the validated source
tab when replacing a two-handed weapon.

TestSharedGearHands covers replay, rejected moves, packet ownership,
a full backpack, opposite-hand replacement and reloading saved gear.
The two-item placement rules still need confirmation in the client.

### Corrected quick unequip layout in v0.18.208

On v0.18.207, the same equipped 136-arrow stack on Switch 1.0.35.0
sent 0x58 with words 5,4 at +9,+13 for Shared and 5,0 for the
backpack. The old diagnostic labels for these two words were reversed.
Quick equip independently reported body slot 5. Treat +9 as the full
32-bit slot, +13 as the destination page and +17 as packed x/y.
Validate the slot and its occupant before removing anything. Select
the shared save barrier by page at +13. Reject an unknown shared owner
without falling back to the personal stash. TestSharedGear covers both
observed combinations and a stale request for the opposite hand.

With v0.18.208 in Harbor, Switch 1.0.35.0 equipped 136 arrows from
Shared page 1 with held A. Held A on slot 5 returned them to the
backpack. After equipping again, held Y moved them to Shared page 1.
After Save and Exit and rejoining, the tab held one stack of 136.

### Shared controller diagnostics in v0.18.207

The v0.18.206 synthetic 0x58 test passed but holding Y over equipped
arrows in a private Switch 1.0.35.0 game still left the stack equipped.
Tapping A returned all 136 arrows to the backpack.

For a session with attached shared tabs, the gateway records the first
0x53 through 0x58 and 0x5E command of each kind under D2GS shared controls.
Use these records to compare owner category, page, cell and slot with
the inferred layouts. They indicate a request, not a committed transfer.
Check both saves separately. TestSharedGearLayout checks the categories,
redaction of unexpected values and rejection of partial commands.

### Depositing equipped items in v0.18.206

On v0.18.205 a Switch 1.0.35.0 client equipped 136 arrows from Shared
page 1 in a private game both by holding A and by selecting the stack
and pressing A over the empty hand. Each left the tab empty and saved
one equipped stack. Holding Y on the equipped stack left it in place.
Tapping A returned all 136 arrows to the backpack.

The 0x58 sender stores the item at +1 (0x3bc614, 681100b8), then four
words at +5 through +17 (0x3bc628–34, 735100b8 749100b8 7bd100b8
691101b8). The original page and slot inference was reversed. See the corrected
v0.18.208 layout. The owner uses the same register as 0x56 at
0x3bbc6c (b35200b8).

Use the shared save barrier for page 4. Require the exact slot and
item, a registered current tab, stash access and an empty destination.
Reserve space for belt overflow before removing any gear. Remove the
local instance before the tab insert. TestSharedGear checks the handoff,
replay and rejected destinations. TestSharedGearBeltOverflow covers a
full backpack and a successful deposit with a potion above the first row.

### Equipping shared items in v0.18.205

On v0.18.204, a Switch 1.0.35.0 client in a private game offered Equip
for a stack of 136 arrows on Shared page 1. Holding A left the stack on
the tab. Selecting it and pressing A over the empty hand left it on the
cursor. Placing it in the backpack and holding A equipped all 136.

Resolve a selected 0x46 item from its reserved cell for 0x1A, 0x1B
and 0x1D. For the page 4 quick commands 0x56 and 0x57, check the tab
owner at +5 or +9, the item ID and the original cell. Check stash range
again at equip time. Use the same character and tab transaction and
placement barrier as other shared transfers.

A held swap reserves backpack room for the previous item on the cursor.
A quick swap can return shareable gear to a current tab. Fall back to the
backpack for Past or when the previous item cannot go on that page.
TestSharedGear checks both ways to equip the quiver, replay, stale IDs,
position, range and helmet swaps. See v0.18.209 for two-hand exchanges.
Shared tabs remain experimental.

### Held belt exchanges in v0.18.222

On the offline 1.0.35.0 client, selecting a Town Portal scroll from
Shared and placing it over the first healing potion left the scroll
on the belt and the potion on the cursor. Closing the menu placed the
potion at (9,3) in the backpack. The v0.18.221 server instead issued
an immediate shared insert.

For a held 0x25 exchange, remove the old belt item with 0x0A type 4,
place the incoming item with engine action 14 (Switch 0x9C action 13),
then give the local cursor the displaced item with 0x9C action 1 and
destination 4. Reserve the original backpack cell or scan from the
bottom right when the source is another grid. If the backpack is full,
reserve the vacated writable cell. Reject an inaccessible fallback or a
swap from a previous-season tab. A later 0x45 places the held item
without another pickup. Unheld swaps still replace the source cell.

TestSharedBeltTransfer checks packet order, stale requests, replay,
saved positions and reversing the swap. TestHeldBeltScroll checks the
scroll and potion across checkpoints and a second tab with both free
and full backpacks. The full-bag fallback is a server recovery policy.
The online controller sequence still needs confirmation.

### Held shared potions in v0.18.204

After 0x46 selects a shared item, allow 0x23 to place it into an empty
belt slot and 0x25 to exchange it with the specified occupant. The gateway
normalizes both to 13-byte 0x26. This form omits the owner, so with shared
tabs attached it follows the same save and packet barrier as 0x53 and
0x5E. Only a matching held item can come from a shared grid. Recheck
stash range and the active belt capacity before clearing the cursor.

A swap removes the old belt item locally, inserts it into the reserved
tab cell under the shared owner and places the held item on the belt.
Past tabs permit empty-slot withdrawals only. Failed placement leaves
the item selected in its original cell. TestSharedBeltTransfer exercises
both withdrawal paths, stale slots, distance, replay, owner packets and
restored contents after swapping in both directions. The Switch command
sequence for a held shared potion still needs live confirmation. Shared
tabs remain experimental.

### Shared belt transfers in v0.18.199

With experimental shared tabs attached, page 4 on 0x53 and 0x5E uses
the same character and stash transaction as a shared grid move. The
gateway holds placement updates until both saves commit. Page 255 on
0x5E still uses the staged ground drop path.

Interpret a registered tab ID at +5 as the shared owner. This extends
the private packet layout below. A live Switch trace for this particular
shared shortcut is still missing. No shared tab is activated by this change.

At stash range, 0x53 can take a belt-compatible item from its exact
tab cell into an empty belt slot. The tab sends action 5 before the
player sends action 14. For 0x5E verify the belt shifts, reject past
tabs, check shareability and require the exact destination. Remove the
local item and shift the column before action 4 under the tab owner.
Reject missing owners, out-of-range moves and replays without changing
either grid. TestSharedBeltTransfer checks owner packets and restored
character and tab contents, including a previous-season withdrawal.

### Belt drops and quick transfers in v0.18.64

Keep all 33 bytes of Switch C2S 0x5E and all 24 bytes of 0x24 through
the gateway and engine. Both start with an item GUID at +1. For 0x5E
the inferred fields are owner at +5, packed u16 x/y at +9, destination
page at +13 and belt index at +14. The page 255 drop uses zero coordinates.
Pages 0, 3 and 4 require the exact free cell in the backpack, Cube or
personal stash. Only the all-ones owner sentinel or the current player
on page 4 is accepted. For shared owners see v0.18.199 above.

The drop sender calls the column builder at 0x3b9988 (75de0294), sets
0x5E at 0x3b9990 (c80b8052), writes the sentinel and zero cell at
0x3b9998–9c (08008012 e8d300f8) and the page at 0x3b99a4–a8
(ea1f8052 ea570039). For a grid move, see 0x393528 (ead303b8),
0x39353c (0a3d1033), 0x393550 (ea1304b8), 0x393574 (f4170139)
and the 33-byte send at 0x39356c (21048052) and 0x393588 (4aedfc97).

For 0x24 the belt index is at +5. See the same builder call at 0x393280
(37780394) and store at 0x39329c (e9f70039). In both commands the last
18 bytes describe three (u32 GUID, u8 old slot, u8 new slot) records.
The initial all-ones identifiers and zero positions follow 0x4713ac
(09008092), 0x4713b8 (890200f9), 0x4713c8 (890a00b9) and 0x4713cc
(9fc200f8). The column mask and row stride are visible at 0x4713c0
(17050012) and 0x47147c (39130091). The builder stores the old index,
GUID and destination at 0x4714d8 (590d00b9), 0x4714dc (480100b9) and
0x4714e4 (481900b9). Recompute the shifts from the current column before
any mutation. A stale request leaves every item in place. TestBeltQuickTransfer
covers sparse rows, replay, pickup, occupied cells, range and ownership.

In the reverse direction, preserve the full 21-byte 0x53. The source
page and packed cell are stored at 0x3c2090 (ea1301b8) and 0x3c2094
(eb5301b8), followed by the belt slot at 0x3c2098 (ed9301b8). The
word at +5 comes from a page-dependent lookup or sentinel, inferred
from 0x3c1d18 (1f110071), 0x3c1d7c (080140b9), 0x3c1d88 (08008012)
and 0x3c208c (e8d300b8). Apply the same owner check as 0x5E and require
an empty slot. Explicit swaps still use 0x25, whose sender reads the
displaced item's GUID at 0x3c1fa8 (080940b9) and stores it at
0x3c1fc0 (e8d300b8).

### Mercenary combat in v0.18.63

Hirelings use increased attack speed for weapon attacks and faster cast
rate for spells. The host scales the eight-frame base interval by
100 / (100 + effective bonus), rounding up. Equipment contributes
floor(120 × bonus / (120 + bonus)). Weapon attacks also include the
unit attack rate. These are server timing estimates. Exact animation
breakpoints for the Switch client remain unverified.

Jab schedules the second strike against the original target using the
same spacing as player multi-hit attacks. Recheck hostility, reach,
line of sight and control effects each frame. Death, replacement and
area changes clear the pending strike.

Charged Bolt casts from Iron Wolves and monsters use the same Skills.txt
calc1 count and fan geometry as player casts. Each bolt has its own GUID,
collision and allegiance. The current two-subtile spacing approximates
the spread. Iron Wolf missile hits retain the hireling GUID for direct
kill experience and the owner still receives party and quest credit.

### Multiplayer ground items in v0.18.62

A successful pickup cancels other walks targeting that pile on the same
level. Clients that saw the pile receive a type 4 RemoveObject (0x0A)
before any new ground ItemAction (0x9C, action 0) for the same GUID.
For an ordinary pickup, the picker receives action 1 instead of a removal.
Gold and scroll refills remove the pile for the picker as well. A failed
pickup leaves the pile visible and other players can still collect it.

TestSameTickRedrop covers a second player walking toward the original
drop while the first picks it up and drops it within the second player's
reach before the next tick. A new pickup command is required.

### Inventory restore in v0.18.61

Before applying LoadState (0x0D), validate the complete list against the
loaded item tables and existing client slots. Reserve grid footprints in
record order, retaining the first-fit fallback within the original page.
Discard these temporary footprints on every exit. Reserve equipment map
capacity before installing the hireling, allocating item GUIDs, applying
modifiers or emitting owned-item updates.

Reject duplicate equipment and belt positions, missing hireling owners,
unknown containers or base items and grids that cannot fit all items.
An empty reply payload signals failure. Only the eight-byte game and
connection acknowledgement permits admission. A failed join removes
the engine client without checkpointing partial gear. The gateway also
rejects records with unrepresentable names, codes or socket contents.
The character storage format and personal stash page remain unchanged.

### First multiplayer frame in v0.18.60

The 25 Hz engine records visibility as it emits each delta. A tick between
adding a client and registering its connection could therefore consume the
only copy of an inventory or unit update. Hold the engine tick gate from
AddClient through LoadState, initial room selection, character packet
construction and publication in both world maps. The gate excludes ticks
during this interval. Socket writes and client load confirmation happen
outside it. Flush queued deltas after the initial UPD burst.

Check the game ID on GameCreated and both game and connection IDs on
ClientJoined. Require a nonzero player GUID, a complete seven-byte record
per room and an exact trailing burst length. Remove the requested client
if the engine reports a malformed successful join.

A host warp may emit LevelRooms before a guest’s LoadState reply. Queue
these transitions alongside those collected during other synchronous
requests. The tick delivers the full sequence once, in arrival order,
before unit updates. This avoids applying an older transition after the
player has already returned to town. These checks cover engine replies
after admission. The opening heartbeat still lacks a verified account ID.

When a player crosses a seamless outdoor border, remove the old area's
peer units on both sides and send AssignPlayer with alignment to both
sides of the new area. Skip players still loading. Room changes, peer
positions and the associated outbound packets share the world lock so
movement cannot overtake the room it needs. Socket writers drain the
queues independently.

### Weapon damage over time in v0.18.59

[Open Wounds](https://d2runewizard.com/articles/mechanics/open-wounds)
uses stat 135 plus stat 248 scaled by attacker level in eighths. Exclude
the inactive weapon and snapshot projectile stats on launch. A successful
roll starts a 200-frame window. Accumulate damage in 1/256 HP units on
the following 199 frames. Halve the rate for flagged unique monsters and
bosses. Refreshing extends expiry while retaining the original rate,
fraction, owner and weapon hand. Poison runs independently. Both damage
sources retain the killing hand for stat 196, including the first frame
of a weaker poison hit.

[Prevent Monster Heal](https://www.theamazonbasin.com/wiki/index.php/Prevent_Monster_Heal)
uses stat 117 on damaging player weapon hits. Suppress natural regeneration
for 120,000 frames except on monster classes 704 through 709. Hirelings
can inflict wounds. Death clears both effects. The effects apply to
hostile monsters only. The server drains queued kill and level casts
after the corpse pass before releasing levels.

### Caster storms and combat rolls in v0.18.58

Thunder Storm, Armageddon and Hurricane run on separate per-character
timers at 25 frames per second. Casts snapshot rank and hard-point
synergies. Recasting replaces that skill’s timer. The effects follow
the caster across levels and expire on death or disconnect. Timers
continue in town without attacking.

| Skill | Timing and targeting |
| --- | --- |
| Thunder Storm (57) | Use perdelay for the first strike and each repeat. Cycle by unit ID among visible hostile monsters within 17 subtiles. Resolve each strike once and emit missile 166. Static Field adds 7% per hard point. Duration is 144 seconds plus 24 per additional rank. |
| Armageddon (249) | Every six frames, select a spot within eight subtiles on each axis. Skip blocked cells. Missile 577 lands there 25 frames later. Resolve physical and fire separately within four subtiles. Missile 623 burns for 37 frames. Volcano scales physical damage. Firestorm and Molten Boulder scale the fire components. |
| Hurricane (250) | Pulse every 20 frames. Apply cold damage and resisted chill to visible hostile monsters within nine subtiles of the current position. |

The Druid timers last ten seconds plus two per hard point in Fissure
or Cyclone Armor respectively. Values follow the installed skill and
missile tables with [Resurrected balance changes](https://news.blizzard.com/en-us/article/23788293/diablo-ii-resurrected-patch-2-4-ladder-now-live).
See the [Armageddon damage bands](https://d2armory.com/db/skills/armageddon)
and [Thunder Storm targeting notes](https://www.theamazonbasin.com/wiki/index.php/Thunder_Storm).
The precise retail order of equally eligible targets and rock locations
has not been verified. Type 3 missile creation remains server-side.
Client visuals and audio need separate comparison.

Physical missiles, ground fire, fire trails and exploding monsters now
sample the inclusive damage interval. The low-word random selector takes
a count, so using the maximum directly could exceed the table ceiling.
This change leaves the item generator untouched. No new settings or save
format changes are required.

### Duplicate dials during loading in v0.18.57

After a complete opening heartbeat claims a seat, the gateway holds the
next GameJoin response until both of these events occur in either order.

- The writer completes the entire initial load buffer for this connection.
- The reader receives a subsequent complete 0x6D heartbeat or a 0x6B load report.

The writer tracks the exact slice queued by the engine or town fallback.
The unsolicited pong, optional logon, opening heartbeat and a partial
write cannot release the queue. A duplicate accepted before the next
response cannot claim that seat even if its heartbeat arrives later.

The loading hold lasts at most 30 seconds from the claim. If either side
is still incomplete then, the server closes that connection so normal
disconnect cleanup can save and release the character and seat. Partial
packets and unrelated activity cannot reset this deadline. Once both
conditions are met, the gameplay idle window applies (see v0.18.219).

An interrupted load or failed seat recheck preserves the unused portion of the original
30-second dial window. A queued RPC still waits at most eight seconds.
Late callbacks from a previous connection cannot release another load.

This supersedes immediate promotion on the first heartbeat in earlier
versions. A heartbeat alone cannot identify a fresh dial after promotion
or expiry. The load checks establish connection progress only.

### Ladder rollover and club rankings in v0.18.56

Only characters in the configured season retain runtime flag 0x40. Legacy
unversioned characters belong to season 1. Roster data, game reservations,
joins and the engine recipe check share the same rule. Saved flags and
season numbers survive rollover.

GetLeaderboardIds retains Expansion IDs 1–8 and adds Hardcore Expansion,
Classic and Hardcore Classic. Each mode has an overall board and a board
for each eligible class. BGS methods 14 and 15 prefer decimal character IDs
and accept unique names for legacy clients. Rank field 5 stores creation
time in milliseconds when known. Payload field 5 requires a known NSA ID.
Older characters missing XP use their level threshold from Experience.txt
when the table is available.

Method 16 checks the gateway subject against the selected membership
source before returning any club ranks. See [club rankings](deploy.md#club-rankings)
for provisioning and source priority.

### Pickup and checkpoint ordering in v0.18.55

The gateway assigns positive 31-bit engine connection IDs across
world lifetimes. If the last player leaves while another seat is being
claimed, rebuilding the world with the same game ID no longer reuses
connection 1. TestRebuiltWorldRejectsLateEvents checks that an old Act
clear cannot reach the replacement player. This only identifies sessions
after admission. The opening heartbeat still lacks a verified account ID.

### Manual equipment exchanges in v0.18.267

Manual hero swaps, two-handed exchanges (0x1E) and hireling moves
(0x51) can use the existing private held record when no cell fits the
displaced gear. Reserve it after removing the incoming item and before
committing the move. Keep the opposite cell mandatory for 0x1E.
Quick moves still require every requested destination. PONG stays at 7.

TestHeroFullBagSwap covers a larger displaced weapon. TestSharedGearHands
checks a shield that fits with no room for the axe and rollback when the
shield cannot fit. TestHirelingFullBagCursor checks removal, replacement,
stale IDs, replay, reload and dropping the recovered item. Client display
for these cases remains unverified.

### Held loot in v0.18.266

Deploy the gateway and engine together with PONG version 7. A cursor
pickup that cannot reserve a backpack cell uses one private item record
with container 254, zero body location and zero coordinates. The record
uses the existing item format, including seed, wear and socket contents.
Never split it into a shared tab. Older binaries cannot restore a character
with this record. Before rolling back, have affected players place or
drop the held item and save.

The live cursor uses the item GUID. Reject duplicate hand records and
stale grid drops. A failed placement keeps the item held. A successful
move or drop removes its private record. Reload and area changes replay
0x9C action 1 with destination 4. A held item has no original cell to
restore on death. It remains held through the return to town. Ordinary
grid selections still return to their reserved cells. Automatic pickup
does not use this extra slot.

TestFullBagHeldLoot covers a two-player pickup, failed placement, private
checkpoint, reload and drop. TestHeldLootTravel checks the area replay,
a stale drop and subsequent placement. TestHeldLootDeathReturn verifies
replay after death. TestHeldLootEquip and TestVendorUnplacedSale cover
replacing worn gear and selling the held item. Client rendering is unverified.

### Ground selection and pickup in v0.18.265

Deploy the gateway and engine together. PONG version 6 prevents
an older engine from treating a ground coordinate as an item ID.

Switch 1.0.35.0 constructs a 17-byte 0x16 at 0x4b7af8 (cb028052)
and 0x4b7afc (eb230039). The stores at 0x4b7b00 (f39300b8),
0x4b7b08 (e8d300b8), 0x4b7b0c (e91301b8) and 0x4b7b10 (ea5301b8)
write the GUID, X, Y and mode as four little-endian words. The length
is 17 at 0x4b7b14 (21028052). A GUID of 4 used to make the gateway
interpret X as the ID. Keep all 17 bytes through the hosted command.

The matching handler loads all four words at 0x6d5978–0x6d5984
(541040b8 495040b8 489040b8 56d040b8). Both coordinate comparisons
at 0x6d5a40 (bf01096b) and 0x6d5a68 (3f01086b) precede the distance
call at 0x6d5a78 (76c5fb97). The comparisons at 0x6d5a7c (1fc80071)
and 0x6d5a84 (1f100071) use 50 and 4. Use the existing unit distance
function with player size 2 and item size 1. The size table at
0x1dae63c (3500371e3c34) selects 0x5c834c (20008052) for type 4.
Recheck the selected coordinates on every walk retry.

Mode interpretation is inferred. The handler passes a boolean at
0x6d5b40–0x6d5b44 (df020071 e2079f1a). The zero branch at 0x647054
(da020036) and 0x6470ac (f9390036) keeps destination 4 from
0x647040 (880080d2) through the transfer at 0x6477fc (05020094).
Use cursor placement for zero and automatic placement otherwise.
When possible, held items reserve backpack cells and bypass automatic
tome and belt storage. Before v0.18.266 a failed reservation left the pile in place.
TestPositionedPickup and TestGroundCursorReservation cover re-drops,
range, delayed completion, cursor conflicts and subsequent release.
Switch rendering of these paths still needs verification.

Controller pickup (0x43 or 0x13 targeting type 4) retains the 13-byte
PickUpItem command and its existing distance tolerance. A request
outside the pickup radius can start a walk. Its
initial checkpoint still describes the inventory before arrival. In
v0.18.92 a direct selection in reach and in sight clears both the
previous pickup target and its path before inventory processing. The
armed movement timer checks for a path before stepping. Ordinary
movement with no pending pickup is unaffected. Only starting a walk
from a direct request sets the deadline. The allowance is the greater of
125 frames and the time to walk 51 axial subtiles at the initial speed,
rounded up. A stale GUID or an automatic retry cannot extend it.

Queued player movement advances one path cell at a time. At 25 Hz the
first step starts immediately. Each axial or diagonal step costs 1768 or
2500 units respectively. Each frame pays 100 times the CharStats walk
or run velocity plus walk velocity times the combined velocity bonus
and chill percentage (clamped to −75 through 200), with a floor of 150.
Only consecutive steps at the same rate carry fractional credit.
Replacing the destination preserves time owed for the previous step.
Stamina and running defense account for the final step even after its
target clears. Outside town an exhausted runner walks on the next queued
step. Direct controller positions still use terrain validation
and their existing timing.

A successful
walk pickup or Telekinesis pickup now sets a per-client completion flag when
the engine removes the ground pile. The next hosted tick emits internal
event 7 once for that client, including gold and scrolls merged into a tome.
The gateway checkpoints inventory, hireling and stats together. Failed,
cancelled and repeated attempts do not emit completion.

A per-player mutex covers the engine read through the roster write for
checkpoints, stat and skill changes, progression events and disconnect.
The final checkpoint retires the session so an event already holding the
old player reference cannot overwrite the save. TestWalkPickupCheckpoint
reloads the roster before logout and checks a stale event after retirement.
TestCharactersPostgresRestart checks the row version on another account
and rejects checkpoints with a deleted ID or mismatched owner.

### Movement and crowded updates in v0.18.54

Dispatch by unit type in the order missile (3), player (0), monster (1),
object (2), item (4). The old numeric list exchanged object and missile
IDs. Each active player path owns one immediate timer. Replacing a
destination during a frame reuses the timer. Arrival, a blocked path,
death or cancellation retires it. Stick input cancels queued movement
in the host. A successful teleport or leap clears the previous path
and pending pickup. A failed cast preserves movement.

Homing checks use five flight updates per projectile. Staggered shots
no longer all turn on the same global frame. The interval remains a
simulation estimate. The flight pass still advances each live projectile
once per frame and admits impact children on the following pass.

A single visibility update can generate several ordered 0x90 IPC frames
for the same connection. Before a record would exceed the 64 KiB buffer,
flush complete packets and resume at offset zero. This also protects
the 22-byte 0x67 walk records from silent loss after the viewer's position
cache advances. The stress case sends 2,988 distinct monster walks and
checks both batch boundaries, uniqueness and the next idle update.

### Quest items and travel in v0.18.53

The engine handles these objectives per character and difficulty. It applies
inventory changes and the completion bit together during the command, then
reports completion once through event 5 on the next hosted tick. Object
creation reconstructs the player's state when the area streams back in.

- [Act II](https://classic.battle.net/diablo2exp/quests/act2.shtml) object
  152 in the seeded boss tomb consumes the assembled staff (hst) from the
  backpack or active hands. Travel to 73 requires quest 10 or a previous
  Duriel clear (14).
- [Act III](https://classic.battle.net/diablo2exp/quests/act3.shtml) object
  404 in 83 consumes equipped qf2 for quest 18. Council credit (stage mask
  8) lets the Orb replace a missing qf1. Travel to 100–102 requires quest
  18 or an existing Mephisto clear (22).
- [Act IV](https://classic.battle.net/diablo2exp/quests/act4.shtml) quest
  27 records Hephasto (mask 1, hfh) and Mephisto (mask 2, mss). Object 376
  in 107 retries missed grants, consumes the carried stone and persists
  placement (mask 4). A subsequent interaction consumes the equipped hammer
  for one rune and [four gems](https://d2runewizard.com/quests/hell%27s-forge),
  including possible skulls. Cain in Act IV can replace an unplaced stone.
  Recovery checks the backpack, Cube, stash and equipped slots.

The Orb and forge accept both interact and entity attacks targeting object
type 2. Weapon checks use active hand slots 4 and 5. Campaign tests exercise
three map seeds, including failed attempts and repeated interactions.

### Item valuation in v0.18.52

The following interpretation uses the Switch update’s merchant routine
and the current item tables. Quotes are calculated server-side. The sale
request cannot supply a price. The item save and packet layouts are unchanged.

- The quality dispatch at 0x57373c (`a0011fd6`) uses the halfword table at
  0x1dabe7a (`940005020000c700f2000700a10007000000`). Low quality subtracts
  half the base (0x57399c `f807884b`). Unique and set branches load factors
  at 0x573a08 (`088140b9`) and 0x573b4c (`083d40b9`). Treat them as fixed
  point. The unique path adds the flat amount to the scaled component
  (0x574a94 `8929890b`) and accumulates it (0x574ab8 `3801180b`).
  Divide the accumulated premium by quantity before adding it to the base
  (0x573f54 `080fdb1a`, 0x573f5c `2801080b`).
- Superior, magic, rare, crafted and tempered items use the stat helper
  at 0x5727e0 (call at 0x573f4c `25faff97`). It subtracts base values
  and shifts to whole units (0x5728d0 `e802006b`, 0x572924 `0829cc1a`).
  Roll intrinsic modifiers once from the item seed, excluding base defense,
  durability and conditional set tiers. For ordinary stats add the flat
  ItemStatCost amount once per stat and layer plus the scaled product of
  base cost, units and multiplier (0x572bb0 `4a0d40b9`, 0x572be0 `291140b9`,
  0x572bf0 `8a298a0b`). At a subtotal of 65536 shift before multiplying
  (0x572cb4 `6b7d0a53`, 0x572cbc `6b350a1b`).
- Encode 1 uses the skill ID directly. Encode 2 and 3 split the layer
  into rank and skill ID (0x572958 `0801090a`, 0x57295c `2925cb1a`).
  Skills.txt supplies the factors. Divide by 4096 for resale and 1024
  for purchase and repair (0x572ac0 `6a318a0b`, 0x572ad8 `6829880b`).
  Recharging remains separate. StaffMods use an additional rank weight
  of 2 × rank − 1 (0x574f9c `107a1f53`, 0x574fa0 `10060051`).
  The precise class gate and client display agreement need comparison.

TestVendorModifiers submits each sale twice and checks the final balance.
For the same 1800-gold ring, damage reduction of one or two gives Akara
payouts of 1169 or 1345 respectively.

### Triggered item skills in v0.18.51

Read Properties.txt function 11 as a percentage with the skill ID in the
upper layer bits and rank in the low six bits. Build the trigger list from
active equipment, unlocked set lists, socket contents and eligible charms.
Keep hireling triggers separate. Combine chances with identical event,
skill and rank after filtering by attacking hand, capped at 100 percent.
See [Chance to Cast](https://www.theamazonbasin.com/wiki/index.php/Chance_to_Cast).

| Stat | Event | Server condition |
| --- | --- | --- |
| 195 | [On Attack](https://www.theamazonbasin.com/wiki/index.php/On_Attack) | Melee attempt before hit and block checks |
| 196 | [Kill](https://www.theamazonbasin.com/wiki/index.php/When_You_Kill_an_Enemy) | First corpse pass following lethal weapon, wound or poison damage |
| 197 | Death | First dead frame before removing equipment |
| 198 | Strike | Unblocked weapon hit, including projectile impact |
| 199 | Level | Each awarded player level |
| 201 | Struck | Incoming unblocked weapon or monster attack |

[Multiple Shot and Whirlwind](https://diablo2.diablowiki.net/Item_Skill_Bonuses)
filter offensive triggers. Roll against the active gear at impact and
retain the projectile’s launching hand. Dispatch after missile and unit
iteration, with the rolled rank and no mana, charge or manual cooldown
changes. [Torch Firestorm](https://theamazonbasin.com/wiki/index.php/Firestorm_%28Diablo%29)
uses skill 197 and the diabwallmaker and diabwall missile rows for a
moving trail of physical and fire damage. Exact trail spread, simultaneous
cast ordering and client visuals remain unverified.

### Carried charms in v0.18.50

Apply [charm bonuses](https://classic.battle.net/diablo2exp/items/charms.shtml)
only to eligible cm1, cm2 and cm3 items on the backpack grid. The cursor
reserves cells but suspends the effect. Recalculate on ownership changes,
moves, level changes and load. Subtract the cached contribution before
saving base attributes. Keep legacy duplicates in saves and count one.
Check the backpack, Cube and personal stash before accepting another
copy of a [unique charm](https://classic.battle.net/diablo2exp/items/normal/ucharms.shtml).

Resolve charged skills by source GUID at both selection and cast. A
backpack charge update uses 0x9d action 4 on page 1. For monster drops,
pass stat 80 to the quality roll and scale gold by stat 79. Pets use the
owner’s bonuses and mercenaries add their own. Find Item uses the caster.
Apply stat 85 to each player’s share of kill experience after the party
split. The Summit quest award remains fixed.

### Set items in v0.18.49

Save records retain the original one-based SetItems.txt and UniqueItems.txt
row numbers. The 12-bit IDs in identified item packets use zero-based rows
with the Expansion separator omitted. Set records carry a five-bit mask
followed by the main stat list and the populated conditional lists in bit
order. Each list has a 9-bit 511 terminator and independent elemental
damage groups. Base defense is separate from flat defense bonuses.
Health, mana and stamina modifiers use eight fractional bits on the wire.

Count distinct equipped SetItems rows separately for each wearer. The
inactive hands, stored items and unrecovered gear supply no bonuses.
Partial list N requires N + 1 distinct pieces. For add func 1 the list
instead identifies a companion in table order, skipping the current piece.
[Civerb’s Ward](https://classic.battle.net/diablo2exp/items/sets/sets2.shtml)
gains mana with the Icon and poison resistance with the Cudgel.

Sets.txt PCode tiers accumulate once per set and FCode entries require
every distinct member. The server uses a stable seed from the set row
for variable set-wide rolls. The exact client seed is unverified.
Individual item rolls keep their saved seeds. Rebuild derived stats and
skill levels on equipment changes and remove them before writing character
attributes. States 175 and 176 follow completion via 0xA7 and 0xA9.
TestSetEquipment checks Trang-Oul’s skill thresholds, state changes,
controller removal and rejoining. Packet checks do not verify rendering.

### Skill bonuses from active gear in v0.18.48

Equipment can supply either a native skill (stat 107) or a skill usable
by other classes (97). The latter contributes at most three ranks to its
native class across all items. A specific native bonus can also improve
the same skill granted to another class. Stats 83, 188, 126 and 127
increase class, tree, fire and all skill levels respectively. These
bonuses alone cannot unlock an untrained skill. Skills.txt supplies the
class and element. SkillDesc.txt supplies the one-based SkillPage, mapped
to layer class × 8 + page − 1. Named skill parameters in Runes.txt and
UniqueItems.txt resolve through Skills.txt before rolling the stat.

The engine rebuilds the skill bonuses from active slots on load, gear
changes, socket insertion, death and recovery. C2S 0x3C uses the ordinary
skill source for these casts. Equipment ranks affect mana, mastery,
passives and cast level. Skill allocation, prerequisites and elemental
damage synergies use invested points. A charged cast uses its fixed item
rank. No additional ranks enter the stored character skill allocation.

See [basic skill rules](https://classic.battle.net/diablo2exp/skills/basics.shtml)
and [oskill stacking](https://theamazonbasin.com/wiki/index.php/Oskill).
TestEquipmentSkills exercises Teleport from Enigma and Warpspear, class
and tree restrictions, training and the controller unequip path.

### Item skill charges in v0.18.47

C2S 0x3C and S2C 0x23 carry the source item GUID in the final four
bytes. Selection and casting both require a matching active body slot
and a positive stat 204 balance. The layer holds skill ID × 64 + rank.
The low byte holds remaining uses and the next byte holds capacity.
A cast uses the item's rank for the duration of dispatch and spends one
charge at the mana payment point. Teleport waits for a valid landing.
The owner receives a 0x9D equipment update. Select the item skill again
after joining a new session because runtime GUIDs change.

Record bytes 263–270 count uses of up to eight stat 204 entries in roll
order, including runewords. Missing JSON charge_uses defaults to zero.
Byte 49 bit 4 selects full capacity as the starting balance instead of the
seeded roll. A Cube recharge or paid smith recharge sets it and clears
the counters. Ordinary durability repairs in the Cube leave them intact.

The Switch repair path requests stat 204 at 0x5747f4 (`81198052`).
The skill row reads at 0x5748d4 (`43288479`), 0x5748d8 (`42dc42b9`)
and 0x574874 (`52e242b9`) correspond to reqlevel, cost mult and cost add.
Scale 10000 × (rank + 2 × (1 + floor(reqlevel / 6))) by cost mult
using the merchant fixed-point rule, then add cost add. Multiply by missing
charges and divide by capacity at 0x574880 (`300ed01a`). The sum joins
the repair subtotal at 0x574918 (`3a01080b`) before reduced prices.
TestItemCharges covers both hands, a rejoin, invalid and depleted sources,
a failed landing and charge-only repairs on unworn gear.

### Gambling offers and prices in v0.18.46

The gambling menu (0x38 action 2) now emits fourteen unidentified 0x9C
offers. The first two are a ring and an amulet. The remaining twelve
draw from Gamble.txt, subject to item level, edition and available
space. This follows the [D2R gambling window description](https://www.wowhead.com/diablo-2/guide/diablo-2-gambling-gold-finding-explained)
and [Arreat Summit item level range](https://classic.battle.net/Diablo2exp/basics/gambling.shtml).
The server assigns item level at offer creation, clamps it to 5–99
and keeps it through the purchase. The replacement uses the same base
and cell with a fresh GUID and eligible level. The owned 0x9D item
reveals the quality and affixes. Ordinary shop items remain identified.

The following interpretation of the Switch update uses the nonzero
item version branch (0x573000 `08814079`, 0x573008 `e80d0034`).
The jewelry comparisons at 0x573368 (`2cac8d52`) and 0x573374
(`4c2e8d52`) lead to the fixed gamble cost at 0x57338c (`1bdd40b9`).
For equipment the client loads the tier codes, stack bounds, cost and
base level at 0x5733d0 (`4c2d5129`), 0x5733dc (`0da95d29`),
0x5733ec (`09e940b9`) and 0x5733f0 (`08354439`).

- Weight exceptional and elite costs in ten-thousandths using
  max(0, 1 + (character level − tier level) × rate). The price rates
  are 50 and 25 (0x573ccc `4f068052`, 0x573c60 `2f038052`).
  Use the base cost times the average stack size, at least one, for
  the remaining weight. Truncate the weighted average (0x573ce8
  `497d091b`, 0x573d08 `292d0a1b`, 0x573d24 `29318a0b`).
- With L = max(5, character level) and Q = base level, add
  ((L − Q/2 + max(45, Q)) × 250 − 11250) / 3. See 0x573d2c
  (`0ac38a1a`), 0x573d38 (`4805484b`), 0x573d44 (`08310b1b`)
  and 0x573d60 (`2801080b`).
- Multiply by 20 + (2L + 1) / 3 and divide by 15, with integer
  truncation at each division (0x573d68 `49791f33`, 0x573d7c
  `29510011`, 0x573d80 `087d091b`, 0x573d9c `3b7d480b`).
  Apply the player discount last (0x573dd4 `7b03084b`).

TestGambleOffers checks the translated offers, purchase and renewal for
hard leather armor at levels 1 and 90. Tier selection still uses the
separate DifficultyLevels.txt odds. Exact random selection order and
the in-game price display have not been compared on the update client.

### Merchant prices in v0.18.45

The Switch update repair caller sets mode 3 at 0x57841c (`65008052`)
and calls 0x572ec0 at 0x578420 (`a8eaff97`). The following interpretation
combines that routine with the tables in the current data pack.

- Quantity has a floor of one (0x572fa8 `c1088052`, 0x572fbc `1bc49f1a`).
  Quivers multiply cost by quantity and divide by 1024 before merchant
  rates (0x5732e0 `e87e081b`, 0x5732f0 `087d0a13`). Books add the charge
  count times Books.CostPerCharge. The loader maps that field to +0x14
  (0x4f6ae8 `08f12091`, 0x4f6af0 `88028052`). The price calculation
  loads it at 0x5734e0 (`081540b9`) and adds the product at 0x5734e8
  (`0829091b`). Ordinary stacks multiply after merchant rates
  (0x574764 `687f091b`, 0x5747c8 `187f1b1b`).
- Armor scales base cost by rolled defense divided by maximum base
  defense (0x573508 `e1038052`, 0x573530 `297d001b`, 0x573534 `280dc81a`).
  Each socket filler adds half its base cost (0x574094 `ade940b9`,
  0x5740a0 `ad7d0113`). Ethereal and class-specific items each divide
  resale by four (0x574148 `087d0213`, 0x57416c `087d0213`).
- Repair scales by lost durability before the NPC rate (0x574324
  `13001b6b`, 0x574364 `087d131b`, 0x574368 `080ddc1a`). The three
  NPC rates use offsets 4, 8 and 12 (0x5743ec `680640b9`, 0x57443c
  `680a40b9`, 0x57445c `690e40b9`). At 65536 and above the shift
  precedes multiplication (0x5743f8 `297d0a53`). Repairable throwing
  stacks deduct the refill cost from full-stack resale (0x5747bc
  `2803174b`, 0x5747c0 `487f081b`, 0x574a20 `1827191b`). Stat 253
  skips the missing-quantity charge (0x5747a4 `a11f8052`, 0x5747b8
  `20130035`). Apply the difficulty payout cap and 99 percent discount
  limit separately (0x574928 `084140b9`, 0x572fd0 `1f8c0171`).
  Repair All sums individual quotes before debiting either balance.

TestVendorResale checks duplicate sales and TestVendorRepairTotal checks
a combined repair at exact payment and one gold short. Special affix and
charged-skill valuations, gambling prices and client display agreement
still need comparison. No storage or packet formats changed.

### Cancelled game connections in v0.18.44

A delivered GameJoin response authorizes one dial for 30 seconds. When
a reservation is withdrawn before the first complete heartbeat, the shared
listener keeps the rest of that window clear. This covers replacement,
disconnect, cancellation, roster changes and game closure. The pending
record is removed immediately. Only the original deadline remains.
A new request receives an empty response if its eight-second wait cannot
reach that deadline. Otherwise it can wait off the reader for promotion.

Cancellation during a WebSocket write waits for the writer's byte count.
A full frame can reach the client even when Write also reports an error.
A short write, an unpublished cancellation or a consumed dial frees the
listener immediately. TestDelayedDialAfterPublishedCancel checks a dial
27 seconds into the original window and promotion at second 30.

This applies across games on the same listener. A late connection after
the window, a duplicate following a successful dial or a process restart
still cannot be identified from 0x6D alone. No protocol fields, ports or
storage formats changed.

### Join reply delivery in v0.18.40

GameJoin stays provisional while its WebSocket response is queued or
partly written. The gateway gives the queue head eight seconds to reach
the writer and bounds each write to eight seconds. Only a complete local
write starts the 30-second connection window. This does not confirm
receipt by the client. A socket accepted earlier cannot claim the seat.
Cancellation before dispatch produces an empty response for the original
token. Cancellation during a write cannot recall bytes already sent, but
a late completion cannot activate a replacement. A failed write releases
the seat. The gateway holds no reservation lock during network I/O.

In the Switch update, the 0x6D senders store the opcode at 0x2c1198
(`ea430039`) and 0x2c1db0 (`eaa30139`). Stores at 0x2c1190
(`e81301b8`) and 0x2c1da8 (`e89306b8`) put a word at +1. Both paths
shift a counter right by one (`297d0153` at 0x2c11a0 and 0x2c1db8)
before storing at +5. The +9 stores are at 0x2c119c (`f79301b8`)
and 0x2c1db4 (`f41307b8`). The optional 0x68 path writes one byte at
+1 (0x2cdb8c, `e8070039`) and clears +4 through +11 (0x2cdba8,
`ff4300f8`). These observations do not establish a GameJoin ticket
in a heartbeat. A delayed new dial after publication remains ambiguous.

### Game admission and process recovery in v0.17.2

The lobby advertises one reservation at a time across the shared game
listener. A pending RPC waits up to eight seconds for its turn, with the
30-second connection window starting on admission. The gateway rechecks the
game record and capacity at admission and atomically claims the seat on
the first complete heartbeat. A socket accepted before that reservation
cannot take it. Account erasure, retries, expiry and cancellation release
waiting requests. The heartbeat still cannot authenticate a newly opened
socket or distinguish a delayed new dial from the expected player.

An account and character ID pair can have only one active game connection.
Its lock covers loading, play and final save. Deletion and expansion
conversion refuse an active character. The engine lifetime is tied to
each connected client. Pipe reads and writes have a 15-second deadline
per command. A failed process closes its own connections, and the next
game creation can start a fresh process. This recovers the last successful
checkpoint. It does not reconstruct the lost world or unsaved changes.

### Game admission in v0.17.1

The server sends AF 00 and the initial 0x8F immediately. It waits for a
complete 13-byte 0x6D heartbeat, optionally preceded by the 0x68 (size corrected in v0.18.9)
logon, before taking a pending GameJoin and creating a world. The buffered
packets then follow the ordinary command path. Missing or expired reservations
close the connection. A retry by the same subject and character replaces the
previous reservation. Different characters still use FIFO order. Heartbeats
do not identify the account, so overlapping joins arriving out of order
cannot be disambiguated by this check.

### Portal and loot handling in v0.17.0

Join bit 6 marks expansion characters. Wirt's body in level 38 supplies
the leg. The cow recipe requires town 1 and completion of slot 26 for
Classic or 40 for expansion. Expansion characters in Hell town 109 can
open levels 133–135 once each with keys, then level 136 with organs.
The engine allocates both class 60 endpoints before consuming inputs.
Both levels stay resident until the game ends. TestTransmute follows
the 0x51 object announcements and 0x13 interactions in both directions.

Monster rolls use MonStats TreasureClass1 or TreasureClass3 for flagged
unique encounters, with the difficulty suffix and a Countess override.
An empty roll leaves no loot. The Cube combat test exercises all three
key sources and organ bosses. In 136 the last death among classes 704,
705 and 709 awards one unique cm2 per game.

### Cube commands

Recipe handling arrived in v0.16.0. C2S 0x1D and 0x57 normalize to a 13-byte hosted command
carrying the incoming GUID, equipped GUID and slot as little-endian u32s.
The host checks that the slot contains that GUID before dispatch.

### Level entry in v0.14.3

If the original entry has no free subtile within eight tiles, the engine
checks generated room centers for a walkable entry before placing missing
quest objectives. TestHellforgePlacement covers seed 3689921436, where
the Act IV graph placed the entry 140 subtiles west of the level origin.

### Combat in v0.14.2

Poison stores its source. See v0.18.34 for the current rate comparison and timing.
Only damaging frames update the last attacker. Static Field credits each
affected target separately. Summoned casters use their owner's faction for
area spells and radial missiles. With BATTLENET_D2_DATA_DIR set to an
absolute path containing the runtime tables and blobs, run
`zig build test-combat` from the engine directory for the focused Zig tests.

### Hosted gameplay in v0.14.0

- C2S 0x23 places a belt item, 0x24 removes it, 0x25 swaps it and 0x53
  handles controller placement or swap. The client sends the item GUID at
  +1. The occupied-slot commands include the previous GUID at +5. The final
  word in the placement commands is the slot. The engine validates the
  previous occupant and uses Armor.txt and Belts.txt for capacity. The
  sender stores are visible at 0x3c1f84 (`ea230039 e99300b8`), 0x3c1fb4
  (`8a0240b9 eb230039`) and before 0x3c209c (`ea1301b8 eb5301b8 ed9301b8`).
  The removal helper loads the slot at 0x4713a0 (`081140b9 882600b9`)
  and stores the GUID at 0x4713d4 (`8a2a00b9`).
- Internal item container 2 stores the belt index in X. Record bytes 27–48
  hold eleven little-endian IDs for six rare affixes, two names, automagic,
  superior and low-quality rows. Legacy JSON defaults these to zero. Missing
  historical affixes cannot be reconstructed.
- Magic and rare merchandise rolls get up to 32 attempts when the result
  drops below magic quality. A failed quest ring roll leaves the quest open.
- The server grants rings for Cain and the Gidbinn, three rescue runes and
  forge drops. Quest completions and inventory use one character save.
  Baal waves use SuperUniques.txt group sizes. Vendor equipment uses NPC
  stock columns and item-level limits. Affix rows affect selling and repair.
  Gambling uses DifficultyLevels.txt thresholds and item quality fallback.
  Vendor stock counts, item upgrades and prices still need comparison with
  retail. Imbuing, socketing and personalization are separate interactions.
- Learned passive stats are applied on join and rank changes and excluded
  from base saves. Prayer heals on a 50-frame pulse. Holy Bolt and Enchant
  accept party targets. Find Potion and Find Item use skills 131 and 142.
- The host compresses unused collision grids into runs until a level has a
  borrower. Active grids remain addressable for pathfinding.
- The Switch references the Rain column at 0x503604 (`4a052991`) and rain
  overlay assets at 0x2cbc68 (`215c1191`). These references establish client
  resources only. The server sends area IDs with rooms and the lighting
  cycle separately. Precipitation timing has no confirmed server command.

### Switch gameplay changes in v0.12.0

- C2S 0x13 and 0x43 reach interaction or pickup dispatch. C2S 0x19 moves
  a carried item to the cursor while reserving its original cells for reconnect.
  Swaps (0x1D and 0x57) require a carried item and the current equipped GUID.
- A zero-life Hardcore character retains the roster entry with the death bit
  set. Revival and re-entry are disabled. Normal characters can still revive.
- Character records retain legacy quest and waypoint fields for Normal.
  Nightmare and Hell have independent quest masks, waypoints and current acts.
  The previous shared format has no difficulty history to reconstruct.
- Nearby living party members can receive allied auras. Temporary bonuses are
  removed from saved base stats. Ground spells retain their caster and ranks.
  Quest tracking includes Nihlathak and all three Ancients in one encounter.
- Leaderboard method 16 takes the board ID, club ID and continuation in fields
  1–3. The response carries up to 100 ranks in field 1 and a continuation in
  field 2. Positions remain relative to the global board.
- Idle monsters wake near players after movement and warps.

### Hosted gameplay in v0.13.0

- Switch v1.0.34.0 handles 0x53 at 0x2e9470. The earlier reference to
  0x2e95e0 used the adjacent dispatch entry. The 10-byte message carries
  little-endian phase and angle at +1 and +5 and a flag at +9. The engine
  uses the six phase boundaries from 0x1dab370 and the alternate table at
  0x1dab3b8 during Tainted Sun. The 1,500-frame cadence and eclipse timing
  are approximations. No separate precipitation command has been confirmed.
- The join flags after the name encode starter items in bit 0, Hardcore
  in bit 1, presence of the 48-byte stage vector in bit 2 and the count of
  rescued Anya rewards in bits 3–4. The 96 quest bytes precede the stage
  vector. Skill triples follow it. Event 6 reports the slot and accumulated
  stage bits. Existing saves start with empty stages and retain completions.
- Cain uses the tree, Akara, five stones, the gibbet and Akara again. The
  staff holder uses the Act II placement roll. Diablo appears after five
  distinct seals and three seal boss kills. Clearing the throne opens the
  Worldstone Chamber. Missing
  presets use fallback placement near the entrance. Quest items use stage
  flags. Some item rewards, dialogue, minion packs and skill effects still
  differ from retail.
- Regular characters retain ownership of gear while a corpse is active.
  Equipment bonuses return within four subtiles and line of sight or on
  rejoin. Up to 16 sites can hold refunds. One holds equipment.
  Hardcore cannot revive.
- NPC multipliers use units of 1/1024. Base cost and durability determine
  durability repairs. Recharging adds a separate cost. Gambling uses 14
  unidentified offers. Full equipment
  stock, quality odds and affix-dependent prices remain approximate.
- Distant monsters release their AI timers. Empty levels retain player drops,
  corpses and portals. Generated gold expires after ten minutes and rolled
  loot after thirty. The final level leaving an act releases its map cache.
  Collision memory within an active act is still shared.
- TestCampaignStages exercises generated maps with a synthetic character,
  including repeated turn-in and seal activation. TestCastCostsAndLight,
  TestRecoverGear, TestQuestVendorDiscount and TestEclipseAndDifficulty
  cover hosted state and packet output. These tests do not check rendering
  or audio playback.
