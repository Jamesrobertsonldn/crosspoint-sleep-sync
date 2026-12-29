package main

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func makeEPUB(marker string) []byte {
	return append([]byte("PK\x03\x04"), marker...)
}

type fixture struct {
	library string
	db      *sql.DB
	nextID  int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	lib := filepath.Join(t.TempDir(), "library")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(lib, "metadata.db"))
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		"CREATE TABLE books (id INTEGER PRIMARY KEY, title TEXT, timestamp TEXT, path TEXT)",
		"CREATE TABLE tags (id INTEGER PRIMARY KEY, name TEXT)",
		"CREATE TABLE books_tags_link (book INTEGER, tag INTEGER)",
		"CREATE TABLE data (book INTEGER, format TEXT, name TEXT)",
		"INSERT INTO tags VALUES (1, 'News')",
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	f := &fixture{library: lib, db: db}
	t.Cleanup(func() { db.Close() })
	return f
}

func (f *fixture) addBook(t *testing.T, title string, when time.Time, news bool) string {
	t.Helper()
	f.nextID++
	id := f.nextID
	rel := filepath.Join("Author", title+" ("+itoa(id)+")")
	folder := filepath.Join(f.library, rel)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	epub := filepath.Join(folder, title+" - Author.epub")
	if err := os.WriteFile(epub, makeEPUB(title), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := when.UTC().Format(calibreTimeFormat)
	if _, err := f.db.Exec("INSERT INTO books VALUES (?, ?, ?, ?)", id, title, ts, rel); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec("INSERT INTO data VALUES (?, 'EPUB', ?)", id, title+" - Author"); err != nil {
		t.Fatal(err)
	}
	if news {
		if _, err := f.db.Exec("INSERT INTO books_tags_link VALUES (?, 1)", id); err != nil {
			t.Fatal(err)
		}
	}
	return epub
}

func itoa(i int) string {
	return string(rune('0' + i)) // fixture ids stay single-digit
}

var (
	builtServer     string
	buildServerErr  error
	buildServerOnce sync.Once
)

func serverCLI(t *testing.T) string {
	t.Helper()
	buildServerOnce.Do(func() {
		serverDir, err := filepath.Abs(filepath.Join("..", "server"))
		if err != nil {
			buildServerErr = err
			return
		}
		out := filepath.Join(os.TempDir(), "sleep-sync-server-test")
		cmd := exec.Command("go", "build", "-o", out, ".")
		cmd.Dir = serverDir
		if output, err := cmd.CombinedOutput(); err != nil {
			buildServerErr = err
			_ = output
			return
		}
		builtServer = out
	})
	if buildServerErr != nil {
		t.Skipf("queue server not built: %v", buildServerErr)
	}
	return builtServer
}

func queueNames(t *testing.T, dataDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dataDir, "queue"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func TestNewsPassHandsOverTodaysIssuesOnce(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	f.addBook(t, "ProPublica", now.Add(-2*time.Hour), true)
	f.addBook(t, "The Intercept", now.Add(-2*time.Hour), true)
	f.addBook(t, "Old News", now.Add(-72*time.Hour), true)
	f.addBook(t, "A Novel", now.Add(-time.Hour), false)
	books, err := loadBooks(f.library)
	if err != nil {
		t.Fatal(err)
	}
	st := &State{NewsHanded: map[string]string{}, ReadeckSeen: map[string]string{}}
	dataDir := t.TempDir()
	picks := newsPicks(books, st, now.UTC().Format(calibreTimeFormat))
	if len(picks) != 2 {
		t.Fatalf("picks = %v", picks)
	}
	if _, err := handOver(picks, dataDir, serverCLI(t), false); err != nil {
		t.Fatal(err)
	}
	got := queueNames(t, dataDir)
	want := []string{"ProPublica - Author.epub", "The Intercept - Author.epub"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("queue = %v, want %v", got, want)
	}
	if again := newsPicks(books, st, now.UTC().Format(calibreTimeFormat)); len(again) != 0 {
		t.Fatalf("second run picked %v", again)
	}
}

func TestBooksPassFirstRunIsNotAFlood(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	f.addBook(t, "Old Book", now.Add(-30*24*time.Hour), false)
	f.addBook(t, "Older Book", now.Add(-40*24*time.Hour), false)
	books, err := loadBooks(f.library)
	if err != nil {
		t.Fatal(err)
	}
	st := &State{NewsHanded: map[string]string{}, ReadeckSeen: map[string]string{}}
	if picks := bookPicks(books, st, 0); len(picks) != 0 {
		t.Fatalf("first run picked %v", picks)
	}
	f.addBook(t, "Fresh Book", now.Add(time.Minute), false)
	books, err = loadBooks(f.library)
	if err != nil {
		t.Fatal(err)
	}
	picks := bookPicks(books, st, 0)
	if len(picks) != 1 || filepath.Base(picks[0]) != "Fresh Book - Author.epub" {
		t.Fatalf("picks = %v", picks)
	}
}

func TestBooksPassBackfillTakesMostRecentAndSkipsNews(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	f.addBook(t, "One", now.Add(-72*time.Hour), false)
	f.addBook(t, "Two", now.Add(-48*time.Hour), false)
	f.addBook(t, "Three", now.Add(-24*time.Hour), false)
	f.addBook(t, "ProPublica", now.Add(-time.Hour), true)
	books, err := loadBooks(f.library)
	if err != nil {
		t.Fatal(err)
	}
	st := &State{NewsHanded: map[string]string{}, ReadeckSeen: map[string]string{}}
	picks := bookPicks(books, st, 2)
	if len(picks) != 2 || filepath.Base(picks[0]) != "Two - Author.epub" || filepath.Base(picks[1]) != "Three - Author.epub" {
		t.Fatalf("picks = %v", picks)
	}
}

func TestReadeckPassDedupesAndFollowsChanges(t *testing.T) {
	dir := t.TempDir()
	article := filepath.Join(dir, "article.epub")
	if err := os.WriteFile(article, makeEPUB("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := &State{NewsHanded: map[string]string{}, ReadeckSeen: map[string]string{}}
	picks, err := readeckPicks(dir, st)
	if err != nil || len(picks) != 1 {
		t.Fatalf("picks = %v, err = %v", picks, err)
	}
	if picks, err = readeckPicks(dir, st); err != nil || len(picks) != 0 {
		t.Fatalf("unchanged re-run picked %v (%v)", picks, err)
	}
	if err := os.WriteFile(article, makeEPUB("v2-longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if picks, err = readeckPicks(dir, st); err != nil || len(picks) != 1 {
		t.Fatalf("changed file picked %v (%v)", picks, err)
	}
	if picks, err = readeckPicks(filepath.Join(dir, "nope"), st); err != nil || len(picks) != 0 {
		t.Fatalf("missing dir picked %v (%v)", picks, err)
	}
}

func TestDryRunHandsOverNothing(t *testing.T) {
	dataDir := t.TempDir()
	src := filepath.Join(t.TempDir(), "book.epub")
	if err := os.WriteFile(src, makeEPUB("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	n, err := handOver([]string{src}, dataDir, serverCLI(t), true)
	if err != nil || n != 1 {
		t.Fatalf("n = %d, err = %v", n, err)
	}
	if got := queueNames(t, dataDir); len(got) != 0 {
		t.Fatalf("dry run queued %v", got)
	}
}

func TestStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st := &State{NewsHanded: map[string]string{"1:ts": "a.epub"}, ReadeckSeen: map[string]string{}, CalibrePrimed: true, LastSeen: "2026-12-30 06:30:00"}
	if err := st.save(path); err != nil {
		t.Fatal(err)
	}
	back, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if back.NewsHanded["1:ts"] != "a.epub" || !back.CalibrePrimed || back.LastSeen != st.LastSeen {
		t.Fatalf("round trip = %+v", back)
	}
}
