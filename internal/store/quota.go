// SPDX-FileCopyrightText: 2026 Philipp Schröer
// SPDX-License-Identifier: MIT
package store

import (
	"context"
	"encoding/json"
	"github.com/jackc/pgx/v5"
)

func init() {
	registerSchema(`CREATE TABLE IF NOT EXISTS provider_quota(host text PRIMARY KEY, state jsonb NOT NULL DEFAULT '{}');`)
}

// UpdateQuota serializes short ledger updates, never network calls or sleeps.
func (s *Store) UpdateQuota(ctx context.Context, host string, change func([]byte) ([]byte, error)) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO provider_quota(host) VALUES($1) ON CONFLICT DO NOTHING`, host); err != nil {
			return err
		}
		var raw json.RawMessage
		if err := tx.QueryRow(ctx, `SELECT state FROM provider_quota WHERE host=$1 FOR UPDATE`, host).Scan(&raw); err != nil {
			return err
		}
		next, err := change(raw)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE provider_quota SET state=$2 WHERE host=$1`, host, json.RawMessage(next))
		return err
	})
}
