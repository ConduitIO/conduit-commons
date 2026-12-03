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
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// fcntlFullFsync issues fcntl(F_FULLFSYNC) on fd. It is a variable so tests
// can count or fail the call.
var fcntlFullFsync = func(fd uintptr) error {
	for {
		_, err := unix.FcntlInt(fd, unix.F_FULLFSYNC, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err //nolint:wrapcheck // wrapped by the caller
	}
}

// newFlusher returns the extra step that makes a badger commit power-loss
// durable on macOS, and a func that releases it.
//
// badger syncs its WAL and value log with msync(MS_SYNC) (ristretto
// z/mmap_darwin.go), which on macOS pushes the pages to the drive but does not
// flush the drive's write cache. Only fcntl(F_FULLFSYNC) does, so it runs after
// every successful commit. One file is enough: F_FULLFSYNC asks the drive to
// flush its whole write cache, not only the blocks of that file, so it also
// covers the WAL and value-log pages msync just wrote to the same volume. The
// directory is held open for the life of the DB to avoid an open per commit.
func newFlusher(dir string) (flush, closeFn func() error, err error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s for F_FULLFSYNC: %w", dir, err)
	}
	// Flushes are serialized and coalesced: a flush that starts after a commit
	// returned covers that commit, so waiters that arrived before it began
	// share its result (and its error). Without this, N concurrent commits
	// would block N OS threads in the syscall.
	var (
		mu      sync.Mutex
		arrived atomic.Uint64
		covered uint64 // highest arrival number a finished flush covers
		lastErr error  // result of that flush
	)
	flush = func() error {
		my := arrived.Add(1)
		mu.Lock()
		defer mu.Unlock()
		if covered >= my {
			return lastErr
		}
		start := arrived.Load()
		lastErr = doFlush(f, dir)
		covered = start
		return lastErr
	}
	return flush, f.Close, nil
}

func doFlush(f *os.File, dir string) error {
	{
		rc, err := f.SyscallConn()
		if err != nil {
			return fmt.Errorf("F_FULLFSYNC on %s: %w", dir, err)
		}
		var ferr error
		if cerr := rc.Control(func(fd uintptr) { ferr = fcntlFullFsync(fd) }); cerr != nil {
			return fmt.Errorf("F_FULLFSYNC on %s: %w", dir, cerr)
		}
		if ferr != nil && errors.Is(ferr, unix.ENOTSUP) {
			// Filesystems without F_FULLFSYNC (e.g. SMB): fall back to a
			// plain fsync and report its error, as the Go runtime does.
			ferr = f.Sync()
		}
		if ferr != nil {
			return fmt.Errorf("F_FULLFSYNC on %s: %w", dir, ferr)
		}
		return nil
	}
}
