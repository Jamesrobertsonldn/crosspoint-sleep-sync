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
	// Durable completion intent: immutable served target for an interrupted move.
	MoveTo string `json:"move_to,omitempty"`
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
	var err error
	s.state, err = s.loadState()
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) queueDir() string    { return filepath.Join(s.Root, queueDirName) }
func (s *Store) servedDir() string   { return filepath.Join(s.Root, servedDirName) }
func (s *Store) oversizeDir() string { return filepath.Join(s.Root, oversizeDirName) }

func (s *Store) loadState() (state, error) {
	empty := state{Version: 1, Reservations: map[string]reservation{}}
	data, err := os.ReadFile(filepath.Join(s.Root, stateFileName))
	if os.IsNotExist(err) {
		return empty, nil
	}
	if err != nil {
		return empty, fmt.Errorf("read reservation state: %w", err)
	}
	var raw state
	if err := json.Unmarshal(data, &raw); err != nil {
		return empty, fmt.Errorf("invalid reservation state: %w", err)
	}
	if raw.Version != 1 || raw.Reservations == nil {
		return empty, fmt.Errorf("unsupported or missing reservation state")
	}
	validName := func(name string) bool {
		return name != "" && filepath.Base(name) == name && !strings.HasPrefix(name, ".")
	}
	for id, entry := range raw.Reservations {
		if classifyEventID(id) == "" || !validName(entry.File) || (entry.MoveTo != "" && (entry.Served || !validName(entry.MoveTo) || entry.SHA256 == "")) {
			return empty, fmt.Errorf("invalid reservation entry; preserving state for recovery")
		}
	}
	return raw, nil
}

// A reservation must be visible durably before any response starts. A
// private, uniquely named temporary file avoids clobbering another writer.
func (s *Store) saveStateLocked() error {
	data, err := json.Marshal(s.state)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Root, ".reservation-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), filepath.Join(s.Root, stateFileName)); err != nil {
		return err
	}
	// The rename is already visible. Do not report a rollback after that point.
	if dir, err := os.Open(s.Root); err == nil {
		if err := dir.Sync(); err != nil {
			log.Printf("WARNING state directory sync: %v", err)
		}
		dir.Close()
	}
	return nil
}

func (s *Store) cloneReservationsLocked() map[string]reservation {
	out := make(map[string]reservation, len(s.state.Reservations))
	for id, e := range s.state.Reservations {
		out[id] = e
	}
	return out
}

// Recover an interrupted completion with the exact target and digest recorded
// before moving the queue file. Never infer a different target from filenames.
func (s *Store) finishMoveLocked(id string, entry reservation) (string, error) {
	source := filepath.Join(s.queueDir(), entry.File)
	target := filepath.Join(s.servedDir(), entry.MoveTo)
	if !s.reservationMatches(target, entry) {
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			return source, fmt.Errorf("completion target unavailable or changed")
		}
		if !s.reservationMatches(source, entry) {
			return source, fmt.Errorf("completion source unavailable or changed")
		}
		if err := os.Rename(source, target); err != nil {
			return source, err
		}
	}
	// Persist the directory change before finalizing state. If interrupted,
	// the intent remains the source of truth.
	for _, dir := range []string{s.queueDir(), s.servedDir()} {
		f, err := os.Open(dir)
		if err != nil {
			return target, err
		}
		err = f.Sync()
		f.Close()
		if err != nil {
			return target, err
		}
	}
	// It is safe to keep the journal on disk if final state persistence fails;
	// a retry or restart will prove the exact served bytes again.
	completed := entry
	completed.File = entry.MoveTo
	completed.MoveTo = ""
	completed.Served = true
	s.state.Reservations[id] = completed
	if err := s.saveStateLocked(); err != nil {
		s.state.Reservations[id] = entry
		return target, err
	}
	return target, nil
}

func (s *Store) recoverMovesLocked() error {
	for id, entry := range s.state.Reservations {
		if entry.MoveTo != "" {
			if _, err := s.finishMoveLocked(id, entry); err != nil {
				return err
			}
		}
	}
	return nil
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

type queueFile struct {
	path string
	name string
	info os.FileInfo
}

// Read each directory entry's metadata once. Sorting with repeated Stat
// calls was O(n log n) filesystem lookups, and gating scanned twice.
func (s *Store) queueFilesLocked() ([]queueFile, error) {
	entries, err := os.ReadDir(s.queueDir())
	if err != nil {
		return nil, err
	}
	files := make([]queueFile, 0, len(entries))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := e.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			files = append(files, queueFile{filepath.Join(s.queueDir(), e.Name()), e.Name(), info})
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].info.ModTime().Equal(files[j].info.ModTime()) {
			return files[i].info.ModTime().Before(files[j].info.ModTime())
		}
		return files[i].name < files[j].name
	})
	return files, nil
}

// Pending: servable, unreserved files, oldest first. Only UNserved
// reservations take a name out of the queue: a served reservation's
// file lives in served/, and a new queue file may legitimately reuse
// the same name (tomorrow's news.epub).
func (s *Store) Pending() []queueFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	files, _ := s.pendingLocked()
	return files
}

func (s *Store) pendingLocked() ([]queueFile, error) {
	taken := map[string]bool{}
	for _, e := range s.state.Reservations {
		if !e.Served {
			taken[e.File] = true
		}
	}
	var out []queueFile
	files, err := s.queueFilesLocked()
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if taken[f.name] {
			continue
		}
		if f.info.Size() > s.MaxBytes {
			target, err := uniqueName(s.oversizeDir(), f.name)
			if err == nil {
				err = os.Rename(f.path, target)
			}
			if err != nil {
				return nil, fmt.Errorf("move oversize file: %w", err)
			} else {
				log.Printf("WARNING OVERSIZE %s (%d bytes > %d): moved to oversize/", f.name, f.info.Size(), s.MaxBytes)
			}
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

type Counts struct {
	Queued   int `json:"queued"`
	Served   int `json:"served"`
	Oversize int `json:"oversize"`
	Reserved int `json:"reserved"`
}

// Counts preserves the original public fields. Health additionally reports
// whether storage could actually be read.
func (s *Store) Counts() Counts { c, _ := s.healthCounts(); return c }

func (s *Store) healthCounts() (Counts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := map[string]bool{}
	for _, e := range s.state.Reservations {
		if !e.Served {
			taken[e.File] = true
		}
	}
	files, err := s.queueFilesLocked()
	if err != nil {
		return Counts{}, err
	}
	queued := 0
	for _, f := range files {
		if !taken[f.name] {
			queued++
		}
	}
	count := func(dir string) (int, error) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return 0, err
		}
		n := 0
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				continue
			}
			info, err := e.Info()
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return 0, err
			}
			if info.Mode().IsRegular() {
				n++
			}
		}
		return n, nil
	}
	served, err := count(s.servedDir())
	if err != nil {
		return Counts{}, err
	}
	oversize, err := count(s.oversizeDir())
	if err != nil {
		return Counts{}, err
	}
	return Counts{Queued: queued, Served: served, Oversize: oversize, Reserved: len(s.state.Reservations)}, nil
}

// Reserve picks the file for this request and remembers it under
// eventID. Returns (path, replay, ok). A replayed id returns the file
// it was reserved for, from served/ (its earlier response completed)
// or queue/ (it did not). A replay whose exact file is unavailable
// returns replay=true, ok=false, distinct from an empty queue.
func (s *Store) Reserve(eventID string) (string, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.recoverMovesLocked(); err != nil {
		log.Printf("WARNING completion recovery: %v", err)
		return "", true, false
	}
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
	files, err := s.pendingLocked()
	if err != nil {
		log.Printf("WARNING queue unavailable: %v", err)
		return "", true, false
	}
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
		previous := s.cloneReservationsLocked()
		s.state.Reservations[eventID] = reservation{File: files[0].name, Served: false, TS: time.Now().Unix(), SHA256: digest}
		s.evictLocked()
		if err := s.saveStateLocked(); err != nil {
			s.state.Reservations = previous
			log.Printf("WARNING cannot persist reservation: %v", err)
			return "", true, false
		}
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
func (s *Store) Complete(path, eventID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if eventID != "" {
		entry, ok := s.state.Reservations[eventID]
		if !ok {
			return path, fmt.Errorf("reservation unavailable")
		}
		if entry.Served {
			return filepath.Join(s.servedDir(), entry.File), nil
		}
		if entry.MoveTo != "" {
			return s.finishMoveLocked(eventID, entry)
		}
		if path != filepath.Join(s.queueDir(), entry.File) || !s.reservationMatches(path, entry) {
			return path, fmt.Errorf("reservation bytes changed")
		}
		target, err := uniqueName(s.servedDir(), entry.File)
		if err != nil {
			return path, err
		}
		previous := entry
		if entry.SHA256 == "" {
			entry.SHA256, err = queueDigest(path)
			if err != nil {
				return path, err
			}
		}
		entry.MoveTo = filepath.Base(target)
		s.state.Reservations[eventID] = entry
		if err = s.saveStateLocked(); err != nil {
			s.state.Reservations[eventID] = previous
			return path, err
		}
		return s.finishMoveLocked(eventID, entry)
	}
	// Anonymous legacy delivery has no durable event key.
	if filepath.Dir(path) != s.queueDir() {
		return path, fmt.Errorf("queue path unavailable")
	}
	target, err := uniqueName(s.servedDir(), filepath.Base(path))
	if err != nil {
		return path, err
	}
	if err = os.Rename(path, target); err != nil {
		return path, err
	}
	return target, nil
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
// dot-prefixed temporary name and is atomically linked into place, so the
// server never sees a half-written file or overwrites another producer. Mtime is the copy time, so
// "oldest first" means enqueue order.
func (s *Store) EnqueueFile(src string) (string, string, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := os.Stat(src)
	if err != nil {
		return "", "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", "", 0, fmt.Errorf("not a regular input file")
	}
	size := info.Size()
	name := filepath.Base(src)
	// The temporary file and both queue destinations share the same data
	// filesystem. Copy first, then choose the destination using actual size.
	tmp, err := os.CreateTemp(s.Root, ".enqueue-*")
	if err != nil {
		return "", "", 0, err
	}
	defer os.Remove(tmp.Name())
	in, err := os.Open(src)
	if err != nil {
		tmp.Close()
		return "", "", 0, err
	}
	size, err = io.Copy(tmp, in)
	in.Close()
	if err != nil {
		tmp.Close()
		return "", "", 0, err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return "", "", 0, err
	}
	if err = tmp.Close(); err != nil {
		return "", "", 0, err
	}
	destination := s.queueDir()
	status := "queued"
	if size > s.MaxBytes {
		destination = s.oversizeDir()
		status = "oversize"
	}
	existing := filepath.Join(destination, name)
	if st, err := os.Stat(existing); err == nil && st.Size() == size && sameContent(tmp.Name(), existing) {
		return "exists", name, size, nil
	}
	// Do not allow simultaneous CLI processes or direct producers to silently
	// overwrite an already published filename. Link is atomic and refuses an
	// existing target; the hidden, synced copy is removed only after publication.
	for attempt := 0; attempt < 64; attempt++ {
		target, err := uniqueName(destination, name)
		if err != nil {
			return "", "", 0, err
		}
		err = os.Link(tmp.Name(), target)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", "", 0, err
		}
		// Publish metadata durably before returning a successful handover.
		dir, err := os.Open(destination)
		if err != nil {
			return "", "", 0, err
		}
		err = dir.Sync()
		dir.Close()
		if err != nil {
			return "", "", 0, err
		}
		if status == "oversize" {
			log.Printf("WARNING OVERSIZE %s (%d bytes > %d): kept in oversize/, use the Calibre Wireless route", filepath.Base(target), size, s.MaxBytes)
		}
		return status, filepath.Base(target), size, nil
	}
	return "", "", 0, fmt.Errorf("queue filename contention; retry")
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
		if !e.Served {
			reservedFor[e.File] = id
		}
	}
	var l Listing
	files, _ := s.queueFilesLocked()
	for _, f := range files {
		lf := ListedFile{Path: f.path, Name: f.name, ReservedFor: reservedFor[f.name], Size: f.info.Size(), ModTime: f.info.ModTime()}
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
