# kvstore

A key-value store in Go, built in stages from a single-node
in-memory server up to a replicated Raft cluster.

Currently a single-node server whose writes survive crashes, using a
write-ahead log (WAL).

## Running

    go run . -port 6379 -data data -fsync always
    ncat localhost 6379

| Flag     | Default  | Meaning                                        |
|----------|----------|------------------------------------------------|
| `-port`  | `6379`   | port to listen on (localhost only)             |
| `-data`  | `data`   | directory that holds `wal.log`                 |
| `-fsync` | `always` | when to fsync: `always`, `batch`, or `never`   |

## Protocol

One command per line, one reply per line.

| Command         | Reply                      |
|-----------------|----------------------------|
| SET key value   | OK                         |
| GET key         | value, or NOT_FOUND        |
| DEL key         | OK                         |
| anything else   | ERR and a reason           |

`OK` means the write is in the log. If logging fails, the reply is
`ERR write failed` and the value in memory does not change.

## Stages

- [X] Stage 1: in-memory map over TCP
- [X] Stage 2: write-ahead log
- [ ] Stage 3: compaction
- [ ] Stage 4: on-disk values (Bitcask-style)
- [ ] Stage 5: leader election
- [ ] Stage 6: log replication
- [ ] Stage 7: chaos testing

## How the write-ahead log works

Every `SET` and `DEL` is appended to `wal.log` before the map changes.
On startup, the server replays the log from the beginning to rebuild
the map.

Each record is a 13-byte header followed by the key and value:

    [crc32 4B][op 1B][keyLen 4B][valLen 4B][key][value]

The checksum covers everything after itself. Lengths come first, so
keys and values can hold any bytes, including newlines.

### Why log first, then apply

If the map changed first, a client could read a value that a crash then
erased. With the log first, the map never holds anything the log
doesn't.

The store holds its lock across both steps, so the log and the map see
writes in the same order. Live writes and replay also share one `apply`
function, so a restart rebuilds the same state.

### Recovering from a torn write

A crash can leave half a record at the end of the file. Replay stops at
the first record that is incomplete or fails its checksum, and the file
is truncated to the end of the last good record.

Truncating matters. Without it, new records would land after the
garbage, and the next replay would stop before reaching them.

### What each fsync setting costs

A plain write only reaches the operating system's cache. `fsync` waits
until the data is on the disk itself.

| Policy   | Time per append | Relative | Can be lost in a power failure   |
|----------|-----------------|----------|----------------------------------|
| `always` | 291 µs          | 67x      | no acknowledged writes           |
| `batch`  | 5.1 µs          | 1.2x     | roughly the last 10 ms of writes |
| `never`  | 4.3 µs          | 1x       | whatever the OS hadn't flushed   |

Average of three runs with 100 bytes of data per record, on an
i7-7700 running Windows. These time the log alone, without the network.

All three policies survive the server process being killed, because the
OS still holds the written data. They differ only when the whole
machine goes down.

## Testing

    go test ./...                          # unit and restart tests
    go test -run '^$' -bench=. ./wal/      # fsync benchmarks
    go run ./cmd/crashtest -fsync always   # kill the server repeatedly

`crashtest` starts the server, writes to it, and kills it at a random
moment, 20 times over. After each restart it checks that every
acknowledged write is still there.

| Policy   | Acknowledged writes | Lost |
|----------|---------------------|------|
| `always` | 10,575              | 0    |
| `batch`  | 41,750              | 0    |
| `never`  | 47,582              | 0    |

This tests process crashes, not power loss.

## Design decisions

- **One goroutine per connection.** A blocked read on one client
  shouldn't stall the others, and goroutines are cheap enough to
  spend one per client.
- **Mutex lives inside `Store`, not the server.** No caller can forget
  to lock, and the store stays reusable when Raft (Stage 6) wraps it.
- **Plain `sync.Mutex` for now.** Writes hold the lock during log I/O,
  so with `always` a read can wait behind an fsync. `RWMutex` would let
  reads run together but would not remove that wait. Revisit with a
  benchmark.
- **A failed write or fsync is permanent.** After one, the log refuses
  all further writes until a restart. Retrying a failed fsync can report
  success even though the data was lost.
- **`always` is the default.** Losing data for speed should be a choice.

## Known limits

- The log grows forever, and startup slows down with it. Stage 3 fixes
  this.
- Corruption in the middle of the log drops every record after it.
- Values can't contain spaces, because the text protocol splits on
  them. The log format itself has no such limit.

## What broke

**Stage 1: concurrent map writes.** `TestConcurrent` runs 100 goroutines
doing `Set`/`Get`/`Delete` on 10 shared keys. With the locks removed it
crashes:

```
fatal error: concurrent map writes
```

The fix was a `sync.Mutex` in `Store`, taken at the top of every
method with `defer Unlock()`. Reads need the lock too, since a read
concurrent with a write is still a race.

**Stage 2: checking that the crash test can fail.** Making the store
skip the log for about 1 write in 500 was caught on the sixth run:

```
FAIL: run 6: LOST ACKNOWLEDGED WRITE: GET k85 = "r5-743", want "r5-771"
```
