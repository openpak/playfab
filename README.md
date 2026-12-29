# PlayFab

OpenPak's PlayFab Server.

| | |
| --- | --- |
| Networks | Nintendo Switch |
| Protocol | PlayFab client and authentication API (SDK `code`/`status`/`data` envelope) |
| Image | `localhost/openpak-playfab:local` |
| Licence | AGPL-3.0-only |

## Titles

| Game | Network | Title ID | Module |
| --- | --- | --- | --- |
| Minecraft Bedrock | Nintendo Switch | `0100D71004694000` | PlayFab TitleId `20CA2` (`20ca2.playfabapi.com` + `b980a380.minecraft.playfabapi.com`: NSA/Xbox/CustomID login, `master_player_account` entity tokens, publisher data, Catalog v2, Lobby SDK, internal `/internal/v1/entity/verify`, optional Rewards shop) |
| Minecraft Dungeons | Nintendo Switch | `01006C100EC08000` | PlayFab TitleId `C839E` (`c839e.playfabapi.com`: Xbox Live login, entity tokens, `/File/*` Entity Files cloud hero storage) |
| Minecraft Dungeons II | Nintendo Switch | `0100A7C01B792000` | PlayFab TitleId `83156` (`83156.playfabapi.com`, staging `511ee.playfabapi.com`: NSA/Xbox login, entity tokens, `/MultiplayerServer/ListQosServersForTitle`, internal `/internal/v1/entity/verify`) |
| Minecraft Legends | Nintendo Switch | `01007C6012CC8000` | PlayFab TitleId `1401D` (`1401d.playfabapi.com`: NSA/Xbox login, `title_player_account`/`master_player_account` entity tokens, Catalog v2, Lobby SDK, internal `/internal/v1/entity/verify`) |
| [Core Keeper](https://openpak.org/titles#t-72356) | Nintendo Switch | `010070201D1BA000` | PlayFab TitleId `94845` (Nintendo service-account login, entity tokens, Party QoS, PlayFab Party Cofa 3.10 relay, Rewards session tracking) |
| Super Animal Royale | Nintendo Switch | `0100DB3011E8C000` | PlayFab TitleId `D36D` (`d36d.playfabapi.com`: NSA login/linking, `GetPlayerCombinedInfo`, `GetPlayerStatistics`/`UpdatePlayerStatistics`, `GetAccountInfo`, `GetTime`, `ConsumeItem`, `PayForPurchase`, `WriteTitleEvent`, 14 `ExecuteCloudScript` handlers, PlayFab Party relay, optional Rewards shop) |
| Grounded | Nintendo Switch | `01006F301AE9C000` | PlayFab TitleId `DB8C6` (profile, user data, friends, Xbox Live linking, CloudScript rooms, PlayFab Party relay) |
| [DOOM + DOOM II](https://openpak.org/titles#t-72353) | Nintendo Switch | `01008CB01E52E000` | PlayFab TitleId `A0C71` (`a0c71.playfabapi.com`: NSA login, entity tokens, PlayFab Multiplayer Lobby SDK, PlayFab Party relay, `/CloudScript/ExecuteFunction` Roomcode functions `PushRoomcodeItem`/`GetRoomcode`/`DeleteRoomcodeItem`, `/Client/SetFriendTags`, `/Client/ReportPlayer`, Rewards session tracking `game_sessions.doom-plus-doom-ii`) |

## Networks

| Network | Reached through |
| --- | --- |
| Nintendo Switch | nx-baas forwards `94845.playfabapi.com`, `20ca2.playfabapi.com`, `b980a380.minecraft.playfabapi.com`, `c839e.playfabapi.com`, `83156.playfabapi.com`, `511ee.playfabapi.com`, `1401d.playfabapi.com`, `a0c71.playfabapi.com`, `d36d.playfabapi.com`, and `db8c6.playfabapi.com` when `NX_PLAYFAB_URL` is set |

## What it serves

| Listener | What | Port |
| --- | --- | --- |
| HTTP API | PlayFab-compatible API, reached through nx-baas | TCP 22650 |
| Health | `GET /health` | TCP 22651 |
| Party QoS beacon (optional) | UDP beacon, when `PLAYFAB_QOS_ADDR` is set | UDP 3075 |
| Party relay (optional) | PlayFab Party DTLS 1.2 / XRNM 1.5 / Cofa 3.9–3.10 relay, when `PLAYFAB_PARTY_ADDR` is set | UDP 22653 (configurable) |

## Run

```sh
GOWORK=off go build ./cmd/playfabd
```

| Environment | Default / requirement |
| --- | --- |
| `PLAYFAB_HTTP_ADDR` | `:22650` (internal HTTP) |
| `PLAYFAB_HEALTH_ADDR` | `:22651` (`GET /health`) |
| `PLAYFAB_DOOM_TITLE` | Unset (DOOM tenant off). Set to the captured PlayFab TitleId to serve `<title>.playfabapi.com` on the same listener |
| `PLAYFAB_DOOM_APP` | `01008CB01E52E000` (override only if a regional build differs) |
| `PLAYFAB_REWARDS_TITLES` | Unset (disabled; Client inventory/catalog/store/purchase return 503). Comma-separated `<TitleId>=<game_id>:<CURRENCY>` (e.g. `D36D=super-animal-royale:ST`) paired with `REWARDS_EVENTS_URL` and `REWARDS_EVENTS_KEY` (or `REWARDS_EVENTS_KEY_FILE`) |
| `PLAYFAB_DATABASE_URL` | Postgres URL (required; players and signing key) |
| `PLAYFAB_STATE_DIR` | `/app/state` (legacy `playfab.json`, imported once into Postgres, file kept) |
| `NX_INTERNAL_URL` | `http://127.0.0.1:20070` |
| `NX_INTERNAL_KEY` | Required; same key as nx-baas. `OPENPAK_INTERNAL_KEY` is a fallback. |
| `XBL_INTERNAL_URL` | Optional; `openpak/xbl` internal URL (e.g. `http://127.0.0.1:23513`) for `LinkXboxAccount` / `LoginWithXbox` XSTS verification |
| `XBL_INTERNAL_KEY` | Optional; `X-Internal-Key` for `openpak/xbl` (defaults to `WEBSITE_INTERNAL_KEY`, then `NX_INTERNAL_KEY`) |
| `PLAYFAB_PARTY_ADDR` | Optional; UDP listen address for the embedded PlayFab Party DTLS/XRNM relay (e.g. `:22653`) |
| `PLAYFAB_PARTY_HOST` | Required when `PLAYFAB_PARTY_ADDR` is set; reachable hostname or IPv4 advertised in `POST /Party/RequestParty` |
| `PLAYFAB_PARTY_CERT_DIR` | Optional; directory to persist the relay's self-signed DTLS X.509 certificate (`party-dtls.pem`/`party-dtls.key`) |

## Docs

- [Protocol](docs/protocol.md)
- [Deploy](docs/deploy.md)
- [Core Keeper protocol flow](docs/core-keeper-flow.md)
- [Deployment record](docs/deployment.md)
- [DOOM + DOOM II plan](docs/doom-doom2.md)

## Licence

AGPL-3.0-only. See [LICENSE](LICENSE).
