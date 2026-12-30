package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var testToken = []byte("test-token-0123456789")

func newTestServer(t *testing.T, maxBytes int64) (*httptest.Server, *Store, *fixture) {
	t.Helper()
	f := newFixture(t)
	s := f.store(t, maxBytes)
	srv := httptest.NewServer(&queueHandler{store: s, token: testToken})
	t.Cleanup(srv.Close)
	return srv, s, f
}

func get(t *testing.T, srv *httptest.Server, path string, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest("GET", srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, body
}

func auth() map[string]string {
	return map[string]string{"X-Sync-Token": string(testToken)}
}

func TestAuthMatrix(t *testing.T) {
	srv, _, _ := newTestServer(t, defaultMaxBytes)
	if code, _, _ := get(t, srv, "/next?id=1", nil); code != 401 {
		t.Fatalf("no token -> %d", code)
	}
	if code, _, _ := get(t, srv, "/next?id=1", map[string]string{"X-Sync-Token": "wrong"}); code != 401 {
		t.Fatalf("wrong token -> %d", code)
	}
	if code, _, _ := get(t, srv, "/next?id=1", auth()); code != 204 {
		t.Fatalf("header token -> %d", code)
	}
	bearer := map[string]string{"Authorization": "Bearer " + string(testToken)}
	if code, _, _ := get(t, srv, "/next?id=1", bearer); code != 204 {
		t.Fatalf("bearer token -> %d", code)
	}
}

func TestUnknownPathIs404(t *testing.T) {
	srv, _, _ := newTestServer(t, defaultMaxBytes)
	if code, _, body := get(t, srv, "/nope", auth()); code != 404 || !strings.Contains(string(body), "not found") {
		t.Fatalf("-> %d %s", code, body)
	}
}

func TestHealthIsOpenAndCounts(t *testing.T) {
	srv, s, f := newTestServer(t, 1000)
	f.enqueue(t, s, "big.epub", "big", 3000)
	code, _, body := get(t, srv, "/health", nil) // no token: health is open
	if code != 200 {
		t.Fatalf("health -> %d", code)
	}
	if !strings.Contains(string(body), `"oversize":1`) || !strings.Contains(string(body), `"queued":0`) {
		t.Fatalf("health body = %s", body)
	}
}

func TestEmptyQueueIs204WithoutContentLength(t *testing.T) {
	srv, _, _ := newTestServer(t, defaultMaxBytes)
	code, header, body := get(t, srv, "/next?id=0000abcd-1", auth())
	if code != 204 || len(body) != 0 {
		t.Fatalf("-> %d body %d bytes", code, len(body))
	}
	if _, present := header["Content-Length"]; present {
		t.Fatalf("204 must not carry Content-Length, headers = %v", header)
	}
}

func TestServeAndReplayOverHTTP(t *testing.T) {
	srv, s, f := newTestServer(t, defaultMaxBytes)
	f.enqueue(t, s, "first.epub", "first", 0)
	f.enqueue(t, s, "second.epub", "second", 0)

	code, header, body := get(t, srv, "/next?id=evt-1", auth())
	if code != 200 || string(body) != string(epub("first", 0)) {
		t.Fatalf("first -> %d %q", code, body)
	}
	if header.Get("X-Sync-Filename") != "first.epub" {
		t.Fatalf("X-Sync-Filename = %q", header.Get("X-Sync-Filename"))
	}
	if got := names(t, s.servedDir()); len(got) != 1 || got[0] != "first.epub" {
		t.Fatalf("served = %v", got)
	}
	// Replay: same id, same book, queue does not advance.
	code, _, body = get(t, srv, "/next?id=evt-1", auth())
	if code != 200 || string(body) != string(epub("first", 0)) {
		t.Fatalf("replay -> %d %q", code, body)
	}
	code, _, body = get(t, srv, "/next?id=evt-2", auth())
	if code != 200 || string(body) != string(epub("second", 0)) {
		t.Fatalf("second -> %d %q", code, body)
	}
	if code, _, _ := get(t, srv, "/next?id=evt-3", auth()); code != 204 {
		t.Fatalf("drained queue -> %d", code)
	}
	// The token file the installer writes must not be confused with a
	// queue file: nothing here may live outside the data dir layout.
	if _, err := os.Stat(filepath.Join(s.Root, "state.json")); err != nil {
		t.Fatalf("state.json missing: %v", err)
	}
}

func TestMissingReservedFileDoesNotConsumeNewSameNameEntry(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	handler := &queueHandler{store: s, token: testToken}
	get := func(id string) (int, []byte) {
		req := httptest.NewRequest("GET", "/next?id="+id, nil)
		req.Header.Set("X-Sync-Token", string(testToken))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	}
	f.enqueue(t, s, "news.epub", "day1", 0)
	if code, _ := get("evt-first"); code != 200 {
		t.Fatalf("first -> %d", code)
	}
	if err := os.Remove(filepath.Join(s.servedDir(), "news.epub")); err != nil {
		t.Fatal(err)
	}
	f.enqueue(t, s, "news.epub", "day2", 0)
	if code, _ := get("evt-first"); code != http.StatusServiceUnavailable {
		t.Fatalf("missing replay -> %d, must fail without consuming the next book", code)
	}
	code, body := get("evt-second")
	if code != 200 || string(body) != string(epub("day2", 0)) {
		t.Fatalf("second -> %d %q", code, body)
	}
	// The new response may have reused the old served filename. The
	// original event still must not be mapped to the new bytes.
	if code, _ := get("evt-first"); code != http.StatusServiceUnavailable {
		t.Fatalf("old replay after new completion -> %d", code)
	}
}

func TestHealthReportsUnavailableStorage(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	if err := os.Remove(s.queueDir()); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	(&queueHandler{store: s, token: testToken}).ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("health availability: %d", rec.Code)
	}
}

func TestReadOnlyHealthAndDeliveryCacheContract(t *testing.T) {
	f := newFixture(t)
	s := f.store(t, defaultMaxBytes)
	f.enqueue(t, s, "first.epub", "first", 0)
	rec := httptest.NewRecorder()
	(&queueHandler{store: s, token: testToken}).ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || s.Counts().Queued != 1 {
		t.Fatal("health must not consume or cache queue state")
	}
}
