package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
)

type queueHandler struct {
	store *Store
	token []byte // nil: no auth (loopback-only mode)
}

func (h *queueHandler) authorized(r *http.Request) bool {
	if h.token == nil {
		return true
	}
	presented := r.Header.Get("X-Sync-Token")
	if presented == "" {
		bearer := r.Header.Get("Authorization")
		if len(bearer) >= 7 && strings.EqualFold(bearer[:7], "bearer ") {
			presented = strings.TrimSpace(bearer[7:])
		}
	}
	if presented == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), h.token) == 1
}

func sendJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Server", "SleepSyncQueue/"+version)
	if status != http.StatusNoContent {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	}
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	if body != nil && status != http.StatusNoContent {
		w.Write(body)
	}
}

func (h *queueHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	route := strings.TrimRight(r.URL.Path, "/")
	if route == "" {
		route = "/"
	}
	switch {
	case route == "/health":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			sendJSON(w, http.StatusMethodNotAllowed, []byte(`{"error":"method not allowed"}`))
			return
		}
		h.health(w, r)
	case route != "/next":
		sendJSON(w, http.StatusNotFound, []byte(`{"error":"not found"}`))
	default:
		if !h.authorized(r) {
			log.Printf("WARNING GET /next from %s -> 401 (missing or wrong token)", remoteIP(r))
			sendJSON(w, http.StatusUnauthorized, []byte(`{"error":"unauthorized"}`))
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			sendJSON(w, http.StatusMethodNotAllowed, []byte(`{"error":"method not allowed"}`))
			return
		}
		h.next(w, r)
	}
}

func remoteIP(r *http.Request) string {
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i >= 0 {
		return host[:i]
	}
	return host
}

func (h *queueHandler) health(w http.ResponseWriter, r *http.Request) {
	counts, err := h.store.healthCounts()
	if err != nil {
		sendJSON(w, http.StatusServiceUnavailable, []byte(`{"ok":false,"error":"queue storage unavailable"}`))
		return
	}
	body, _ := json.Marshal(struct {
		OK bool `json:"ok"`
		Counts
	}{OK: true, Counts: counts})
	sendJSON(w, http.StatusOK, body)
}

func (h *queueHandler) next(w http.ResponseWriter, r *http.Request) {
	rawID := r.URL.Query().Get("id")
	eventID := classifyEventID(rawID)
	if eventID == "" && rawID != "" {
		log.Printf("WARNING request id=%q is not a usable event id; serving without dedupe", rawID)
	}
	path, replay, ok := h.store.Reserve(eventID)
	if !ok {
		if replay {
			log.Printf("WARNING GET /next id=%s -> 503 (reserved file unavailable)", dash(rawID))
			sendJSON(w, http.StatusServiceUnavailable, []byte(`{"error":"reserved file unavailable"}`))
			return
		}
		log.Printf("INFO GET /next id=%s -> 204 (queue empty)", dash(rawID))
		sendJSON(w, http.StatusNoContent, nil)
		return
	}
	fh, info, err := h.store.openReserved(path, eventID)
	if err != nil {
		log.Printf("WARNING GET /next id=%s: %v", dash(rawID), err)
		sendJSON(w, http.StatusServiceUnavailable, []byte(`{"error":"reserved file unavailable"}`))
		return
	}
	defer fh.Close()
	w.Header().Set("Server", "SleepSyncQueue/"+version)
	w.Header().Set("Content-Type", "application/epub+zip")
	w.Header().Set("Content-Length", fmt.Sprint(info.Size()))
	w.Header().Set("X-Sync-Filename", url.PathEscape(info.Name()))
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusOK)
	// Stream at most the verified length even if the underlying file
	// changes; a short transfer must not commit the reservation.
	if _, err := io.CopyN(w, fh, info.Size()); err != nil {
		// The response did not complete: the file stays where it is
		// and the reservation is kept, so a retry of the same id
		// serves it again.
		log.Printf("WARNING GET /next id=%s -> client went away (%v) during %s; kept for retry",
			dash(rawID), err, info.Name())
		return
	}
	final, err := h.store.Complete(path, eventID)
	if err != nil {
		log.Printf("WARNING GET /next id=%s: response sent, completion pending: %v", dash(rawID), err)
		return
	}
	replayNote := ""
	if replay {
		replayNote = " replay"
	}
	log.Printf("INFO GET /next id=%s -> 200 %s (%d bytes)%s", dash(rawID), final, info.Size(), replayNote)
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

var _ = url.URL{}
