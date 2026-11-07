package store

import (
	"context"
	"database/sql"
)

// SetMeta stores (or overwrites) a JSON snapshot in kv_meta. The old server
// used this table for the upstream quota cache, the rate-limit resume state and
// the legacy data-import marker.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	t := upsertTable{
		name:    "kv_meta",
		cols:    []string{"key", "value"},
		pk:      []string{"key"},
		updates: []string{"value = {x}value"},
	}
	_, err := s.DB.ExecContext(ctx, s.insertSQL(t, 1), key, value)
	return err
}

// GetMeta reads a kv_meta value. found=false also covers a nil database row.
func (s *Store) GetMeta(ctx context.Context, key string) (value string, found bool, err error) {
	q := "SELECT value FROM kv_meta WHERE " + s.ident("key") + " = ?"
	err = s.DB.QueryRowContext(ctx, s.rebind(q), key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// DeleteMeta removes a kv_meta value; deleting a missing key is not an error.
func (s *Store) DeleteMeta(ctx context.Context, key string) error {
	q := "DELETE FROM kv_meta WHERE " + s.ident("key") + " = ?"
	_, err := s.DB.ExecContext(ctx, s.rebind(q), key)
	return err
}

// withTx runs fn inside one transaction with a bounded write timeout and the
// Store's single-writer lock, which keeps accounting and admin writes ordered.
func (s *Store) withTx(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
	wctx, cancel := context.WithTimeout(ctx, s.writeTimeout())
	defer cancel()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.DB.BeginTx(wctx, nil)
	if err != nil {
		return err
	}
	if err := fn(wctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// trimSQL returns the "keep newest N rows" tail statement for tables that have
// an AUTOINCREMENT id (errors, audit_log, quota_adjust_history). MySQL refuses
// to reference the target table in a subquery, so a derived table is used there.
func (s *Store) trimSQL(table string, keep int) string {
	if s.dialectName() == "mysql" {
		return "DELETE FROM " + table + " WHERE id NOT IN (SELECT id FROM (SELECT id FROM " + table +
			" ORDER BY id DESC LIMIT " + itoa(keep) + ") AS keep_rows)"
	}
	return "DELETE FROM " + table + " WHERE id NOT IN (SELECT id FROM " + table +
		" ORDER BY id DESC LIMIT " + itoa(keep) + ")"
}

func itoa(v int) string {
	// small positive ints only; avoids importing strconv in several files
	if v == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
