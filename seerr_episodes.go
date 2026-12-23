package main

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A bad episode, reported in Seerr (or Moonfin) as a Video issue on that episode:
//   - the grab behind the current file is marked failed, once: Sonarr blocklists the release and searches again;
//   - Sonarr's own search only takes upgrades, and an equally good copy isn't one. So from the next run on curator
//     searches too, daily, and also takes a release Sonarr turns down only because of the existing file (otherCopy);
//   - Sonarr replaces the file at the import; until then the reported one stays. Once another file is there, the issue
//     is resolved. After SEERR_UPGRADE_DAYS without one curator gives up and says so;
//   - issues on a whole season or show, episodes without a file in Sonarr and everything in the archive get one comment
//     and nothing changes.
// Every step that fails is tried again on the next run.

// episodeImportGrace: a download still running when SEERR_UPGRADE_DAYS end gets this much longer.
const episodeImportGrace = 3 * 24 * time.Hour

// reportedEpisode is what the upgrade record keeps for an episode.
type reportedEpisode struct {
	Season  int      `json:"season"`
	Episode int      `json:"episode"`
	FileID  int      `json:"file_id"` // the reported file
	Path    string   `json:"path"`
	Size    int64    `json:"size"`
	Marked  bool     `json:"marked,omitempty"` // its grab was marked failed (or it has none)
	Avoid   []string `json:"avoid,omitempty"`  // releases never to grab: the reported one and those already tried
}

func (r *reportedEpisode) avoid(title string) {
	if title != "" {
		r.Avoid = append(r.Avoid, title)
	}
}

// avoids compares names without punctuation: indexers write the same release with dots or spaces.
func (r *reportedEpisode) avoids(title string) bool {
	return slices.ContainsFunc(r.Avoid, func(t string) bool { return normalizeTitle(t) == normalizeTitle(title) })
}

// seerrEpisodeIssue takes the next step for an open Video issue on a show.
func (a *App) seerrEpisodeIssue(is seerrIssue, l *seerrUpgradeLog) {
	rec := l.items[is.ID]
	if rec != nil && rec.Stage != "searching" {
		return
	}
	if a.Config.DryRun {
		log.Printf("[dry run] Seerr episodes: would handle issue %d (tmdb %d, S%02dE%02d)", is.ID, is.Media.TmdbID, is.Season, is.Episode)
		return
	}
	if rec == nil {
		rec = &seerrUpgradeRecord{Tmdb: is.Media.TmdbID, Stage: "searching", Started: a.now()}
		l.items[is.ID] = rec
	}
	if is.Episode == 0 {
		a.finishEpisode(is, rec, "declined", "I can only replace single episodes. Please report a Video issue on the episode that is bad (choose its season and episode); nothing was changed.")
		return
	}
	if err := a.replaceEpisode(is, rec, l); err != nil {
		log.Printf("Seerr episodes: issue %d (%s): %v (trying again next run)", is.ID, rec.Title, err)
	}
}

func (a *App) replaceEpisode(is seerrIssue, rec *seerrUpgradeRecord, l *seerrUpgradeLog) error {
	series, err := a.Sonarr.seriesByID(is.Media.TvdbID, is.Media.TmdbID)
	if err != nil {
		return err
	}
	if series == nil {
		a.finishEpisode(is, rec, "declined", "This show isn't in Sonarr, so I can't fetch another copy. Nothing was changed.")
		return nil
	}
	rec.Title = fmt.Sprintf("%s S%02dE%02d", series.Title, is.Season, is.Episode)
	ep, err := a.Sonarr.FindEpisode(series.ID, is.Season, is.Episode)
	if err != nil {
		return err
	}
	if ep == nil {
		a.finishEpisode(is, rec, "declined", fmt.Sprintf("Sonarr doesn't know %s, so I can't fetch another copy. Nothing was changed.", rec.Title))
		return nil
	}
	queued, err := a.episodeQueued(ep.ID)
	if err != nil {
		return err
	}
	if !ep.HasFile || ep.EpisodeFileID == 0 {
		if rec.Reported != nil && queued {
			return nil // the old file is gone, the new one isn't imported yet
		}
		a.finishEpisode(is, rec, "declined", fmt.Sprintf("Sonarr has no file for %s (archived, deleted after watching, or not downloaded yet), so there is nothing to replace.", rec.Title))
		return nil
	}
	file, err := a.Sonarr.EpisodeFile(ep.EpisodeFileID)
	if err != nil {
		return err
	}
	old := rec.Reported
	if old != nil && file.ID != old.FileID && (file.Path != old.Path || file.Size != old.Size) {
		return a.episodeReplaced(is, rec, file)
	}
	for _, p := range []string{file.Path, series.Path} { // the import writes to the series folder
		if err := a.deletable(p); err != nil {
			log.Printf("Seerr episodes: %s: %v", rec.Title, err)
			a.finishEpisode(is, rec, "declined", fmt.Sprintf("%s is in the archive, which I never change. Nothing was changed.", rec.Title))
			return nil
		}
	}
	if old == nil {
		rec.Reported = &reportedEpisode{Season: is.Season, Episode: is.Episode, Path: file.Path, Size: file.Size, Avoid: rec.Avoid}
		rec.Reported.avoid(file.SceneName)
	}
	rec.Reported.FileID = file.ID // Sonarr read the same file again
	if !rec.Reported.Marked || !rec.Told {
		return a.reportEpisode(is, rec, ep.ID)
	}
	return a.searchEpisode(is, rec, l, ep.ID, file, queued)
}

// reportEpisode marks the reported file's grab as failed and says so on the issue. Sonarr searches by itself then, so
// curator's own search waits for the next run.
func (a *App) reportEpisode(is seerrIssue, rec *seerrUpgradeRecord, episodeID int) error {
	if !rec.Reported.Marked {
		hist, err := a.Sonarr.history(fmt.Sprintf("history?episodeId=%d&pageSize=50", episodeID))
		if err != nil {
			return err
		}
		grab, failed := fileGrab(hist)
		if grab.ID != 0 && !failed {
			if err := a.Sonarr.markFailed(grab.ID); err != nil {
				return err
			}
			log.Printf("Seerr episodes: marked %s failed (%s reported in issue %d)", grab.SourceTitle, rec.Title, is.ID)
			metrics.Inc("curator_actions_total", "action", "seerr_episode_reported")
		}
		rec.Reported.avoid(grab.SourceTitle)
		rec.Reported.Marked = true
	}
	limit := ""
	if a.Config.SeerrUpgradeDays > 0 {
		limit = fmt.Sprintf(" for up to %d days", a.Config.SeerrUpgradeDays)
	}
	rec.Told = a.seerrComment(is.ID, fmt.Sprintf("Looking for another copy of %s%s. The current file stays until a new one is in; the issue closes then.", rec.Title, limit))
	return nil
}

// fileGrab returns the grab behind the episode's current file, and whether it is already marked failed. The newest grab
// may be another one, still downloading; a file imported by hand has none (ID 0), though Sonarr may record a grab still
// downloading as its download: such an import names no download client.
func fileGrab(hist []arrEvent) (grab arrEvent, failed bool) {
	newest := func(eventType string, match func(arrEvent) bool) (e arrEvent) {
		for _, h := range hist {
			if h.EventType == eventType && h.Date > e.Date && match(h) {
				e = h
			}
		}
		return e
	}
	imported := newest("downloadFolderImported", func(arrEvent) bool { return true })
	if imported.ID != 0 && imported.Data.DownloadClient == "" {
		return arrEvent{}, false
	}
	grab = newest("grabbed", func(h arrEvent) bool {
		return imported.ID == 0 || (h.DownloadID != "" && h.DownloadID == imported.DownloadID)
	})
	failure := newest("downloadFailed", func(h arrEvent) bool { return h.DownloadID != "" && h.DownloadID == grab.DownloadID })
	return grab, failure.ID != 0 && failure.Date >= grab.Date
}

// searchEpisode grabs another copy, at most one search a day per episode, or gives up.
func (a *App) searchEpisode(is seerrIssue, rec *seerrUpgradeRecord, l *seerrUpgradeLog, episodeID int, file *SonarrEpisodeFile, queued bool) error {
	limit := time.Duration(a.Config.SeerrUpgradeDays) * 24 * time.Hour
	if queued {
		limit += episodeImportGrace
	}
	if a.Config.SeerrUpgradeDays > 0 && a.now().Sub(rec.Started) > limit {
		if a.finishEpisode(is, rec, "gave_up", fmt.Sprintf("No other copy of %s turned up in %d days, so I stopped looking. The current file stays. Report a new Video issue to try again.", rec.Title, a.Config.SeerrUpgradeDays)) {
			metrics.Inc("curator_actions_total", "action", "seerr_episode_gave_up")
		}
		return nil
	}
	if queued || a.now().Sub(l.lastEpisodeSearch(rec)) < 24*time.Hour {
		return nil
	}
	rs, err := a.Sonarr.Releases(fmt.Sprintf("episodeId=%d", episodeID))
	if err != nil {
		return err
	}
	last := rec.LastSearch
	rec.LastSearch = a.now()
	var down error
	for _, r := range a.otherCopies(rs, rec.Reported, file.CustomFormatScore) {
		if err := a.Sonarr.Grab(r); err != nil {
			log.Printf("Seerr episodes: %s: grabbing %s: %v", rec.Title, r.Title, err)
			if errors.Is(err, errOutage) {
				down = err
			}
			continue
		}
		rec.Release, rec.GrabbedAt = r.Title, a.now()
		rec.Reported.avoid(r.Title)
		log.Printf("Seerr episodes: grabbed %s for %s", r.Title, rec.Title)
		a.seerrComment(is.ID, fmt.Sprintf("Downloading another copy of %s: %s (%dp, %.1f GB).", rec.Title, r.Title, r.Quality.Quality.Resolution, float64(r.Size)/(1<<30)))
		metrics.Inc("curator_actions_total", "action", "seerr_episode_grabbed")
		return nil
	}
	if down != nil {
		rec.LastSearch = last // the next run tries again
		return fmt.Errorf("no copy grabbed: %w", down)
	}
	log.Printf("Seerr episodes: %s: no other copy among %d releases", rec.Title, len(rs))
	return nil
}

// lastEpisodeSearch is the newest search for rec's episode, whichever issue it was for.
func (l *seerrUpgradeLog) lastEpisodeSearch(rec *seerrUpgradeRecord) time.Time {
	last := rec.LastSearch
	for _, o := range l.items {
		if o.Reported != nil && o.Tmdb == rec.Tmdb && o.Reported.Season == rec.Reported.Season &&
			o.Reported.Episode == rec.Reported.Episode && o.Stage == "searching" {
			last = later(last, o.LastSearch)
		}
	}
	return last
}

// otherCopies returns the releases that can replace the reported file, in Sonarr's order; those of groups that
// reliably deliver starved files (imports.go) come last.
func (a *App) otherCopies(rs []arrRelease, reported *reportedEpisode, score int) []arrRelease {
	var good, starved []arrRelease
	for _, r := range rs {
		switch {
		case reported.avoids(r.Title) || !otherCopy(r, score):
		case a.groupStats().starved(r.ReleaseGroup, a.Config.ImportMinMBPerMin):
			starved = append(starved, r)
		default:
			good = append(good, r)
		}
	}
	return append(good, starved...)
}

// otherCopy: Sonarr approves the release, or turns it down only because the existing file is good enough already. A
// lower quality, revision or format score than the existing file's is out: Sonarr would refuse the import.
func otherCopy(r arrRelease, score int) bool {
	if r.Approved {
		return true
	}
	for _, m := range r.Rejections {
		if !strings.HasPrefix(m, "Existing file") || strings.Contains(m, "equal or higher preference") || strings.Contains(m, "equal or higher revision") {
			return false
		}
	}
	return len(r.Rejections) > 0 && r.CustomFormatScore >= score
}

// episodeReplaced: another file is in; resolve the issue, then say so.
func (a *App) episodeReplaced(is seerrIssue, rec *seerrUpgradeRecord, file *SonarrEpisodeFile) error {
	log.Printf("Seerr episodes: %s has a new file (%s); resolving issue %d", rec.Title, file.Path, is.ID)
	return a.seerrResolve(is, rec, "seerr_episode_replaced", fmt.Sprintf("Done: %s has a new file (%s).", rec.Title, filepath.Base(file.Path)))
}

// finishEpisode ends the work on an issue (also a movie's) with a comment; without the comment it stays open for the next run.
func (a *App) finishEpisode(is seerrIssue, rec *seerrUpgradeRecord, stage, msg string) bool {
	if !a.seerrComment(is.ID, msg) {
		return false
	}
	rec.Stage, rec.Finished = stage, a.now()
	return true
}

func (a *App) episodeQueued(episodeID int) (bool, error) {
	q, err := a.Sonarr.Queue()
	return slices.ContainsFunc(q, func(it queueItem) bool { return it.EpisodeID == episodeID }), err
}

// seriesByID finds a series by TVDB or TMDB ID (Seerr doesn't always know the first); nil when Sonarr doesn't have it.
func (s *Sonarr) seriesByID(tvdb, tmdb int) (*SonarrSeries, error) {
	var all []SonarrSeries
	if err := s.do("GET", "/api/v3/series", nil, &all); err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("sonarr reports no series (API problem?)")
	}
	for i := range all {
		if (tvdb > 0 && all[i].TvdbID == tvdb) || (tmdb > 0 && all[i].TmdbID == tmdb) {
			return &all[i], nil
		}
	}
	return nil, nil
}
