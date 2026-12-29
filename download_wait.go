package main

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Sonarr imports a download that already runs, also after curator unmonitored the episode and deleted its file: a
// better copy brings the watched episode back (CUR-181). So the episode waits for the import, and the new file is
// deleted or archived instead.

// downloadWaitMax is how long a download may go without progress before nothing waits for it any longer: an import can
// stay stuck.
const downloadWaitMax = 3 * 24 * time.Hour

// errDownloading keeps a queue entry without counting a failed attempt: Sonarr is downloading another copy.
var errDownloading = errors.New("downloading another copy")

// downloadWait is how far the downloads an episode or movie waits for have come.
type downloadWait struct {
	SizeLeft   float64   `json:"size_left"`   // bytes
	ProgressAt time.Time `json:"progress_at"` // when SizeLeft was first seen or last changed
	Overdue    bool      `json:"overdue,omitempty"`
}

// next is the record once left bytes are missing at now.
func (w downloadWait) next(left float64, now time.Time) downloadWait {
	if w.ProgressAt.IsZero() || left != w.SizeLeft { // first seen counts too, even with nothing left
		return downloadWait{SizeLeft: left, ProgressAt: now}
	}
	w.Overdue = w.Overdue || now.Sub(w.ProgressAt) > downloadWaitMax
	return w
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
	before, after = cur.Download, cur.Download.next(left, now)
	if after != before {
		cur.Download = after
		q.items[it.Key()] = cur
		q.saveLocked()
	}
	return before, after
}

// A file found by name waits the same way when Sonarr downloads its own copy of an episode in it (CUR-184). After the
// import there are two files. The queue entry remembers the episodes (PendingItem.Named), so that both go: without a
// wait, a file found by name is left alone when Sonarr has another for the episode.

// importedFile is a file Sonarr imported while the item waited, with the ids of all episodes in it.
type importedFile struct {
	file     *SonarrEpisodeFile
	episodes []int
}

// namedInSonarr looks up the episodes of the files found by name in Sonarr. It returns the files without those Sonarr
// imported while the item waited, the ids of the episodes a download may bring back, and the imported files.
func (a *App) namedInSonarr(it PendingItem, show watchedShow, found []string) (files []string, episodes []int, imported []importedFile, err error) {
	if show.SeriesID == 0 || len(found)+len(it.Named) == 0 {
		return found, nil, nil, nil
	}
	eps, err := a.Sonarr.SeasonEpisodes(show.SeriesID, it.Season)
	if err != nil {
		return nil, nil, nil, err
	}
	episodes = slices.Clone(it.Named)
	byFile := map[int][]int{}
	for _, e := range eps {
		byFile[e.EpisodeFileID] = append(byFile[e.EpisodeFileID], e.ID)
	}
	for _, e := range eps {
		if !slices.Contains(it.Named, e.ID) || !e.HasFile || e.EpisodeFileID == 0 ||
			slices.ContainsFunc(imported, func(im importedFile) bool { return im.file.ID == e.EpisodeFileID }) {
			continue
		}
		file, err := a.Sonarr.EpisodeFile(e.EpisodeFileID)
		if err != nil {
			return nil, nil, nil, err
		}
		imported = append(imported, importedFile{file, byFile[e.EpisodeFileID]})
		episodes = append(episodes, byFile[e.EpisodeFileID]...)
	}
	for _, f := range found {
		if slices.ContainsFunc(imported, func(im importedFile) bool { return filepath.Clean(im.file.Path) == filepath.Clean(f) }) {
			continue
		}
		ids, err := a.onlyInFile(eps, f)
		if err != nil {
			return nil, nil, nil, err
		}
		files, episodes = append(files, f), append(episodes, ids...)
	}
	slices.Sort(episodes)
	return files, slices.Compact(episodes), imported, nil
}

// waitNamed is waitWhileDownloading for the episodes in it.Named, which it saves when the item has to wait.
func (a *App) waitNamed(it PendingItem) error {
	if len(it.Named) == 0 {
		return nil
	}
	err := a.waitWhileDownloading(it, it.Named)
	if errors.Is(err, errDownloading) {
		a.Queue.setNamed(it)
	}
	return err
}

// setNamed saves it.Named in the item's queue entry.
func (q *Queue) setNamed(it PendingItem) {
	q.mu.Lock()
	defer q.mu.Unlock()
	cur, ok := q.items[it.Key()]
	if !ok || slices.Equal(cur.Named, it.Named) {
		return
	}
	cur.Named = it.Named
	q.items[it.Key()] = cur
	q.saveLocked()
}

// deleteImported deletes the files found by name that Sonarr has a file for each episode of: the archive gets Sonarr's.
// It returns the others, which are archived, and in a dry run what it would do.
func (a *App) deleteImported(it PendingItem, show watchedShow, files []string) (rest, would []string, err error) {
	eps, err := a.Sonarr.SeasonEpisodes(show.SeriesID, it.Season)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range files {
		second, err := a.sonarrHasAll(eps, f)
		if err != nil {
			return nil, nil, err
		}
		if !second || a.deletable(f) != nil { // the caller logs the refusal
			rest = append(rest, f)
			continue
		}
		if a.Config.DryRun {
			would = append(would, "would delete "+f+", Sonarr has its own file")
			continue
		}
		if err := deleteNamed(it, f); err != nil {
			return nil, nil, err
		}
	}
	return rest, would, nil
}

// sonarrHasAll reports whether Sonarr has another file, complete on disk, for every episode the name of path covers.
func (a *App) sonarrHasAll(eps []SonarrEpisode, path string) (bool, error) {
	_, season, first, last, _ := parseRelease(filepath.Base(path))
	for n := first; n <= last; n++ {
		i := slices.IndexFunc(eps, func(e SonarrEpisode) bool { return e.SeasonNumber == season && e.EpisodeNumber == n })
		if i < 0 || !eps[i].HasFile || eps[i].EpisodeFileID == 0 {
			return false, nil
		}
		file, err := a.Sonarr.EpisodeFile(eps[i].EpisodeFileID)
		if err != nil {
			return false, err
		}
		st, err := os.Stat(file.Path)
		if err != nil || st.Size() != file.Size || filepath.Clean(file.Path) == filepath.Clean(path) {
			return false, nil //nolint:nilerr // without Sonarr's file, the one found by name is the copy to keep
		}
	}
	return true, nil
}

// applyImported archives or deletes a file Sonarr imported while the item waited. One in an archive folder stays.
func (a *App) applyImported(it PendingItem, im importedFile, action string, archiveDst func(string) (string, error)) error {
	if dir, ok := a.inArchive(im.file.Path); ok {
		log.Printf("%s: %s is already in the archive (%s), keeping it there", it, im.file.Path, dir)
		return nil
	}
	if action == "delete" {
		if err := a.ownerKeeps(it, im.file.Path); err != nil {
			return err
		}
	}
	_, err := a.applySonarrFile(it, im.episodes, im.file, action, archiveDst)
	return err
}
