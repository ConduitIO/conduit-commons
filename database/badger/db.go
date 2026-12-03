// Copyright © 2022 Meroxa, Inc.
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

package badger

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"github.com/conduitio/conduit-commons/database"
	"github.com/dgraph-io/badger/v4"
	"github.com/rs/zerolog"
)

// ErrWriteAbandoned is returned (wrapped together with ctx.Err()) by Set when
// its context ended after the write was handed to badger. Set has stopped
// waiting, but the write keeps going in the background: it either commits
// in full or not at all, and the caller cannot know which. See Set.
var ErrWriteAbandoned = errors.New("badger: stopped waiting for write, it may still complete")

// DB implements the database.DB interface for server persistence.
//
// DB is safe for concurrent use.
type DB struct {
	db *badger.DB

	// keyLocks orders Set calls (outside a transaction) per key, so a write
	// abandoned on context cancel can't land after a later write to the same
	// key. See Set.
	keyLocks keyLocks
	// inflight counts Set writes that are still running, including
	// abandoned ones. Close waits for them. closeMu and closed keep a Set
	// from adding to inflight once Close has started waiting.
	inflight sync.WaitGroup
	closeMu  sync.RWMutex
	closed   bool
	// commit commits a transaction. It is txn.Commit, swapped in tests to
	// simulate a write that blocks.
	commit func(*badger.Txn) error
	// flush makes a successful commit power-loss durable on platforms where
	// badger's own sync does not (macOS: F_FULLFSYNC). nil when the platform
	// needs nothing or AllowUnsyncedCommits was passed. closeFlush releases it.
	flush      func() error
	closeFlush func() error

	logger zerolog.Logger
	// abandoned and abandonedFailed count writes Set stopped waiting for,
	// and those of them whose commit then failed. See AbandonedWrites.
	abandoned       atomic.Uint64
	abandonedFailed atomic.Uint64
	// betweenStatsLoads runs between AbandonedWrites' two loads. Tests use
	// it to land a write in that window; it is nil otherwise.
	betweenStatsLoads func()
}

// AbandonedWriteStats counts writes whose caller stopped waiting
// (ErrWriteAbandoned) since the DB was opened.
type AbandonedWriteStats struct {
	// Abandoned is the number of writes Set returned ErrWriteAbandoned for.
	Abandoned uint64
	// Failed is how many of those failed to commit after Set returned, so
	// the key kept its old value. The rest committed, or are still running.
	// Failed <= Abandoned always holds. Abandoned can briefly count a write
	// that finished at the same moment its ctx ended and was reported to
	// the caller after all; that count is taken back right away.
	Failed uint64
}

// AbandonedWrites returns the abandoned-write counters. Each failure is
// also logged at error level, because no caller is left to see it.
func (d *DB) AbandonedWrites() AbandonedWriteStats {
	// Load Failed first. Every failure is counted after its write was
	// permanently counted as abandoned, so Abandoned read afterwards is at
	// least Failed. Loading in the other order lets a write be abandoned
	// and fail between the two loads, and the reader sees Failed > Abandoned.
	failed := d.abandonedFailed.Load()
	if d.betweenStatsLoads != nil {
		d.betweenStatsLoads()
	}
	return AbandonedWriteStats{
		Abandoned: d.abandoned.Load(),
		Failed:    failed,
	}
}

var _ database.DB = (*DB)(nil)

const codeDurabilityUnsupported = "BADGER_DURABILITY_UNSUPPORTED"

// ErrDurabilityUnsupported is returned (wrapped) by New when the store cannot
// make commits power-loss durable on this filesystem: today, macOS volumes
// that do not support fcntl(F_FULLFSYNC). The message carries the code
// BADGER_DURABILITY_UNSUPPORTED. Move the data directory to a local volume, or
// pass AllowUnsyncedCommits to accept losing recent commits on power loss.
var ErrDurabilityUnsupported = errors.New("badger: [" + codeDurabilityUnsupported +
	"] cannot make commits power-loss durable; use a local volume or open with AllowUnsyncedCommits()")

// Option customizes New.
type Option func(*badger.Options)

// AllowUnsyncedCommits opens the store with SyncWrites=false. A committed
// transaction then survives a process crash (SIGKILL) but NOT a power loss,
// kernel panic or hypervisor reset: the write sits in the page cache and the
// memory-mapped files until the OS flushes them, and an upstream ack released
// after such a commit can point past the position the store restores. Use it
// only when losing the tail of committed state on a machine crash is
// acceptable. The default is durable.
func AllowUnsyncedCommits() Option {
	return func(o *badger.Options) { o.SyncWrites = false }
}

// New returns a DB implementation that fulfills the Store interface.
//
// Durability: by default the store opens with SyncWrites=true, so
// Transaction.Commit (and a Set outside a transaction) returns only after the
// write is on stable storage. A position committed before an upstream ack was
// released is therefore still there after a power loss (invariants 1, 2, 3 and
// 5 of the Conduit data-integrity rules). The price is one fsync per commit.
// A failed fsync is returned by Commit.
//
// Platforms: badger syncs its WAL and value log with msync(MS_SYNC) on
// memory-mapped files. On Linux that reaches stable storage. On macOS it does
// not flush the drive's write cache, so after every successful commit the store
// also issues fcntl(F_FULLFSYNC) (one drive flush per commit), and Commit
// returns that call's error if it fails. There is no fallback to a plain fsync.
// New probes F_FULLFSYNC once and returns ErrDurabilityUnsupported if the
// volume does not support it; AllowUnsyncedCommits is the opt-out. Tested: the flush is issued after a
// commit and its failure is returned (flush_darwin_test.go). Not tested: an
// actual power cut, on any platform here. Pass AllowUnsyncedCommits to trade
// this away.
func New(l zerolog.Logger, path string, opts ...Option) (*DB, error) {
	opt := badger.DefaultOptions(path)
	// guard: badger-sync-writes-default tests=^TestNew_DurableByDefault$
	// Invariant 1/2/5: a commit is durable on return, not only process-crash safe.
	opt.SyncWrites = true
	for _, o := range opts {
		o(&opt)
	}
	opt.Logger = logger(l.With().Str("component", "badger.DB").Logger())

	db, err := badger.Open(opt)
	if err != nil {
		return nil, fmt.Errorf("badger: could not open db: %w", err)
	}

	var flush, closeFlush func() error
	if opt.SyncWrites { // false only under AllowUnsyncedCommits
		// guard: badger-darwin-fullfsync tests=^TestDarwinFullFsync_
		// Invariant 1/2/5: on macOS msync does not flush the drive cache.
		flush, closeFlush, err = newFlusher(opt.Dir)
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("badger: could not set up durable commits: %w", err)
		}
		if flush != nil {
			if err := probeFlusher(flush, opt.Dir); err != nil {
				_ = closeFlush()
				_ = db.Close()
				return nil, err
			}
		}
	}

	return &DB{
		flush:      flush,
		closeFlush: closeFlush,
		db:         db,
		keyLocks:   keyLocks{m: make(map[string]*keyLock)},
		logger:     l.With().Str("component", "badger.DB").Logger(),
		commit:     (*badger.Txn).Commit,
	}, nil
}

func (d *DB) Ping(context.Context) error {
	// Writing or reading data through any of the BadgerDB APIs
	// (transactions, batch writer etc.)
	// doesn't trigger a complete flush to disk, until the DB
	// is closed or keys are dropped.
	// The latter can be done in this ping, but it's a "heavy" operation
	// since it stops all writes, compacts the DB etc.
	// Hence, for now, we'll only check if the directory backing BadgerDB
	// is accessible.
	_, err := os.ReadDir(d.db.Opts().Dir)
	if err != nil {
		return fmt.Errorf("failed reading key data dir %s: %w", d.db.Opts().Dir, err)
	}

	_, err = os.ReadDir(d.db.Opts().ValueDir)
	if err != nil {
		return fmt.Errorf("failed reading value data dir %s: %w", d.db.Opts().ValueDir, err)
	}

	return nil
}

// NewTransaction starts a new transaction and returns a context that contains
// it. If the context is passed to other functions in this DB the transaction
// will be used for executing the operation.
func (d *DB) NewTransaction(ctx context.Context, update bool) (database.Transaction, context.Context, error) {
	txn := &transaction{Txn: d.db.NewTransaction(update), db: d}
	return txn, database.ContextWithTransaction(ctx, txn), nil
}

// transaction is a badger transaction whose Commit also runs the platform
// flush, so a caller's Commit is durable on return.
type transaction struct {
	*badger.Txn
	db *DB
}

// Commit commits the transaction and then flushes the drive cache where the
// platform needs it. A flush error is returned: the commit may be in the page
// cache only, so the caller must not release an ack for it.
func (t *transaction) Commit() error {
	if err := t.Txn.Commit(); err != nil {
		return err //nolint:wrapcheck // same error contract as badger.Txn.Commit
	}
	return t.db.flushAfterCommit()
}

// flushAfterCommit runs the platform flush, if any.
func (d *DB) flushAfterCommit() error {
	if d.flush == nil {
		return nil
	}
	if err := d.flush(); err != nil {
		return fmt.Errorf("badger: commit applied but not flushed to stable storage: %w", err)
	}
	return nil
}

// Close waits for Set writes still in flight, including ones whose caller
// stopped waiting (ErrWriteAbandoned), then flushes pending writes and closes
// the db. After Close returns, every abandoned write has either committed or
// failed, so a reopened db shows its final outcome.
func (d *DB) Close() error {
	d.closeMu.Lock()
	d.closed = true
	d.closeMu.Unlock()
	d.inflight.Wait()
	if d.closeFlush != nil {
		defer d.closeFlush() //nolint:errcheck // read-only directory handle
	}
	if err := d.db.Close(); err != nil {
		return fmt.Errorf("failed to close badger db: %w", err)
	}
	return nil
}

// Get finds the value corresponding to the key and returns it or an error.
// If the key doesn't exist an error is returned.
func (d *DB) Get(ctx context.Context, key string) ([]byte, error) {
	txn := d.getTxn(ctx)
	if txn == nil {
		// create new transaction just for this call
		txn = d.db.NewTransaction(false)
		defer txn.Discard()
	}
	return d.getWithTxn(txn, key)
}

func (d *DB) getWithTxn(txn *badger.Txn, key string) ([]byte, error) {
	item, err := txn.Get([]byte(key))
	if err != nil {
		if errors.Is(err, badger.ErrKeyNotFound) {
			err = database.ErrKeyNotExist // translate to internal error
		}
		return nil, fmt.Errorf("badger: could not get key %q: %w", key, err)
	}

	val, err := item.ValueCopy(nil)
	if err != nil {
		return nil, fmt.Errorf("badger: could not get value for key %q: %w", key, err)
	}

	return val, nil
}

// Set updates key to value. A nil value deletes the key; to store an empty
// value use an empty, non-nil slice.
//
// If ctx carries a transaction (see NewTransaction), the write is only staged
// in it, which does not block; the caller's Commit applies it.
//
// Otherwise Set writes and commits in its own transaction and honours ctx:
//
//   - If ctx ends before the write starts (including while waiting behind an
//     earlier write to the same key), Set returns ctx.Err() and nothing is
//     written.
//   - If ctx ends while the commit is running, Set returns an error that
//     matches both ErrWriteAbandoned and ctx.Err(). The commit keeps running
//     in the background and may still succeed. The caller must treat the key
//     as unknown: either the old value or the new one, never a mix.
//     Invariant 5: badger commits a transaction atomically, and on a crash
//     replay drops a transaction whose commit marker was not written, so the
//     key is never torn.
//     The background outcome is logged (error level if the commit failed)
//     and counted in AbandonedWrites.
//
// A Set does not start its write while an earlier Set to the same key is
// still running, abandoned or not; it waits, bounded by its own ctx. So an
// abandoned write can never land on top of a value written after it. Writes
// to different keys do not wait for each other. Close waits for abandoned
// writes to finish.
func (d *DB) Set(ctx context.Context, key string, value []byte) error {
	if txn := d.getTxn(ctx); txn != nil {
		return d.setWithTxn(txn, key, value)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("badger: did not set key %q: %w", key, err)
	}
	unlock, err := d.keyLocks.lock(ctx, key)
	if err != nil {
		return fmt.Errorf("badger: did not set key %q: %w", key, err)
	}
	// lock's select may pick the free lock even though ctx has ended, so
	// check again: a Set whose ctx ended before the write starts writes
	// nothing.
	if err := ctx.Err(); err != nil {
		unlock()
		return fmt.Errorf("badger: did not set key %q: %w", key, err)
	}

	d.closeMu.RLock()
	if d.closed {
		d.closeMu.RUnlock()
		unlock()
		return fmt.Errorf("badger: did not set key %q: %w", key, badger.ErrDBClosed)
	}
	d.inflight.Add(1)
	d.closeMu.RUnlock()

	// The goroutine owns the transaction and the key lock from here on, so
	// it can finish (or fail) the write after we stop waiting for it.
	// handoff decides, exactly once, who reports the outcome: the goroutine
	// hands it to Set (handoffDelivered), or Set gives up first
	// (handoffAbandoned) and the goroutine logs and counts it instead.
	var handoff atomic.Int32
	done := make(chan error, 1)
	go func() {
		defer d.inflight.Done()
		defer unlock()
		err := d.setAndCommit(key, value)
		if handoff.CompareAndSwap(handoffWaiting, handoffDelivered) {
			done <- err
			return
		}
		d.reportAbandoned(key, err)
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		// Count before the CAS, so a reader never sees Failed > Abandoned:
		// once Set wins, the goroutine may count a failure at any moment.
		d.abandoned.Add(1)
		if !handoff.CompareAndSwap(handoffWaiting, handoffAbandoned) {
			d.abandoned.Add(^uint64(0)) // not abandoned after all
			return <-done               // finished at the same moment; report what happened
		}
		return fmt.Errorf("badger: set key %q: %w: %w", key, ErrWriteAbandoned, ctx.Err())
	}
}

const (
	handoffWaiting int32 = iota
	handoffDelivered
	handoffAbandoned
)

// reportAbandoned records the outcome of a write whose caller already got
// ErrWriteAbandoned. Nobody else will see a failure, so it is logged at
// error level and counted.
func (d *DB) reportAbandoned(key string, err error) {
	if err != nil {
		d.abandonedFailed.Add(1)
		d.logger.Error().Err(err).Str("key", key).
			Msg("badger: abandoned write failed, the key keeps its previous value")
		return
	}
	d.logger.Info().Str("key", key).Msg("badger: abandoned write committed after its caller stopped waiting")
}

// setAndCommit writes key in a new transaction and commits it. The
// transaction is discarded if anything fails, so nothing is half-applied.
func (d *DB) setAndCommit(key string, value []byte) error {
	txn := d.db.NewTransaction(true)
	defer txn.Discard() // no-op after a successful Commit
	if err := d.setWithTxn(txn, key, value); err != nil {
		return err
	}
	commit := d.commit
	if commit == nil {
		commit = (*badger.Txn).Commit
	}
	if err := commit(txn); err != nil {
		return fmt.Errorf("badger: could not commit transaction setting key %q: %w", key, err)
	}
	if err := d.flushAfterCommit(); err != nil {
		return fmt.Errorf("badger: could not commit transaction setting key %q: %w", key, err)
	}
	return nil
}

// setWithTxn will update a key using the provided transaction.
func (d *DB) setWithTxn(txn *badger.Txn, key string, value []byte) error {
	// if we set the value to nothing, we're considering that a delete.
	// if we need to maintain an empty value, it should be an empty byte slice.
	if value == nil {
		err := txn.Delete([]byte(key))
		if err != nil {
			return fmt.Errorf("badger: could not delete key %q: %w", key, err)
		}
	} else {
		err := txn.Set([]byte(key), value)
		if err != nil {
			return fmt.Errorf("badger: could not set key %q: %w", key, err)
		}
	}
	return nil
}

// GetKeys will range over DB keys and return the ones with the given prefix.
func (d *DB) GetKeys(ctx context.Context, prefix string) ([]string, error) {
	txn := d.getTxn(ctx)
	if txn == nil {
		// create new transaction just for this call
		txn = d.db.NewTransaction(false)
		defer txn.Discard()
	}
	return d.getKeysWithTxn(txn, prefix)
}

// getKeysWithTxn will return keys with a prefix using the provided transaction.
func (d *DB) getKeysWithTxn(txn *badger.Txn, prefix string) ([]string, error) {
	opt := badger.DefaultIteratorOptions
	opt.Prefix = []byte(prefix)
	opt.PrefetchValues = false // only iterate keys
	it := txn.NewIterator(opt)
	defer it.Close()

	var results []string
	for it.Rewind(); it.Valid(); it.Next() {
		results = append(results, string(it.Item().Key()))
	}

	return results, nil
}

// getTxn takes the transaction out of the context and returns it. If the
// context does not contain a transaction it returns nil.
func (d *DB) getTxn(ctx context.Context) *badger.Txn {
	switch txn := database.TransactionFromContext(ctx).(type) {
	case *transaction:
		return txn.Txn
	case *badger.Txn:
		return txn
	}
	return nil
}

// keyLocks hands out one lock per key. Entries exist only while a lock is
// held or waited for, so the map does not grow with the key space.
type keyLocks struct {
	mu sync.Mutex
	m  map[string]*keyLock
}

type keyLock struct {
	ch   chan struct{} // capacity 1; holding the lock = a value in ch
	refs int           // holders plus waiters, guarded by keyLocks.mu
}

// lock acquires the lock for key, or returns ctx.Err() if ctx ends first.
// The returned func releases it and must be called exactly once.
func (k *keyLocks) lock(ctx context.Context, key string) (func(), error) {
	k.mu.Lock()
	if k.m == nil {
		k.m = make(map[string]*keyLock)
	}
	l, ok := k.m[key]
	if !ok {
		l = &keyLock{ch: make(chan struct{}, 1)}
		k.m[key] = l
	}
	l.refs++
	k.mu.Unlock()

	select {
	case l.ch <- struct{}{}:
		return func() {
			<-l.ch
			k.release(key, l)
		}, nil
	case <-ctx.Done():
		k.release(key, l)
		return nil, ctx.Err()
	}
}

func (k *keyLocks) release(key string, l *keyLock) {
	k.mu.Lock()
	defer k.mu.Unlock()
	l.refs--
	if l.refs == 0 {
		delete(k.m, key)
	}
}
