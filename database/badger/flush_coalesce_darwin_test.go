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
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// waitBlockedOnFlushLock waits until n goroutines are parked on the flusher's
// mutex, so arrival order is fixed without sleeps.
func waitBlockedOnFlushLock(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		buf := make([]byte, 1<<20)
		s := string(buf[:runtime.Stack(buf, true)])
		c := 0
		for _, g := range strings.Split(s, "\n\n") {
			if strings.Contains(g, "sync.(*Mutex).Lock") && strings.Contains(g, "newFlusher.func") {
				c++
			}
		}
		if c >= n {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("timed out waiting for %d waiters", n)
}

// A commit that lands while a flush is already running must get a flush that
// started after it, not the in-flight one's result.
func TestDarwinFullFsync_InFlightFlushDoesNotCoverLaterArrival(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	orig := fcntlFullFsync
	fcntlFullFsync = func(uintptr) error {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return nil
	}
	t.Cleanup(func() { fcntlFullFsync = orig })
	flush, closeFn, err := newFlusher(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()

	aDone := make(chan error, 1)
	go func() { aDone <- flush() }()
	<-entered // A's flush is in the syscall
	bDone := make(chan error, 1)
	go func() { bDone <- flush() }() // B's commit completed after A's flush started
	waitBlockedOnFlushLock(t, 1)
	close(release)
	if err := <-aDone; err != nil {
		t.Fatal(err)
	}
	if err := <-bDone; err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("F_FULLFSYNC calls = %d, want 2: B was covered by a flush that started before its commit", got)
	}
}

// Waiters that arrived before a flush started share that flush; a failure is
// delivered to each of them, and a caller arriving after it gets a fresh flush,
// not the stale error.
func TestDarwinFullFsync_ErrorToCoveredWaitersOnly(t *testing.T) {
	boom := errors.New("boom")
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	orig := fcntlFullFsync
	fcntlFullFsync = func(uintptr) error {
		switch calls.Add(1) {
		case 1: // A's flush: hold it so B and C queue behind it
			close(entered)
			<-release
			return nil
		case 2: // the flush covering B and C fails
			return boom
		}
		return nil
	}
	t.Cleanup(func() { fcntlFullFsync = orig })
	flush, closeFn, err := newFlusher(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()

	aDone := make(chan error, 1)
	go func() { aDone <- flush() }()
	<-entered
	bDone, cDone := make(chan error, 1), make(chan error, 1)
	go func() { bDone <- flush() }()
	go func() { cDone <- flush() }()
	waitBlockedOnFlushLock(t, 2)
	close(release)
	if err := <-aDone; err != nil {
		t.Fatalf("A: %v", err)
	}
	if err := <-bDone; !errors.Is(err, boom) {
		t.Fatalf("B: got %v, want boom", err)
	}
	if err := <-cDone; !errors.Is(err, boom) {
		t.Fatalf("C: got %v, want boom", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2 (B and C coalesced)", got)
	}
	if err := flush(); err != nil { // D arrives after: fresh flush, no stale error
		t.Fatalf("D: got stale %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("calls = %d, want 3", got)
	}
}
