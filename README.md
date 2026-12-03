# Conduit Commons

[![License](https://img.shields.io/badge/license-Apache%202-blue)](https://github.com/ConduitIO/conduit-commons/blob/main/LICENSE.md)
[![Test](https://github.com/ConduitIO/conduit-commons/actions/workflows/test.yml/badge.svg)](https://github.com/ConduitIO/conduit-commons/actions/workflows/test.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/conduitio/conduit-commons)](https://goreportcard.com/report/github.com/conduitio/conduit-commons)
[![Go Reference](https://pkg.go.dev/badge/github.com/conduitio/conduit-commons.svg)](https://pkg.go.dev/github.com/conduitio/conduit-commons)

Conduit Commons is a module containing shared code between
[Conduit](https://github.com/conduitio/conduit) and other related Conduit
repositories like [Conduit Connector SDK](https://github.com/conduitio/conduit-connector-sdk)
and [Conduit Processor SDK](https://github.com/conduitio/conduit-processor-sdk).

Check the [Go Reference](https://pkg.go.dev/github.com/conduitio/conduit-commons)
documentation for more information on the included packages.
## Property tests

Property tests use [rapid](https://pkg.go.dev/pgregory.net/rapid). Shared
generators for Avro schemas and values live in
[`schema/avro/avrotest`](schema/avro/avrotest), which other modules can import
from their tests. `go test` runs each property 100 times; set `RAPID_CHECKS`
(or pass `-rapid.checks`) to run more. A failure prints the `-rapid.seed` that
replays it. The `property-nightly` workflow runs every test whose name
contains `Property` with `RAPID_CHECKS=20000`.

## Durable state stores

`database/badger` and `database/sqlite` are durable on commit by default:
badger opens with `SyncWrites: true` and SQLite runs WAL with
`synchronous=FULL` (plus `fullfsync` and `checkpoint_fullfsync`, which make
macOS flush the drive cache), so `Commit` returns only after the write is on stable
storage and survives a power loss, not only a process crash. This costs one
fsync per commit (measured in
[ConduitIO/conduit#3477](https://github.com/ConduitIO/conduit/pull/3477)).
Both constructors take an `AllowUnsyncedCommits()` option that restores the
old process-crash-only behavior; it is for callers that accept losing the tail
of committed state on a machine crash. Postgres is unchanged.

Platforms: both stores are designed to be power-loss durable on Linux and
macOS. SQLite on macOS uses `F_FULLFSYNC` through the pragmas above. Badger
syncs its memory-mapped log files with `msync(MS_SYNC)`, which reaches stable
storage on Linux but does not flush the drive cache on macOS, so on macOS the
badger store also issues `fcntl(F_FULLFSYNC)` after every successful commit and
returns its error if it fails. There is no fallback to a plain `fsync`, which
does not flush the drive cache on macOS. `badger.New` probes `F_FULLFSYNC` once
and refuses to open (`ErrDurabilityUnsupported`, code
`BADGER_DURABILITY_UNSUPPORTED`) on a volume that does not support it; the
explicit opt-out is `AllowUnsyncedCommits()`. That costs one drive flush per
commit on macOS.

What is tested: the effective options and pragmas read back from an opened
store, and (macOS) that the flush is issued after each commit, skipped under
`AllowUnsyncedCommits()`, and that its failure is returned by `Commit`. What is
not: no test cuts power on either platform; the Linux and drive-cache behavior
rests on the measurements in the design doc and on the platform's documented
fsync semantics.
