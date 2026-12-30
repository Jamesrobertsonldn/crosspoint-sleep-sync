package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func buildBridge(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "sleep-sync-bridge")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build bridge: %v\n%s", err, out)
	}
	return bin
}

func runBridge(t *testing.T, bin string, args ...string) string {
	t.Helper()
	out, err := exec.Command(bin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("bridge: %v\n%s", err, out)
	}
	return string(out)
}

func readStateBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func writeArticle(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, makeEPUB(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPrimeOnlyAllLanesCLI(t *testing.T) {
	bin := buildBridge(t)
	f := newFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-time.Hour)
	f.addBook(t, "Existing Book", old, false)
	f.addBook(t, "Existing Other Book", old, false)
	f.addBook(t, "Existing Issue", old, true)
	f.addBook(t, "Stale Issue", now.Add(-72*time.Hour), true)
	watch := t.TempDir()
	article := filepath.Join(watch, "article.epub")
	writeArticle(t, article, "baseline article")
	dataDir := filepath.Join(t.TempDir(), "private")
	statePath := filepath.Join(dataDir, "bridge-state.json")
	args := []string{"--library", f.library, "--watch-dir", watch, "--data-dir", dataDir}
	primeArgs := append(append([]string{}, args...), "--prime-only", "--server-cli", filepath.Join(t.TempDir(), "must-not-run"))
	out := runBridge(t, bin, primeArgs...)
	for _, line := range []string{
		"news: 1 marked as baseline (no enqueue)",
		"books: 2 marked as baseline (no enqueue)",
		"readeck: 1 marked as baseline (no enqueue)",
	} {
		if !strings.Contains(out, line) {
			t.Fatalf("missing %q in %s", line, out)
		}
	}
	if strings.Contains(out, "handed to the queue") || len(queueNames(t, dataDir)) != 0 {
		t.Fatalf("prime-only falsely handed over or queued: %s", out)
	}
	st, err := loadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !st.CalibrePrimed || st.LastSeen != old.Format(calibreTimeFormat) ||
		!reflect.DeepEqual(st.IDsAtLastSeen, []int{1, 2}) || len(st.NewsHanded) != 0 ||
		len(st.NewsPrimed) != 1 || !st.NewsPrimed["3:"+old.Format(calibreTimeFormat)] ||
		len(st.ReadeckSeen) != 1 {
		t.Fatalf("unexpected baseline: %+v", st)
	}
	for path, mode := range map[string]os.FileMode{dataDir: 0o700, statePath: 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Fatalf("%s mode = %o, want %o", path, info.Mode().Perm(), mode)
		}
	}
	snapshot := readStateBytes(t, statePath)
	out = runBridge(t, bin, primeArgs...)
	if strings.Count(out, "0 marked as baseline") != 3 || !bytes.Equal(snapshot, readStateBytes(t, statePath)) {
		t.Fatalf("repeat prime changed state: %s", out)
	}

	// New ordinary book tied at the high-water timestamp, new issue, changed
	// Readeck export and entirely new export are all eligible exactly once.
	f.addBook(t, "New Tied Book", old, false)
	f.addBook(t, "New Issue", now, true)
	writeArticle(t, article, "changed article")
	writeArticle(t, filepath.Join(watch, "another.epub"), "new article")
	out = runBridge(t, bin, append(append([]string{}, args...), "--server-cli", serverCLI(t))...)
	want := []string{"New Issue - Author.epub", "New Tied Book - Author.epub", "another.epub", "article.epub"}
	if got := queueNames(t, dataDir); !reflect.DeepEqual(got, want) {
		t.Fatalf("queue = %v, want %v; output: %s", got, want, out)
	}
	st, err = loadState(statePath)
	if err != nil || len(st.NewsHanded) != 1 || len(st.NewsPrimed) != 1 {
		t.Fatalf("actual news handovers and baseline must remain distinct: %+v, %v", st, err)
	}
	out = runBridge(t, bin, append(append([]string{}, args...), "--server-cli", filepath.Join(t.TempDir(), "must-not-run"))...)
	if strings.Count(out, "0 handed to the queue") != 3 || !reflect.DeepEqual(queueNames(t, dataDir), want) {
		t.Fatalf("ordinary repeat is not deduplicated: %s", out)
	}
}

func TestPrimeOnlyDryRunDisabledLanesAndConflictCLI(t *testing.T) {
	bin := buildBridge(t)
	f := newFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	f.addBook(t, "One", now, false)
	f.addBook(t, "Issue", now, true)
	watch := t.TempDir()
	writeArticle(t, filepath.Join(watch, "a.epub"), "a")
	dir := filepath.Join(t.TempDir(), "not-created")
	statePath := filepath.Join(dir, "bridge-state.json")
	args := []string{"--library", f.library, "--watch-dir", watch, "--data-dir", dir, "--prime-only",
		"--server-cli", filepath.Join(t.TempDir(), "must-not-run")}

	out := runBridge(t, bin, append(append([]string{}, args...), "--dry-run")...)
	if strings.Count(out, "1 would be marked as baseline") != 3 {
		t.Fatalf("dry run output: %s", out)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("dry run created data directory or unexpected stat error: %v", err)
	}
	for _, conflict := range []string{"--backfill=0", "--backfill=1"} {
		out, err := exec.Command(bin, append(append([]string{}, args...), conflict)...).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "--prime-only cannot be combined with --backfill") {
			t.Fatalf("conflict %s accepted: %v %s", conflict, err, out)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("conflict created a state directory: %v", err)
	}
	// Legacy state is preserved; a write upgrades old permissive file modes.
	legacy := &State{NewsHanded: map[string]string{"legacy": "legacy.epub"}, ReadeckSeen: map[string]string{"legacy.epub": "legacy-digest"}}
	if err := legacy.save(statePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(statePath, 0o644); err != nil {
		t.Fatal(err)
	}
	snapshot := readStateBytes(t, statePath)
	runBridge(t, bin, append(append([]string{}, args...), "--dry-run")...)
	if !bytes.Equal(snapshot, readStateBytes(t, statePath)) {
		t.Fatal("dry run modified existing state")
	}
	if info, err := os.Stat(statePath); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatal("dry run changed existing state mode")
	}
	out = runBridge(t, bin, append(append([]string{}, args...), "--no-news", "--no-readeck")...)
	if strings.Contains(out, "news:") || strings.Contains(out, "readeck:") {
		t.Fatalf("disabled lane ran: %s", out)
	}
	st, err := loadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !st.CalibrePrimed || len(st.NewsPrimed) != 0 || !reflect.DeepEqual(st.NewsHanded, legacy.NewsHanded) ||
		!reflect.DeepEqual(st.ReadeckSeen, legacy.ReadeckSeen) {
		t.Fatalf("disabled lane state changed: %+v", st)
	}
	if info, err := os.Stat(statePath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("private state mode not restored: %v", err)
	}
	// A later ordinary book must remain pending when only the other lanes prime.
	f.addBook(t, "Later", now.Add(time.Second), false)
	out = runBridge(t, bin, append(append([]string{}, args...), "--no-books")...)
	next, err := loadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "books:") || next.LastSeen != st.LastSeen ||
		!reflect.DeepEqual(next.IDsAtLastSeen, st.IDsAtLastSeen) || len(next.NewsPrimed) != 1 ||
		len(next.ReadeckSeen) != 2 || !reflect.DeepEqual(next.NewsHanded, legacy.NewsHanded) {
		t.Fatalf("disabled books changed or old state lost: %+v; %s", next, out)
	}
	if len(queueNames(t, dir)) != 0 {
		t.Fatal("prime-only copied files")
	}
}

func TestPrimeEmptyBooksThenFirstFutureBook(t *testing.T) {
	f := newFixture(t)
	st := &State{}
	if got := primeBooks(nil, st); len(got) != 0 || !st.CalibrePrimed {
		t.Fatalf("empty prime: %v %+v", got, st)
	}
	path := f.addBook(t, "First future book", time.Now(), false)
	books, err := loadBooks(f.library)
	if err != nil {
		t.Fatal(err)
	}
	if got := bookPicks(books, st, 0); !reflect.DeepEqual(got, []string{path}) {
		t.Fatalf("first future book dropped: %v", got)
	}
}
