package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func epub(marker string, size int) []byte {
	data := append([]byte("PK\x03\x04"), marker...)
	if size > len(data) {
		data = append(data, []byte(strings.Repeat(".", size-len(data)))...)
	}
	return data
}

type fixture struct {
	dir string
	src string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	return &fixture{dir: filepath.Join(root, "data"), src: src}
}

func (f *fixture) store(t *testing.T, maxBytes int64) *Store {
	t.Helper()
	s, err := NewStore(f.dir, maxBytes, defaultMaxReservations)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *fixture) writeSource(t *testing.T, name, marker string, size int) string {
	t.Helper()
	path := filepath.Join(f.src, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, epub(marker, size), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func (f *fixture) enqueue(t *testing.T, s *Store, name, marker string, size int) (string, string) {
	t.Helper()
	status, final, _, err := s.EnqueueFile(f.writeSource(t, name, marker, size))
	if err != nil {
		t.Fatal(err)
	}
	return status, final
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestServesOldestFirstInEnqueueOrder(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	for _, n := range []string{"c.epub", "a.epub", "b.epub"} {
		f.enqueue(t, s, n, n, 0)
		time.Sleep(2 * time.Millisecond) // mtime order = enqueue order
	}
	var order []string
	for i := 0; i < 3; i++ {
		path, _, ok := s.Reserve(string(rune('1' + i)))
		if !ok {
			t.Fatal("queue ran dry")
		}
		order = append(order, filepath.Base(path))
		s.Complete(path, string(rune('1'+i)))
	}
	if strings.Join(order, ",") != "c.epub,a.epub,b.epub" {
		t.Fatalf("order = %v", order)
	}
}

func TestBoundaryAtOneMillion(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes) // the real default gate
	status, _ := f.enqueue(t, s, "ok.epub", "ok", 1_000_000)
	if status != "queued" {
		t.Fatalf("1,000,000 bytes -> %s, want queued", status)
	}
	status, _ = f.enqueue(t, s, "too-big.epub", "big", 1_000_001)
	if status != "oversize" {
		t.Fatalf("1,000,001 bytes -> %s, want oversize", status)
	}
	pending := s.Pending()
	if len(pending) != 1 || pending[0].name != "ok.epub" {
		t.Fatalf("pending = %v", pending)
	}
}

func TestOversizeIsNeverServedAndIsCounted(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, 1000)
	status, _ := f.enqueue(t, s, "big.epub", "big", 3000)
	if status != "oversize" {
		t.Fatalf("status = %s", status)
	}
	if _, _, ok := s.Reserve("1"); ok {
		t.Fatal("oversize file was served")
	}
	counts := s.Counts()
	if counts.Oversize != 1 || counts.Queued != 0 {
		t.Fatalf("counts = %+v", counts)
	}
}

func TestGateCatchesDirectDropsIntoQueue(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, 1000)
	drop := filepath.Join(s.queueDir(), "dropped.epub")
	if err := os.WriteFile(drop, epub("dropped", 2000), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := s.Pending(); len(got) != 0 {
		t.Fatalf("pending = %v", got)
	}
	if got := names(t, s.oversizeDir()); len(got) != 1 {
		t.Fatalf("oversize dir = %v", got)
	}
}

func TestIdenticalFileIsSkippedAndCollisionGetsFreshName(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	a := f.writeSource(t, filepath.Join("a", "daily.epub"), "monday", 0)
	b := f.writeSource(t, filepath.Join("b", "daily.epub"), "tuesday", 0)
	status, name, _, _ := s.EnqueueFile(a)
	if status != "queued" || name != "daily.epub" {
		t.Fatalf("first = %s %s", status, name)
	}
	status, name, _, _ = s.EnqueueFile(b)
	if status != "queued" || name != "daily-2.epub" {
		t.Fatalf("collision = %s %s", status, name)
	}
	status, name, _, _ = s.EnqueueFile(a)
	if status != "exists" || name != "daily.epub" {
		t.Fatalf("identical = %s %s", status, name)
	}
}

func TestSameNameRequeuedAfterServingIsNotBlocked(t *testing.T) {
	// Regression: a SERVED reservation must not hold its filename
	// against a new queue file with the same name.
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	f.enqueue(t, s, "news.epub", "day1", 0)
	path, _, ok := s.Reserve("1")
	if !ok {
		t.Fatal("first reserve failed")
	}
	s.Complete(path, "1")
	f.enqueue(t, s, "news.epub", "day2", 0)
	path, _, ok = s.Reserve("2")
	if !ok {
		t.Fatal("second reserve blocked by the served reservation")
	}
	body, _ := os.ReadFile(path)
	if string(body) != string(epub("day2", 0)) {
		t.Fatalf("second serve body = %q", body)
	}
	s.Complete(path, "2")
	if got := names(t, s.servedDir()); len(got) != 2 {
		t.Fatalf("served = %v", got)
	}
	// Each id still replays to its own copy.
	p1, replay, ok := s.Reserve("1")
	if !ok || !replay {
		t.Fatalf("replay 1: ok=%v replay=%v", ok, replay)
	}
	b1, _ := os.ReadFile(p1)
	p2, _, _ := s.Reserve("2")
	b2, _ := os.ReadFile(p2)
	if string(b1) != string(epub("day1", 0)) || string(b2) != string(epub("day2", 0)) {
		t.Fatalf("replays = %q / %q", b1, b2)
	}
}

func TestUncompletedReservationReplaysTheSameFile(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	f.enqueue(t, s, "first.epub", "first", 0)
	f.enqueue(t, s, "second.epub", "second", 0)
	p1, _, _ := s.Reserve("evt-1")
	// No Complete: the response never finished.
	p2, replay, ok := s.Reserve("evt-1")
	if !ok || !replay || p1 != p2 {
		t.Fatalf("replay = %s (want %s), replay=%v ok=%v", p2, p1, replay, ok)
	}
	if got := s.Pending(); len(got) != 1 || got[0].name != "second.epub" {
		t.Fatalf("pending = %v", got)
	}
}

func TestClassifyEventID(t *testing.T) {
	for _, bad := range []string{"", "{event.id}", "a b", "a\tb", strings.Repeat("x", 129)} {
		if got := classifyEventID(bad); got != "" {
			t.Fatalf("classifyEventID(%q) = %q, want anonymous", bad, got)
		}
	}
	if got := classifyEventID("3fa9c21b-7"); got != "3fa9c21b-7" {
		t.Fatalf("classifyEventID(valid) = %q", got)
	}
}

func TestEvictionDropsOldestServedOnly(t *testing.T) {
	f := newFixture(t)
	s, err := NewStore(f.dir, defaultMaxBytes, 2)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"a", "b", "c"} {
		f.enqueue(t, s, string(rune('x'+i))+".epub", id, 0)
		path, _, ok := s.Reserve(id)
		if !ok {
			t.Fatalf("reserve %s failed", id)
		}
		s.Complete(path, id)
		time.Sleep(time.Millisecond)
	}
	if len(s.state.Reservations) != 2 {
		t.Fatalf("reservations = %d, want 2 after eviction", len(s.state.Reservations))
	}
	if _, ok := s.state.Reservations["a"]; ok {
		t.Fatal("oldest served reservation was not evicted")
	}
}

func TestStateSurvivesAStoreRestart(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, 1000)
	f.enqueue(t, s, "big.epub", "big", 2000)
	again, err := NewStore(f.dir, 1000, defaultMaxReservations)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, again.oversizeDir()); len(got) != 1 || got[0] != "big.epub" {
		t.Fatalf("oversize after restart = %v", got)
	}
	if got := again.Pending(); len(got) != 0 {
		t.Fatalf("pending after restart = %v", got)
	}
}

func TestSameNameUnfinishedReplayAfterRestartUsesNewBytes(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	f.enqueue(t, s, "news.epub", "day1", 0)
	first, _, ok := s.Reserve("evt-first")
	if !ok {
		t.Fatal("first reserve failed")
	}
	s.Complete(first, "evt-first")

	f.enqueue(t, s, "news.epub", "day2", 0)
	second, _, ok := s.Reserve("evt-second")
	if !ok {
		t.Fatal("second reserve failed")
	}
	// The second response never completed; reconstruct the store from disk.
	s = f.store(t, defaultMaxBytes)
	secondRetry, replay, ok := s.Reserve("evt-second")
	if !ok || !replay || secondRetry != second {
		t.Fatalf("unfinished replay = %s, want %s, replay=%v ok=%v", secondRetry, second, replay, ok)
	}
	body, err := os.ReadFile(secondRetry)
	if err != nil || string(body) != string(epub("day2", 0)) {
		t.Fatalf("unfinished replay body = %q, err=%v", body, err)
	}
	s.Complete(secondRetry, "evt-second")

	s = f.store(t, defaultMaxBytes)
	for id, marker := range map[string]string{"evt-first": "day1", "evt-second": "day2"} {
		path, replay, ok := s.Reserve(id)
		if !ok || !replay {
			t.Fatalf("completed replay %s: replay=%v ok=%v", id, replay, ok)
		}
		body, err := os.ReadFile(path)
		if err != nil || string(body) != string(epub(marker, 0)) {
			t.Fatalf("completed replay %s body = %q, err=%v", id, body, err)
		}
	}
}

func TestDuplicateCompletionDoesNotMoveNewSameNameFile(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	f.enqueue(t, s, "news.epub", "day1", 0)
	first, _, ok := s.Reserve("evt-first")
	if !ok {
		t.Fatal("first reserve failed")
	}
	s.Complete(first, "evt-first")
	f.enqueue(t, s, "news.epub", "day2", 0)
	// A second handler that finished the old response arrives late.
	s.Complete(first, "evt-first")
	next, _, ok := s.Reserve("evt-second")
	if !ok {
		t.Fatal("late old completion consumed the new queue entry")
	}
	body, err := os.ReadFile(next)
	if err != nil || string(body) != string(epub("day2", 0)) {
		t.Fatalf("next body = %q, err=%v", body, err)
	}
}

func TestEnqueueExitCodePrioritizesAnyFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		want  int
	}{
		{"missing before oversize", []string{"missing", "big", "small"}, 1},
		{"missing after oversize", []string{"big", "missing", "small"}, 1},
		{"oversize only", []string{"big", "small"}, 2},
		{"no failure", []string{"small"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			paths := map[string]string{
				"missing": filepath.Join(f.src, "missing.epub"),
				"big":     f.writeSource(t, "big.epub", "oversize", 1001),
				"small":   f.writeSource(t, "small.epub", "small", 20),
			}
			args := []string{"--data-dir", f.dir, "--max-bytes", "1000"}
			for _, name := range tc.files {
				args = append(args, paths[name])
			}
			if got := cmdEnqueue(args); got != tc.want {
				t.Fatalf("enqueue exit code %d, want %d", got, tc.want)
			}
			s := f.store(t, 1000)
			if got := s.Counts().Queued; got != 1 {
				t.Fatalf("valid small file must still be queued: count=%d", got)
			}
		})
	}
}

func TestReservedReplayNeverExceedsSizeGate(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, 1000)
	f.enqueue(t, s, "growing.epub", "small", 20)
	path, _, ok := s.Reserve("evt-first")
	if !ok {
		t.Fatal("first reserve failed")
	}
	if err := os.WriteFile(path, epub("larger", 1001), 0o644); err != nil {
		t.Fatal(err)
	}
	s = f.store(t, 1000)
	if _, replay, ok := s.Reserve("evt-first"); !replay || ok {
		t.Fatalf("oversize replay must be unavailable: replay=%v ok=%v", replay, ok)
	}
}

func TestOpenReservedRejectsStalePathAfterDuplicateCompletion(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	f.enqueue(t, s, "news.epub", "day1", 0)
	stale, _, ok := s.Reserve("evt-first")
	if !ok {
		t.Fatal("first reserve failed")
	}
	s.Complete(stale, "evt-first")
	f.enqueue(t, s, "news.epub", "day2", 0)
	if fh, _, err := s.openReserved(stale, "evt-first"); err == nil {
		fh.Close()
		t.Fatal("stale path reopened after completed reservation")
	}
	path, replay, ok := s.Reserve("evt-first")
	if !ok || !replay {
		t.Fatal("completed replay not found")
	}
	fh, _, err := s.openReserved(path, "evt-first")
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	body, err := io.ReadAll(fh)
	if err != nil || string(body) != string(epub("day1", 0)) {
		t.Fatalf("reopened reserved bytes = %q, err=%v", body, err)
	}
}

func TestInterruptedMoveFailsClosedRatherThanReplayingReplacement(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	f.enqueue(t, s, "news.epub", "day1", 0)
	path, _, ok := s.Reserve("evt-first")
	if !ok {
		t.Fatal("first reserve failed")
	}
	// Model a process crash after the rename, before Served and File
	// are persisted. The stale record must not consume replacement bytes.
	if err := os.Rename(path, filepath.Join(s.servedDir(), "news.epub")); err != nil {
		t.Fatal(err)
	}
	s = f.store(t, defaultMaxBytes)
	f.enqueue(t, s, "news.epub", "day2", 0)
	if _, replay, ok := s.Reserve("evt-first"); !replay || ok {
		t.Fatalf("interrupted move replay must fail closed: replay=%v ok=%v", replay, ok)
	}
	if _, found := s.state.Reservations["evt-first"]; !found {
		t.Fatal("interrupted reservation was discarded")
	}
}
