package main

import (
	"fmt"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Download health: Sonarr and Radarr leave broken downloads in their queue forever. Every sweep, curator
// removes them from qBittorrent through the app's queue, blocklists the release and lets the app search again:
//   - fakes and unusable downloads: an executable or an archive instead of a video, or nothing importable;
//   - stalled downloads: no data (or no metadata) for STALL_TIMEOUT while they could download (stalls.go);
//   - stopped downloads: stopped before they finished for STOPPED_TIMEOUT. Nothing restarts them (The
//     Altruists S01E05, 2026-11-23: stopped at 11.8 % with no seeds for 76 hours until the owner noticed).
// A torrent tagged `keep` in qBittorrent is never rejected as stalled or stopped.
// A download whose video is already gone from the downloads share was moved by an import that failed halfway (the
// file reached the series folder, the database write didn't, e.g. "database is locked" on a busy disk). Sonarr then
// reports "no files found are eligible" too, but the release is good: rescan the series/movie so the app finds the
// file, and drop the queue entry without blocklisting or searching again.
// Never for fakes: a single-file torrent whose file is an executable (Dark Matter S02E09 and Grey's Anatomy S23E02,
// 2026-10-22/24: "... H264-FLUX.exe", "... H264-EZTV.exe" from Knaben) has nothing at its output path either, because
// qBittorrent skips the excluded file and completes with 0 bytes. Treated as moved, they were removed without
// blocklisting and grabbed again every sweep (12 and 21 times); now they are rejected and blocklisted.

type queueItem struct {
	ID             int     `json:"id"`
	Title          string  `json:"title"`
	DownloadID     string  `json:"downloadId"`
	Protocol       string  `json:"protocol"`
	TrackedState   string  `json:"trackedDownloadState"`
	OutputPath     string  `json:"outputPath"`
	SeriesID       int     `json:"seriesId"`  // Sonarr
	EpisodeID      int     `json:"episodeId"` // Sonarr
	MovieID        int     `json:"movieId"`   // Radarr
	SizeLeft       float64 `json:"sizeleft"`  // bytes
	StatusMessages []struct {
		Messages []string `json:"messages"`
	} `json:"statusMessages"`
}

// unusableReasons are Sonarr/Radarr import warnings that mean the download will never import, whichever file has them.
var unusableReasons = []string{"executable file", "archive file", "no files found are eligible"}

// undeterminedSample is their warning when they can't read the running time: the file may be fine, so it stays queued.
const undeterminedSample = "unable to determine if file is a sample"

// unusable returns the warning that means the download will never import, or "".
func (q queueItem) unusable() string {
	if !q.importStuck() {
		return ""
	}
	for _, sm := range q.StatusMessages {
		for _, m := range sm.Messages {
			lower := strings.ToLower(m)
			if slices.ContainsFunc(unusableReasons, func(r string) bool { return strings.Contains(lower, r) }) {
				return m
			}
		}
	}
	return ""
}

// onlySamples returns the "Sample" warning if every file the app didn't import has one, else "". The apps report one
// entry per such file, after a first entry without messages; files they did import have none (partlyImported).
func (q queueItem) onlySamples() string {
	if !q.importStuck() {
		return ""
	}
	reason := ""
	for _, sm := range q.StatusMessages {
		if len(sm.Messages) == 0 {
			continue
		}
		i := slices.IndexFunc(sm.Messages, func(m string) bool {
			lower := strings.ToLower(m)
			return strings.Contains(lower, "sample") && !strings.Contains(lower, undeterminedSample)
		})
		if i < 0 {
			return ""
		}
		reason = sm.Messages[i]
	}
	return reason
}

// importStuck reports a finished download the app hasn't imported.
func (q queueItem) importStuck() bool {
	return q.TrackedState == "importPending" || q.TrackedState == "importBlocked" || q.TrackedState == "importFailed"
}

// junkExts are the files of fakes: a folder holding one of these isn't an emptied download.
var junkExts = []string{".exe", ".lnk", ".scr", ".bat", ".cmd", ".msi", ".zip", ".rar", ".7z", ".iso"}

// junkPath reports an output path that is itself a fake's file (a single-file torrent of an .exe and the like).
func junkPath(path string) bool {
	return slices.Contains(junkExts, strings.ToLower(filepath.Ext(path)))
}

// alreadyMoved reports a download whose content has been moved away: the path is gone, or it's a folder left with
// extras only (no video, nothing a fake would hold). The parent must exist, so an unmounted share never qualifies.
func alreadyMoved(path string) bool {
	if path == "" {
		return false
	}
	p := filepath.Clean(path)
	if st, err := os.Stat(filepath.Dir(p)); err != nil || !st.IsDir() {
		return false
	}
	st, err := os.Stat(p)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil || !st.IsDir() {
		return false
	}
	moved := true
	// The callback handles every error itself (an unreadable entry means "not moved"), so WalkDir returns nil.
	_ = filepath.WalkDir(p, func(f string, d fs.DirEntry, err error) error {
		if err != nil {
			moved = false
			return filepath.SkipAll
		}
		ext := strings.ToLower(filepath.Ext(f))
		if !d.IsDir() && (slices.Contains(videoExts, ext) || slices.Contains(junkExts, ext)) {
			moved = false
			return filepath.SkipAll
		}
		return nil
	})
	return moved
}

// downloadingStates are the states of a torrent that should be receiving data (queued ones wait for a slot).
var downloadingStates = []string{"downloading", "forcedDL", "stalledDL", "metaDL", "forcedMetaDL"}

// stoppedStates are the states of a download stopped before it finished: stoppedDL in qBittorrent 5, pausedDL before.
var stoppedStates = []string{"stoppedDL", "pausedDL"}

// keepTag exempts a torrent from the stall rules, e.g. one stopped on purpose for longer than STOPPED_TIMEOUT.
const keepTag = "keep"

// stallTimeout is how long a torrent may go without data before it counts as stalled; 0 means never.
func stallTimeout(t Torrent, c Config) time.Duration {
	switch {
	case t.hasTag(keepTag):
		return 0
	case slices.Contains(downloadingStates, t.State):
		return c.StallTimeout
	case slices.Contains(stoppedStates, t.State):
		return c.StoppedTimeout
	}
	return 0
}

func (a *Arr) Queue() ([]queueItem, error) {
	var page struct {
		Records []queueItem `json:"records"`
	}
	err := a.do("GET", "/api/v3/queue?pageSize=500", nil, &page)
	return page.Records, err
}

// Reject removes a download from the client, blocklists its release and lets the app search for another.
func (a *Arr) Reject(id int) error {
	return a.do("DELETE", fmt.Sprintf("/api/v3/queue/%d?removeFromClient=true&blocklist=true&skipRedownload=false", id), nil, nil)
}

// Remove drops a download from the queue and the client without blocklisting it or searching again.
func (a *Arr) Remove(id int) error {
	return a.do("DELETE", fmt.Sprintf("/api/v3/queue/%d?removeFromClient=true&blocklist=false&skipRedownload=true", id), nil, nil)
}

// partlyImported reports whether the app imported any file of a download (event type 3 in both apps), such as the
// other episodes of a season pack.
func (a *Arr) partlyImported(downloadID string) (bool, error) {
	hist, err := a.history("history?pageSize=1&eventType=3&downloadId=" + url.QueryEscape(downloadID))
	return len(hist) > 0, err
}

// Rescan has the app scan the item's series (Sonarr) or movie (Radarr) folder for files it doesn't know yet.
func (a *Arr) Rescan(q queueItem) error {
	switch {
	case q.SeriesID > 0:
		return a.do("POST", "/api/v3/command", map[string]any{"name": "RescanSeries", "seriesId": q.SeriesID}, nil)
	case q.MovieID > 0:
		return a.do("POST", "/api/v3/command", map[string]any{"name": "RescanMovie", "movieId": q.MovieID}, nil)
	}
	return fmt.Errorf("no series or movie ID")
}

// downloadKind is what CheckDownloads does with one queue item.
type downloadKind int

const (
	downloadSkip           downloadKind = iota
	downloadRejectUnusable              // a fake or nothing importable: reject, blocklist, search again
	downloadRejectSamples               // only samples: as unusable, unless the app imported other files of it
	downloadRejectStalled               // no data for its timeout: reject, blocklist, search again
	downloadRescanMoved                 // an import that failed halfway: rescan, remove without blocklisting
)

// downloadAction is the decision for one queue item: its kind and the reason to log.
type downloadAction struct {
	kind   downloadKind
	reason string
}

// decideDownload applies the download health rules to one queue item and its torrent (known: qBittorrent has it; idle:
// how long it has gone without data, see stalls.go).
// It changes nothing; for a download that can't import it looks at the output path to tell a moved one from a fake.
func decideDownload(q queueItem, t Torrent, known bool, idle time.Duration, c Config) downloadAction {
	if (q.Protocol != "" && q.Protocol != "torrent") || !known {
		return downloadAction{} // rejecting deletes the torrent's data: only for torrents whose location we can check
	}
	if reason := q.unusable(); reason != "" {
		if strings.Contains(strings.ToLower(reason), "no files found are eligible") && t.Size > 0 &&
			!junkPath(q.OutputPath) && alreadyMoved(q.OutputPath) {
			return downloadAction{downloadRescanMoved, reason}
		}
		return downloadAction{downloadRejectUnusable, reason}
	}
	if reason := q.onlySamples(); reason != "" {
		return downloadAction{downloadRejectSamples, reason}
	}
	if timeout := stallTimeout(t, c); timeout > 0 && idle > timeout {
		return downloadAction{downloadRejectStalled, fmt.Sprintf("stalled (%s) for over %s", t.State, timeout)}
	}
	return downloadAction{}
}

// CheckDownloads applies the download health rules to Sonarr's and Radarr's queues.
func (a *App) CheckDownloads() {
	if a.Qbt == nil || (a.Sonarr == nil && a.Radarr == nil) {
		return
	}
	if err := a.Qbt.Login(); err != nil {
		a.stallClock().pause()
		log.Printf("Downloads: %v", err)
		return
	}
	torrents, err := a.Qbt.Torrents()
	if err != nil {
		a.stallClock().pause()
		log.Printf("Downloads: %v", err)
		return
	}
	byHash := map[string]Torrent{}
	for _, t := range torrents {
		byHash[strings.ToLower(t.Hash)] = t
	}
	idle := a.idleTimes(torrents)
	type namedArr struct {
		name string
		arr  *Arr
	}
	var apps []namedArr
	if a.Sonarr != nil {
		apps = append(apps, namedArr{"Sonarr", a.Sonarr.arr()})
	}
	if a.Radarr != nil {
		apps = append(apps, namedArr{"Radarr", a.Radarr})
	}
	removed := 0
	for _, app := range apps {
		items, err := app.arr.Queue()
		if err != nil {
			log.Printf("Downloads (%s): %v", app.name, err)
			continue
		}
		// Sonarr has one entry per episode of a season pack: the first one that needs action settles its download.
		// Entries that need nothing don't, as their states can differ; those without a download ID always need nothing.
		// One kept after its samples check isn't settled: a later entry can still have another reason to reject it.
		settled, samplesChecked := map[string]bool{}, map[string]bool{}
		for _, q := range items {
			hash := strings.ToLower(q.DownloadID)
			if settled[hash] {
				continue
			}
			t, known := byHash[hash]
			act := decideDownload(q, t, known, idle[hash], a.Config)
			if act.kind == downloadSkip || (act.kind == downloadRejectSamples && samplesChecked[hash]) {
				continue
			}
			if err := a.deletable(t.SavePath); err != nil {
				settled[hash] = true
				log.Printf("Downloads (%s): refusing to reject %s: %v", app.name, q.Title, err)
				continue
			}
			if act.kind == downloadRejectSamples {
				samplesChecked[hash] = true
				if imported, err := app.arr.partlyImported(q.DownloadID); err != nil {
					log.Printf("Downloads (%s): keeping %s, its import history can't be read: %v", app.name, q.Title, err)
					continue
				} else if imported {
					continue
				}
			}
			if removed >= a.Config.SweepMaxRemove {
				log.Printf("Downloads: limit of %d removals reached, the rest waits for the next run", a.Config.SweepMaxRemove)
				return
			}
			settled[hash] = true // also when it fails: the next run tries again
			if a.applyDownload(app.name, app.arr, q, act) {
				removed++
			}
		}
	}
}

// applyDownload carries out a decision (or logs it in a dry run) and reports whether a download left the queue.
func (a *App) applyDownload(name string, app *Arr, q queueItem, act downloadAction) bool {
	moved := act.kind == downloadRescanMoved
	switch {
	case a.Config.DryRun && moved:
		log.Printf("[dry run] Downloads (%s): would rescan and remove %s (files already moved out of %s)", name, q.Title, q.OutputPath)
		return false
	case a.Config.DryRun:
		log.Printf("[dry run] Downloads (%s): would reject %s: %s", name, q.Title, act.reason)
		return false
	case moved:
		if err := app.Rescan(q); err != nil {
			log.Printf("Downloads (%s): rescanning for %s: %v", name, q.Title, err)
			return false
		}
		if err := app.Remove(q.ID); err != nil {
			log.Printf("Downloads (%s): removing %s: %v", name, q.Title, err)
			return false
		}
		log.Printf("Downloads (%s): %s was already moved out of %s (import failed halfway); rescanned, removed without blocklisting", name, q.Title, q.OutputPath)
		metrics.Inc("curator_actions_total", "action", "download_rescanned", "reason", "moved")
		return true
	}
	if err := app.Reject(q.ID); err != nil {
		log.Printf("Downloads (%s): rejecting %s: %v", name, q.Title, err)
		return false
	}
	log.Printf("Downloads (%s): rejected %s (%s); blocklisted, searching again", name, q.Title, act.reason)
	kind := "unusable"
	if act.kind == downloadRejectStalled {
		kind = "stalled"
	}
	metrics.Inc("curator_actions_total", "action", "download_rejected", "reason", kind)
	return true
}
