# Deploy: playfab

`CreateAccount=false` never creates a player. Mapping, platform links, user
data, friends, and signing material are persisted together in Postgres (tables
`playfab_meta`, `playfab_players`, `playfab_platform_links`, `playfab_user_data`,
`playfab_friends`); a legacy `playfab.json` is imported once.
Startup refuses a corrupt legacy file. Keep the entire state
volume across upgrades and restarts: replacing it changes player identifiers
and invalidates credentials. A failed mapping write never reports success.

| Environment | Default / requirement |
| --- | --- |
| `PLAYFAB_HTTP_ADDR` | `:22650` (internal HTTP) |
| `PLAYFAB_HEALTH_ADDR` | `:22651` (`GET /health`) |
| `PLAYFAB_DOOM_TITLE` | Unset (DOOM tenant off). Set to the captured PlayFab TitleId to serve `<title>.playfabapi.com` on the same listener |
| `PLAYFAB_DOOM_APP` | `01008CB01E52E000` (override only if a regional build differs) |
| `PLAYFAB_REWARDS_TITLES` | Unset (disabled). Comma-separated `<TitleId>=<game_id>:<CURRENCY>` (e.g. `D36D=super-animal-royale:ST`) enabling the opt-in Rewards-backed Client inventory, catalog, store, and purchase routes for those titles |
| `REWARDS_EVENTS_URL` | Required when `PLAYFAB_REWARDS_TITLES` is set; OpenPak Rewards internal bridge URL |
| `REWARDS_EVENTS_KEY` | Required when `PLAYFAB_REWARDS_TITLES` is set (or set `REWARDS_EVENTS_KEY_FILE` pointing to a file containing the key) |
| `PLAYFAB_DATABASE_URL` | Postgres URL (required; players and signing key) |
| `PLAYFAB_STATE_DIR` | `/app/state` (legacy `playfab.json`, imported once into Postgres, file kept) |
| `NX_INTERNAL_URL` | `http://127.0.0.1:20070` |
| `NX_INTERNAL_KEY` | Required; same key as nx-baas. `OPENPAK_INTERNAL_KEY` is a fallback. |
| `XBL_INTERNAL_URL` | Optional; `openpak/xbl` internal URL (e.g. `http://127.0.0.1:23513`) for Xbox Live XSTS verification (`LinkXboxAccount`, `LoginWithXbox`) |
| `XBL_INTERNAL_KEY` | Optional; `X-Internal-Key` for `openpak/xbl` (defaults to `WEBSITE_INTERNAL_KEY`, then `NX_INTERNAL_KEY`) |
| `PLAYFAB_PARTY_ADDR` | Optional; UDP listen address for the PlayFab Party 1.8.5 DTLS/XRNM/Cofa relay (e.g. `:22653`). Allow this UDP port through host and cloud firewalls. |
| `PLAYFAB_PARTY_HOST` | Required when `PLAYFAB_PARTY_ADDR` is set; reachable hostname or IPv4 returned by `POST /Party/RequestParty` |
| `PLAYFAB_PARTY_CERT_DIR` | Optional; directory for the relay's self-signed DTLS certificate (`party-dtls.pem`, `party-dtls.key`). Uses an ephemeral self-signed cert when unset. |

Build and check independently of the parent Go workspace:

```sh
GOWORK=off go test -race ./...
GOWORK=off go vet ./...
GOWORK=off go build ./cmd/playfabd
podman build -t localhost/openpak-playfab:local .
```

An example Quadlet is in [deploy/openpak-playfab.container](../deploy/openpak-playfab.container).
Build its local image before starting it, and set nx-baas's
`NX_PLAYFAB_URL=http://openpak-playfab:22650`. The current signed network
profile, TLS certificate fallback and Core Keeper NPLN deployment already
cover the required HTTP host.

## Rewards session events

This host sends none. Rewards sessions (`game_sessions.core-keeper`, `game_sessions.doom-plus-doom-ii`) need
server-observed room membership, and playfabd does not see any: Core Keeper rooms are PlayFab Party networks
that live on the relay, and `/Lobby/*` and `/Match/*` are not implemented here (HTTP 503). Nothing is guessed.
If lobbies are implemented later, carry the nx-baas `baas_user_id` with the entity, keep an `emit.Registry`
(rewards-emit) with `Join`/`Leave`, and set `REWARDS_EVENTS_URL` / `REWARDS_EVENTS_KEY`.

## Account erasure

`DELETE /internal/accounts/{account_id}/data` on the health listener (`http://openpak-playfab:22651`, not routed by Traefik), header `Authorization: Bearer <ACCOUNT_ERASE_KEY>`; key unset answers 503. Answers `{"service":"playfab","rows":N}`.

`playfab_players.account_id` is the OpenPak account id, so no core lookup is needed. Erased: every `playfab_players`, `playfab_platform_links`, `playfab_user_data`, and `playfab_friends` row of the account (all titles). Already issued credentials are HMAC-signed and checked against `playfab_players` on use, so they stop working. Kept: nothing; the token signing key (`playfab_meta`) is the service's, and Party relay sessions / CloudScript rooms are ephemeral in memory.

## Process termination

Send `SIGTERM` or `SIGINT` and allow at least ten seconds before forcing a stop.
Allow active requests up to six seconds to finish. Long-lived connections can close at the deadline.
Check the service logs before retrying interrupted writes.
