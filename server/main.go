// CrossPoint Sleep Sync queue server (Go, stdlib only).
//
// Serves queued EPUBs to a CrossPoint reader, oldest first, one file
// per request, over a token-protected HTTP endpoint.
//
// The reader's sleep.enter download handler (see plugin/device.json)
// makes exactly one request per sleep:
//
//	GET /next?id=<event.id>
//	X-Sync-Token: <token>
//
// Responses:
//
//	200  the oldest queued file, streamed
//	204  nothing queued: the device clears the event and sleeps
//	401  missing or wrong token
//	404  any other path
//
// Dedupe: the server reserves event.id -> file before streaming and
// replays the same file if the same id arrives again, so a delivery
// that completed on the server but failed on the device never
// consumes the next book.
//
// Data directory layout (--data-dir):
//
//	queue/      waiting files, servable
//	served/     files whose response completed at least once
//	oversize/   files over --max-bytes; never served
//	state.json  {"version": 1, "reservations": {...}}
//	token       the shared token, generated on first start
//
// Subcommands: serve, enqueue, list, gen-token.
package main

import (
	"crypto/rand"
	"encoding/base64"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const version = "1.0.0"

func defaultDataDir() string {
	if env := os.Getenv("SLEEP_SYNC_DATA_DIR"); env != "" {
		return env
	}
	return "sleep-sync-data"
}

func genTokenString() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// loadOrCreateToken: env SLEEP_SYNC_TOKEN wins; otherwise the token
// file (created with mode 600 on first start).
func loadOrCreateToken(tokenFile string) ([]byte, error) {
	if env := os.Getenv("SLEEP_SYNC_TOKEN"); env != "" {
		return []byte(env), nil
	}
	if data, err := os.ReadFile(tokenFile); err == nil {
		value := strings.TrimSpace(string(data))
		if value == "" {
			return nil, fmt.Errorf("empty token file; fix file or explicitly use --no-token on loopback")
		}
		return []byte(value), nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(tokenFile), 0o755); err != nil {
		return nil, err
	}
	value := genTokenString()
	fh, err := os.OpenFile(tokenFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err = fh.WriteString(value + "\n"); err != nil {
		fh.Close()
		return nil, err
	}
	if err = fh.Close(); err != nil {
		return nil, err
	}
	log.Printf("INFO generated a new shared token at %s; copy it into the plugin's config.json", tokenFile)
	return []byte(value), nil
}

func isLoopback(bind string) bool {
	return bind == "127.0.0.1" || bind == "localhost" || bind == "::1"
}

func main() {
	log.SetFlags(log.Ldate | log.Ltime)
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	switch os.Args[1] {
	case "serve":
		os.Exit(cmdServe(os.Args[2:]))
	case "enqueue":
		os.Exit(cmdEnqueue(os.Args[2:]))
	case "list":
		os.Exit(cmdList(os.Args[2:]))
	case "gen-token":
		fmt.Println(genTokenString())
	default:
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: sleep-sync-server [-v] {serve|enqueue|list|gen-token} ...")
	fmt.Fprintln(os.Stderr, "CrossPoint Sleep Sync queue server (Go, stdlib only). Run a subcommand with -h for its flags.")
}

type dataOptions struct {
	dataDir  string
	maxBytes int64
}

func addDataOptions(fs *flag.FlagSet, o *dataOptions) {
	fs.StringVar(&o.dataDir, "data-dir", defaultDataDir(), "queue/ served/ oversize/ state.json live here")
	fs.Int64Var(&o.maxBytes, "max-bytes", defaultMaxBytes, "files larger than this are never served")
}

func cmdServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	var o dataOptions
	addDataOptions(fs, &o)
	bind := fs.String("bind", "127.0.0.1", "address to listen on")
	port := fs.Int("port", 8788, "port to listen on")
	tokenFile := fs.String("token-file", "", "shared token file (default <data-dir>/token)")
	noToken := fs.Bool("no-token", false, "serve without a token (loopback only)")
	maxRes := fs.Int("max-reservations", defaultMaxReservations, "event ids remembered for dedupe")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	store, err := NewStore(o.dataDir, o.maxBytes, *maxRes)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sleep-sync-server:", err)
		return 1
	}
	var token []byte
	if !*noToken {
		tf := *tokenFile
		if tf == "" {
			tf = filepath.Join(o.dataDir, tokenFileName)
		}
		token, err = loadOrCreateToken(tf)
		if err != nil {
			fmt.Fprintln(os.Stderr, "sleep-sync-server:", err)
			return 1
		}
	}
	if token == nil && !isLoopback(*bind) {
		fmt.Fprintf(os.Stderr, "refusing to serve files on %s without a token: --no-token is only allowed on loopback\n", *bind)
		return 2
	}
	// One server process owns the reservation journal. CLI enqueue/list remain
	// independent; another server against this same queue cannot race recovery.
	lock, err := os.OpenFile(filepath.Join(store.Root, ".serve.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sleep-sync-server: lock:", err)
		return 1
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fmt.Fprintln(os.Stderr, "sleep-sync-server: data directory already has an active server")
		return 1
	}
	addr := net.JoinHostPort(*bind, fmt.Sprint(*port))
	auth := "required"
	if token == nil {
		auth = "disabled"
	}
	log.Printf("INFO sleep-sync queue server %s on http://%s  data=%s  token=%s  max=%d bytes/file",
		version, addr, store.Root, auth, store.MaxBytes)
	server := &http.Server{
		Addr:              addr,
		Handler:           &queueHandler{store: store, token: token},
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       20 * time.Second,
	}
	if err := server.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, "sleep-sync-server:", err)
		return 1
	}
	return 0
}

func cmdEnqueue(args []string) int {
	fs := flag.NewFlagSet("enqueue", flag.ContinueOnError)
	var o dataOptions
	addDataOptions(fs, &o)
	if err := fs.Parse(args); err != nil {
		return 1
	}
	files := fs.Args()
	if len(files) == 0 {
		fmt.Fprintln(os.Stderr, "enqueue: at least one file is required")
		return 1
	}
	store, err := NewStore(o.dataDir, o.maxBytes, defaultMaxReservations)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sleep-sync-server:", err)
		return 1
	}
	rc := 0
	for _, src := range files {
		info, err := os.Stat(src)
		if err != nil || !info.Mode().IsRegular() {
			log.Printf("ERROR not a file: %s", src)
			rc = 1
			continue
		}
		status, name, size, err := store.EnqueueFile(src)
		if err != nil {
			log.Printf("ERROR enqueue %s: %v", src, err)
			rc = 1
			continue
		}
		switch status {
		case "queued":
			fmt.Printf("queued    %s  (%d bytes)  <- %s\n", name, size, src)
			ext := strings.ToLower(filepath.Ext(src))
			if !contains(readerExtensions, ext) {
				fmt.Fprintf(os.Stderr, "  note: %s is not a reader extension %s; the device will save it but not list it\n",
					ext, strings.Join(readerExtensions, "/"))
			}
		case "oversize":
			fmt.Printf("OVERSIZE  %s  (%d bytes > %d)  kept in oversize/, send it with Calibre Wireless  <- %s\n",
				name, size, store.MaxBytes, src)
			// A real enqueue failure must take precedence over a successful
			// hand-over to oversize/, irrespective of argument order.
			if rc == 0 {
				rc = 2
			}
		default: // exists
			fmt.Printf("skipped   %s: already stored with the same content  <- %s\n", name, src)
		}
	}
	return rc
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func cmdList(args []string) int {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	var o dataOptions
	addDataOptions(fs, &o)
	if err := fs.Parse(args); err != nil {
		return 1
	}
	store, err := NewStore(o.dataDir, o.maxBytes, defaultMaxReservations)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sleep-sync-server:", err)
		return 1
	}
	listing := store.Listing()
	fmt.Printf("data dir: %s   (max %d bytes per file)\n", store.Root, store.MaxBytes)
	fmt.Printf("queue/ (%d waiting, oldest first):\n", len(listing.Queue))
	for _, f := range listing.Queue {
		note := ""
		if f.ReservedFor != "" {
			note = "   reserved for id=" + f.ReservedFor
		}
		fmt.Printf("  %s  %9d B  %s%s\n", f.ModTime.Format("2006-01-02 15:04:05"), f.Size, f.Name, note)
	}
	fmt.Printf("served/ (%d):\n", len(listing.Served))
	for _, name := range listing.Served {
		fmt.Printf("  %s\n", name)
	}
	fmt.Printf("oversize/ (%d) -> Calibre Wireless:\n", len(listing.Oversize))
	for _, f := range listing.Oversize {
		fmt.Printf("  %s  (%d bytes)\n", f.Name, f.Size)
	}
	return 0
}
