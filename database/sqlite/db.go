// Copyright © 2024 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/conduitio/conduit-commons/database"
	"github.com/rs/zerolog"
	_ "modernc.org/sqlite" // import sqlite driver
)

type DB struct {
	db     *sql.DB
	logger zerolog.Logger
	table  string
}

var _ database.DB = (*DB)(nil)

// Option customizes New.
type Option func(*options)

type options struct {
	synchronous string
}

// AllowUnsyncedCommits opens the store with synchronous=NORMAL. In WAL mode a
// commit then survives a process crash but NOT a power loss or kernel panic:
// the WAL is synced at checkpoints, not at commit, so the newest commits can
// be rolled back. An upstream ack released after such a commit can point past
// the position the store restores. Use it only when losing the tail of
// committed state on a machine crash is acceptable. The default is durable.
func AllowUnsyncedCommits() Option {
	return func(o *options) { o.synchronous = "NORMAL" }
}

// New initializes the database structures needed by DB.
//
// Durability: by default every connection runs journal_mode=WAL with
// synchronous=FULL, so a committed transaction is on stable storage when
// Commit returns and survives a power loss (invariants 1, 2, 3 and 5 of the
// Conduit data-integrity rules). The database file stays consistent either
// way; FULL costs one WAL fsync per commit. On macOS fullfsync and
// checkpoint_fullfsync are also set, because there a plain fsync does not
// flush the drive cache; they are no-ops on Linux. Pass AllowUnsyncedCommits to trade
// this away.
func New(ctx context.Context, l zerolog.Logger, path, table string, opts ...Option) (*DB, error) {
	l = l.With().Str("component", "sqlite.DB").Logger()

	// guard: sqlite-synchronous-full-default tests=^TestNew_DurableByDefault$
	// Invariant 1/2/5: a commit is durable on return, not only process-crash safe.
	o := options{synchronous: "FULL"}
	for _, opt := range opts {
		opt(&o)
	}

	dbpath, err := dburl(path, o.synchronous)
	if err != nil {
		return nil, fmt.Errorf("failed to construct db path: %w", err)
	}
	l.Info().Ctx(ctx).Str("path", dbpath).Msg("opening sqlite database")

	db, err := sql.Open("sqlite", dbpath)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	query := fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %q (
			key TEXT CHECK(key != "") NOT NULL PRIMARY KEY,
			value BLOB
		)`,
		table,
	)
	if _, err := db.ExecContext(ctx, query); err != nil {
		return nil, fmt.Errorf("failed to init database: %w", err)
	}

	return &DB{
		logger: l,
		db:     db,
		table:  table,
	}, nil
}

// NewTransaction starts a new transaction. The `update` parameter controls the
// access mode ("read only" or "read write"). It returns the transaction as well
// as a context that contains the transaction. Passing the context in future
// calls to *DB will execute that action in that transaction.
func (d *DB) NewTransaction(ctx context.Context, update bool) (database.Transaction, context.Context, error) {
	tx, err := d.db.BeginTx(ctx, &sql.TxOptions{
		ReadOnly: !update,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to start transaction: %w", err)
	}

	txn := &Transaction{
		tx:     tx,
		logger: d.logger,
		ctx:    ctx,
	}

	return txn, database.ContextWithTransaction(ctx, txn), nil
}

// Close closes all open connections.
func (d *DB) Close() error {
	if err := d.db.Close(); err != nil {
		return fmt.Errorf("failed to close sqlite database: %w", err)
	}
	return nil
}

func (d *DB) Ping(ctx context.Context) error {
	if err := d.db.PingContext(ctx); err != nil {
		return fmt.Errorf("failed to ping sqlite database: %w", err)
	}
	return nil
}

// Set will store the value under the key. If value is `nil` we consider that a
// delete.
func (d *DB) Set(ctx context.Context, key string, v []byte) error {
	if v == nil {
		return d.delete(ctx, key)
	}
	return d.upsert(ctx, key, v)
}

func (d *DB) Get(ctx context.Context, key string) ([]byte, error) {
	var v []byte

	query := fmt.Sprintf("SELECT value FROM %q WHERE key = $1 LIMIT 1", d.table)
	if err := d.getQuerier(ctx).QueryRowContext(
		ctx, query, key,
	).Scan(&v); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return v, database.ErrKeyNotExist
		}
		return v, fmt.Errorf("failed to get key %q: %w", key, err)
	}

	return v, nil
}

func (d *DB) GetKeys(ctx context.Context, prefix string) ([]string, error) {
	var v string

	query := "SELECT ifnull(group_concat(key), '') AS keys FROM %q WHERE key LIKE '%s%%'"
	if err := d.getQuerier(ctx).QueryRowContext(
		ctx,
		fmt.Sprintf(query, d.table, prefix),
	).Scan(&v); err != nil {
		return nil, fmt.Errorf("failed to get keys with prefix %q: %w", prefix, err)
	}

	if v == "" {
		return nil, nil
	}

	return strings.Split(v, ","), nil
}

func (d *DB) upsert(ctx context.Context, key string, v []byte) error {
	query := fmt.Sprintf(`
		INSERT INTO %q (key, value) VALUES ($1, $2) ON CONFLICT(key)
			DO UPDATE SET value = $2`,
		d.table,
	)
	res, err := d.getQuerier(ctx).ExecContext(ctx, query, key, v)
	if err != nil {
		return fmt.Errorf("failed to set %q: %w", key, err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to retrieve affected rows: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("unexpected write result: %d", n)
	}

	return nil
}

func (d *DB) delete(ctx context.Context, key string) error {
	query := fmt.Sprintf("DELETE FROM %q WHERE key = $1", d.table)
	res, err := d.getQuerier(ctx).ExecContext(ctx, query, key)
	if err != nil {
		return fmt.Errorf("failed to delete %q: %w", key, err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to retrieve affected rows: %w", err)
	}

	if n == 0 {
		d.logger.Warn().Ctx(ctx).Str("key", key).Msg("zero rows deleted")
	}

	return nil
}

type querier interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// getQuerier tries to take the transaction out of the context, if it does not
// find a transaction it falls back directly to the sqlite connection.
func (d *DB) getQuerier(ctx context.Context) querier {
	txn := d.getTxn(ctx)
	if txn != nil {
		return txn.tx
	}
	return d.db
}

// getTxn takes the transaction out of the context and returns it. If the
// context does not contain a transaction it returns nil.
func (d *DB) getTxn(ctx context.Context) *Transaction {
	txn, ok := database.TransactionFromContext(ctx).(*Transaction)
	if !ok {
		return nil
	}
	return txn
}

func dburl(path, synchronous string) (string, error) {
	v := url.Values{}
	v.Add("_pragma", "journal_mode(WAL)")
	v.Add("_pragma", "synchronous("+synchronous+")")
	// fullfsync and checkpoint_fullfsync make SQLite use F_FULLFSYNC on macOS,
	// where a plain fsync does not flush the drive's write cache and
	// synchronous=FULL alone would not survive a power loss. No-ops elsewhere.
	v.Add("_pragma", "fullfsync(1)")
	v.Add("_pragma", "checkpoint_fullfsync(1)")
	v.Add("_pragma", "temp_store(MEMORY)")
	v.Add("_pragma", "busy_timeout(10000)")

	// N.B. By default all SQLite transactions are started as
	//      deferred. This can lead to some issues when the database
	//      is used concurrently. This sets the tx lock to take place
	//       immediately.
	v.Add("_txlock", "immediate")

	abspath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("failed to get absolute path: %w", err)
	}

	if err := os.MkdirAll(abspath, 0o700); err != nil {
		return "", fmt.Errorf("failed to create directories in path %s: %w", abspath, err)
	}

	u := url.URL{
		Scheme:   "file",
		Path:     filepath.Join(abspath, "conduit.db"),
		RawQuery: v.Encode(),
	}

	return u.String(), nil
}
