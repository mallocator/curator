package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log"
	"net"
	"os"
	"slices"
	"strings"
	"time"
)

// Stall clock: how long curator has seen each torrent go without data while it could have received some. qBittorrent's
// own times (added_on, last_activity) also run while a torrent waits in its queue, is stopped, or nothing is connected
// at all, so after an outage every unfinished torrent would look stalled at once.
// Only the time between two successful checks in a row counts, when both found the torrent downloading (or both
// stopped), qBittorrent connected and the internet reachable. Everything else pauses the clock. New data, or changing
// between downloading and stopped, starts it again. The totals are saved (STALL_STATE_FILE), so frequent restarts don't
// keep dead downloads.

// stallRecord is what curator has seen of one unfinished torrent.
type stallRecord struct {
	Stopped bool          `json:"stopped"` // stopped before it finished, else downloading
	Idle    time.Duration `json:"idle"`    // counted time without data, in nanoseconds
	running bool          // the last check found it downloading or stopped, not waiting
}

type stallClock struct {
	path    string
	records map[string]stallRecord // by lower-case hash
	checked time.Time              // the last check, if it could see the torrents and they could download; else zero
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
		err = replaceFile(c.path, data, 0o644)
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

// internetUp reports whether one of hosts answers a TLS handshake; without hosts it isn't checked. curator has to look
// itself: with only the line behind the router cut, qBittorrent 5.3.1 kept its connection_status and dht_nodes, and
// still listed peers for a torrent without data (tried 2026-12-23). An accepted TCP connection isn't enough: Docker
// Desktop accepts one for every address. Any certificate will do, as nothing is sent.
func internetUp(hosts []string) bool {
	dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}}
	for _, host := range hosts {
		conn, err := dialer.DialContext(context.Background(), "tcp", host)
		if err == nil {
			conn.Close()
			return true
		}
		var badCert *tls.CertificateVerificationError
		if errors.As(err, &badCert) {
			return true
		}
	}
	return len(hosts) == 0
}

func (a *App) stallClock() *stallClock {
	a.stallsOnce.Do(func() { a.stalls = loadStallClock(a.Config.StallStateFile) })
	return a.stalls
}

// idleTimes updates the stall clock and returns how long each unfinished torrent (by lower-case hash) has gone without
// data. Empty while qBittorrent isn't connected or the internet is down: nothing is stalled then, and a new search would
// find nothing either.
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
	if !internetUp(a.Config.InternetCheck) {
		log.Printf("Downloads: not checking for stalled downloads: no internet (none of %s answers)", strings.Join(a.Config.InternetCheck, ", "))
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
