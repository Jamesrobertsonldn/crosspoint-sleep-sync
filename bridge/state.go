package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// State is the bridge's single state file: what each pass has already
// handed over, so one scheduled run is cheap and never repeats itself.
type State struct {
	NewsHanded      map[string]string `json:"news_handed"` // "<book id>:<timestamp>" -> file name
	LastSeen        string            `json:"last_seen"`   // newest Calibre timestamp processed
	IDsAtLastSeen   []int             `json:"ids_at_last_seen"`
	ReadeckSeen     map[string]string `json:"readeck_seen"` // file name -> sha256
	CalibrePrimed   bool              `json:"calibre_primed"`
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
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
