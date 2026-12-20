package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var errNoAccount = errors.New("title player not found")

type titlePlayer struct {
	AccountID string    `json:"account_id"`
	TitleID   string    `json:"title_id"`
	PlayFabID string    `json:"playfab_id"`
	EntityID  string    `json:"entity_id"`
	Created   time.Time `json:"created"`
	LastLogin time.Time `json:"last_login"`
}

// legacyState is the old playfab.json.
type legacyState struct {
	Version    int                    `json:"version"`
	SigningKey []byte                 `json:"signing_key"`
	Players    map[string]titlePlayer `json:"players"`
}

// store keeps the token signing key and the title-player mappings in Postgres.
type store struct {
	pool *pgxpool.Pool
	key  []byte // immutable once loaded
}

const schema = `
CREATE TABLE IF NOT EXISTS playfab_meta (
  name  text PRIMARY KEY,
  value bytea NOT NULL
);
CREATE TABLE IF NOT EXISTS playfab_players (
  title_id    text NOT NULL,
  account_id  text NOT NULL,
  playfab_id  text NOT NULL,
  entity_id   text NOT NULL,
  created     timestamptz NOT NULL,
  last_login  timestamptz NOT NULL,
  PRIMARY KEY (title_id, account_id)
);
CREATE TABLE IF NOT EXISTS playfab_platform_links (
  title_id          text NOT NULL,
  account_id        text NOT NULL,
  platform          text NOT NULL,
  platform_user_id  text NOT NULL,
  linked_at         timestamptz NOT NULL,
  PRIMARY KEY (title_id, platform, platform_user_id)
);
CREATE INDEX IF NOT EXISTS playfab_platform_links_acct ON playfab_platform_links (title_id, account_id);
CREATE TABLE IF NOT EXISTS playfab_user_data (
  title_id    text NOT NULL,
  account_id  text NOT NULL,
  data_key    text NOT NULL,
  data_value  text NOT NULL,
  permission  text NOT NULL DEFAULT 'Private',
  updated_at  timestamptz NOT NULL,
  PRIMARY KEY (title_id, account_id, data_key)
);
CREATE TABLE IF NOT EXISTS playfab_friends (
  title_id          text NOT NULL,
  account_id        text NOT NULL,
  friend_playfab_id text NOT NULL,
  added_at          timestamptz NOT NULL,
  PRIMARY KEY (title_id, account_id, friend_playfab_id)
);
CREATE TABLE IF NOT EXISTS playfab_entity_files (
  title_id        text NOT NULL,
  account_id      text NOT NULL,
  entity_id       text NOT NULL,
  file_name       text NOT NULL,
  content         bytea NOT NULL,
  staged          boolean NOT NULL DEFAULT false,
  profile_version integer NOT NULL DEFAULT 1,
  checksum        text NOT NULL DEFAULT '',
  updated_at      timestamptz NOT NULL,
  PRIMARY KEY (title_id, account_id, file_name)
);`

// openStore connects (small pool), creates the schema, imports playfab.json from importDir
// once if present (key value kept identical, file left in place) and loads the signing key.
// A key is generated only when neither the database nor the legacy file has one, and an
// existing key is never replaced.
func openStore(ctx context.Context, url, importDir string) (*store, error) {
	if url == "" {
		return nil, errors.New("PLAYFAB_DATABASE_URL is not set: player state lives in Postgres")
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 3
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s := &store{pool: pool}
	ok := false
	defer func() {
		if !ok {
			pool.Close()
		}
	}()
	if _, err := pool.Exec(ctx, schema); err != nil {
		return nil, err
	}
	if importDir != "" {
		if err := s.importLegacy(ctx, filepath.Join(importDir, "playfab.json")); err != nil {
			return nil, fmt.Errorf("import playfab.json: %w", err)
		}
	}
	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return nil, err
	}
	if _, err := pool.Exec(ctx, `INSERT INTO playfab_meta (name,value) VALUES ('signing_key',$1) ON CONFLICT DO NOTHING`, fresh); err != nil {
		return nil, err
	}
	if err := pool.QueryRow(ctx, `SELECT value FROM playfab_meta WHERE name='signing_key'`).Scan(&s.key); err != nil {
		return nil, err
	}
	if len(s.key) != 32 {
		return nil, errors.New("invalid PlayFab signing key in database")
	}
	ok = true
	return s, nil
}

func (s *store) close() error { s.pool.Close(); return nil }

func (s *store) signingKey() []byte { return append([]byte(nil), s.key...) }

func playerKey(title, account string) string { return title + ":" + account }

// importLegacy copies the signing key and players of playfab.json. Idempotent; never
// overwrites a key already in the database.
func (s *store) importLegacy(ctx context.Context, path string) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st legacyState
	if err := json.Unmarshal(b, &st); err != nil {
		return err
	}
	if st.Version != 1 || len(st.SigningKey) != 32 || st.Players == nil {
		return errors.New("invalid PlayFab state file")
	}
	for key, p := range st.Players {
		if key != playerKey(p.TitleID, p.AccountID) || p.AccountID == "" || p.TitleID == "" || p.PlayFabID == "" || p.EntityID == "" || p.Created.IsZero() {
			return errors.New("invalid title-player mapping")
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	kt, err := tx.Exec(ctx, `INSERT INTO playfab_meta (name,value) VALUES ('signing_key',$1) ON CONFLICT DO NOTHING`, st.SigningKey)
	if err != nil {
		return err
	}
	added := 0
	for _, p := range st.Players {
		ct, err := tx.Exec(ctx, `INSERT INTO playfab_players (title_id,account_id,playfab_id,entity_id,created,last_login)
VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, p.TitleID, p.AccountID, p.PlayFabID, p.EntityID, p.Created, p.LastLogin)
		if err != nil {
			return err
		}
		added += int(ct.RowsAffected())
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	var n int
	s.pool.QueryRow(ctx, `SELECT count(*) FROM playfab_players`).Scan(&n)
	log.Printf("[playfab] postgres store: import of %s: signing key %s, %d/%d players added; table holds %d players",
		path, map[bool]string{true: "imported", false: "already in database (kept)"}[kt.RowsAffected() == 1], added, len(st.Players), n)
	return nil
}

func randomID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(b)), nil
}

const playerCols = `title_id,account_id,playfab_id,entity_id,created,last_login`

func scanPlayer(row pgx.Row) (titlePlayer, error) {
	var p titlePlayer
	err := row.Scan(&p.TitleID, &p.AccountID, &p.PlayFabID, &p.EntityID, &p.Created, &p.LastLogin)
	p.Created, p.LastLogin = p.Created.UTC(), p.LastLogin.UTC()
	return p, err
}

func (s *store) login(title, account string, create bool, now time.Time) (titlePlayer, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := scanPlayer(s.pool.QueryRow(ctx, `SELECT `+playerCols+` FROM playfab_players WHERE title_id=$1 AND account_id=$2`, title, account))
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return p, false, err
	}
	if !exists {
		if !create {
			return p, false, errNoAccount
		}
		id, err := randomID()
		if err != nil {
			return p, false, err
		}
		entity, err := randomID()
		if err != nil {
			return p, false, err
		}
		ct, err := s.pool.Exec(ctx, `INSERT INTO playfab_players (`+playerCols+`) VALUES ($1,$2,$3,$4,$5,$5) ON CONFLICT DO NOTHING`, title, account, id, entity, now)
		if err != nil {
			return p, false, err
		}
		// A concurrent first login may have inserted it: then this call is not the creator.
		p, err = scanPlayer(s.pool.QueryRow(ctx, `SELECT `+playerCols+` FROM playfab_players WHERE title_id=$1 AND account_id=$2`, title, account))
		if err != nil {
			return p, false, err
		}
		created := ct.RowsAffected() == 1
		// Callers report the pre-login view: LastLogin of a new player is "now" only after this call.
		if created {
			p.LastLogin = time.Time{}
		}
		if _, err := s.pool.Exec(ctx, `UPDATE playfab_players SET last_login=$3 WHERE title_id=$1 AND account_id=$2`, title, account, now); err != nil {
			return p, false, err
		}
		return p, created, nil
	}
	if _, err := s.pool.Exec(ctx, `UPDATE playfab_players SET last_login=$3 WHERE title_id=$1 AND account_id=$2`, title, account, now); err != nil {
		return p, false, err
	}
	return p, false, nil
}

func (s *store) player(title, account string) (titlePlayer, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := scanPlayer(s.pool.QueryRow(ctx, `SELECT `+playerCols+` FROM playfab_players WHERE title_id=$1 AND account_id=$2`, title, account))
	return p, err == nil
}

func (s *store) count() int {
	var n int
	s.pool.QueryRow(context.Background(), `SELECT count(*) FROM playfab_players`).Scan(&n)
	return n
}

func (s *store) playerByPlayFabID(title, playfabID string) (titlePlayer, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := scanPlayer(s.pool.QueryRow(ctx, `SELECT `+playerCols+` FROM playfab_players WHERE title_id=$1 AND upper(playfab_id)=upper($2)`, title, playfabID))
	return p, err == nil
}

func (s *store) playerByEntityID(title, entityID string) (titlePlayer, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := scanPlayer(s.pool.QueryRow(ctx, `SELECT `+playerCols+` FROM playfab_players WHERE title_id=$1 AND upper(entity_id)=upper($2)`, title, entityID))
	return p, err == nil
}

type platformLink struct {
	Platform       string
	PlatformUserID string
	LinkedAt       time.Time
}

func (s *store) upsertPlatformLink(title, account, platform, platformUserID string, now time.Time) error {
	if platformUserID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Ensure one account holds at most one link per (title, platform) by replacing prior ID if changed.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM playfab_platform_links WHERE title_id=$1 AND account_id=$2 AND platform=$3 AND lower(platform_user_id)<>lower($4)`,
		title, account, platform, platformUserID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO playfab_platform_links (title_id,account_id,platform,platform_user_id,linked_at)
VALUES ($1,$2,$3,$4,$5)
ON CONFLICT (title_id,platform,platform_user_id) DO UPDATE SET account_id=EXCLUDED.account_id, linked_at=EXCLUDED.linked_at`,
		title, account, platform, platformUserID, now.UTC()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *store) deletePlatformLink(title, account, platform string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := s.pool.Exec(ctx, `DELETE FROM playfab_platform_links WHERE title_id=$1 AND account_id=$2 AND platform=$3`, title, account, platform)
	return err
}

func (s *store) listPlatformLinks(title, account string) ([]platformLink, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := s.pool.Query(ctx, `SELECT platform,platform_user_id,linked_at FROM playfab_platform_links WHERE title_id=$1 AND account_id=$2 ORDER BY platform`, title, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []platformLink
	for rows.Next() {
		var l platformLink
		if err := rows.Scan(&l.Platform, &l.PlatformUserID, &l.LinkedAt); err != nil {
			return nil, err
		}
		l.LinkedAt = l.LinkedAt.UTC()
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *store) lookupPlayFabIDByPlatform(title, platform, platformUserID string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var pfID string
	err := s.pool.QueryRow(ctx, `SELECT p.playfab_id
FROM playfab_platform_links l
JOIN playfab_players p ON p.title_id=l.title_id AND p.account_id=l.account_id
WHERE l.title_id=$1 AND l.platform=$2 AND lower(l.platform_user_id)=lower($3)`, title, platform, platformUserID).Scan(&pfID)
	return pfID, err == nil
}

func (s *store) lookupAccountByPlatform(title, platform, platformUserID string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var acct string
	err := s.pool.QueryRow(ctx, `SELECT account_id FROM playfab_platform_links WHERE title_id=$1 AND platform=$2 AND lower(platform_user_id)=lower($3)`,
		title, platform, platformUserID).Scan(&acct)
	return acct, err == nil
}

type userDataRecord struct {
	Value       string    `json:"Value"`
	LastUpdated time.Time `json:"LastUpdated"`
	Permission  string    `json:"Permission"`
}

func (s *store) getUserData(title, account string, keys []string, publicOnly bool) (map[string]userDataRecord, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	q := `SELECT data_key,data_value,permission,updated_at FROM playfab_user_data WHERE title_id=$1 AND account_id=$2`
	args := []any{title, account}
	if publicOnly {
		q += ` AND permission='Public'`
	}
	if len(keys) > 0 {
		q += ` AND data_key = ANY($3)`
		args = append(args, keys)
	}
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]userDataRecord)
	for rows.Next() {
		var k, v, perm string
		var ts time.Time
		if err := rows.Scan(&k, &v, &perm, &ts); err != nil {
			return nil, err
		}
		out[k] = userDataRecord{Value: v, LastUpdated: ts.UTC(), Permission: perm}
	}
	return out, rows.Err()
}

func (s *store) updateUserData(title, account string, data map[string]*string, removeKeys []string, permission string, now time.Time) error {
	if permission != "Public" {
		permission = "Private"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for _, k := range removeKeys {
		if _, err := tx.Exec(ctx, `DELETE FROM playfab_user_data WHERE title_id=$1 AND account_id=$2 AND data_key=$3`, title, account, k); err != nil {
			return err
		}
	}
	for k, v := range data {
		if v == nil {
			if _, err := tx.Exec(ctx, `DELETE FROM playfab_user_data WHERE title_id=$1 AND account_id=$2 AND data_key=$3`, title, account, k); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO playfab_user_data (title_id,account_id,data_key,data_value,permission,updated_at)
VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT (title_id,account_id,data_key) DO UPDATE SET data_value=EXCLUDED.data_value, permission=EXCLUDED.permission, updated_at=EXCLUDED.updated_at`,
			title, account, k, *v, permission, now.UTC()); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *store) listFriends(title, account string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := s.pool.Query(ctx, `SELECT friend_playfab_id FROM playfab_friends WHERE title_id=$1 AND account_id=$2 ORDER BY added_at`, title, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *store) addFriend(title, account, friendPlayFabID string, now time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := s.pool.Exec(ctx, `INSERT INTO playfab_friends (title_id,account_id,friend_playfab_id,added_at) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
		title, account, strings.ToUpper(friendPlayFabID), now.UTC())
	return err
}

func (s *store) removeFriend(title, account, friendPlayFabID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := s.pool.Exec(ctx, `DELETE FROM playfab_friends WHERE title_id=$1 AND account_id=$2 AND upper(friend_playfab_id)=upper($3)`,
		title, account, friendPlayFabID)
	return err
}
