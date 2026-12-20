package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	emit "github.com/openpak/rewards-emit"
)

const maxEntityFileBytes = 4 << 20 // 4 MiB per cloud hero save

type entityFileRecord struct {
	FileName       string
	Content        []byte
	Staged         bool
	ProfileVersion int
	Checksum       string
	UpdatedAt      time.Time
}

type fileBlobClaims struct {
	Op        string `json:"op"` // "put" or "get"
	TitleID   string `json:"t"`
	AccountID string `json:"a"`
	EntityID  string `json:"e"`
	FileName  string `json:"f"`
	Exp       int64  `json:"exp"`
}

func (s *server) signFileBlobToken(cl fileBlobClaims) (string, error) {
	b, err := json.Marshal(cl)
	if err != nil {
		return "", err
	}
	p := base64.RawURLEncoding.EncodeToString(b)
	mac := hmac.New(sha256.New, s.state.signingKey())
	mac.Write([]byte("pfb1." + p))
	return "pfb1." + p + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (s *server) verifyFileBlobToken(tok, wantOp string, now time.Time) (fileBlobClaims, bool) {
	var cl fileBlobClaims
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] != "pfb1" {
		return cl, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return cl, false
	}
	mac := hmac.New(sha256.New, s.state.signingKey())
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return cl, false
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(b, &cl) != nil {
		return cl, false
	}
	if cl.Op != wantOp || cl.TitleID == "" || cl.AccountID == "" || cl.FileName == "" || cl.Exp <= now.Unix() {
		return fileBlobClaims{}, false
	}
	return cl, true
}

func (s *server) blobURL(r *http.Request, cfg titleConfig, tok string) string {
	scheme := "https"
	if r.TLS == nil && (strings.HasPrefix(r.Host, "127.0.0.1") || strings.HasPrefix(r.Host, "localhost")) {
		scheme = "http"
	}
	host := r.Host
	if host == "" {
		host = cfg.Host
	}
	return scheme + "://" + host + "/File/Blob/" + tok
}

func (s *server) requireEntityCred(w http.ResponseWriter, r *http.Request, cfg titleConfig) (credential, bool) {
	toks := r.Header.Values("X-EntityToken")
	if len(toks) != 1 || strings.TrimSpace(toks[0]) == "" {
		failure(w, 401, "NotAuthenticated", 1074, "X-EntityToken is required.")
		return credential{}, false
	}
	c, err := s.verify(strings.TrimSpace(toks[0]), entityAudience, cfg.Title, s.now().UTC())
	if err != nil {
		failure(w, 401, "NotAuthenticated", 1074, "Entity token is invalid or expired.")
		return credential{}, false
	}
	return c, true
}

func (st *store) listEntityFiles(ctx context.Context, titleID, accountID string) ([]entityFileRecord, int, error) {
	rows, err := st.pool.Query(ctx,
		`SELECT file_name, content, staged, profile_version, checksum, updated_at
		 FROM playfab_entity_files
		 WHERE title_id = $1 AND account_id = $2
		 ORDER BY file_name`,
		titleID, accountID)
	if err != nil {
		return nil, 1, err
	}
	defer rows.Close()
	var out []entityFileRecord
	ver := 1
	for rows.Next() {
		var r entityFileRecord
		if err := rows.Scan(&r.FileName, &r.Content, &r.Staged, &r.ProfileVersion, &r.Checksum, &r.UpdatedAt); err != nil {
			return nil, 1, err
		}
		if r.ProfileVersion > ver {
			ver = r.ProfileVersion
		}
		out = append(out, r)
	}
	return out, ver, rows.Err()
}

func (st *store) getEntityFile(ctx context.Context, titleID, accountID, fileName string) (entityFileRecord, bool, error) {
	var r entityFileRecord
	err := st.pool.QueryRow(ctx,
		`SELECT file_name, content, staged, profile_version, checksum, updated_at
		 FROM playfab_entity_files
		 WHERE title_id = $1 AND account_id = $2 AND file_name = $3`,
		titleID, accountID, fileName).Scan(&r.FileName, &r.Content, &r.Staged, &r.ProfileVersion, &r.Checksum, &r.UpdatedAt)
	if err != nil {
		return r, false, nil
	}
	return r, true, nil
}

func (st *store) putEntityFile(ctx context.Context, titleID, accountID, entityID, fileName string, data []byte, staged bool, now time.Time) (int, error) {
	sum := sha256.Sum256(data)
	checksum := hex.EncodeToString(sum[:16])
	var ver int
	err := st.pool.QueryRow(ctx,
		`INSERT INTO playfab_entity_files (title_id, account_id, entity_id, file_name, content, staged, profile_version, checksum, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 1, $7, $8)
		 ON CONFLICT (title_id, account_id, file_name) DO UPDATE
		   SET content = EXCLUDED.content,
		       staged = EXCLUDED.staged,
		       profile_version = playfab_entity_files.profile_version + 1,
		       checksum = EXCLUDED.checksum,
		       updated_at = EXCLUDED.updated_at
		 RETURNING profile_version`,
		titleID, accountID, entityID, fileName, data, staged, checksum, now).Scan(&ver)
	return ver, err
}

func (st *store) finalizeEntityFiles(ctx context.Context, titleID, accountID string, names []string, now time.Time) (int, error) {
	ver := 1
	for _, name := range names {
		var v int
		err := st.pool.QueryRow(ctx,
			`UPDATE playfab_entity_files
			 SET staged = false, profile_version = profile_version + 1, updated_at = $4
			 WHERE title_id = $1 AND account_id = $2 AND file_name = $3
			 RETURNING profile_version`,
			titleID, accountID, name, now).Scan(&v)
		if err == nil && v > ver {
			ver = v
		}
	}
	return ver, nil
}

func (st *store) deleteEntityFiles(ctx context.Context, titleID, accountID string, names []string) error {
	for _, name := range names {
		if _, err := st.pool.Exec(ctx,
			`DELETE FROM playfab_entity_files WHERE title_id = $1 AND account_id = $2 AND file_name = $3`,
			titleID, accountID, name); err != nil {
			return err
		}
	}
	return nil
}

func (s *server) fileGetFiles(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntityCred(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		Entity *entityKey `json:"Entity"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	files, ver, err := s.state.listEntityFiles(r.Context(), cfg.Title, c.AccountID)
	if err != nil {
		unavailable(w)
		return
	}
	now := s.now().UTC()
	meta := map[string]any{}
	for _, f := range files {
		if f.Staged {
			continue
		}
		tok, err := s.signFileBlobToken(fileBlobClaims{
			Op:        "get",
			TitleID:   cfg.Title,
			AccountID: c.AccountID,
			EntityID:  c.EntityID,
			FileName:  f.FileName,
			Exp:       now.Add(1 * time.Hour).Unix(),
		})
		if err != nil {
			continue
		}
		meta[f.FileName] = map[string]any{
			"FileName":     f.FileName,
			"Size":         len(f.Content),
			"DownloadUrl":  s.blobURL(r, cfg, tok),
			"LastModified": f.UpdatedAt.UTC().Format(time.RFC3339),
			"Checksum":     f.Checksum,
		}
	}
	success(w, map[string]any{
		"Entity":         entityKey{ID: c.EntityID, Type: c.entityType()},
		"Metadata":       meta,
		"ProfileVersion": ver,
	})
}

func (s *server) fileInitiateUploads(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntityCred(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		Entity    *entityKey `json:"Entity"`
		FileNames []string   `json:"FileNames"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	now := s.now().UTC()
	details := make([]map[string]any, 0, len(in.FileNames))
	ver := 1
	for _, raw := range in.FileNames {
		name := strings.TrimSpace(raw)
		if name == "" || len(name) > 256 || strings.Contains(name, "..") {
			continue
		}
		tok, err := s.signFileBlobToken(fileBlobClaims{
			Op:        "put",
			TitleID:   cfg.Title,
			AccountID: c.AccountID,
			EntityID:  c.EntityID,
			FileName:  name,
			Exp:       now.Add(1 * time.Hour).Unix(),
		})
		if err != nil {
			continue
		}
		details = append(details, map[string]any{
			"FileName":  name,
			"UploadUrl": s.blobURL(r, cfg, tok),
		})
	}
	if _, v, err := s.state.listEntityFiles(r.Context(), cfg.Title, c.AccountID); err == nil && v > ver {
		ver = v
	}
	success(w, map[string]any{
		"Entity":         entityKey{ID: c.EntityID, Type: c.entityType()},
		"ProfileVersion": ver,
		"UploadDetails":  details,
	})
}

func (s *server) fileFinalizeUploads(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntityCred(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		Entity    *entityKey `json:"Entity"`
		FileNames []string   `json:"FileNames"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	now := s.now().UTC()
	ver, err := s.state.finalizeEntityFiles(r.Context(), cfg.Title, c.AccountID, in.FileNames, now)
	if err != nil {
		unavailable(w)
		return
	}
	files, _, _ := s.state.listEntityFiles(r.Context(), cfg.Title, c.AccountID)
	meta := map[string]any{}
	for _, f := range files {
		if f.Staged {
			continue
		}
		tok, err := s.signFileBlobToken(fileBlobClaims{
			Op:        "get",
			TitleID:   cfg.Title,
			AccountID: c.AccountID,
			EntityID:  c.EntityID,
			FileName:  f.FileName,
			Exp:       now.Add(1 * time.Hour).Unix(),
		})
		if err != nil {
			continue
		}
		meta[f.FileName] = map[string]any{
			"FileName":     f.FileName,
			"Size":         len(f.Content),
			"DownloadUrl":  s.blobURL(r, cfg, tok),
			"LastModified": f.UpdatedAt.UTC().Format(time.RFC3339),
			"Checksum":     f.Checksum,
		}
	}
	if cfg.Title == dungeons1Title && s.rw != nil && s.rw.Enabled() && c.AccountID != "" && len(in.FileNames) > 0 {
		evID := fmt.Sprintf("mcd1:cloud:%s:%d", c.AccountID, ver)
		s.rw.Event(emit.Event{
			ID:      evID,
			Account: c.AccountID,
			Metric:  "mcd1_cloud_uploads",
			Delta:   1,
			Keys:    []string{evID},
		})
	}
	success(w, map[string]any{
		"Entity":         entityKey{ID: c.EntityID, Type: c.entityType()},
		"Metadata":       meta,
		"ProfileVersion": ver,
	})
}

func (s *server) fileAbortUploads(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntityCred(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		Entity    *entityKey `json:"Entity"`
		FileNames []string   `json:"FileNames"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	success(w, map[string]any{
		"Entity":         entityKey{ID: c.EntityID, Type: c.entityType()},
		"ProfileVersion": 1,
	})
}

func (s *server) fileDeleteFiles(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntityCred(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		Entity    *entityKey `json:"Entity"`
		FileNames []string   `json:"FileNames"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if err := s.state.deleteEntityFiles(r.Context(), cfg.Title, c.AccountID, in.FileNames); err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{
		"Entity":         entityKey{ID: c.EntityID, Type: c.entityType()},
		"ProfileVersion": 1,
	})
}

func (s *server) fileBlobHandler(w http.ResponseWriter, r *http.Request, cfg titleConfig, tok string) {
	now := s.now().UTC()
	switch r.Method {
	case http.MethodPut:
		cl, ok := s.verifyFileBlobToken(tok, "put", now)
		if !ok || cl.TitleID != cfg.Title {
			http.Error(w, "invalid upload token", http.StatusUnauthorized)
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, maxEntityFileBytes+1))
		if err != nil {
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		if len(data) > maxEntityFileBytes {
			http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
			return
		}
		if _, err := s.state.putEntityFile(r.Context(), cl.TitleID, cl.AccountID, cl.EntityID, cl.FileName, data, true, now); err != nil {
			http.Error(w, "store failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
	case http.MethodGet:
		cl, ok := s.verifyFileBlobToken(tok, "get", now)
		if !ok || cl.TitleID != cfg.Title {
			http.Error(w, "invalid download token", http.StatusUnauthorized)
			return
		}
		rec, found, err := s.state.getEntityFile(r.Context(), cl.TitleID, cl.AccountID, cl.FileName)
		if err != nil || !found {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rec.Content)
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
