package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"time"
)

// ruleMemory remembers which movies the collection rule already handled (exclusions and unmonitors), so it acts once per
// movie: when the owner re-monitors a movie in Radarr or deletes its exclusion, curator leaves it that way.
type ruleMemory struct {
	Unmonitored map[int]string `json:"unmonitored"` // tmdb -> when and why
	Excluded    map[int]string `json:"excluded"`
	path        string
}

// loadRuleMemory reads the memory file. Without one (first run), every movie Radarr already has unmonitored without a
// file and every existing exclusion counts as handled: earlier versions applied the rules without remembering them.
// A file that can't be read is an error: an empty memory would undo the owner's changes and overwrite the record.
func loadRuleMemory(path string, radarrMovies []map[string]any, excluded map[int]bool) (*ruleMemory, error) {
	m := &ruleMemory{Unmonitored: map[int]string{}, Excluded: map[int]string{}, path: path}
	if path == "" {
		return m, nil
	}
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, m); err != nil {
			return nil, fmt.Errorf("reading %s: %w", path, err)
		}
		if m.Unmonitored == nil {
			m.Unmonitored = map[int]string{}
		}
		if m.Excluded == nil {
			m.Excluded = map[int]string{}
		}
		return m, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err // names the file
	}
	stamp := time.Now().Format("2006-01-02") + " (before v2.5)"
	for _, mv := range radarrMovies {
		if tmdb := toInts([]any{mv["tmdbId"]}); len(tmdb) == 1 && mv["monitored"] == false && mv["hasFile"] != true {
			m.Unmonitored[tmdb[0]] = stamp
		}
	}
	for id := range excluded {
		m.Excluded[id] = stamp
	}
	if err := m.save(); err != nil {
		return nil, err
	}
	return m, nil
}

// claim records a movie in handled (Unmonitored or Excluded) and saves that. Call it before changing the movie in
// Radarr: on an error leave the movie alone, or a later sync would change it again after the owner changed it back.
func (m *ruleMemory) claim(handled map[int]string, tmdb int, reason string) error {
	handled[tmdb] = time.Now().Format("2006-01-02") + " " + reason
	if err := m.save(); err != nil {
		delete(handled, tmdb)
		return err
	}
	return nil
}

// release takes a claim back when Radarr refused the change, so the next sync tries the movie again.
func (m *ruleMemory) release(handled map[int]string, tmdb int) {
	delete(handled, tmdb)
	if err := m.save(); err != nil {
		log.Printf("Simkl: tmdb %d stays recorded as handled: %v", tmdb, err)
	}
}

func (m *ruleMemory) save() error {
	if m.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("saving %s: %w", m.path, err)
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return fmt.Errorf("saving %s: %w", m.path, err)
	}
	if err := os.Rename(tmp, m.path); err != nil {
		return fmt.Errorf("saving %s: %w", m.path, err)
	}
	return nil
}
