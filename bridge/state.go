package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
)

// State is the bridge's single state file: what each pass has processed
// or marked as baseline, so one scheduled run is cheap and deduplicated.
type State struct {
	NewsHanded    map[string]string `json:"news_handed"`           // "<book id>:<timestamp>" -> file name
	NewsPrimed    map[string]bool   `json:"news_primed,omitempty"` // baseline only, not delivered
	LastSeen      string            `json:"last_seen"`             // newest Calibre timestamp processed
	IDsAtLastSeen []int             `json:"ids_at_last_seen"`
	ReadeckSeen   map[string]string `json:"readeck_seen"` // file name -> sha256
	CalibrePrimed bool              `json:"calibre_primed"`
	PendingBooks  map[int]string    `json:"pending_books,omitempty"` // post-baseline books awaiting EPUB
}

func loadState(path string) (*State, error) {
	s := &State{
		NewsHanded:  map[string]string{},
		ReadeckSeen: map[string]string{},
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, err
	}
	if s.NewsHanded == nil {
		s.NewsHanded = map[string]string{}
	}
	if s.ReadeckSeen == nil {
		s.ReadeckSeen = map[string]string{}
	}
	return s, nil
}

func (s *State) save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	// Avoid rewriting an unchanged state on every hourly idle tick. Preserve
	// mode migration for older installations.
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		if info, err := os.Stat(path); err == nil && info.Mode().Perm() == 0600 {
			return nil
		}
	}
	// CreateTemp creates a private (0600) file with an exclusive name.
	// An atomic rename preserves the previous state if the write fails.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".bridge-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
