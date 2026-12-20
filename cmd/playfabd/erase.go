package main

import "context"

// erase removes every title-player row of the OpenPak account (card openpak/prds#120): the
// PlayFab id and entity id minted for it on each title. Idempotent; other accounts are untouched.
// The PlayFab session tokens already issued are HMAC credentials that carry the ids, are never
// stored, and stop being accepted because the row they are checked against is gone.
func (s *store) erase(ctx context.Context, account string) (int, error) {
	total := 0
	for _, q := range []string{
		`DELETE FROM playfab_entity_files WHERE lower(account_id) = lower($1)`,
		`DELETE FROM playfab_platform_links WHERE lower(account_id) = lower($1)`,
		`DELETE FROM playfab_user_data WHERE lower(account_id) = lower($1)`,
		`DELETE FROM playfab_friends WHERE lower(account_id) = lower($1)`,
		`DELETE FROM playfab_players WHERE lower(account_id) = lower($1)`,
	} {
		t, err := s.pool.Exec(ctx, q, account)
		if err != nil {
			return total, err
		}
		total += int(t.RowsAffected())
	}
	return total, nil
}
