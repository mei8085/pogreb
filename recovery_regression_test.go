package pogreb

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// segmentFileBytes returns the total size in bytes of all data segment files
// (*.psg) in dir.
func segmentFileBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var total int64
	matches, err := filepath.Glob(filepath.Join(dir, "*"+segmentExt))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range matches {
		fi, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		total += fi.Size()
	}
	return total
}

// reopenAfterCrash creates the lock file left behind by an unclean shutdown and
// opens the database, so Open runs recovery.
func reopenAfterCrash(t *testing.T, dir string, opts *Options) *DB {
	t.Helper()
	if err := touchFile(filepath.Join(dir, lockName)); err != nil {
		t.Fatal(err)
	}
	db, err := Open(dir, opts)
	if err != nil {
		t.Fatalf("Open after simulated crash: %v", err)
	}
	return db
}

// TestRecoveryReplayDoesNotRewriteLog verifies that recovery only rebuilds the
// index and never appends records to the data log. Repeated crash recoveries
// with no new writes must keep the total data-segment size constant, and the
// original commit order (including deletes followed by later writes) must be
// preserved.
func TestRecoveryReplayDoesNotRewriteLog(t *testing.T) {
	dir := t.TempDir()
	opts := &Options{maxSegmentSize: 1024}

	db, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}

	const n = 64
	for i := 0; i < n; i++ {
		key := []byte{byte(i)}
		if err := db.Put(key, []byte(fmt.Sprintf("value-%02d", i))); err != nil {
			t.Fatal(err)
		}
	}
	// A confirmed delete.
	if err := db.Delete([]byte{1}); err != nil {
		t.Fatal(err)
	}
	// A confirmed delete followed by a later write to the same key.
	if err := db.Delete([]byte{2}); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte{2}, []byte("written-after-delete")); err != nil {
		t.Fatal(err)
	}
	// Another confirmed delete.
	if err := db.Delete([]byte{3}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// 64 puts, keys 1 and 3 permanently deleted, key 2 re-created after delete.
	const wantCount = n - 2
	wantKey2 := []byte("written-after-delete")
	initialBytes := segmentFileBytes(t, dir)

	for cycle := 1; cycle <= 3; cycle++ {
		db = reopenAfterCrash(t, dir, opts)

		if got := db.Count(); got != wantCount {
			t.Fatalf("cycle %d: Count=%d, want %d", cycle, got, wantCount)
		}
		for _, deleted := range []byte{1, 3} {
			v, err := db.Get([]byte{deleted})
			if err != nil {
				t.Fatalf("cycle %d: Get deleted key %d: %v", cycle, deleted, err)
			}
			if v != nil {
				t.Fatalf("cycle %d: deleted key %d resurfaced with value %q", cycle, deleted, v)
			}
		}
		if v, err := db.Get([]byte{2}); err != nil || string(v) != string(wantKey2) {
			t.Fatalf("cycle %d: key 2 (delete then later write) = %q, err=%v; want %q", cycle, v, err, wantKey2)
		}
		for i := 4; i < n; i++ {
			want := []byte(fmt.Sprintf("value-%02d", i))
			v, err := db.Get([]byte{byte(i)})
			if err != nil {
				t.Fatalf("cycle %d: Get key %d: %v", cycle, i, err)
			}
			if string(v) != string(want) {
				t.Fatalf("cycle %d: key %d = %q, want %q", cycle, i, v, want)
			}
		}

		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		if got := segmentFileBytes(t, dir); got != initialBytes {
			t.Fatalf("cycle %d: data segment bytes changed from %d to %d after recovery", cycle, initialBytes, got)
		}
	}
}

// TestRecoveryTruncatedTailDoesNotResurrectOldValues ensures a torn/partial
// record at the end of a segment is truncated to the last valid record and
// that recovering again neither grows the segments nor brings back older
// values that were superseded or deleted.
func TestRecoveryTruncatedTailDoesNotResurrectOldValues(t *testing.T) {
	dir := t.TempDir()

	db, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("k"), []byte("old-value")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("k")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("k"), []byte("new-value")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	segs, err := filepath.Glob(filepath.Join(dir, "*"+segmentExt))
	if err != nil || len(segs) != 1 {
		t.Fatalf("expected exactly one segment, got %v (err=%v)", segs, err)
	}
	// Append a partial record header/body (torn write).
	if err := appendFile(segs[0], []byte{1, 0, 1, 0, 0, 0, 'k', 1, 1}); err != nil {
		t.Fatal(err)
	}

	db = reopenAfterCrash(t, dir, nil)
	if v, err := db.Get([]byte("k")); err != nil || string(v) != "new-value" {
		t.Fatalf("recovery with torn tail: k=%q err=%v; want %q", v, err, "new-value")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	stableBytes := segmentFileBytes(t, dir)

	// A second crash recovery with no new writes must be a no-op for the files.
	db = reopenAfterCrash(t, dir, nil)
	if v, err := db.Get([]byte("k")); err != nil || string(v) != "new-value" {
		t.Fatalf("second recovery: k=%q err=%v; want %q", v, err, "new-value")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if got := segmentFileBytes(t, dir); got != stableBytes {
		t.Fatalf("segment bytes changed across repeated recovery: %d -> %d", stableBytes, got)
	}
}

// TestDeletePersistsWithoutRecovery checks that a normal delete followed by a
// clean close and a normal (non-crash) reopen remains persisted via the index.
func TestDeletePersistsWithoutRecovery(t *testing.T) {
	dir := t.TempDir()

	db, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("a"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("b"), []byte("2")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// No lock file: clean shutdown path, index is loaded directly.
	db, err = Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if db.Count() != 1 {
		t.Fatalf("Count=%d want 1", db.Count())
	}
	if v, err := db.Get([]byte("a")); err != nil || v != nil {
		t.Fatalf("persisted delete: a=%q err=%v", v, err)
	}
	if v, err := db.Get([]byte("b")); err != nil || string(v) != "2" {
		t.Fatalf("surviving key b=%q err=%v", v, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}
