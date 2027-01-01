# Changelog — playfab

## Unreleased

- Format OpenPak Rewards (`20CA2=minecraft:MC`) offers on Minecraft Bedrock `/Catalog/Search` and `/Catalog/GetPublishedItem` as Bedrock `v1.26.71` `PersonaDurable` (`persona_*` slots) and `MarketplaceDurableCatalog_V1.2` (`skin_pack`, `resource_pack`, `world_template`, `addon`) items with `DisplayProperties` (`pieceType`, `packType`, `packIdentity`, `creatorName`), OpenPak CDN `Images`/`Contents`, and OData `Filter` matching (`contentType`, `displayProperties/pieceType eq/ne`, `alternateIds`) (`openpak/prds#893`).
- Support `3PServerContent_V1.2` featured community servers on Minecraft Bedrock (`20CA2`) `/Catalog/Search` and `/Catalog/GetPublishedItem` via `PLAYFAB_BEDROCK_SERVERS` (or `BEDROCK_FEATURED_SERVERS`, accepting both `id|Name|host|port[|Description]` and `id=Name@host:port`) (`openpak/prds#892`).
- Add `POST /internal/v1/platform-link` on the internal listener (`:22651`, `X-Internal-Key`) so `openpak/minecraft-bedrock` persists and unlinks `XboxLive` platform links in `playfab_platform_links` during Switch `POST /api/v1.0/account/nintendo` / `/account/xbox` / `/account/nintendo/unlink`, ensuring subsequent `LoginWithNintendoServiceAccount` calls return `AccountInfo.XboxInfo.XboxUserId` (`openpak/prds#888`).
- Match `TitleId` case-insensitively on `/Client/LoginWithXbox` and `/Client/LoginWithNintendoServiceAccount` (matching `/Client/LoginWithCustomID`, `openpak/prds#832`).
- Fall back `XBL_INTERNAL_KEY` to `WEBSITE_INTERNAL_KEY` (matching `openpak/xbl`'s internal listener default) before `NX_INTERNAL_KEY`, and treat `401 {"error":"unauthorized"}` from `openpak/xbl` `/internal/v1/xsts/verify` as `ServiceUnavailable` with a clear server log instead of masking key mismatches as `InvalidXboxLiveToken`.
- Accept `X-EntityToken` (alongside `X-Authorization`/`X-Authentication`) on `/Client/GetUserPublisherData`, `/Client/UpdateUserPublisherData`, and `/Client/WritePlayerEvent`, and accept Economy v2 boolean `Count` / integer `Top` fields on `/Catalog/Search` to match Minecraft Bedrock Switch `v1.26.71` requests.
- Populate `InfoResultPayload.AccountInfo.NintendoSwitchAccountInfo`, `XboxInfo`, and `CustomIdInfo` from the account's actual `playfab_platform_links` rows (instead of copying synthetic XUID / `custom:` values into `NintendoSwitchAccountSubjectId`), and resolve real `baas_user_id` in `/internal/v1/entity/verify` so Minecraft Bedrock Switch `LoginWithXbox` no longer triggers the "Microsoft account already linked to another Nintendo account" error.
- DOOM + DOOM II (`A0C71`, `cmd/playfabd/grounded.go`, `openpak/prds#659`): return `CuratedCollectionID: "featured"` (plus `CertCuratedCollectionID` and `IntCuratedCollectionID`) from `/Client/GetTitleData` so DOOM + DOOM II's Switch mod manager (`bnetModManagerNX::LoadRequiredModUpdateInfo`) resolves the OpenDoom curated list and advances queued WAD downloads.
- PlayFab PubSub SignalR hub (`cmd/playfabd/pubsub.go`, `openpak/prds#656`): implement `POST /pubsub/negotiate`, RFC 6455 WebSocket `GET /pubsub` with both SignalR JSON and MessagePack Hub Protocols (`StartOrRecoverSession`, `AddEntityToSession`, `RemoveEntityFromSession`, `EndSession`, 5s keepalive pings), real `Topic` subscriptions in `/Lobby/SubscribeToLobbyResource` and `/Lobby/UnsubscribeFromLobbyResource` (`ReceiveSubscriptionChangeMessage`), lobby invites (`/Lobby/InviteToLobby`), and real-time `ReceiveMessage` `lobbyChanges` delta push notifications on `/Lobby/JoinLobby`, `/Lobby/UpdateLobby`, `/Lobby/LeaveLobby`, `/Lobby/RemoveMember`, and `/Lobby/DeleteLobby`.
- DOOM + DOOM II Switch (`v1.0.6`, `01008CB01E52E000`, `A0C71`, `openpak/prds#656`): register `a0c71.playfabapi.com` in `defaultTitles()`, implement `/CloudScript/ExecuteFunction` (`PushRoomcodeItem`, `GetRoomcode`, `DeleteRoomcodeItem`), `/Client/SetFriendTags`, and `/Client/ReportPlayer`, and map `A0C71` PlayFab Party sessions to `game_sessions.doom-plus-doom-ii` in `partySessionMetrics`.
- Populate `InfoResultPayload.UserInventory` and `UserVirtualCurrency` inline on `POST /Client/LoginWithNintendoServiceAccount` when requested via `InfoRequestParameters` for `PLAYFAB_REWARDS_TITLES` (failing open to empty defaults if Rewards is unreachable) (`openpak/prds#654`).
- Minecraft Legends Switch (`v1.18.19068.0`, `01007C6012CC8000`, `1401D`): register `1401d.playfabapi.com` in `defaultTitles()` and implement `/Client/LinkNintendoServiceAccount`, `/Client/UnlinkNintendoServiceAccount`, `/Client/AttributeInstall`, and `/Event/GetTelemetryIngestionConfig` (`openpak/prds#648`).
- Minecraft Dungeons Switch (`v1.17.0.0`, `01006C100EC08000`, `C839E`): register `c839e.playfabapi.com` in `defaultTitles()` and implement PlayFab Entity Files (`/File/GetFiles`, `/File/InitiateFileUploads`, `/File/FinalizeFileUploads`, `/File/AbortFileUploads`, `/File/DeleteFiles`, plus HMAC-signed `/File/Blob/{token}` upload/download backed by Postgres `playfab_entity_files`, covered by account erasure) for cross-platform cloud hero saves (`openpak/prds#638`).
- Minecraft Dungeons II Switch (`v1.2.2.0`, `0100A7C01B792000`, `83156` / staging `511EE`): register `83156.playfabapi.com` and `511ee.playfabapi.com` in `defaultTitles()` and serve `/MultiplayerServer/ListQosServersForTitle` (`openpak/prds#632`).
- Minecraft Bedrock Switch (`v1.26.71`, `0100D71004694000`, `20CA2`): register `b980a380.minecraft.playfabapi.com` alongside `20ca2.playfabapi.com`, support `master_player_account` entity tokens in `/Authentication/GetEntityToken`, add `LoginWithCustomID`, `GetTitlePublicKey`, `GetUserPublisherData`/`UpdateUserPublisherData`, `WritePlayerEvent`, PlayFab Economy/Catalog v2 (`/Catalog/*`), PlayFab Multiplayer Lobby SDK (`/Lobby/*`, `/PubSub/ExtendConnectionLifetime`), and `POST /internal/v1/entity/verify` on the internal listener (`:22651`) for `openpak/minecraft-bedrock`.
- Register Grounded (`DB8C6`, Switch application `01006F301AE9C000`, `db8c6.playfabapi.com`) in `defaultTitles()` and accept older SDK `"Token"` alongside `"IdentityToken"` on `/Client/LoginWithNintendoServiceAccount`.
- Implement the embedded PlayFab Party DTLS 1.2 / XRNM 1.5 / Cofa 3.9–3.10 relay (`internal/party/`) and `POST /Party/RequestParty` (`cmd/playfabd/party.go`), gated by `PLAYFAB_PARTY_ADDR` and `PLAYFAB_PARTY_HOST` (plus optional `PLAYFAB_PARTY_CERT_DIR`), operating in clean relay-only mode with self-signed cert thumbprint pinning, Cofa minor version negotiation (`3.9` for Grounded, `3.10` for Core Keeper), serialized DTLS writes, prompt XRNM ACK pacing (`ackType` 2/3), exact `TERMINATE_CHANNEL` `wTargetRelUnseqCount` tracking, reuse-averse `deviceIndex` and endpoint ID allocation, and `rewards-emit` session tracking (`game_sessions.grounded` for Crossplay Party sessions and `game_sessions.core-keeper` for Core Keeper Party sessions, `cmd/playfabd/party_rewards.go`).
- Implement Grounded PlayFab endpoints (`cmd/playfabd/grounded.go`, `xbl_client.go`): `GetPlayerProfile`, `UpdateUserTitleDisplayName`, `GetTitleData`, `GetUserReadOnlyData`, `GetUserData`, `UpdateUserData`, `LinkXboxAccount`, `UnlinkXboxAccount`, `LoginWithXbox` (verified via `XBL_INTERNAL_URL`), `GetPlayFabIDsFromNintendoServiceAccountIds`, `GetPlayFabIDsFromXboxLiveIDs`, `GetFriendsList` (including `XboxInfo.XboxUserId` and profile timestamps for crossplay discovery), `AddFriend`, `RemoveFriend`, `ExecuteCloudScript` (Revision 80: `CreateGameRoom`, `UpdateGameRoom`, `GetUserGameRooms`, `DestroyGameRoom`), and `/Event/WriteEvents`.
- Add Postgres tables `playfab_platform_links`, `playfab_user_data`, and `playfab_friends` (no player identity columns) and cover all three in `DELETE /internal/accounts/{account_id}/data`.

## v0.5.0 — 2026-12-17

- Register Super Animal Royale (`D36D`, Switch application `0100DB3011E8C000`, `d36d.playfabapi.com`) in `defaultTitles()`.
- Add opt-in shared PlayFab Rewards shop adapter (`cmd/playfabd/rewards.go`) gated by `PLAYFAB_REWARDS_TITLES` (`<TitleId>=<game_id>:<CURRENCY>`), `REWARDS_EVENTS_URL`, and `REWARDS_EVENTS_KEY[_FILE]`:
  - Serves `POST /Client/GetUserInventory`, `POST /Client/GetCatalogItems`, `POST /Client/GetStoreItems`, and `POST /Client/PurchaseItem` (returns HTTP 503 for unconfigured titles or when disabled).
  - Authenticates `X-Authentication` session tickets, hides balance/items for frozen or unlinked accounts, validates currency and exact offer price on purchase, and redeems idempotently via deterministic `trans_id`.

## v0.4.2 — 2026-12-14

- Handle termination during service restarts. Allow active requests up to six seconds to finish. Long-lived connections can close at the deadline.

## v0.4.0 — 2026-11-04

- Account erasure (prds#120): `DELETE /internal/accounts/{account_id}/data` on the health listener (22651; `Authorization: Bearer $ACCOUNT_ERASE_KEY`, unset = 503). `playfab_players.account_id` is the OpenPak account id (nx-baas hands it over at login), so the call deletes every title-player row of the account (PlayFab id and entity id, all titles); issued session credentials stop validating because their row is gone. Idempotent, one `account erased` log line. The signing key and Party placements (keyed by network id, in memory) hold no account data.

## v0.3.0 — 2026-11-03
- Per-request logging: one slog line per HTTP request (method, path, status, ms) on stderr via internal/httplog. Query strings, headers and bodies are never logged; /healthz and /metrics are skipped.

## v0.2.0 — 2026-11-03

**Players and the signing key live in Postgres.** `playfab.json` is replaced by the tables `playfab_meta` (the token
signing key) and `playfab_players` (title-player mappings), small pool (3 connections), so one database backup covers
the service.

- New `PLAYFAB_DATABASE_URL` (or `-database-url`). Without it the service refuses to start; nothing is kept in memory
  or on disk. The state file lock is gone.
- `PLAYFAB_STATE_DIR` (`-state`) now only names a legacy directory: at start a `playfab.json` found there is imported
  once, signing key value identical and players with their timestamps (idempotent, `ON CONFLICT DO NOTHING`, an existing
  database key is never replaced). The file is never deleted or modified. A corrupt file is refused, never regenerated over.
- Restart test (same key, same players), import test, failed-write test (`PLAYFAB_TEST_DATABASE_URL`, skipped when unset).
