package main

import (
	"fmt"
	"log"
	"slices"
	"strings"
)

// Radarr can't import a download whose movie has left it, so the download would stay in the downloads for good
// (CUR-191). A watched movie's downloads are therefore removed with it. A movie for the archive waits for the import
// first (download_wait.go has the limit), so the archive gets the better file.

// movieWait is a downloadWait of a movie for the archive, and the downloads it is about.
type movieWait struct {
	downloadWait
	DownloadIDs string `json:"download_ids"`
}

// movieWaits returns the movies for the archive that wait for a download, by Radarr ID (ARCHIVE_WAIT_STATE_FILE).
func (a *App) movieWaits() map[int]movieWait {
	if a.archiveWaits == nil {
		a.archiveWaits = map[int]movieWait{}
		readState("Archive", a.Config.ArchiveWaitStateFile, &a.archiveWaits)
	}
	return a.archiveWaits
}

func (a *App) setMovieWait(movieID int, w movieWait) {
	waits := a.movieWaits()
	if waits[movieID] == w {
		return
	}
	if w == (movieWait{}) {
		delete(waits, movieID)
	} else {
		waits[movieID] = w
	}
	writeState("Archive", a.Config.ArchiveWaitStateFile, waits)
}

// movieDownloads returns what Radarr downloads for a movie. A release it only holds back (no download ID yet) doesn't
// count: Radarr drops it with the movie.
func (a *App) movieDownloads(movieID int) ([]queueItem, error) {
	items, err := a.Radarr.Queue()
	return slices.DeleteFunc(items, func(q queueItem) bool { return q.DownloadID == "" || q.MovieID != movieID }), err
}

// archiveWaitsForDownload reports whether a movie for the archive has to wait for the import of a running download: not
// after downloadWaitMax without progress. A dry run saves nothing.
func (a *App) archiveWaitsForDownload(name string, movieID int) (bool, error) {
	items, err := a.movieDownloads(movieID)
	if err != nil {
		return false, err
	}
	if len(items) == 0 {
		if !a.Config.DryRun {
			a.setMovieWait(movieID, movieWait{})
		}
		return false, nil
	}
	var ids, titles []string
	left := 0.0
	for _, q := range items {
		ids, titles, left = append(ids, q.DownloadID), append(titles, q.Title), left+q.SizeLeft
	}
	title := strings.Join(titles, ", ")
	if a.Config.DryRun {
		log.Printf("[dry run] Archive: %s: would wait until Radarr has imported %s, then archive the new file", name, title)
		return true, nil
	}
	slices.Sort(ids)
	before := a.movieWaits()[movieID]
	if id := strings.Join(ids, ","); before.DownloadIDs != id { // another download: its time starts now
		before = movieWait{DownloadIDs: id}
	}
	now := movieWait{before.next(left, a.now()), before.DownloadIDs}
	a.setMovieWait(movieID, now)
	switch {
	case now.Overdue && !before.Overdue:
		log.Printf("Archive: %s: %s made no progress for 3 days in Radarr, no longer waiting for it", name, title)
	case before.ProgressAt.IsZero():
		log.Printf("Archive: %s: waiting for Radarr to import %s, the new file is archived then", name, title)
	}
	return !now.Overdue, nil
}

// removeMovieDownloads takes a movie's downloads out of Radarr's queue and qBittorrent, before the movie leaves Radarr.
// One whose folder can't be checked or is outside DELETE_ROOTS stays and doesn't hold the movie. An error means that a
// download may still be there: the movie has to stay for the next run.
func (a *App) removeMovieDownloads(name string, movieID int) error {
	items, err := a.movieDownloads(movieID)
	if err != nil || len(items) == 0 {
		return err
	}
	var torrents []Torrent
	if a.Qbt != nil {
		if err := a.Qbt.Login(); err != nil {
			return outage(err)
		}
		if torrents, err = a.Qbt.Torrents(); err != nil {
			return outage(err)
		}
	}
	for _, q := range items {
		i := slices.IndexFunc(torrents, func(t Torrent) bool { return strings.EqualFold(t.Hash, q.DownloadID) })
		if i < 0 {
			log.Printf("%s: leaving its download %s: not in qBittorrent, so curator can't tell where it is saved", name, q.Title)
			continue
		}
		if err := a.deletable(torrents[i].SavePath); err != nil {
			log.Printf("%s: leaving its download %s: %v", name, q.Title, err)
			continue
		}
		if a.Config.DryRun {
			log.Printf("[dry run] would remove %s, still downloading for %s", q.Title, name)
			continue
		}
		if err := a.Radarr.Remove(q.ID); err != nil {
			return fmt.Errorf("removing its download %s: %w", q.Title, err)
		}
		log.Printf("%s: removed %s from Radarr's queue and qBittorrent, the movie is leaving Radarr", name, q.Title)
	}
	return nil
}
