package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// The reader's download handler caps a response at 1 MiB
// (MAX_EVENT_DOWNLOAD in PluginEvents.cpp) and fails the whole
// transfer past it. Stay under that with a margin.
const defaultMaxBytes = 1_000_000

// Reservations are kept so a replayed event id re-serves the same
// file. The device's outbox holds ~40 sleep.enter lines, so 2048
// entries is about fifty times more history than any retry needs.
const defaultMaxReservations = 2048

const (
	queueDirName    = "queue"
	servedDirName   = "served"
	oversizeDirName = "oversize"
	stateFileName   = "state.json"
	tokenFileName   = "token"
	maxIDLen        = 128
)

var readerExtensions = []string{".epub", ".txt", ".md", ".xtc"}

// classifyEventID returns the id to dedupe on, or "" when the id
// cannot be trusted. An empty id, an unsubstituted template, or
// anything with whitespace or control characters is anonymous: the
// request is served, but without a reservation. That keeps older
// firmware working (at-least-once, no dedupe) instead of rejecting
// it and making the device retry forever.
func classifyEventID(raw string) string {
	if raw == "" || len(raw) > maxIDLen {
		return ""
	}
	for _, r := range raw {
		if r == '{' || r == '}' || r <= 0x20 || r == 0x7f {
			return ""
		}
	}
	return raw
}

type reservation struct {
	File   string `json:"file"`
	Served bool   `json:"served"`
	TS     int64  `json:"ts"`
	// Optional for compatibility with existing reservations. New entries
	// pin the actual bytes, not just a reusable filename.
	SHA256 string `json:"sha256,omitempty"`
}

type state struct {
	Version      int                    `json:"version"`
	Reservations map[string]reservation `json:"reservations"`
}

// Store is a filesystem-backed queue: queue/ -> served/, oversize/,
// state.json. All mutating operations take the mutex, so concurrent
// requests with different event ids reserve different files.
type Store struct {
	Root            string
	MaxBytes        int64
	MaxReservations int

	mu    sync.Mutex
	state state
}

func NewStore(dataDir string, maxBytes int64, maxReservations int) (*Store, error) {
	s := &Store{Root: dataDir, MaxBytes: maxBytes, MaxReservations: maxReservations}
	for _, name := range []string{queueDirName, servedDirName, oversizeDirName} {
		if err := os.MkdirAll(filepath.Join(dataDir, name), 0o755); err != nil {
			return nil, err
		}
	}
	s.state = s.loadState()
	return s, nil
}

func (s *Store) queueDir() string    { return filepath.Join(s.Root, queueDirName) }
func (s *Store) servedDir() string   { return filepath.Join(s.Root, servedDirName) }
func (s *Store) oversizeDir() string { return filepath.Join(s.Root, oversizeDirName) }

func (s *Store) loadState() state {
	empty := state{Version: 1, Reservations: map[string]reservation{}}
	data, err := os.ReadFile(filepath.Join(s.Root, stateFileName))
	if err != nil {
		return empty
	}
	var raw struct {
		Reservations map[string]reservation `json:"reservations"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.Reservations == nil {
		log.Printf("WARNING %s unreadable; starting with no reservations", stateFileName)
		return empty
	}
	clean := map[string]reservation{}
	for id, entry := range raw.Reservations {
		if entry.File != "" && filepath.Base(entry.File) == entry.File {
			clean[id] = entry
		} else {
			log.Printf("WARNING dropping malformed reservation %q", id)
		}
	}
	return state{Version: 1, Reservations: clean}
}

func (s *Store) saveStateLocked() {
	data, err := json.MarshalIndent(s.state, "", " ")
	if err != nil {
		log.Printf("WARNING cannot encode state: %v", err)
		return
	}
	tmp := filepath.Join(s.Root, stateFileName+".tmp")
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		log.Printf("WARNING cannot write state: %v", err)
		return
	}
	if err := os.Rename(tmp, filepath.Join(s.Root, stateFileName)); err != nil {
		log.Printf("WARNING cannot replace state: %v", err)
	}
}

// evict bounds state growth: drop the oldest SERVED reservations
// first. In-flight (unserved) reservations are never evicted; they
// are what a retry needs.
func (s *Store) evictLocked() {
	if len(s.state.Reservations) <= s.MaxReservations {
		return
	}
	type kv struct {
		id string
		ts int64
	}
	var served []kv
	for id, e := range s.state.Reservations {
		if e.Served {
			served = append(served, kv{id, e.TS})
		}
	}
	sort.Slice(served, func(i, j int) bool {
		if served[i].ts != served[j].ts {
			return served[i].ts < served[j].ts
		}
		return served[i].id < served[j].id // timestamps are second-granular; break ties by id
	})
	for len(s.state.Reservations) > s.MaxReservations && len(served) > 0 {
		delete(s.state.Reservations, served[0].id)
		served = served[1:]
	}
}

func servable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && !strings.HasPrefix(filepath.Base(path), ".")
}

func uniqueName(dir, name string) (string, error) {
	candidate := filepath.Join(dir, name)
	if _, err := os.Stat(candidate); os.IsNotExist(err) {
		return candidate, nil
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for n := 2; n < 10000; n++ {
		candidate = filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, n, ext))
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("cannot find a free name for %s in %s", name, dir)
}

// gateOversizeLocked moves queued files over MaxBytes aside; enqueue
// already routes oversize files there, this catches files a bridge
// copied straight into queue/.
func (s *Store) gateOversizeLocked() {
	entries, err := os.ReadDir(s.queueDir())
	if err != nil {
		return
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(s.queueDir(), name)
		if !servable(path) {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || info.Size() <= s.MaxBytes {
			continue
		}
		target, err := uniqueName(s.oversizeDir(), name)
		if err != nil {
			continue
		}
		if err := os.Rename(path, target); err == nil {
			log.Printf("WARNING OVERSIZE %s (%d bytes > %d): moved to oversize/, use the Calibre Wireless route",
				name, info.Size(), s.MaxBytes)
		}
	}
}

type queueFile struct {
	path string
	name string
}

func (s *Store) queueFilesLocked() []queueFile {
	entries, err := os.ReadDir(s.queueDir())
	if err != nil {
		return nil
	}
	var files []queueFile
	for _, e := range entries {
		path := filepath.Join(s.queueDir(), e.Name())
		if servable(path) {
			files = append(files, queueFile{path, e.Name()})
		}
	}
	sort.Slice(files, func(i, j int) bool {
		ii, _ := os.Stat(files[i].path)
		jj, _ := os.Stat(files[j].path)
		if ii != nil && jj != nil && !ii.ModTime().Equal(jj.ModTime()) {
			return ii.ModTime().Before(jj.ModTime())
		}
		return files[i].name < files[j].name
	})
	return files
}

// Pending: servable, unreserved files, oldest first. Only UNserved
// reservations take a name out of the queue: a served reservation's
// file lives in served/, and a new queue file may legitimately reuse
// the same name (tomorrow's news.epub).
func (s *Store) Pending() []queueFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingLocked()
}

func (s *Store) pendingLocked() []queueFile {
	s.gateOversizeLocked()
	taken := map[string]bool{}
	for _, e := range s.state.Reservations {
		if !e.Served {
			taken[e.File] = true
		}
	}
	var out []queueFile
	for _, f := range s.queueFilesLocked() {
		if !taken[f.name] {
			out = append(out, f)
		}
	}
	return out
}

type Counts struct {
	Queued   int `json:"queued"`
	Served   int `json:"served"`
	Oversize int `json:"oversize"`
	Reserved int `json:"reserved"`
}

func (s *Store) Counts() Counts {
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := map[string]bool{}
	for _, e := range s.state.Reservations {
		if !e.Served {
			taken[e.File] = true
		}
	}
	queued := 0
	for _, f := range s.queueFilesLocked() {
		if !taken[f.name] {
			queued++
		}
	}
	count := func(dir string) int {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return 0
		}
		n := 0
		for _, e := range entries {
			if servable(filepath.Join(dir, e.Name())) {
				n++
			}
		}
		return n
	}
	return Counts{
		Queued:   queued,
		Served:   count(s.servedDir()),
		Oversize: count(s.oversizeDir()),
		Reserved: len(s.state.Reservations),
	}
}

// Reserve picks the file for this request and remembers it under
// eventID. Returns (path, replay, ok). A replayed id returns the file
// it was reserved for, from served/ (its earlier response completed)
// or queue/ (it did not). A replay whose exact file is unavailable
// returns replay=true, ok=false, distinct from an empty queue.
func (s *Store) Reserve(eventID string) (string, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if eventID != "" {
		if entry, ok := s.state.Reservations[eventID]; ok {
			// A filename can simultaneously exist in both directories (for
			// example yesterday's and today's news). The reservation's phase,
			// not whichever path happens to exist, identifies its exact copy.
			dir := s.queueDir()
			if entry.Served {
				dir = s.servedDir()
			}
			candidate := filepath.Join(dir, entry.File)
			if s.reservationMatches(candidate, entry) {
				return candidate, true, true
			}
			// Never silently reassign a known event or clear it as an empty
			// queue: that would lose the retry or deliver a different book.
			log.Printf("WARNING reservation %s points at unavailable %s; preserving it", eventID, candidate)
			return "", true, false
		}
	}
	files := s.pendingLocked()
	if len(files) == 0 {
		return "", false, false
	}
	path := files[0].path
	if eventID != "" {
		digest, err := queueDigest(path)
		if err != nil {
			log.Printf("WARNING cannot pin queued file %s: %v", path, err)
			return "", true, false
		}
		s.state.Reservations[eventID] = reservation{File: files[0].name, Served: false, TS: time.Now().Unix(), SHA256: digest}
		s.evictLocked()
		s.saveStateLocked()
		log.Printf("INFO reserved %s for id=%s", files[0].name, eventID)
	} else {
		log.Printf("INFO reserved %s for an anonymous request", files[0].name)
	}
	return path, false, true
}

// openReserved validates the path's current reservation while opening
// the actual file under the store mutex. A duplicate handler may have
// completed the reservation between Reserve and this call; it must
// retry rather than opening a newly enqueued file at the stale path.
func (s *Store) openReserved(path, eventID string) (*os.File, os.FileInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var expectedDigest string
	if eventID != "" {
		entry, ok := s.state.Reservations[eventID]
		dir := s.queueDir()
		if entry.Served {
			dir = s.servedDir()
		}
		if !ok || path != filepath.Join(dir, entry.File) {
			return nil, nil, fmt.Errorf("reservation changed before open")
		}
		expectedDigest = entry.SHA256
	}
	fh, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := fh.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > s.MaxBytes {
		fh.Close()
		return nil, nil, fmt.Errorf("reserved file unavailable or over size limit")
	}
	if expectedDigest != "" {
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(fh, s.MaxBytes+1))
		if err != nil || n != info.Size() || fmt.Sprintf("%x", h.Sum(nil)) != expectedDigest {
			fh.Close()
			return nil, nil, fmt.Errorf("reserved file bytes changed")
		}
		if _, err := fh.Seek(0, io.SeekStart); err != nil {
			fh.Close()
			return nil, nil, err
		}
	}
	return fh, info, nil
}

// Complete marks a finished response: queue/<f> moves to served/ and
// the reservation is updated to the final name.
func (s *Store) Complete(path, eventID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A delayed duplicate completion must not move a newer queue file
	// that has since reused this filename. Completed reservations already
	// identify their final copy, so there is no further state to mutate.
	if eventID != "" {
		entry, ok := s.state.Reservations[eventID]
		if !ok {
			return path
		}
		if entry.Served {
			return filepath.Join(s.servedDir(), entry.File)
		}
		if path != filepath.Join(s.queueDir(), entry.File) || !s.reservationMatches(path, entry) {
			return path
		}
	}
	final := path
	if filepath.Dir(path) == s.queueDir() {
		target, err := uniqueName(s.servedDir(), filepath.Base(path))
		if err != nil {
			log.Printf("WARNING cannot complete %s: %v; preserving reservation", path, err)
			return path
		}
		if err := os.Rename(path, target); err != nil {
			log.Printf("WARNING cannot complete %s: %v; preserving reservation", path, err)
			return path
		}
		final = target
	}
	if eventID != "" {
		if entry, ok := s.state.Reservations[eventID]; ok {
			entry.File = filepath.Base(final)
			entry.Served = true
			s.state.Reservations[eventID] = entry
			s.saveStateLocked()
		}
	}
	return final
}

// reservationMatches prevents a known event from being rebound to
// different bytes, and applies the same size gate even on replay.
func (s *Store) reservationMatches(path string, entry reservation) bool {
	info, err := os.Stat(path)
	if err != nil || !servable(path) || info.Size() > s.MaxBytes {
		return false
	}
	if entry.SHA256 == "" {
		// Old version-1 reservations lacked a content digest. Their
		// persisted phase still identifies the only eligible directory.
		return true
	}
	digest, err := queueDigest(path)
	return err == nil && digest == entry.SHA256
}

func queueDigest(path string) (string, error) {
	fh, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer fh.Close()
	h := sha256.New()
	if _, err := io.Copy(h, fh); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func sameContent(a, b string) bool {
	da, err1 := queueDigest(a)
	db, err2 := queueDigest(b)
	return err1 == nil && err2 == nil && da == db
}

// EnqueueFile copies src in. Returns (status, name, size) with status
// "queued" | "oversize" | "exists" — the status strings are an API:
// the CLI exit code and the bridge depend on them. Files over
// MaxBytes go straight to oversize/. The copy lands under a
// dot-prefixed temporary name and is renamed into place, so the
// server never sees a half-written file. Mtime is the copy time, so
// "oldest first" means enqueue order.
func (s *Store) EnqueueFile(src string) (string, string, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := os.Stat(src)
	if err != nil {
		return "", "", 0, err
	}
	size := info.Size()
	name := filepath.Base(src)
	existing := filepath.Join(s.queueDir(), name)
	if st, err := os.Stat(existing); err == nil && st.Size() == size && sameContent(src, existing) {
		return "exists", name, size, nil
	}
	destination := s.queueDir()
	if size > s.MaxBytes {
		destination = s.oversizeDir()
	}
	target, err := uniqueName(destination, name)
	if err != nil {
		return "", "", 0, err
	}
	tmp := filepath.Join(destination, fmt.Sprintf(".tmp-%d-%s", time.Now().UnixNano(), filepath.Base(target)))
	if err := copyFile(src, tmp); err != nil {
		os.Remove(tmp)
		return "", "", 0, err
	}
	st, err := os.Stat(tmp)
	if err != nil {
		os.Remove(tmp)
		return "", "", 0, err
	}
	size = st.Size() // the source may have grown during the copy
	if size > s.MaxBytes && destination == s.queueDir() {
		aside, err := uniqueName(s.oversizeDir(), filepath.Base(target))
		if err != nil {
			os.Remove(tmp)
			return "", "", 0, err
		}
		if err := os.Rename(tmp, aside); err != nil {
			os.Remove(tmp)
			return "", "", 0, err
		}
		log.Printf("WARNING OVERSIZE %s (%d bytes > %d): kept in oversize/, use the Calibre Wireless route",
			filepath.Base(aside), size, s.MaxBytes)
		return "oversize", filepath.Base(aside), size, nil
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return "", "", 0, err
	}
	status := "queued"
	if destination == s.oversizeDir() {
		status = "oversize"
		log.Printf("WARNING OVERSIZE %s (%d bytes > %d): kept in oversize/, use the Calibre Wireless route",
			filepath.Base(target), size, s.MaxBytes)
	}
	return status, filepath.Base(target), size, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Listing backs the `list` subcommand.
type Listing struct {
	Queue    []ListedFile
	Served   []string
	Oversize []ListedFile
}

type ListedFile struct {
	Path        string
	Name        string
	Size        int64
	ModTime     time.Time
	ReservedFor string
}

func (s *Store) Listing() Listing {
	s.mu.Lock()
	defer s.mu.Unlock()
	reservedFor := map[string]string{}
	for id, e := range s.state.Reservations {
		reservedFor[e.File] = id
	}
	var l Listing
	for _, f := range s.queueFilesLocked() {
		info, _ := os.Stat(f.path)
		lf := ListedFile{Path: f.path, Name: f.name, ReservedFor: reservedFor[f.name]}
		if info != nil {
			lf.Size = info.Size()
			lf.ModTime = info.ModTime()
		}
		l.Queue = append(l.Queue, lf)
	}
	for _, dir := range []string{s.servedDir(), s.oversizeDir()} {
		entries, _ := os.ReadDir(dir)
		var names []string
		for _, e := range entries {
			if servable(filepath.Join(dir, e.Name())) {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		if dir == s.servedDir() {
			l.Served = names
		} else {
			for _, n := range names {
				info, _ := os.Stat(filepath.Join(dir, n))
				lf := ListedFile{Name: n}
				if info != nil {
					lf.Size = info.Size()
				}
				l.Oversize = append(l.Oversize, lf)
			}
		}
	}
	return l
}
