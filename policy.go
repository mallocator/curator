package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// maxAttempts is how often an item may fail before it leaves the queue: about two hours with the default 5-minute
// interval. Checks while an app isn't answering (errOutage), a configured Jellyfin user doesn't exist
// (errNoSuchUser) or a Jellyfin favourite can't be told apart (errUnclearFavorite) don't count.
const maxAttempts = 24

// errDryRun keeps a queue entry whose action a dry run only logged: it is carried out once DRY_RUN is off.
var errDryRun = errors.New("dry run")

func logf(format string, args ...any) { log.Printf(format, args...) }

// ProcessDue applies the house rules to every queued item whose grace period has passed. A dry run logs what it would do
// with an item once (again after a restart) and leaves it queued.
func (a *App) ProcessDue() {
	for _, it := range a.Queue.Due(a.now(), a.Config.GracePeriod) {
		if a.Config.DryRun && a.dryRunLogged[it.Key()] {
			continue
		}
		done, err := a.apply(it)
		if errors.Is(err, errDryRun) {
			if a.dryRunLogged == nil {
				a.dryRunLogged = map[string]bool{}
			}
			a.dryRunLogged[it.Key()] = true
			continue
		}
		if errors.Is(err, errOwnerWait) || errors.Is(err, errPlaying) || errors.Is(err, errDownloading) {
			continue // the owner watched it recently, it's playing or a better copy is coming: due later, not a failure
		}
		if errors.Is(err, errNotOwner) {
			if !a.Queue.RemoveUnlessWatched(it) {
				log.Printf("%s: someone else watched it meanwhile, deciding again on the next check", it)
			}
			continue
		}
		if errors.Is(err, errOutage) || errors.Is(err, errNoSuchUser) || errors.Is(err, errUnclearFavorite) {
			log.Printf("%s: %v (will retry, not counted as an attempt)", it, err)
			continue
		}
		if err != nil {
			n := a.Queue.Failed(it)
			log.Printf("%s: %v (attempt %d/%d)", it, err, n, maxAttempts)
			if n >= maxAttempts {
				log.Printf("%s: giving up", it)
				metrics.Inc("curator_actions_total", "action", "cleanup_gave_up")
				a.Queue.Remove(it)
			}
			continue
		}
		if done {
			a.Queue.Remove(it)
		}
	}
}

// apply handles one due episode. It returns done=true when the item can leave the queue.
func (a *App) apply(it PendingItem) (bool, error) {
	if it.Kind == "movie" {
		return a.applyMovie(it)
	}
	var series *SonarrSeries
	var others []*SonarrSeries // further shows with this name
	if a.Sonarr != nil {
		var err error
		if series, others, err = a.Sonarr.FindSeries(it.Series); err != nil {
			return false, err
		}
	}
	show := watchedShow{Shared: len(others) > 0}
	if _, show.Year = splitYear(it.Series); show.Year == 0 && series != nil {
		show.Year = series.year()
	}
	if series == nil {
		return a.applyByNameElse(it, show, func() (bool, error) {
			if len(others) > 0 {
				log.Printf("%s: can't tell which show this is (Sonarr has %s), keeping", it, seriesNames(others))
				return true, nil
			}
			a.debugf("%s: no rule for this show, keeping", it)
			return true, nil
		})
	}
	show.SeriesID = series.ID
	labels, err := a.Sonarr.TagLabels(series.Tags)
	if err != nil {
		return false, err
	}
	action := tagAction(labels, a.Config.DeleteTag, a.Config.ArchiveTag)
	if action == "" {
		return a.applyByNameElse(it, show, func() (bool, error) {
			log.Printf("%s: no %q or %q tag on %s, keeping", it, a.Config.DeleteTag, a.Config.ArchiveTag, series.Title)
			return true, nil
		})
	}

	ep, inFile, err := a.Sonarr.FindEpisodeAndFileMates(series.ID, it.Season, it.Episode)
	if err != nil {
		return false, err
	}
	archiveDst := a.episodeArchiveDst(series, show.Shared)
	if ep == nil || !ep.HasFile || ep.EpisodeFileID == 0 || len(it.Named) > 0 {
		return a.applyWithoutSonarrFile(it, show, series, action, archiveDst)
	}
	file, err := a.Sonarr.EpisodeFile(ep.EpisodeFileID)
	if err != nil {
		return false, err
	}
	if dir, ok := a.inArchive(file.Path); ok {
		log.Printf("%s: %s is already in the archive (%s), keeping it there", it, file.Path, dir)
		return true, nil
	}
	if action == "delete" {
		if err := a.ownerKeeps(it, file.Path); err != nil {
			return false, err
		}
	}
	return a.applySonarrFile(it, inFile, file, action, archiveDst)
}

// tagAction picks what a show's Sonarr tags ask for: "archive", "delete" or "" (neither tag set).
// Archive wins if both tags are set: keeping is the safer choice. Case doesn't matter: Sonarr and Radarr store tags
// in lower case, whatever was typed.
func tagAction(labels []string, deleteTag, archiveTag string) string {
	action := ""
	for _, l := range labels {
		switch {
		case strings.EqualFold(l, archiveTag):
			return "archive"
		case strings.EqualFold(l, deleteTag):
			action = "delete"
		}
	}
	return action
}

// applyByNameElse applies ARCHIVE_SHOWS/DELETE_SHOWS, which win over Sonarr's tags; for a show neither lists it
// returns otherwise().
func (a *App) applyByNameElse(it PendingItem, show watchedShow, otherwise func() (bool, error)) (bool, error) {
	if handled, err := a.applyByName(it, show); handled || err != nil {
		return err == nil, err
	}
	return otherwise()
}

// episodeArchiveDst returns where a file of series goes in the archive: a flat show folder under ARCHIVE_DIR
// (ANIME_ARCHIVE_DIR for anime), no quality suffix (archive_names.go). shared: Sonarr has another show with this name.
// Plex is asked for the folder only when a file is archived.
func (a *App) episodeArchiveDst(series *SonarrSeries, shared bool) func(string) (string, error) {
	archiveRoot := a.Config.ArchiveDir
	if series.SeriesType == "anime" && a.Config.AnimeArchiveDir != "" {
		archiveRoot = a.Config.AnimeArchiveDir
	}
	return func(f string) (string, error) {
		showDir, err := a.archiveShowDir(archiveRoot, series, shared)
		return filepath.Join(showDir, archiveEpisodeName(filepath.Base(f))), err
	}
}

// applyWithoutSonarrFile handles an episode Sonarr knows the show of but not the file: downloaded by a
// qBittorrent RSS rule (before the show moved to Sonarr, or a show an import list added). ARCHIVE_SHOWS/DELETE_SHOWS
// win; otherwise the tag of a show Sonarr monitors applies to the file found by name. Unmonitored shows (added by
// an import list, tags never chosen) are left alone. An item whose file found by name waited for a download (it.Named)
// comes here also after the import, so the same rule handles both files.
func (a *App) applyWithoutSonarrFile(it PendingItem, show watchedShow, series *SonarrSeries, action string, archiveDst func(string) (string, error)) (bool, error) {
	return a.applyByNameElse(it, show, func() (bool, error) {
		if !series.Monitored && len(it.Named) == 0 {
			log.Printf("%s: no file in Sonarr and %s isn't monitored, keeping", it, series.Title)
			return true, nil
		}
		if err := a.applyToFiles(it, show, action, archiveDst); err != nil {
			return false, err
		}
		return true, nil
	})
}

// applySonarrFile archives (copy with its subtitles, then delete) or deletes an episode file Sonarr tracks. All episodes in the file
// (episodeIDs) are unmonitored before the delete: a monitored episode without a file is downloaded again. If a step
// fails, the later ones wait for the next check, which starts over; an archive copy that is already there counts as done.
// A file that is playing, or may be, or that a running download will replace waits the same way.
func (a *App) applySonarrFile(it PendingItem, episodeIDs []int, file *SonarrEpisodeFile, action string, archiveDst func(string) (string, error)) (bool, error) {
	wait := func() error {
		if err := a.waitWhilePlaying(it, file.Path); err != nil {
			return err
		}
		return a.waitWhileDownloading(it, slices.Concat(episodeIDs, it.Named)) // one set per item: its progress is one number
	}
	if err := wait(); err != nil {
		return false, err
	}
	counted := "episode_deleted"
	if action == "archive" {
		counted = "episode_archived" // once it is finished, not per try
		dst, err := archiveDst(file.Path)
		if err != nil {
			return false, err
		}
		if a.Config.DryRun {
			log.Printf("[dry run] %s: would copy %s to %s, then delete it in Sonarr", it, file.Path, dst)
			return false, errDryRun
		}
		files, err := archiveEpisode(file.Path, dst, file.Size)
		if err != nil {
			return false, fmt.Errorf("archiving to %s: %w", dst, err)
		}
		log.Printf("%s: archived to %s (%d file(s))", it, dst, len(files))
	} else if a.Config.DryRun {
		log.Printf("[dry run] %s: would delete %s in Sonarr", it, file.Path)
		return false, errDryRun
	}

	if err := a.deletable(file.Path); err != nil {
		log.Printf("%s: refusing to delete: %v", it, err)
		if action == "archive" {
			metrics.Inc("curator_actions_total", "action", counted)
		}
		return true, nil
	}
	if action == "archive" { // the copy can take minutes: ask again before the file goes
		if err := wait(); err != nil {
			return false, err
		}
	}
	if err := a.Sonarr.Unmonitor(episodeIDs); err != nil {
		return false, fmt.Errorf("keeping the file until Sonarr stops monitoring the episode: %w", err)
	}
	a.unmonitored.add(episodeIDs, a.now())
	if err := a.Sonarr.DeleteEpisodeFile(file.ID); err != nil {
		return false, fmt.Errorf("unmonitored the episode, but deleting its file failed: %w", err)
	}
	log.Printf("%s: unmonitored the episode and deleted %s", it, file.Path)
	metrics.Inc("curator_actions_total", "action", counted)
	metrics.Add("curator_freed_bytes_total", float64(file.Size))
	return true, nil
}

// archiveEpisode copies an episode's video to dst and its subtitles next to it, and returns the files it copied. The
// video must have wantSize bytes, if that is known (not 0).
func archiveEpisode(video, dst string, wantSize int64) ([]string, error) {
	st, err := os.Stat(video)
	if err != nil {
		return nil, err
	}
	if wantSize > 0 && st.Size() != wantSize {
		return nil, fmt.Errorf("source size %d, expected %d", st.Size(), wantSize)
	}
	files, err := videoFiles(video)
	if err != nil {
		return nil, err
	}
	return files, copyToArchive(files, strings.TrimSuffix(dst, filepath.Ext(dst)))
}

// copyFile delegates archive writes when the main process has read-only archive mounts.
// Standalone deployments also refuse to replace an existing archive file.
func copyFile(src, dst string, wantSize int64) error {
	if socket := os.Getenv("ARCHIVE_IMPORT_SOCKET"); socket != "" {
		return requestArchiveCopy(socket, src, dst, wantSize)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return errors.New("source is not a regular file")
	}
	if wantSize <= 0 {
		wantSize = st.Size()
	}
	if st.Size() != wantSize {
		return fmt.Errorf("source size %d, expected %d", st.Size(), wantSize)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0775); err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer root.Close()
	return publishArchive(in, root, filepath.Base(dst), wantSize)
}
