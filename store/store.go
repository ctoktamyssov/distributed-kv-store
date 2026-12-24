package store

import (
	"fmt"
	"sync"

	"kvstore/wal"
)

// Store is a thread-safe key-value store whose writes are made durable
// by a write-ahead log.
//
// Every change follows the same rule: log first, then apply. Live writes
// and startup replay both change the map through apply, so a replayed log
// always rebuilds exactly the state that the live writes produced.
type Store struct {
	mu     sync.Mutex // TODO later: would sync.RWMutex be better? Why?
	data   map[string]string
	wal    *wal.WAL
	closed bool
}

// Open loads the store from the log at path (creating it if needed) and
// returns a store ready for reads and writes.
func Open(path string, policy wal.SyncPolicy) (*Store, error) {
	s := &Store{
		data: make(map[string]string),
	}

	// wal.Open replays every record in the log into s.apply before it
	// returns, so by the time we get w back, s.data is fully rebuilt.
	// No lock is needed here: nobody else can see s yet.
	w, err := wal.Open(path, policy, s.apply)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	s.wal = w
	return s, nil
}

// apply changes the in-memory map to reflect one record. It is the ONLY
// code that modifies s.data.
//
// The caller must hold s.mu, or be the only one with access to s (as
// during Open).
func (s *Store) apply(r wal.Record) error {
	switch r.Op {
	case wal.OpSet:
		s.data[string(r.Key)] = string(r.Value)
	case wal.OpDel:
		delete(s.data, string(r.Key))
	default:
		return fmt.Errorf("store: unknown op %d", r.Op)
	}
	return nil
}

func (s *Store) Get(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	val, ok := s.data[key]
	return val, ok
}

// Set stores value under key. When it returns nil, the write is in the
// log (and on disk, if the sync policy says so).
func (s *Store) Set(key, value string) error {
	return s.write(wal.Record{Op: wal.OpSet, Key: []byte(key), Value: []byte(value)})
}

// Delete removes key. Deleting a missing key is not an error.
func (s *Store) Delete(key string) error {
	return s.write(wal.Record{Op: wal.OpDel, Key: []byte(key)})
}

// write logs r, then applies it. The lock is held across both steps so
// the order of records in the log always matches the order of changes
// to the map.
func (s *Store) write(r wal.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.wal.Append(r); err != nil {
		// Not logged means not applied: the map never gets ahead of the log.
		return fmt.Errorf("store: %w", err)
	}
	return s.apply(r)
}

// Close flushes and closes the log. Calling it more than once is safe.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true
	return s.wal.Close()
}
