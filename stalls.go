package main

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"time"
)

// Stall clock: how long curator has seen each torrent go without data while it could have received some. qBittorrent's
// own times (added_on, last_activity) also run while a torrent waits in its queue, is stopped, or nothing is connected
// at all, so after an outage every unfinished torrent would look stalled at once.
// Only the time between two successful checks in a row counts, when both found the torrent downloading (or both
// stopped) and qBittorrent connected. Everything else pauses the clock. New data, or changing between downloading and
// stopped, starts it again. The totals are saved (STALL_STATE_FILE), so frequent restarts don't keep dead downloads.

// stallRecord is what curator has seen of one unfinished torrent.
type stallRecord struct {
	Stopped bool          `json:"stopped"` // stopped before it finished, else downloading
	Idle    time.Duration `json:"idle"`    // counted time without data, in nanoseconds
	running bool          // the last check found it downloading or stopped, not waiting
}

type stallClock struct {
	path    string
	records map[string]stallRecord // by lower-case hash
	checked time.Time              // the last check, if it could see the torrents and qBittorrent was connected; else zero
}

func loadStallClock(path string) *stallClock {
	c := &stallClock{path: path, records: map[string]stallRecord{}}
	if path == "" {
		return c
	}
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &c.records)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("Downloads: reading %s: %v", path, err)
	}
	if c.records == nil { // the file holds "null"
		c.records = map[string]stallRecord{}
	}
	return c
}

func (c *stallClock) save() {
	if c.path == "" {
		return
	}
	data, err := json.Marshal(c.records)
	if err == nil {
		tmp := c.path + ".tmp"
		if err = os.WriteFile(tmp, data, 0o644); err == nil {
			err = os.Rename(tmp, c.path)
		}
	}
	if err != nil {
		log.Printf("Downloads: saving %s: %v", c.path, err)
	}
}

// pause leaves out the time until the next successful check: this one couldn't see whether torrents can download.
func (c *stallClock) pause() { c.checked = time.Time{} }

// observe adds the time since the last check to the torrents that could have received data in it, and forgets the
// finished and removed ones.
func (c *stallClock) observe(torrents []Torrent, now time.Time) {
	var passed time.Duration
	if !c.checked.IsZero() {
		passed = max(0, now.Sub(c.checked))
	}
	c.checked = now
	seen := map[string]stallRecord{}
	for _, t := range torrents {
		// Progress, not amount_left, decides "unfinished": without metadata the size (and so amount_left) is still 0.
		if t.Progress >= 1 {
			continue
		}
		hash := strings.ToLower(t.Hash)
		r, known := c.records[hash]
		stopped := slices.Contains(stoppedStates, t.State)
		if !stopped && !slices.Contains(downloadingStates, t.State) { // queued, checking, moving, ...
			if known {
				r.running = false
				seen[hash] = r
			}
			continue
		}
		switch {
		case !known || r.Stopped != stopped:
			r = stallRecord{Stopped: stopped}
		case r.running:
			r.Idle += passed
		}
		r.running = true
		// Never longer than since the last data, so new data starts the count again.
		last := time.Unix(max(t.AddedOn, t.LastActivity), 0)
		r.Idle = max(0, min(r.Idle, now.Sub(last)))
		seen[hash] = r
	}
	c.records = seen
	c.save()
}

func (a *App) stallClock() *stallClock {
	a.stallsOnce.Do(func() { a.stalls = loadStallClock(a.Config.StallStateFile) })
	return a.stalls
}

// idleTimes updates the stall clock and returns how long each unfinished torrent (by lower-case hash) has gone without
// data. Empty while qBittorrent isn't connected: nothing is stalled then, and a new search would find nothing either.
func (a *App) idleTimes(torrents []Torrent) map[string]time.Duration {
	clock := a.stallClock()
	connected, err := a.Qbt.Connected()
	if err != nil {
		log.Printf("Downloads: not checking for stalled downloads: %v", err)
	}
	if err != nil || !connected {
		clock.pause()
		return nil
	}
	clock.observe(torrents, a.now())
	idle := map[string]time.Duration{}
	for hash, r := range clock.records {
		idle[hash] = r.Idle
	}
	return idle
}
