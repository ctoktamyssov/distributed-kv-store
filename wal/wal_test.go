package wal

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// makeRecord builds a predictable record for test i: key3 → val3, etc.
func makeRecord(i int) Record {
	return Record{
		Op:    OpSet,
		Key:   []byte(fmt.Sprintf("key%d", i)),
		Value: []byte(fmt.Sprintf("val%d", i)),
	}
}

// reopen opens the WAL at path and returns every record replay found.
func reopen(t *testing.T, path string) (*WAL, []Record) {
	t.Helper()
	var got []Record
	w, err := Open(path, SyncNever, func(r Record) error {
		got = append(got, r)
		return nil
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return w, got
}

func TestReopenReplaysEverything(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.wal")

	w, _ := reopen(t, path)
	for i := 0; i < 100; i++ {
		if err := w.Append(makeRecord(i)); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, got := reopen(t, path)
	defer w.Close()

	if len(got) != 100 {
		t.Fatalf("replayed %d records, want 100", len(got))
	}
	for i, r := range got {
		want := makeRecord(i)
		if r.Op != want.Op || !bytes.Equal(r.Key, want.Key) || !bytes.Equal(r.Value, want.Value) {
			t.Errorf("record %d = {%d %q %q}, want {%d %q %q}",
				i, r.Op, r.Key, r.Value, want.Op, want.Key, want.Value)
		}
	}
}

func TestTornTailIsTruncated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.wal")

	// Write 3 records.
	w, _ := reopen(t, path)
	for i := 0; i < 3; i++ {
		if err := w.Append(makeRecord(i)); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	w.Close()

	// Fake a crash: chop the last 3 bytes off record 3.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()-3); err != nil {
		t.Fatal(err)
	}

	// Reopen: only the 2 complete records should come back.
	w, got := reopen(t, path)
	if len(got) != 2 {
		t.Fatalf("after crash: replayed %d records, want 2", len(got))
	}

	// And the file should have been cut back to exactly the end of record 2.
	wantSize := int64(len(Encode(makeRecord(0))) + len(Encode(makeRecord(1))))
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != wantSize {
		t.Fatalf("file size = %d, want %d", info.Size(), wantSize)
	}

	// New writes must land right after record 2, not after garbage.
	if err := w.Append(makeRecord(99)); err != nil {
		t.Fatalf("Append after recovery: %v", err)
	}
	w.Close()

	w, got = reopen(t, path)
	defer w.Close()
	if len(got) != 3 {
		t.Fatalf("after new write: replayed %d records, want 3", len(got))
	}
	if !bytes.Equal(got[2].Key, []byte("key99")) {
		t.Errorf("third record key = %q, want %q", got[2].Key, "key99")
	}
}

func TestAppendAfterCloseFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.wal")

	w, _ := reopen(t, path)
	w.Close()

	err := w.Append(makeRecord(0))
	if err == nil {
		t.Fatal("Append after Close succeeded, want an error")
	}
	if !errors.Is(err, os.ErrClosed) {
		t.Errorf("err = %v, want one wrapping os.ErrClosed", err)
	}
}

// --- batch mode -------------------------------------------------------------

// openBatch opens an empty WAL in batch mode, with syncLoop running.
func openBatch(t *testing.T) (*WAL, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.wal")
	w, err := Open(path, SyncBatch, func(Record) error { return nil })
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return w, path
}

func (w *WAL) isDirty() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.dirty
}

func TestBatchReplaysEverything(t *testing.T) {
	w, path := openBatch(t)
	for i := 0; i < 100; i++ {
		if err := w.Append(makeRecord(i)); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, got := reopen(t, path)
	defer w.Close()
	if len(got) != 100 {
		t.Fatalf("replayed %d records, want 100", len(got))
	}
}

// TestBatchSyncsInBackground checks that syncLoop notices an Append and
// syncs it without anyone calling Sync.
func TestBatchSyncsInBackground(t *testing.T) {
	w, _ := openBatch(t)
	defer w.Close()

	if err := w.Append(makeRecord(0)); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if !w.isDirty() {
		t.Fatal("dirty = false right after Append, want true")
	}

	// Poll instead of sleeping a fixed time, so a slow machine doesn't make
	// the test flaky. syncLoop should clear dirty within one batchInterval.
	deadline := time.Now().Add(2 * time.Second)
	for w.isDirty() {
		if time.Now().After(deadline) {
			t.Fatal("dirty still true after 2s: syncLoop never synced")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestBatchCloseDoesNotHang checks that Close stops syncLoop and returns.
// If close(done) or wg.Wait were wrong, Close would block forever.
func TestBatchCloseDoesNotHang(t *testing.T) {
	w, _ := openBatch(t)
	if err := w.Append(makeRecord(0)); err != nil {
		t.Fatalf("Append: %v", err)
	}

	closed := make(chan error, 1)
	go func() { closed <- w.Close() }()

	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return within 2s")
	}
}

// TestBatchConcurrentAppends has many goroutines appending while syncLoop
// runs in the background. Run with -race to check the locking.
func TestBatchConcurrentAppends(t *testing.T) {
	w, path := openBatch(t)

	const goroutines, each = 10, 100
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if err := w.Append(makeRecord(g*each + i)); err != nil {
					t.Error(err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, got := reopen(t, path)
	defer w.Close()
	if len(got) != goroutines*each {
		t.Fatalf("replayed %d records, want %d", len(got), goroutines*each)
	}
}

// go test -bench=. ./wal/
func BenchmarkAppendAlways(b *testing.B) { benchAppend(b, SyncAlways) }
func BenchmarkAppendBatch(b *testing.B)  { benchAppend(b, SyncBatch) }
func BenchmarkAppendNever(b *testing.B)  { benchAppend(b, SyncNever) }

func benchAppend(b *testing.B, p SyncPolicy) {
	path := filepath.Join(b.TempDir(), "bench.wal")
	w, err := Open(path, p, func(Record) error { return nil })
	if err != nil {
		b.Fatal(err)
	}

	// 3-byte key + 97-byte value = 100 bytes of data per record.
	rec := Record{Op: OpSet, Key: []byte("key"), Value: bytes.Repeat([]byte("v"), 97)}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := w.Append(rec); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()

	w.Close()
}
