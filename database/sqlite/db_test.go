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
	"testing"

	"github.com/conduitio/conduit-commons/database"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
)

func TestDB(t *testing.T) {
	is := is.New(t)

	db, err := New(
		context.Background(),
		zerolog.Nop(),
		t.TempDir(),
		"conduit_kv_test",
	)
	is.NoErr(err)
	database.AcceptanceTest(t, db)
}

// TestNew_DurableByDefault fails on a store that opens with synchronous=NORMAL:
// a commit would then not survive a power loss (conduit#3470). 2 is FULL,
// 1 is NORMAL. fullfsync and checkpoint_fullfsync must be on in both modes.
func TestNew_DurableByDefault(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		opts []Option
		want int
	}{
		"default":                {nil, 2},
		"allow unsynced commits": {[]Option{AllowUnsyncedCommits()}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			db, err := New(ctx, zerolog.Nop(), t.TempDir(), "kv", tc.opts...)
			is.NoErr(err)
			t.Cleanup(func() { _ = db.Close() })

			// The pragma is per connection; hold several at once to check
			// that every pooled connection got it, not only the first.
			var conns []*sql.Conn
			for i := 0; i < 4; i++ {
				c, err := db.db.Conn(ctx)
				is.NoErr(err)
				conns = append(conns, c)
			}
			for _, c := range conns {
				var got int
				is.NoErr(c.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&got))
				is.Equal(got, tc.want)
				var mode string
				is.NoErr(c.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode))
				is.Equal(mode, "wal")
				// macOS only flushes the drive cache with F_FULLFSYNC.
				for _, pragma := range []string{"fullfsync", "checkpoint_fullfsync"} {
					var on int
					is.NoErr(c.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&on))
					is.Equal(on, 1)
				}
				is.NoErr(c.Close())
			}
		})
	}
}
