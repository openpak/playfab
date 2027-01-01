# Protocol: playfab

The service runs separately from both nx-baas and NPLN. nx-baas terminates the
existing console TLS and forwards `94845.playfabapi.com`, `20ca2.playfabapi.com`,
`d36d.playfabapi.com`, and `db8c6.playfabapi.com` when `NX_PLAYFAB_URL` is
configured. Unsupported PlayFab titles retain their 503 response. Nintendo
credential verification remains in nx-baas.

| API | Behavior |
| --- | --- |
| `POST /Client/LoginWithNintendoServiceAccount` | Proves `IdentityToken` (or older `Token`) through nx-baas, checks the verified application, creates/loads the local title player, records `NintendoSwitchAccount` link, returns a session ticket and title-player entity token, and populates `InfoResultPayload.UserInventory` / `UserVirtualCurrency` inline from Rewards when requested for `PLAYFAB_REWARDS_TITLES` (failing open if Rewards is unreachable) |
| `POST /Client/LoginWithXbox`, `POST /Client/LinkXboxAccount`, `POST /Client/UnlinkXboxAccount` | Verifies `XBL3.0` XSTS tokens through `XBL_INTERNAL_URL` (`/internal/v1/xsts/verify`) and links/unlinks `XboxLive` XUIDs in `playfab_platform_links` |
| `POST /Client/GetPlayerProfile`, `POST /Client/UpdateUserTitleDisplayName` | Returns local player profile with `LinkedAccounts` (`NintendoSwitchAccount`, `XboxLive`); caches title display name in memory without persisting player identity columns in SQL |
| `POST /Client/GetPlayerCombinedInfo`, `POST /Client/GetAccountInfo` | Returns local `AccountInfo` (with linked platform blocks), optional `PlayerProfile`, `TitleData`, `UserData`, `PlayerStatistics`, and inline Rewards `UserInventory`/`UserVirtualCurrency` (failing open if Rewards is unreachable) |
| `POST /Client/GetPlayerStatistics`, `POST /Client/UpdatePlayerStatistics` | Per-title player statistics persisted under internal `stat:` keys in `playfab_user_data` (filtered out of unfiltered `GetUserData`, removed by account erasure) |
| `POST /Client/GetTime`, `POST /Client/WriteTitleEvent` | Returns UTC server time (`YYYY-MM-DDTHH:MM:SS.000Z`) and accepts client title telemetry events (`EventId`) without logging payloads |
| `POST /Client/ConsumeItem`, `POST /Client/PayForPurchase` | Acknowledges consumable item consumption (`RemainingUses: 0`); rejects real-money IAP orders (`400 PurchaseDoesNotExist`, code `1054`) rather than fabricating purchases |
| `POST /Client/RegisterPlayFabUser`, `POST /Client/LoginWithEmailAddress`, `POST /Client/LoginWithPlayFab`, `POST /Client/AddUsernamePassword`, `POST /Client/SendAccountRecoveryEmail` | Intentionally disabled (`503 ServiceUnavailable`, after `TitleId`/session validation, never logging payloads): OpenPak uses `openpak/account` + `nx-baas` Nintendo Service Account identity and does not store email/password credentials in `playfabd` |
| `POST /Client/GetTitleData`, `POST /Client/GetUserReadOnlyData`, `POST /Client/GetUserData`, `POST /Client/UpdateUserData` | Title data defaults (empty unless title-specific like DOOM `CuratedCollectionID`), empty read-only data, and per-account `playfab_user_data` key/value storage |
| `POST /Client/GetPlayFabIDsFromNintendoServiceAccountIds`, `POST /Client/GetPlayFabIDsFromXboxLiveIDs`, `POST /Client/GetFriendsList`, `POST /Client/AddFriend`, `POST /Client/RemoveFriend` | Platform-ID-to-PlayFabID resolution and per-title PlayFab friends (`playfab_friends`) |
| `POST /Client/ExecuteCloudScript` | Grounded Revision 80 room directory (`CreateGameRoom` returning string room ID, `UpdateGameRoom`, `GetUserGameRooms` returning array of room objects, `DestroyGameRoom`), Minecraft account-transfer helper (`transferDeviceAccountToXBLAccount`), and Super Animal Royale (`D36D`) 14 string-result scripts (`getItemStore`, `purchaseFromItemStore4`, `attemptClaimMilestoneReward`, `attemptClaimAllMilestoneRewards`, `attemptPurchaseAnimalPassOrArchiveS10`, `attemptPurchaseAnimalPassTierWithClaim`, `attemptActivateAnimalPassArchive`, `claimAllTiersAnimalPass`, `attemptRefreshDailiesAndWeeklies6`, `attemptUnlockAnimal`, `attemptUseMagnet`, `attemptRedeemCouponCode`, `reportPlayerPostMatch`, `onConsoleUnlink`) |
| `POST /Client/GetUserInventory` | When the title is listed in `PLAYFAB_REWARDS_TITLES`, authenticates `X-Authentication` and returns the linked Rewards balance (clamped to `int32`) and owned/base items (frozen or unlinked accounts receive zero balance and an empty inventory); otherwise HTTP 503 |
| `POST /Client/GetCatalogItems` | When enabled for the title, returns active Rewards offers priced in the configured currency; otherwise HTTP 503 |
| `POST /Client/GetStoreItems` | When enabled for the title, returns active Rewards offers as PlayFab `Store` entries; otherwise HTTP 503 |
| `POST /Client/PurchaseItem` | When enabled for the title, verifies `VirtualCurrency` and server-side offer `Price` and redeems once via a deterministic `trans_id` (already-owned retries return HTTP 200 with `UnitPrice: 0`); otherwise HTTP 503 |
| `POST /Authentication/GetEntityToken` | Exchanges `X-Authentication` or refreshes `X-EntityToken`, rechecks account locks and linkage, returns the same entity with renewed expiry |
| `POST /MultiplayerServer/ListPartyQosServers` | When enabled, advertises the service's bound UDP beacon in `UkSouth`; otherwise HTTP 503 |
| `POST /Party/RequestParty` | When `PLAYFAB_PARTY_ADDR` and `PLAYFAB_PARTY_HOST` are configured, authenticates `X-EntityToken`, decodes `SessionCookie`, registers the network on the embedded DTLS 1.2 / XRNM 1.5 / Cofa 3.9–3.10 relay (`internal/party`), and returns the validated `Allocation`; otherwise HTTP 503 |
| `POST /Event/WriteEvents` | Authenticates `X-EntityToken` and accepts event batches (`AssignedEventIds: []`) |
| Other operations | PlayFab `ServiceUnavailable` envelope, HTTP 503 |

Responses use the SDK's `code`, `status`, `data` envelope. Credentials are
separate HMAC-authenticated local token types with a one-hour lifetime, scoped
to the title, proven account, Nintendo identity and entity. No Nintendo token
is retained. Refresh accepts exactly one authentication header; it cannot
switch entities or spend an entity token as a session ticket.

Requested combined info describes local account/profile data and empty local
collections. This service starts with no character, inventory, statistics,
currency or user-data records; it does not import Microsoft purchases or
friends. New-player profiles are omitted according to the login contract.
Account lock decisions retain nx-baas's existing cache and backend behavior.

Requests have a 32 KiB body limit and are never dumped. Logs contain only the
operation and response status; unsupported SDK operations expose their API
name for the next console observation. Queries and credential/header values
are excluded. A diagnostic observer for `/Event/WriteTelemetryEvents` logs
hashed event names and integer error/result fields after proving the entity
credential; it retains no payloads and still returns 503. The health listener
is separate from the console API.

Party QoS is optional. Set `PLAYFAB_QOS_ADDR=:3075` and
`PLAYFAB_QOS_HOST=<reachable IPv4 address>`, publish `3075:3075/udp`, and allow
that UDP port through both host and cloud firewalls. Both settings are required;
startup fails if the socket cannot bind. Discovery uses the bound beacon's
address, rather than a placeholder. The implementation follows Microsoft's
[UDP beacon protocol](https://learn.microsoft.com/en-us/gaming/playfab/multiplayer/servers/using-qos-beacons-to-measure-player-latency-to-azure): it replaces the leading
`ffff` marker with `0000` and preserves the remaining datagram. Malformed and
oversized probes are ignored; responses are size-preserving and rate-limited.
The internal health endpoint reports `qos_probes_served` when enabled.

Region routing (federation) is optional. Set `OPENPAK_ROUTING_URL` (the
account core, e.g. `http://openpak-account:8000`) and `OPENPAK_ROUTING_KEY`.
`ListPartyQosServers` then lists home's `UkSouth` beacon first, followed by
one entry per other region whose node announces a `playfab_qos` beacon (bare
IPv4 or `ip:3075`), named by the region's Azure name. Test nodes are listed
only for test-allow-listed accounts, identified through the request's entity
token (linked Switch BAAS user); without a valid token the caller is not a
tester. With the URL unset, the table unreachable or no nodes, the reply is
exactly the home-only one. `internal/party.Place` holds the allocation rule
for when an allocator exists: the creator's `PreferredRegions` in order, the
first whose own region has a `playfab_party` relay node (or is home) wins,
unknown names are skipped; then the account country; then home (`UkSouth`).
Joiners reuse the network's placement (`party.Networks`). The QoS beacon is
not yet runnable on a node by itself (the binary always serves the API and
needs `NX_INTERNAL_KEY`), and there is no Party relay to run there yet.

Core Keeper selects `PlayFabPartyNetworking` even with cross-play off; the embedded Party relay
negotiates Cofa 3.10 for Core Keeper (`94845`) and tracks active sessions under
`game_sessions.core-keeper` when Rewards reporting is enabled.

## Titles

Minecraft Legends (Switch `v1.18.19068.0`, `01007C6012CC8000`, codename `Badger`)
uses PlayFab `1401D` (`1401d.playfabapi.com`). It uses `LoginWithNintendoServiceAccount`,
`LoginWithXbox`/`LinkXboxAccount`, `ExecuteCloudScript` (`transferDeviceAccountToXBLAccount`),
`LinkNintendoServiceAccount`/`UnlinkNintendoServiceAccount`, `AttributeInstall`,
`GetTelemetryIngestionConfig`, `/Object/GetObjects` and `/Object/SetObjects`, `title_player_account` and `master_player_account` entity tokens,
Catalog v2, Lobby SDK, and internal token verification (`POST /internal/v1/entity/verify` on
`:22651`) consumed by `openpak/minecraft-bedrock`.

Minecraft Dungeons II (Switch `v1.2.2.0`, `0100A7C01B792000`, codename `Spicewood`)
uses PlayFab `83156` (`83156.playfabapi.com`, staging `511EE` / `511ee.playfabapi.com`).
It uses `LoginWithNintendoServiceAccount`, `LoginWithXbox`/`LinkXboxAccount`,
`GetEntityToken`, `/MultiplayerServer/ListQosServersForTitle`, and internal token
verification (`POST /internal/v1/entity/verify` on `:22651`) consumed by
`openpak/minecraft-dungeons`.

Minecraft Bedrock uses PlayFab `20CA2` (`20ca2.playfabapi.com` and custom host
`b980a380.minecraft.playfabapi.com`) and Switch application `0100D71004694000`.
It supports Nintendo service-account, Xbox Live, and CustomID login, both
`title_player_account` and `master_player_account` entity tokens, `GetTitlePublicKey`,
`GetUserPublisherData`/`UpdateUserPublisherData` and `WritePlayerEvent` (accepting
either session tickets or `X-EntityToken`), PlayFab Economy/Catalog v2 (`/Catalog/*`
backed by OpenPak Rewards when `20CA2=minecraft:MC` is listed in
`PLAYFAB_REWARDS_TITLES` — formatting `persona_*` offers as Bedrock `PersonaDurable`
items with `DisplayProperties.pieceType`/`packIdentity` and skin/resource/world/addon
offers as `MarketplaceDurableCatalog_V1.2`, with OpenPak CDN preview/asset URLs and
OData `Filter` support for `contentType`, `displayProperties/pieceType`, and
`alternateIds` — plus `3PServerContent_V1.2` featured servers configured via
`PLAYFAB_BEDROCK_SERVERS` / `BEDROCK_FEATURED_SERVERS`, accepting both boolean
`Count` + integer `Top` and legacy integer `Count`), PlayFab Multiplayer Lobby SDK (`/Lobby/*`,
`/PubSub/ExtendConnectionLifetime`), internal token verification
(`POST /internal/v1/entity/verify` on `:22651`), and internal platform-link
persistence (`POST /internal/v1/platform-link` on `:22651`) consumed by
`openpak/minecraft-bedrock`.

Grounded on Switch uses PlayFab `DB8C6` and Switch application `01006F301AE9C000`.
Both Switch-only (Crossplay OFF) and Cross-Platform Play (Crossplay ON) use
`LoginWithNintendoServiceAccount`, `GetPlayerProfile`, `UpdateUserTitleDisplayName`,
`GetTitleData`, `GetUserReadOnlyData`, CloudScript Revision 80 (`CreateGameRoom`,
`UpdateGameRoom`, `GetUserGameRooms`, `DestroyGameRoom`), and the embedded PlayFab
Party 1.8.5 DTLS/XRNM/Cofa relay (`internal/party/relay.go`, clean relay-only mode
with `directPeerConnectivityOptions = 0x00` and deterministic reuse-averse endpoint
ID allocation). Crossplay ON adds `LinkXboxAccount` and `GetPlayFabIDsFromXboxLiveIDs`
backed by `openpak/xbl`.

Core Keeper on Switch uses PlayFab `94845`, application `010070201D1BA000`. Super Animal Royale on Switch uses PlayFab `D36D`, application `0100DB3011E8C000` (recovered from `PlayFabSharedSettings` in Switch update `v1703936`). It uses `LoginWithNintendoServiceAccount`, `LinkNintendoServiceAccount`/`UnlinkNintendoServiceAccount`, `GetPlayerCombinedInfo`, `GetPlayerStatistics`/`UpdatePlayerStatistics`, `GetAccountInfo`, `GetTime`, `GetTitleData`, `GetUserData`/`UpdateUserData`, `GetUserReadOnlyData`, `ConsumeItem`, `PayForPurchase`, `WritePlayerEvent`, `WriteTitleEvent`, optional Rewards shop endpoints (`GetUserInventory`, `GetCatalogItems`, `GetStoreItems`, `PurchaseItem`), PlayFab Party (`GetEntityToken`, `ListPartyQosServers`, `RequestParty`), and 14 `D36D`-scoped `/Client/ExecuteCloudScript` handlers whose string `FunctionResult` shapes match the Switch client (`getItemStore` returning a JSON-encoded rotating store string, `attemptActivateAnimalPassArchive` returning `"Success:activate"` / `"Success:deactivate"`, milestone/animal/magnet/dailies/report/unlink scripts returning `"Success"`, and unavailable store/pass/coupon actions returning clean `"Error:..."` strings). Standalone PlayFab email/username account routes (`RegisterPlayFabUser`, `LoginWithEmailAddress`, `LoginWithPlayFab`, `AddUsernamePassword`, `SendAccountRecoveryEmail`) return `503 ServiceUnavailable` so players sign in with their Nintendo account without storing credentials in `playfabd`. DOOM +
DOOM II (application `01008CB01E52E000`) is registered optionally; its tenant stays off
until its PlayFab TitleId is captured ([doom-doom2.md](doom-doom2.md)). The
[Core Keeper flow](core-keeper-flow.md) records the login, allocation, descriptor integrity,
presence and invitation gates. `internal/party` holds the allocation models, connection
validation, region placement rule (`placement.go`), and the DTLS 1.2 / XRNM 1.5 / Cofa 3.9–3.10
relay (`relay.go`) with exact `TERMINATE_CHANNEL` `wTargetRelUnseqCount` tracking, prompt XRNM
ACK pacing (`ackType` 2/3), and reuse-averse `deviceIndex` and endpoint allocation. Requirements:
[Core Keeper requirements](../../npln/titles/core-keeper/docs/playfab-requirements.md).

## Contract sources

Written from OpenPak requirements, its internal identity API, public Microsoft contracts and SDK
definitions; no reference backend implementation was used.

- Login route, `TitleId`, `IdentityToken`, `CreateAccount` and result fields follow Microsoft's
  [Nintendo service-account login](https://learn.microsoft.com/en-us/rest/api/playfab/client/authentication/login-with-nintendo-service-account?view=playfab-rest).
- Entity token exchange, UTC expiry, `X-Authentication` / `X-EntityToken` follow
  [GetEntityToken](https://learn.microsoft.com/en-us/rest/api/playfab/authentication/authentication/get-entity-token?view=playfab-rest).
  The optional entity selector from older SDKs can select only the current `title_player_account`;
  title/server secret-key authentication is unsupported.
- Error constants (Unity SDK `PlayFabErrors.cs`): `InvalidParams=1000`, `AccountNotFound=1001`,
  `AccountBanned=1002`, `InvalidTitleId=1004`, `NotAuthenticated=1074`, `ServiceUnavailable=1123`.
- nx-baas's `idToken` carries the application in `nintendo.ai`; `pidForIDToken` verifies
  signature, issuer, type and expiry, and the internal API returns `application_id` only after
  that proof. PID-only refresh checks do not assert an application: the original local credential
  already scopes it.
- Port block 22650-22659 follows Klei ([port plan](https://docs.openpak.org/contributors/ports/)).

## Console observations

- Party's post-login `/Event/WriteTelemetryEvents` requests were seen on a physical Switch; the
  observer reads the documented Events/Payload/PayloadJSON fields, emits hashed names and numeric
  diagnostics, and keeps returning 503 (not a persistence implementation).
- In this build's `Party.nro`, `PartyCreateLocalUser` rejects an entity identifier of 21 bytes or
  more and a token of 8192 bytes or more; registration stores an opaque copy and no JWT decoding
  was seen. OpenPak's identifier and token fit, which argues against a local size/format
  rejection; it does not prove relay token acceptance.
- The managed `PlayFabHasNetworkCheck` callback holds client `GetTitleData`, `GetTitleNews` and
  `GetTitlePublicKey` checks; none appeared in the first post-login window, so they are not the
  immediate failing dependency.
- The successful login and exchange have physical-console 200 observations; online entry and
  subsequent networking were unresolved in the first retest.
- OpenPak's player mapping, token format, persistence and issuer are local decisions and do not
  assert compatibility with Microsoft's private token verification or the native Party relay.
