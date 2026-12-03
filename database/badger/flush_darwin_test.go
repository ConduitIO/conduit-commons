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
	"sync/atomic"
	"testing"

	"github.com/matryer/is"
	"github.com/rs/zerolog"
)

// stubFullFsync replaces the F_FULLFSYNC call for one test. The real call is
// still made unless fail is non-nil, so the counter observes real wiring.
func stubFullFsync(t *testing.T, fail error) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	orig := fcntlFullFsync
	fcntlFullFsync = func(fd uintptr) error {
		n.Add(1)
		if fail != nil {
			return fail
		}
		return orig(fd)
	}
	t.Cleanup(func() { fcntlFullFsync = orig })
	return &n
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

// TestDarwinFullFsync_IssuedAfterCommit fails when the store does not issue
// F_FULLFSYNC after a commit (conduit#3470, macOS: msync alone does not flush
// the drive cache), and when the opt-out stops skipping it.
func TestDarwinFullFsync_IssuedAfterCommit(t *testing.T) {
	ctx := context.Background()
	t.Run("transaction commit", func(t *testing.T) {
		is := is.New(t)
		n := stubFullFsync(t, nil)
		db := openForTest(t)
		txn, txCtx, err := db.NewTransaction(ctx, true)
		is.NoErr(err)
		is.NoErr(db.Set(txCtx, "k", []byte("v")))
		is.Equal(n.Load(), int32(0)) // staging a write flushes nothing
		is.NoErr(txn.Commit())
		is.Equal(n.Load(), int32(1))
	})
	t.Run("set outside a transaction", func(t *testing.T) {
		is := is.New(t)
		n := stubFullFsync(t, nil)
		db := openForTest(t)
		is.NoErr(db.Set(ctx, "k", []byte("v")))
		is.Equal(n.Load(), int32(1))
	})
	t.Run("opt-out skips it", func(t *testing.T) {
		is := is.New(t)
		n := stubFullFsync(t, nil)
		db := openForTest(t, AllowUnsyncedCommits())
		txn, txCtx, err := db.NewTransaction(ctx, true)
		is.NoErr(err)
		is.NoErr(db.Set(txCtx, "k", []byte("v")))
		is.NoErr(txn.Commit())
		is.NoErr(db.Set(ctx, "k2", []byte("v")))
		is.Equal(n.Load(), int32(0))
	})
}

// TestDarwinFullFsync_FailureIsReturned fails when a flush error is swallowed:
// the caller would then release an upstream ack for a commit that may be lost.
func TestDarwinFullFsync_FailureIsReturned(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("injected F_FULLFSYNC failure")

	t.Run("transaction commit", func(t *testing.T) {
		is := is.New(t)
		stubFullFsync(t, boom)
		db := openForTest(t)
		txn, txCtx, err := db.NewTransaction(ctx, true)
		is.NoErr(err)
		is.NoErr(db.Set(txCtx, "k", []byte("v")))
		is.True(errors.Is(txn.Commit(), boom))
	})
	t.Run("set outside a transaction", func(t *testing.T) {
		is := is.New(t)
		stubFullFsync(t, boom)
		db := openForTest(t)
		is.True(errors.Is(db.Set(ctx, "k", []byte("v")), boom))
	})
}
