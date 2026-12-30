// sleep-sync-bridge: the single enqueue bridge for CrossPoint Sleep Sync.
//
// One run does three passes and hands everything it finds to the queue
// server's own CLI, so the server's rules (1 MB gate, name handling,
// oversize routing) apply identically whatever the source:
//
//	news     Calibre books tagged "News" fetched in the last 26 hours
//	books    Calibre books added since the last run (high-water mark)
//	readeck  new or changed EPUBs in the Readeck export folder
//
// State lives in one JSON file next to the queue data. Exits non-zero
// only on real failures (a locked Calibre DB, a missing library); an
// oversize file is a successful hand-over (CLI exit 2), not an error.
//
//	sudo -u user sleep-sync-bridge \
//	    --library "~/Books/Calibre Library" \
//	    --data-dir ~/Library/Application\ Support/SleepSync \
//	    --watch-dir ~/Books/readeck-out [--prime-only] [--dry-run] [--backfill 5]
package main

import (
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	var (
		library   = flag.String("library", "", "path to the Calibre library (empty: skip Calibre passes)")
		dataDir   = flag.String("data-dir", "", "queue server data dir (required)")
		watchDir  = flag.String("watch-dir", "", "Readeck export folder (empty: skip)")
		statePath = flag.String("state", "", "state file (default <data-dir>/bridge-state.json)")
		serverCLI = flag.String("server-cli", "", "path to sleep-sync-server (default: beside this binary, ../server/, or PATH)")
		dryRun    = flag.Bool("dry-run", false, "preview the operation without enqueueing or changing state")
		primeOnly = flag.Bool("prime-only", false, "mark current eligible items in enabled lanes as the baseline; never enqueue")
		backfill  = flag.Int("backfill", 0, "on the first books pass, enqueue the N most recent books")
		noNews    = flag.Bool("no-news", false, "skip the news pass")
		noBooks   = flag.Bool("no-books", false, "skip the new-books pass")
		noReadeck = flag.Bool("no-readeck", false, "skip the Readeck pass")
	)
	flag.Parse()
	backfillSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "backfill" {
			backfillSet = true
		}
	})
	if *primeOnly && backfillSet {
		fmt.Fprintln(os.Stderr, "sleep-sync-bridge: --prime-only cannot be combined with --backfill")
		os.Exit(1)
	}
	if *dataDir == "" {
		fmt.Fprintln(os.Stderr, "sleep-sync-bridge: --data-dir is required")
		os.Exit(1)
	}
	if *serverCLI == "" {
		*serverCLI = defaultServerCLI()
	}
	stateFile := *statePath
	if stateFile == "" {
		stateFile = filepath.Join(*dataDir, "bridge-state.json")
	}
	// A scheduled and a manual run must not race the same checkpoint.
	// Dry runs stay strictly read-only.
	if !*dryRun {
		if err := os.MkdirAll(filepath.Dir(stateFile), 0700); err != nil {
			fmt.Fprintln(os.Stderr, "sleep-sync-bridge: state directory:", err)
			os.Exit(1)
		}
		lock, err := os.OpenFile(stateFile+".lock", os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			fmt.Fprintln(os.Stderr, "sleep-sync-bridge: lock:", err)
			os.Exit(1)
		}
		defer lock.Close()
		if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			fmt.Fprintln(os.Stderr, "sleep-sync-bridge: another run holds the checkpoint")
			os.Exit(1)
		}
	}
	st, err := loadState(stateFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sleep-sync-bridge: state:", err)
		os.Exit(1)
	}

	var books []Book
	if *library != "" && (!*noNews || !*noBooks) {
		books, err = loadBooks(*library)
		if err != nil {
			fmt.Fprintln(os.Stderr, "sleep-sync-bridge: calibre:", err)
			os.Exit(1)
		}
	}

	checkpoint := func() {
		if !*dryRun {
			if err := st.save(stateFile); err != nil {
				fmt.Fprintln(os.Stderr, "sleep-sync-bridge: saving state:", err)
				os.Exit(1)
			}
		}
	}
	run := func(name string, picks []string) {
		if *primeOnly {
			if *dryRun {
				fmt.Printf("%s: %d would be marked as baseline (no enqueue)\n", name, len(picks))
			} else {
				checkpoint()
				fmt.Printf("%s: %d marked as baseline (no enqueue)\n", name, len(picks))
			}
			return
		}
		n, err := handOver(picks, *dataDir, *serverCLI, *dryRun)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sleep-sync-bridge: %s pass: %v\n", name, err)
			os.Exit(1)
		}
		if *dryRun {
			fmt.Printf("%s: %d would be handed to the queue\n", name, n)
		} else {
			checkpoint()
			fmt.Printf("%s: %d handed to the queue\n", name, n)
		}
	}

	if *library != "" && !*noNews {
		nowUTC := time.Now().UTC().Format(calibreTimeFormat)
		if *primeOnly {
			run("news", primeNews(books, st, nowUTC))
		} else {
			run("news", newsPicks(books, st, nowUTC))
		}
	}
	if *library != "" && !*noBooks {
		if *primeOnly {
			run("books", primeBooks(books, st))
		} else {
			run("books", bookPicks(books, st, *backfill))
		}
	}
	if *watchDir != "" && !*noReadeck {
		picks, err := readeckPicks(*watchDir, st)
		if err != nil {
			fmt.Fprintln(os.Stderr, "sleep-sync-bridge: readeck:", err)
			os.Exit(1)
		}
		run("readeck", picks)
	}

	checkpoint()
}

// readeckPicks: EPUBs in the folder whose name+content are new.
func readeckPicks(dir string, st *State) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if st.ReadeckSeen == nil {
		st.ReadeckSeen = map[string]string{}
	}
	var picks []string
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".epub") || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		digest, err := fileDigest(path)
		if err != nil {
			return nil, err
		}
		if st.ReadeckSeen[entry.Name()] == digest {
			continue
		}
		st.ReadeckSeen[entry.Name()] = digest
		picks = append(picks, path)
	}
	return picks, nil
}

func fileDigest(path string) (string, error) {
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

// handOver runs the queue server's enqueue CLI. Exit 0 (all queued)
// and exit 2 (some oversize, kept aside) are both success.
func handOver(files []string, dataDir, serverCLI string, dryRun bool) (int, error) {
	if len(files) == 0 {
		return 0, nil
	}
	if dryRun {
		for _, f := range files {
			fmt.Println("DRY-RUN would enqueue", f)
		}
		return len(files), nil
	}
	args := []string{"enqueue", "--data-dir", dataDir}
	args = append(args, files...)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, serverCLI, args...)
	out, err := cmd.CombinedOutput()
	fmt.Print(string(out))
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 2 {
			return len(files), nil
		}
		return 0, fmt.Errorf("enqueue CLI: %w", err)
	}
	return len(files), nil
}

func defaultServerCLI() string {
	exe, err := os.Executable()
	if err == nil {
		for _, candidate := range []string{
			filepath.Join(filepath.Dir(exe), "sleep-sync-server"),
			filepath.Join(filepath.Dir(exe), "..", "server", "sleep-sync-server"),
		} {
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
	}
	return "sleep-sync-server" // last resort: PATH lookup will fail loudly
}
