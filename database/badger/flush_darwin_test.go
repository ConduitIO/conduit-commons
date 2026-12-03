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

//go:build darwin

package badger

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"golang.org/x/sys/unix"
)

// fsyncStub replaces the F_FULLFSYNC call for one test. The real call is made
// unless an error is set, so the counter observes real wiring.
type fsyncStub struct {
	n   atomic.Int32
	err atomic.Pointer[error]
}

func (s *fsyncStub) failWith(err error) { s.err.Store(&err) }

func stubFullFsync(t *testing.T) *fsyncStub {
	t.Helper()
	s := &fsyncStub{}
	orig := fcntlFullFsync
	fcntlFullFsync = func(fd uintptr) error {
		s.n.Add(1)
		if e := s.err.Load(); e != nil {
			return *e
		}
		return orig(fd)
	}
	t.Cleanup(func() { fcntlFullFsync = orig })
	return s
}

func openForTest(t *testing.T, opts ...Option) *DB {
	t.Helper()
	db, err := New(zerolog.Nop(), filepath.Join(t.TempDir(), "badger.db"), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// openStubbed opens a store and returns it with the stub's counter reset past
// the probe New runs.
func openStubbed(t *testing.T, opts ...Option) (*DB, *fsyncStub) {
	t.Helper()
	s := stubFullFsync(t)
	db := openForTest(t, opts...)
	s.n.Store(0)
	return db, s
}

// TestDarwinFullFsync_IssuedAfterCommit fails when the store does not issue
// F_FULLFSYNC after a commit (conduit#3470, macOS: msync alone does not flush
// the drive cache), and when the opt-out stops skipping it.
func TestDarwinFullFsync_IssuedAfterCommit(t *testing.T) {
	ctx := context.Background()
	t.Run("transaction commit", func(t *testing.T) {
		is := is.New(t)
		db, n := openStubbed(t)
		txn, txCtx, err := db.NewTransaction(ctx, true)
		is.NoErr(err)
		is.NoErr(db.Set(txCtx, "k", []byte("v")))
		is.Equal(n.n.Load(), int32(0)) // staging a write flushes nothing
		is.NoErr(txn.Commit())
		is.Equal(n.n.Load(), int32(1))
	})
	t.Run("set outside a transaction", func(t *testing.T) {
		is := is.New(t)
		db, n := openStubbed(t)
		is.NoErr(db.Set(ctx, "k", []byte("v")))
		is.Equal(n.n.Load(), int32(1))
	})
	t.Run("opt-out skips it", func(t *testing.T) {
		is := is.New(t)
		db, n := openStubbed(t, AllowUnsyncedCommits())
		txn, txCtx, err := db.NewTransaction(ctx, true)
		is.NoErr(err)
		is.NoErr(db.Set(txCtx, "k", []byte("v")))
		is.NoErr(txn.Commit())
		is.NoErr(db.Set(ctx, "k2", []byte("v")))
		is.Equal(n.n.Load(), int32(0))
	})
}

// TestDarwinFullFsync_FailureIsReturned fails when a flush error is swallowed:
// the caller would then release an upstream ack for a commit that may be lost.
func TestDarwinFullFsync_FailureIsReturned(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("injected F_FULLFSYNC failure")

	t.Run("transaction commit", func(t *testing.T) {
		is := is.New(t)
		db, stub := openStubbed(t)
		stub.failWith(boom)
		txn, txCtx, err := db.NewTransaction(ctx, true)
		is.NoErr(err)
		is.NoErr(db.Set(txCtx, "k", []byte("v")))
		is.True(errors.Is(txn.Commit(), boom))
	})
	t.Run("set outside a transaction", func(t *testing.T) {
		is := is.New(t)
		db, stub := openStubbed(t)
		stub.failWith(boom)
		is.True(errors.Is(db.Set(ctx, "k", []byte("v")), boom))
	})
}

// TestDarwinFullFsync_UnsupportedFailsClosed fails if the store falls back to
// plain fsync (not power-loss durable on macOS) or opens on a volume where
// F_FULLFSYNC does not work.
func TestDarwinFullFsync_UnsupportedFailsClosed(t *testing.T) {
	ctx := context.Background()
	t.Run("New refuses, naming the opt-out", func(t *testing.T) {
		is := is.New(t)
		stub := stubFullFsync(t)
		stub.failWith(unix.ENOTSUP)
		_, err := New(zerolog.Nop(), filepath.Join(t.TempDir(), "badger.db"))
		is.True(errors.Is(err, ErrDurabilityUnsupported))
		is.True(strings.Contains(err.Error(), "BADGER_DURABILITY_UNSUPPORTED"))
		is.True(strings.Contains(err.Error(), "AllowUnsyncedCommits()"))
		is.Equal(stub.n.Load(), int32(1)) // no fallback retry
	})
	t.Run("New refuses on another probe error", func(t *testing.T) {
		is := is.New(t)
		stubFullFsync(t).failWith(unix.EIO)
		_, err := New(zerolog.Nop(), filepath.Join(t.TempDir(), "badger.db"))
		is.True(errors.Is(err, unix.EIO))
	})
	t.Run("opt-out opens without probing", func(t *testing.T) {
		is := is.New(t)
		stub := stubFullFsync(t)
		stub.failWith(unix.ENOTSUP)
		db := openForTest(t, AllowUnsyncedCommits())
		is.NoErr(db.Set(ctx, "k", []byte("v")))
		is.Equal(stub.n.Load(), int32(0))
	})
	t.Run("ENOTSUP at commit is an error, not a fallback", func(t *testing.T) {
		is := is.New(t)
		db, stub := openStubbed(t)
		stub.failWith(unix.ENOTSUP)
		txn, txCtx, err := db.NewTransaction(ctx, true)
		is.NoErr(err)
		is.NoErr(db.Set(txCtx, "k", []byte("v")))
		is.True(errors.Is(txn.Commit(), unix.ENOTSUP))
		is.True(errors.Is(db.Set(ctx, "k2", []byte("v")), unix.ENOTSUP))
	})
}
