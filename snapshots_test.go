package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSnapshotUndoDiffAndRollback(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "demo.txt")
	if err := SafeWrite(path, "before\n"); err != nil {
		t.Fatal(err)
	}
	store := NewSnapshotStore()
	store.BeginBatch()
	if err := store.RecordFile(path); err != nil {
		t.Fatal(err)
	}
	if err := SafeWrite(path, "after\n"); err != nil {
		t.Fatal(err)
	}
	store.CommitBatch()
	if diff := store.Diff(path); !diff.OK || !strings.Contains(diff.Content, "-before") || !strings.Contains(diff.Content, "+after") {
		t.Fatalf("diff = %+v", diff)
	}
	if result := store.Undo(); !result.OK {
		t.Fatalf("undo = %+v", result)
	}
	content, err := SafeRead(path)
	if err != nil || content != "before\n" {
		t.Fatalf("content = %q, err = %v", content, err)
	}

	store.BeginBatch()
	if err := store.RecordFile(path); err != nil {
		t.Fatal(err)
	}
	if err := SafeWrite(path, "changed\n"); err != nil {
		t.Fatal(err)
	}
	if err := store.RollbackBatch(); err != nil {
		t.Fatal(err)
	}
	content, _ = SafeRead(path)
	if content != "before\n" {
		t.Fatalf("rollback content = %q", content)
	}
}

func TestSnapshotNewFileUndo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new.txt")
	store := NewSnapshotStore()
	store.BeginBatch()
	if err := store.RecordFile(path); err != nil {
		t.Fatal(err)
	}
	if err := SafeWrite(path, "new\n"); err != nil {
		t.Fatal(err)
	}
	store.CommitBatch()
	if result := store.Undo(); !result.OK {
		t.Fatal(result.Content)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file still exists: %v", err)
	}
}

func TestSnapshotKeepsFirstConcurrentRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demo.txt")
	if err := SafeWrite(path, "before\n"); err != nil {
		t.Fatal(err)
	}
	store := NewSnapshotStore()
	store.BeginBatch()
	var wait sync.WaitGroup
	for range 8 {
		wait.Go(func() {
			if err := store.RecordFile(path); err != nil {
				t.Error(err)
			}
		})
	}
	wait.Wait()
	if err := SafeWrite(path, "after\n"); err != nil {
		t.Fatal(err)
	}
	if err := store.RollbackBatch(); err != nil {
		t.Fatal(err)
	}
	content, _ := SafeRead(path)
	if content != "before\n" {
		t.Fatalf("content = %q", content)
	}
}

func TestSnapshotUndoFailsWhenMissingPathBecomesDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "created")
	store := NewSnapshotStore()
	store.BeginBatch()
	if err := store.RecordFile(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	store.CommitBatch()

	result := store.Undo()
	if result.OK || result.ErrorType != "undo_failed" {
		t.Fatalf("Undo() = %#v, want retryable undo_failed", result)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("directory should remain for repair: %v", err)
	}
	result = store.Undo()
	if result.OK {
		t.Fatal("failed undo snapshot was discarded")
	}
}
