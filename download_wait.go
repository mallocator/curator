package main

import (
	"errors"
	"log"
	"slices"
	"time"
)

// Sonarr imports a download that already runs, also after curator unmonitored the episode and deleted its file: a
// better copy brings the watched episode back (CUR-181). So the episode waits for the import, and the new file is
// deleted or archived instead.

// downloadWaitMax is how long a download may go without progress before the episode no longer waits for it: an import
// can stay stuck.
const downloadWaitMax = 3 * 24 * time.Hour

// errDownloading keeps a queue entry without counting a failed attempt: Sonarr is downloading another copy.
var errDownloading = errors.New("downloading another copy")

// downloadWait is how far the downloads a queued episode waits for have come.
type downloadWait struct {
	SizeLeft   float64   `json:"size_left"`   // bytes
	ProgressAt time.Time `json:"progress_at"` // when SizeLeft was first seen or last changed
	Overdue    bool      `json:"overdue,omitempty"`
}

// waitWhileDownloading returns errDownloading while Sonarr downloads something for one of the episodes, until that has
// made no progress for downloadWaitMax. A release Sonarr only holds back (no download ID yet) doesn't count: it isn't
// grabbed once the episode is unmonitored. A dry run saves nothing, so it logs the wait and returns errDryRun.
func (a *App) waitWhileDownloading(it PendingItem, episodeIDs []int) error {
	items, err := a.Sonarr.Queue()
	if err != nil {
		return err
	}
	found, title, left := false, "", 0.0
	for _, q := range items {
		if q.DownloadID != "" && slices.Contains(episodeIDs, q.EpisodeID) {
			found, title, left = true, q.Title, left+q.SizeLeft
		}
	}
	if !found {
		return nil
	}
	if a.Config.DryRun {
		log.Printf("[dry run] %s: would wait until Sonarr has imported %s, then handle the new file", it, title)
		return errDryRun
	}
	before, now := a.Queue.downloadProgress(it, left, a.now())
	if now.Overdue {
		if !before.Overdue {
			log.Printf("%s: %s made no progress for 3 days in Sonarr, no longer waiting for it", it, title)
		}
		return nil
	}
	if before.ProgressAt.IsZero() {
		log.Printf("%s: waiting for Sonarr to import %s, the new file is handled then", it, title)
	}
	return errDownloading
}

// downloadProgress records what is left of the downloads the item waits for, and returns the record before and after.
func (q *Queue) downloadProgress(it PendingItem, left float64, now time.Time) (before, after downloadWait) {
	q.mu.Lock()
	defer q.mu.Unlock()
	cur := q.items[it.Key()]
	before, after = cur.Download, cur.Download
	if before.ProgressAt.IsZero() || left != before.SizeLeft { // first seen counts too, even with nothing left
		after = downloadWait{SizeLeft: left, ProgressAt: now}
	} else if now.Sub(before.ProgressAt) > downloadWaitMax {
		after.Overdue = true
	}
	if after != before {
		cur.Download = after
		q.items[it.Key()] = cur
		q.saveLocked()
	}
	return before, after
}
