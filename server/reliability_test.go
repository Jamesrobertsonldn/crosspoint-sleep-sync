package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestCorruptStateFailsClosed(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	f.enqueue(t, s, "first.epub", "first", 0)
	if _, _, ok := s.Reserve("evt-1"); !ok {
		t.Fatal("initial reservation missing")
	}
	if err := os.WriteFile(filepath.Join(s.Root, stateFileName), []byte("{truncated"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(s.Root, defaultMaxBytes, defaultMaxReservations); err == nil {
		t.Fatal("corruption must not erase the existing reservation")
	}
}

func TestReserveRequiresDurableState(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	f.enqueue(t, s, "first.epub", "first", 0)
	if err := os.Mkdir(filepath.Join(s.Root, stateFileName), 0700); err != nil {
		t.Fatal(err)
	}
	if _, retry, ok := s.Reserve("evt-1"); ok || !retry {
		t.Fatalf("unpersisted reservation was accepted: %t %t", retry, ok)
	}
	if len(s.state.Reservations) != 0 {
		t.Fatal("unpersisted reservation retained in memory")
	}
	if err := os.Remove(filepath.Join(s.Root, stateFileName)); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.Reserve("evt-1"); !ok {
		t.Fatal("transient error should recover")
	}
}

func TestJournalRecoversExactCompletedMove(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	f.enqueue(t, s, "news.epub", "day1", 0)
	path, _, ok := s.Reserve("evt-1")
	if !ok {
		t.Fatal("reserve")
	}
	entry := s.state.Reservations["evt-1"]
	raw := map[string]any{"version": 1, "reservations": map[string]any{"evt-1": map[string]any{"file": entry.File, "served": false, "ts": entry.TS, "sha256": entry.SHA256, "move_to": "news.epub"}}}
	data, _ := json.Marshal(raw)
	if err := os.WriteFile(filepath.Join(s.Root, stateFileName), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, filepath.Join(s.servedDir(), "news.epub")); err != nil {
		t.Fatal(err)
	}
	// A later same-name book must remain independently eligible.
	f.enqueue(t, s, "news.epub", "day2", 0)
	s = f.store(t, defaultMaxBytes)
	p, replay, ok := s.Reserve("evt-1")
	if !ok || !replay || filepath.Dir(p) != s.servedDir() {
		t.Fatalf("journal replay %s %t %t", p, replay, ok)
	}
	got, _ := os.ReadFile(p)
	if string(got) != string(epub("day1", 0)) {
		t.Fatal("wrong replay")
	}
	p, _, ok = s.Reserve("evt-2")
	if !ok {
		t.Fatal("second reservation missing")
	}
	got, _ = os.ReadFile(p)
	if string(got) != string(epub("day2", 0)) {
		t.Fatal("new bytes lost")
	}
}

func BenchmarkPending1000(b *testing.B) {
	s, err := NewStore(b.TempDir(), defaultMaxBytes, defaultMaxReservations)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		if err := os.WriteFile(filepath.Join(s.queueDir(), fmt.Sprintf("%04d.epub", i)), []byte("fixture"), 0600); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if len(s.Pending()) != 1000 {
			b.Fatal("incorrect queue")
		}
	}
}

func TestJournalRecoversIntentBeforeMove(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	f.enqueue(t, s, "news.epub", "first", 0)
	_, _, ok := s.Reserve("evt-1")
	if !ok {
		t.Fatal("reserve")
	}
	entry := s.state.Reservations["evt-1"]
	entry.MoveTo = "news.epub"
	s.state.Reservations["evt-1"] = entry
	if err := s.saveStateLocked(); err != nil {
		t.Fatal(err)
	}
	s = f.store(t, defaultMaxBytes)
	p, replay, ok := s.Reserve("evt-1")
	if !ok || !replay || filepath.Dir(p) != s.servedDir() {
		t.Fatal("did not recover intent")
	}
	if _, err := os.Stat(filepath.Join(s.queueDir(), "news.epub")); !os.IsNotExist(err) {
		t.Fatal("queue was not completed")
	}
}

func TestUnavailableQueueDoesNotReportEmpty(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	if err := os.Remove(s.queueDir()); err != nil {
		t.Fatal(err)
	}
	if _, retry, ok := s.Reserve("evt-1"); ok || !retry {
		t.Fatalf("queue missing: %t %t", retry, ok)
	}
}

func TestEmptyTokenFileRequiresExplicitNoToken(t *testing.T) {
	t.Setenv("SLEEP_SYNC_TOKEN", "")
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateToken(path); err == nil {
		t.Fatal("empty token accepted")
	}
}

func TestIndependentEnqueueProducersPreserveBothCopies(t *testing.T) {
	f := newFixture(t)
	s1 := f.store(t, defaultMaxBytes)
	s2 := f.store(t, defaultMaxBytes)
	a := f.writeSource(t, "a/news.epub", "first", 500000)
	b := f.writeSource(t, "b/news.epub", "second", 500000)
	errs := make(chan error, 2)
	start := make(chan struct{})
	for _, item := range []struct {
		s *Store
		p string
	}{{s1, a}, {s2, b}} {
		go func(s *Store, p string) { <-start; _, _, _, err := s.EnqueueFile(p); errs <- err }(item.s, item.p)
	}
	close(start)
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if len(s1.Pending()) != 2 {
		t.Fatal("one producer's copy disappeared")
	}
}
