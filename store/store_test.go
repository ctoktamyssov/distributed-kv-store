package store

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"kvstore/wal"
)

// --- helpers ---------------------------------------------------------------

// openAt opens a store backed by the log at path. It is closed
// automatically when the test ends (Close is safe to call twice, so tests
// may also close it themselves to simulate a restart).
func openAt(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path, wal.SyncNever)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// newStore opens a fresh, empty store in its own temp directory and
// returns it with the log path, so the test can reopen it later.
func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.wal")
	return openAt(t, path), path
}

// restart closes s and reopens the store from the same log, like a server
// shutting down and starting again.
func restart(t *testing.T, s *Store, path string) *Store {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return openAt(t, path)
}

func mustSet(t *testing.T, s *Store, key, value string) {
	t.Helper()
	if err := s.Set(key, value); err != nil {
		t.Fatalf("Set(%q, %q): %v", key, value, err)
	}
}

func mustDelete(t *testing.T, s *Store, key string) {
	t.Helper()
	if err := s.Delete(key); err != nil {
		t.Fatalf("Delete(%q): %v", key, err)
	}
}

func wantValue(t *testing.T, s *Store, key, want string) {
	t.Helper()
	v, ok := s.Get(key)
	if !ok || v != want {
		t.Fatalf("Get(%q) = %q, %v; want %q, true", key, v, ok, want)
	}
}

func wantMissing(t *testing.T, s *Store, key string) {
	t.Helper()
	if v, ok := s.Get(key); ok {
		t.Fatalf("Get(%q) = %q, true; want missing", key, v)
	}
}

// --- stage 1 behaviour (now with a WAL underneath) -------------------------

func TestSetGet(t *testing.T) {
	s, _ := newStore(t)
	mustSet(t, s, "foo", "bar")
	wantValue(t, s, "foo", "bar")
}

func TestGetMissing(t *testing.T) {
	s, _ := newStore(t)
	wantMissing(t, s, "missing")
}

func TestOverwrite(t *testing.T) {
	s, _ := newStore(t)
	mustSet(t, s, "foo", "one")
	mustSet(t, s, "foo", "two")
	wantValue(t, s, "foo", "two")
}

func TestEmptyValueIsNotMissing(t *testing.T) {
	s, _ := newStore(t)
	mustSet(t, s, "foo", "")
	wantValue(t, s, "foo", "")
}

func TestDelete(t *testing.T) {
	s, _ := newStore(t)
	mustSet(t, s, "foo", "bar")
	mustDelete(t, s, "foo")
	wantMissing(t, s, "foo")
}

func TestDeleteMissingIsNoop(t *testing.T) {
	s, _ := newStore(t)
	mustDelete(t, s, "never-existed") // must not panic or error
}

// TestConcurrent hammers the store from many goroutines. Run it with
// go test -race ./store to have the race detector check the locking.
func TestConcurrent(t *testing.T) {
	s, _ := newStore(t)
	var wg sync.WaitGroup

	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				key := fmt.Sprintf("key%d", j%10)
				// t.Fatal must not be called from another goroutine; t.Error is fine.
				if err := s.Set(key, fmt.Sprintf("v%d", n)); err != nil {
					t.Error(err)
					return
				}
				s.Get(key)
				if j%100 == 0 {
					if err := s.Delete(key); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}(i)
	}

	wg.Wait()
}

// --- stage 2: durability across restarts -----------------------------------

func TestPersistsAcrossRestart(t *testing.T) {
	s, path := newStore(t)
	mustSet(t, s, "name", "alice")
	mustSet(t, s, "city", "paris")

	s = restart(t, s, path)

	wantValue(t, s, "name", "alice")
	wantValue(t, s, "city", "paris")
}

func TestDeletePersists(t *testing.T) {
	s, path := newStore(t)
	mustSet(t, s, "foo", "bar")
	mustDelete(t, s, "foo")

	s = restart(t, s, path)

	// The log holds SET then DEL. Replay must apply both, in order.
	wantMissing(t, s, "foo")
}

func TestOverwritePersists(t *testing.T) {
	s, path := newStore(t)
	mustSet(t, s, "foo", "one")
	mustSet(t, s, "foo", "two")
	mustSet(t, s, "foo", "three")

	s = restart(t, s, path)

	// Only the last value should survive, which proves replay keeps order.
	wantValue(t, s, "foo", "three")
}

func TestRestartTwiceKeepsWritingAfterReplay(t *testing.T) {
	s, path := newStore(t)
	mustSet(t, s, "a", "1")

	s = restart(t, s, path)
	mustSet(t, s, "b", "2") // written after a replay

	s = restart(t, s, path)
	wantValue(t, s, "a", "1")
	wantValue(t, s, "b", "2")
}

func TestWriteAfterCloseFails(t *testing.T) {
	s, _ := newStore(t)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Set("foo", "bar"); err == nil {
		t.Fatal("Set after Close succeeded, want an error")
	}
	// A failed write must not change the map.
	wantMissing(t, s, "foo")
}
