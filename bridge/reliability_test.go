package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestDelayedEPUBSurvivesNewerBook(t *testing.T) {
	f := newFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	f.addBook(t, "Baseline", now.Add(-time.Hour), false)
	books, _ := loadBooks(f.library)
	st := &State{}
	primeBooks(books, st)
	late := f.addBook(t, "Delayed", now, false)
	if err := os.Remove(late); err != nil {
		t.Fatal(err)
	}
	newer := f.addBook(t, "Newer", now.Add(time.Minute), false)
	books, _ = loadBooks(f.library)
	if got := bookPicks(books, st, 0); !reflect.DeepEqual(got, []string{newer}) {
		t.Fatalf("newer = %v", got)
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := st.save(path); err != nil {
		t.Fatal(err)
	}
	st, _ = loadState(path)
	if err := os.WriteFile(late, makeEPUB("delayed"), 0600); err != nil {
		t.Fatal(err)
	}
	books, _ = loadBooks(f.library)
	if got := bookPicks(books, st, 0); !reflect.DeepEqual(got, []string{late}) {
		t.Fatalf("lost delayed EPUB: %v", got)
	}
	if got := bookPicks(books, st, 0); len(got) != 0 {
		t.Fatalf("duplicate: %v", got)
	}
}

func TestReadeckUnreadablePathIsNotEmptySuccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-directory")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readeckPicks(path, &State{ReadeckSeen: map[string]string{}}); err == nil {
		t.Fatal("wrong source path must be surfaced")
	}
}

func BenchmarkIdleBooks10000(b *testing.B) {
	path := filepath.Join(b.TempDir(), "book.epub")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		b.Fatal(err)
	}
	books := make([]Book, 10000)
	for i := range books {
		books[i] = Book{ID: i + 1, Timestamp: "2026-12-29 12:00:00", EPUB: path}
	}
	st := &State{CalibrePrimed: true, LastSeen: "2026-12-30 12:00:00"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if len(bookPicks(books, st, 0)) != 0 {
			b.Fatal("unexpected book")
		}
	}
}

func TestIdleStateDoesNotRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st := &State{CalibrePrimed: true}
	if err := st.save(path); err != nil {
		t.Fatal(err)
	}
	original := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, original, original); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(path)
	if err := st.save(path); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(path)
	if !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("idle checkpoint rewritten")
	}
}

func TestSuccessfulLaneCheckpointSurvivesLaterFailure(t *testing.T) {
	bin := buildBridge(t)
	f := newFixture(t)
	now := time.Now()
	f.addBook(t, "New Issue", now, true)
	dir := t.TempDir()
	bad := filepath.Join(dir, "not-directory")
	if err := os.WriteFile(bad, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--library", f.library, "--watch-dir", bad, "--data-dir", dir, "--no-books", "--server-cli", serverCLI(t)}
	if out, err := exec.Command(bin, args...).CombinedOutput(); err == nil {
		t.Fatalf("expected source failure: %s", out)
	}
	st, err := loadState(filepath.Join(dir, "bridge-state.json"))
	if err != nil || len(st.NewsHanded) != 1 {
		t.Fatalf("successful lane lost: %+v %v", st, err)
	}
	if len(queueNames(t, dir)) != 1 {
		t.Fatal("missing news")
	}
}
