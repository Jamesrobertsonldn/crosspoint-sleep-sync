package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Book is the slice of a Calibre library row the bridge needs.
type Book struct {
	ID        int
	Title     string
	Timestamp string // UTC, "YYYY-MM-DD HH:MM:SS" as Calibre stores it
	Tags      map[string]bool
	EPUB      string // absolute path, "" when the book has no EPUB format
}

func (b Book) hasEPUBOnDisk() bool {
	if b.EPUB == "" {
		return false
	}
	_, err := os.Stat(b.EPUB)
	return err == nil
}

// loadBooks reads metadata.db read-only: a running Calibre is never
// disturbed, and a locked DB fails the run so the next one retries.
func loadBooks(library string) ([]Book, error) {
	dbPath := filepath.Join(library, "metadata.db")
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("no metadata.db under %s", library)
	}
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer db.Close()

	tags := map[int]map[string]bool{}
	rows, err := db.Query("SELECT books_tags_link.book, tags.name FROM books_tags_link JOIN tags ON tags.id = books_tags_link.tag")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var book int
		var name string
		if err := rows.Scan(&book, &name); err != nil {
			return nil, err
		}
		if tags[book] == nil {
			tags[book] = map[string]bool{}
		}
		tags[book][name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	formats := map[int]string{}
	rows, err = db.Query("SELECT book, name FROM data WHERE format = 'EPUB'")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var book int
		var name string
		if err := rows.Scan(&book, &name); err != nil {
			return nil, err
		}
		formats[book] = name
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = db.Query("SELECT id, title, timestamp, path FROM books")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var books []Book
	for rows.Next() {
		var b Book
		var rel string
		if err := rows.Scan(&b.ID, &b.Title, &b.Timestamp, &rel); err != nil {
			return nil, err
		}
		b.Tags = tags[b.ID]
		if name, ok := formats[b.ID]; ok {
			b.EPUB = filepath.Join(library, rel, name+".epub")
		}
		books = append(books, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(books, func(i, j int) bool {
		if books[i].Timestamp != books[j].Timestamp {
			return books[i].Timestamp < books[j].Timestamp
		}
		return books[i].ID < books[j].ID
	})
	return books, nil
}

// newsPicks: News-tagged books fetched inside the window, not yet handed.
// The 26-hour window covers "since yesterday's run" without a timezone
// knife-edge (Calibre timestamps are UTC strings; lexicographic compare
// is chronological for this format).
func newsPicks(books []Book, st *State, nowUTC string) []string {
	return selectNews(books, st, nowUTC, false)
}

// primeNews records existing eligible issues separately from actual handovers.
func primeNews(books []Book, st *State, nowUTC string) []string {
	return selectNews(books, st, nowUTC, true)
}

func selectNews(books []Book, st *State, nowUTC string, primeOnly bool) []string {
	cutoff := utcMinus26h(nowUTC)
	var picks []string
	for _, b := range books {
		if !b.Tags["News"] || b.Timestamp < cutoff || !b.hasEPUBOnDisk() {
			continue
		}
		key := fmt.Sprintf("%d:%s", b.ID, b.Timestamp)
		if _, done := st.NewsHanded[key]; done || st.NewsPrimed[key] {
			continue
		}
		if primeOnly {
			if st.NewsPrimed == nil {
				st.NewsPrimed = map[string]bool{}
			}
			st.NewsPrimed[key] = true
		} else {
			st.NewsHanded[key] = filepath.Base(b.EPUB)
		}
		picks = append(picks, b.EPUB)
	}
	return picks
}

// primeBooks uses the normal high-water logic without handing over its picks.
// Prime an empty eligible set as well, so the first future book is not lost.
func primeBooks(books []Book, st *State) []string {
	picks := bookPicks(books, st, len(books))
	st.CalibrePrimed = true
	return picks
}

// bookPicks: newly added non-News books since the high-water mark.
// First run primes the mark and hands over nothing unless backfill > 0
// (the existing library is not a backlog).
func bookPicks(books []Book, st *State, backfill int) []string {
	var eligible []Book
	for _, b := range books {
		if b.Tags["News"] || !b.hasEPUBOnDisk() {
			continue
		}
		eligible = append(eligible, b)
	}
	if len(eligible) == 0 {
		return nil
	}
	newest := eligible[len(eligible)-1].Timestamp
	if !st.CalibrePrimed {
		st.CalibrePrimed = true
		st.LastSeen = newest
		st.IDsAtLastSeen = idsAt(eligible, newest)
		if backfill <= 0 {
			return nil
		}
		if backfill > len(eligible) {
			backfill = len(eligible)
		}
		var picks []string
		for _, b := range eligible[len(eligible)-backfill:] {
			picks = append(picks, b.EPUB)
		}
		return picks
	}
	seen := map[int]bool{}
	for _, id := range st.IDsAtLastSeen {
		seen[id] = true
	}
	var fresh []Book
	for _, b := range eligible {
		if b.Timestamp > st.LastSeen || (b.Timestamp == st.LastSeen && !seen[b.ID]) {
			fresh = append(fresh, b)
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	newMark := fresh[len(fresh)-1].Timestamp
	ids := idsAt(eligible, newMark)
	if newMark == st.LastSeen {
		// Keep IDs that disappeared from disk or the database at this mark;
		// otherwise their reappearance can replay a previously processed book.
		for _, id := range ids {
			if !seen[id] {
				st.IDsAtLastSeen = append(st.IDsAtLastSeen, id)
			}
		}
		sort.Ints(st.IDsAtLastSeen)
	} else {
		st.LastSeen = newMark
		st.IDsAtLastSeen = ids
	}
	var picks []string
	for _, b := range fresh {
		picks = append(picks, b.EPUB)
	}
	return picks
}

func idsAt(books []Book, ts string) []int {
	var ids []int
	for _, b := range books {
		if b.Timestamp == ts {
			ids = append(ids, b.ID)
		}
	}
	return ids
}

const calibreTimeFormat = "2006-01-02 15:04:05"

func utcMinus26h(nowUTC string) string {
	// nowUTC and Calibre timestamps share "YYYY-MM-DD HH:MM:SS" (UTC).
	t, err := time.Parse(calibreTimeFormat, nowUTC)
	if err != nil {
		return nowUTC
	}
	return t.Add(-26 * time.Hour).Format(calibreTimeFormat)
}

var _ = strings.Compare
