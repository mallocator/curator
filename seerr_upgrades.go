package main

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Better versions through Seerr (SEERR_UPGRADE_INTERVAL, default 15m; 0 disables).
//
// A movie that is already in the library shows as "available" in Seerr and in apps such as Moonfin, so it can't be
// requested again. Instead, a **Video** issue reported on it ("Report an issue" → Video, any text) asks for a better
// version:
//   - curator puts the movie (back) into Radarr if it isn't there (archived movies were removed with an import
//     exclusion: the exclusion is lifted), unmonitored, quality profile SEERR_UPGRADE_PROFILE, tagged for the archive
//     and with the reporter's user tag;
//   - an interactive search; the first release Radarr approves that beats the best version already there is grabbed:
//     a higher resolution, or the same resolution at SeerrUpgradeMinSizeRatio x the size. When Radarr refuses the grab,
//     the next such release is tried (grabFirst). Existing versions come from Jellyfin (archive copies) and from
//     Radarr's own file;
//   - when Radarr doesn't answer the grab, the download may run anyway: the next runs look for it before they search;
//   - the archive step (movies.go) copies the download next to the old version (another resolution label) and Jellyfin
//     merges the versions: nothing in the archive is replaced or deleted (only the owner does that). A movie that was in
//     Radarr already and isn't marked for the archive stays there instead, and the download replaces its file;
//   - a movie whose file in Radarr is itself in the archive gets one comment and nothing changes: the import would
//     delete that file;
//   - every step is a comment on the issue; it is resolved once the new version is in the archive, or for a movie that
//     stays in Radarr once its new file is there. A download that makes no progress for 3 days, or is gone by then,
//     makes way for another search, but still counts when it arrives later. Without a better release the search repeats
//     daily for SEERR_UPGRADE_DAYS, then curator gives up, says so, and restores Radarr (a movie it added is removed
//     again with its exclusion, tried on every run until Radarr confirms, unless another issue still works on it);
//   - an issue closed by hand stops the work the same way. A movie curator added stays in Radarr while its download may
//     still arrive, and goes after 3 days without progress, together with that download (removeMovieDownloads).
//   - an issue that is open again after it was closed or resolved starts over, but a movie's download that is still
//     running goes on instead; one that stayed open doesn't start again.
//
// Video issues on single episodes: seerr_episodes.go. State of both: SEERR_UPGRADE_STATE_FILE.

const (
	seerrIssueVideo  = 1
	seerrIssueOpen   = 1
	seerrUpgradeKeep = 30 * 24 * time.Hour // finished entries are forgotten after this
	seerrUpgradeWait = 3 * 24 * time.Hour  // a download without progress this long makes way for another search
)

// SeerrUpgradeMinSizeRatio: a release at the same resolution must be this much larger to count as better.
var SeerrUpgradeMinSizeRatio = 1.5

type seerrIssue struct {
	ID        int `json:"id"`
	IssueType int `json:"issueType"`
	Status    int `json:"status"`
	Season    int `json:"problemSeason"`
	Episode   int `json:"problemEpisode"` // 0: the whole season or show (and movies)
	Media     struct {
		TmdbID    int    `json:"tmdbId"`
		TvdbID    int    `json:"tvdbId"`
		MediaType string `json:"mediaType"`
	} `json:"media"`
	CreatedBy struct {
		ID          int    `json:"id"`
		DisplayName string `json:"displayName"`
	} `json:"createdBy"`
}

// OpenIssues returns Seerr's open issues.
func (s *Seerr) OpenIssues() ([]seerrIssue, error) {
	var out []seerrIssue
	for skip := 0; ; skip += 50 {
		var page struct {
			PageInfo struct {
				Results int `json:"results"`
			} `json:"pageInfo"`
			Results []seerrIssue `json:"results"`
		}
		if _, err := s.do("GET", fmt.Sprintf("/api/v1/issue?take=50&skip=%d&sort=added&filter=open", skip), nil, &page); err != nil {
			return nil, err
		}
		if page.Results == nil { // not an empty list: every issue would count as closed
			return nil, errors.New("seerr answered without a list of issues")
		}
		out = append(out, page.Results...)
		if len(page.Results) == 0 || skip+50 >= page.PageInfo.Results {
			return out, nil
		}
	}
}

func (s *Seerr) CommentIssue(id int, msg string) error {
	_, err := s.do("POST", fmt.Sprintf("/api/v1/issue/%d/comment", id), map[string]string{"message": msg}, nil)
	return err
}

func (s *Seerr) ResolveIssue(id int) error {
	_, err := s.do("POST", fmt.Sprintf("/api/v1/issue/%d/resolved", id), nil, nil)
	return err
}

// mediaVersion is one copy of a film: its vertical resolution class (480/720/1080/2160) and size.
type mediaVersion struct {
	Resolution int   `json:"resolution"`
	Size       int64 `json:"size"`
}

// beats: a higher resolution, or the larger one at the same.
func (v mediaVersion) beats(o mediaVersion) bool {
	return v.Resolution > o.Resolution || (v.Resolution == o.Resolution && v.Size > o.Size)
}

func (v mediaVersion) String() string {
	return fmt.Sprintf("%dp, %.1f GB", v.Resolution, float64(v.Size)/(1<<30))
}

// resolutionClass maps a frame height to the usual class (a 1920x800 film is "1080p").
func resolutionClass(height, width int) int {
	switch {
	case height >= 1500 || width >= 3000:
		return 2160
	case height >= 900 || width >= 1700:
		return 1080
	case height >= 600 || width >= 1100:
		return 720
	case height > 0:
		return 480
	}
	return 0
}

// MovieVersions returns the versions of a film (TMDB id) below pathPrefix, read from Jellyfin's media sources.
func (j *Jellyfin) MovieVersions(tmdb int, pathPrefix string) ([]mediaVersion, error) {
	var items struct {
		Items []struct {
			Path         string            `json:"Path"`
			ProviderIds  map[string]string `json:"ProviderIds"`
			MediaSources []struct {
				Size         int64 `json:"Size"`
				MediaStreams []struct {
					Type   string `json:"Type"`
					Height int    `json:"Height"`
					Width  int    `json:"Width"`
				} `json:"MediaStreams"`
			} `json:"MediaSources"`
		} `json:"Items"`
	}
	// all movies, filtered here (Jellyfin ignores AnyProviderIdEquals)
	if err := j.allMovies("ProviderIds,Path,MediaSources", &items); err != nil {
		return nil, err
	}
	var out []mediaVersion
	for _, it := range items.Items {
		if pathPrefix != "" && !strings.HasPrefix(it.Path, strings.TrimRight(pathPrefix, "/")+"/") {
			continue
		}
		if tmdb <= 0 || tmdbID(it.ProviderIds) != tmdb {
			continue
		}
		for _, src := range it.MediaSources {
			v := mediaVersion{Size: src.Size}
			for _, st := range src.MediaStreams {
				if st.Type == "Video" {
					v.Resolution = max(v.Resolution, resolutionClass(st.Height, st.Width))
				}
			}
			out = append(out, v)
		}
	}
	return out, nil
}

// bestVersion is the highest-resolution version, the larger one among equals.
func bestVersion(vs []mediaVersion) (mediaVersion, bool) {
	if len(vs) == 0 {
		return mediaVersion{}, false
	}
	best := vs[0]
	for _, v := range vs[1:] {
		if v.beats(best) {
			best = v
		}
	}
	return best, true
}

// betterThan reports whether release r beats the best existing version.
func betterThan(r arrRelease, have []mediaVersion) bool {
	best, ok := bestVersion(have)
	if !ok {
		return true
	}
	res := r.Quality.Quality.Resolution
	return res > best.Resolution || (res == best.Resolution && float64(r.Size) >= SeerrUpgradeMinSizeRatio*float64(best.Size))
}

// betterReleases returns the releases Radarr approves that beat the existing versions, in Radarr's own order.
func betterReleases(rs []arrRelease, have []mediaVersion) (better []arrRelease) {
	for _, r := range rs {
		if r.Approved && betterThan(r, have) {
			better = append(better, r)
		}
	}
	return better
}

type seerrUpgradeRecord struct {
	Tmdb       int       `json:"tmdb"`
	Title      string    `json:"title,omitempty"`
	Stage      string    `json:"stage"` // searching, grabbed, done, gave_up, declined (nothing to do); closed once the issue is
	RadarrID   int       `json:"radarr_id,omitempty"`
	Added      bool      `json:"added,omitempty"`  // curator put the movie into Radarr (remove it again when giving up)
	Remove     bool      `json:"remove,omitempty"` // finished, but the movie curator added is still to be removed
	Started    time.Time `json:"started"`
	LastSearch time.Time `json:"last_search,omitzero"`
	GrabbedAt  time.Time `json:"grabbed_at,omitzero"`
	Release    string    `json:"release,omitempty"`    // the last grab; kept while searching again, as it may still arrive
	SizeLeft   float64   `json:"size_left,omitempty"`  // of the download, when last seen in Radarr's queue
	ProgressAt time.Time `json:"progress_at,omitzero"` // when SizeLeft was first seen or last changed
	Told       bool      `json:"told,omitempty"`       // "nothing better yet" was commented
	Finished   time.Time `json:"finished,omitzero"`
	Paused     time.Time `json:"paused,omitzero"` // since when a dry run has kept curator from working on it

	Lost     *lostGrab        `json:"lost,omitempty"`     // the last grab, when Radarr didn't answer it and nothing shows yet that it worked
	Kept     *keptMovie       `json:"kept,omitempty"`     // set at the grab for a movie that isn't marked for the archive
	Reported *reportedEpisode `json:"reported,omitempty"` // episodes only (seerr_episodes.go)
	Avoid    []string         `json:"avoid,omitempty"`    // reopened episodes: Reported.Avoid from before
}

// keptMovie is what the record keeps for a movie that stays in Radarr, to recognise its new file.
type keptMovie struct {
	Best       mediaVersion `json:"best"`       // the best version at the grab
	Resolution int          `json:"resolution"` // the grabbed release's
	Replaces   bool         `json:"replaces"`   // Radarr had a file
}

// lostGrab is a grab Radarr didn't answer: what the record takes over once the download shows up.
type lostGrab struct {
	At      time.Time  `json:"at"` // before the request
	Release string     `json:"release"`
	Kept    *keptMovie `json:"kept,omitempty"`
	HadFile bool       `json:"had_file,omitempty"` // Radarr had a file, which can leave with the movie too
	Comment string     `json:"comment"`            // for the issue, once the download is seen
}

// adoptLost makes the lost grab, if any, the record's last grab.
func (rec *seerrUpgradeRecord) adoptLost() {
	if g := rec.Lost; g != nil {
		rec.GrabbedAt, rec.Release, rec.Kept, rec.Lost = g.At, g.Release, g.Kept, nil
	}
}

type seerrUpgradeLog struct {
	mu    sync.Mutex
	path  string
	items map[int]*seerrUpgradeRecord

	dryRunLogged map[int]time.Time // issue -> when a dry run last logged what it would do
}

func (l *seerrUpgradeLog) save() { writeState("Seerr upgrades", l.path, l.items) }

func (a *App) seerrUpgradeLog() *seerrUpgradeLog {
	a.seerrUpgradesOnce.Do(func() {
		l := &seerrUpgradeLog{path: a.Config.SeerrUpgradeStateFile, items: map[int]*seerrUpgradeRecord{}, dryRunLogged: map[int]time.Time{}}
		readState("Seerr upgrades", l.path, &l.items)
		a.seerrUpgrades = l
	})
	return a.seerrUpgrades
}

// pause keeps the time a dry run takes out of SEERR_UPGRADE_DAYS.
func (rec *seerrUpgradeRecord) pause(dryRun bool, now time.Time) {
	switch {
	case dryRun && rec.Paused.IsZero():
		rec.Paused = now
	case !dryRun && !rec.Paused.IsZero():
		rec.Started, rec.Paused = rec.Started.Add(now.Sub(rec.Paused)), time.Time{}
	}
}

func (l *seerrUpgradeLog) loggedToday(id int, now time.Time) bool {
	at, ok := l.dryRunLogged[id]
	return ok && now.Sub(at) < 24*time.Hour
}

// logDryRun logs what a dry run would do about an issue; SeerrUpgrades then leaves that issue alone for a day.
func (a *App) logDryRun(id int, format string, args ...any) {
	log.Printf("[dry run] "+format, args...)
	a.seerrUpgradeLog().dryRunLogged[id] = a.now()
}

// SeerrUpgrades handles Video issues on movies (see the top of this file) and episodes (seerr_episodes.go). Runs every SEERR_UPGRADE_INTERVAL.
// A dry run logs each issue at most once a day (again after a restart) and saves no progress on it.
func (a *App) SeerrUpgrades() {
	if a.Seerr == nil || (a.Radarr == nil && a.Sonarr == nil) {
		return
	}
	issues, err := a.Seerr.OpenIssues()
	if err != nil {
		log.Printf("Seerr upgrades: %v", err)
		return
	}
	l := a.seerrUpgradeLog()
	l.mu.Lock()
	defer l.mu.Unlock()
	defer l.save()
	open := map[int]bool{}
	for _, is := range issues {
		if is.IssueType != seerrIssueVideo || is.Status != seerrIssueOpen || open[is.ID] { // a new issue can shift one onto two pages
			continue
		}
		open[is.ID] = true
		if rec := l.items[is.ID]; rec != nil && (rec.Stage == "closed" || rec.Stage == "done") {
			l.items[is.ID] = a.seerrReopen(is.ID, rec)
		}
		if rec := l.items[is.ID]; rec != nil {
			rec.pause(a.Config.DryRun, a.now())
		}
		if a.Config.DryRun && l.loggedToday(is.ID, a.now()) {
			continue
		}
		if is.Media.MediaType == "tv" && a.Sonarr != nil {
			a.seerrEpisodeIssue(is, l)
			continue
		}
		if is.Media.MediaType != "movie" || is.Media.TmdbID == 0 || a.Radarr == nil {
			continue
		}
		rec := l.items[is.ID]
		if rec == nil {
			rec = &seerrUpgradeRecord{Tmdb: is.Media.TmdbID, Stage: "searching", Started: a.now()}
			if !a.Config.DryRun {
				l.items[is.ID] = rec
			}
		} else if a.Config.DryRun {
			c := *rec // what a dry run finds out isn't kept
			rec = &c
		}
		switch rec.Stage {
		case "searching":
			if (rec.Release == "" && rec.Lost == nil) || a.seerrUpgradeCheck(is, rec) {
				a.seerrUpgradeSearch(is, rec)
			}
		case "grabbed":
			a.seerrUpgradeCheck(is, rec)
		}
	}
	// issues closed by hand (or by us) and old entries
	for id, rec := range l.items {
		if !open[id] && (rec.Stage == "searching" || rec.Stage == "grabbed") {
			log.Printf("Seerr upgrades: issue %d (%s) was closed; stopping", id, rec.Title)
			rec.Remove = rec.Added
			rec.Stage, rec.Finished = "closed", a.now()
		}
		if !open[id] && (rec.Stage == "gave_up" || rec.Stage == "declined") {
			rec.Stage = "closed"
		}
		if rec.Stage != "searching" { // a removal or a reopened issue goes by the last grab
			rec.adoptLost()
		}
	}
	// after the searches, so a new issue for the same movie takes it over first
	for id, rec := range l.items {
		if rec.Remove && a.Radarr != nil {
			a.seerrUpgradeRestore(id, rec, l)
		}
		// an issue still open keeps its entry, or it would start all over
		if !open[id] && !rec.Remove && !rec.Finished.IsZero() && a.now().Sub(rec.Finished) > seerrUpgradeKeep {
			delete(l.items, id)
		}
	}
}

// seerrReopen returns the record to work on for an issue that is open again. A movie whose download still makes progress
// goes on with it; anything else starts over. When Radarr doesn't answer, the record stays closed for the next run.
func (a *App) seerrReopen(id int, rec *seerrUpgradeRecord) *seerrUpgradeRecord {
	if rec.Stage == "closed" && rec.RadarrID != 0 && rec.Release != "" && a.Radarr != nil {
		m, moving, err := a.seerrUpgradeDownload(rec)
		if err != nil && !isNotFound(err) {
			log.Printf("Seerr upgrades: issue %d (%s) was reopened: %v (trying again next run)", id, rec.Title, err)
			return rec
		}
		if err == nil && moving && !rec.hasUpgrade(m, false) {
			log.Printf("Seerr upgrades: issue %d (%s) was reopened; going on with the download of %s", id, rec.Title, rec.Release)
			rec.Stage, rec.Started = "grabbed", a.now()
			rec.Remove, rec.Finished, rec.Paused = false, time.Time{}, time.Time{}
			return rec
		}
	}
	log.Printf("Seerr upgrades: issue %d (%s) was reopened; starting over", id, rec.Title)
	return rec.reopened(a.now())
}

// reopened is the record an issue starts over with. A movie still to be removed from Radarr stays for the new search and
// goes when that ends; an episode's current file becomes the reported one.
func (rec *seerrUpgradeRecord) reopened(now time.Time) *seerrUpgradeRecord {
	n := &seerrUpgradeRecord{Tmdb: rec.Tmdb, Title: rec.Title, Stage: "searching", Started: now, Avoid: rec.Avoid}
	if rec.Remove {
		n.Added, n.RadarrID = true, rec.RadarrID
	}
	if rec.Reported != nil {
		n.Avoid = rec.Reported.Avoid
	}
	return n
}

func (a *App) seerrUpgradeSearch(is seerrIssue, rec *seerrUpgradeRecord) {
	if !rec.LastSearch.IsZero() && a.now().Sub(rec.LastSearch) < 24*time.Hour {
		return
	}
	if !a.Config.DryRun && a.Config.SeerrUpgradeDays > 0 && a.now().Sub(rec.Started) > time.Duration(a.Config.SeerrUpgradeDays)*24*time.Hour {
		title := rec.Title
		if title == "" { // Radarr never got as far as naming it
			title = "this movie"
		}
		if a.finishEpisode(is, rec, "gave_up", fmt.Sprintf("No better version of %s turned up in %d days, so I stopped looking. Report a new Video issue to try again.", title, a.Config.SeerrUpgradeDays)) {
			rec.Remove = rec.Added
			metrics.Inc("curator_actions_total", "action", "seerr_upgrade_gave_up")
		}
		return
	}
	m, added, err := a.radarrMovieFor(is)
	if m.Title != "" {
		rec.Title = fmt.Sprintf("%s (%d)", m.Title, m.Year)
	}
	if err != nil {
		log.Printf("Seerr upgrades: issue %d (tmdb %d): %v", is.ID, is.Media.TmdbID, err)
		return
	}
	rec.RadarrID, rec.Added = m.ID, rec.Added || added
	if a.fileInArchive(m) {
		a.declineArchived(is, rec)
		return
	}
	var have []mediaVersion
	if a.Jellyfin != nil {
		// without the versions any release would look better; LastSearch stays, so the next run tries again
		if have, err = a.Jellyfin.MovieVersions(is.Media.TmdbID, a.Config.MovieArchiveHostPath); err != nil {
			log.Printf("Seerr upgrades: %s: jellyfin versions: %v (trying again next run)", rec.Title, err)
			return
		}
	}
	if m.HasFile && m.MovieFile != nil {
		have = append(have, mediaVersion{Resolution: m.MovieFile.Quality.Quality.Resolution, Size: m.MovieFile.Size})
	}
	archived, err := a.willArchive(m)
	if err != nil {
		log.Printf("Seerr upgrades: %s: %v (trying again next run)", rec.Title, err)
		return
	}
	if a.Config.DryRun {
		a.logDryRun(is.ID, "Seerr upgrades: would search a better version of %s (have %d version(s))", rec.Title, len(have))
		return
	}
	last := rec.LastSearch
	rec.LastSearch = a.now()
	rs, err := a.Radarr.Releases(fmt.Sprintf("movieId=%d", m.ID))
	if err != nil {
		log.Printf("Seerr upgrades: %s: search: %v", rec.Title, err)
		if errors.Is(err, errOutage) {
			rec.LastSearch = last // the next run tries again
		}
		return
	}
	best, haveAny := bestVersion(have)
	better := betterReleases(rs, have)
	if len(better) == 0 {
		log.Printf("Seerr upgrades: %s: nothing better than %s among %d releases", rec.Title, describeHave(best, haveAny), len(rs))
		if !rec.Told {
			rec.Told = a.seerrComment(is.ID, fmt.Sprintf("Looking for a better version of %s than the current one (%s): nothing better is available right now. I'll look again every day%s.", rec.Title, describeHave(best, haveAny), a.upgradeLimit("for")))
		}
		return
	}
	at := a.now()
	r, err := a.Radarr.grabFirst(better, "Seerr upgrades: "+rec.Title)
	if err != nil && !errors.Is(err, errOutage) {
		return
	}
	grab := &lostGrab{At: at, Release: r.Title, HadFile: m.HasFile}
	next := "It goes into the archive next to the current version; the issue closes when it's there."
	if !archived {
		grab.Kept = &keptMovie{Best: best, Resolution: r.Quality.Quality.Resolution, Replaces: m.HasFile}
		next = "The issue closes when it's in the library."
		if m.HasFile {
			next = "It replaces the current file; the issue closes when it's in."
		}
	}
	grab.Comment = fmt.Sprintf("Downloading a better version of %s: %s (%dp, %.1f GB; current: %s). %s",
		rec.Title, r.Title, r.Quality.Quality.Resolution, float64(r.Size)/(1<<30), describeHave(best, haveAny), next)
	rec.Lost = grab
	if err != nil {
		rec.LastSearch = last // the next run looks for the download, then tries again
		return
	}
	rec.SizeLeft, rec.ProgressAt = 0, time.Time{}
	log.Printf("Seerr upgrades: grabbed %s for %s (better than %s)", r.Title, rec.Title, describeHave(best, haveAny))
	a.seerrGrabbed(is, rec)
}

// seerrGrabbed records the grab in rec.Lost as one that worked, and says so on the issue.
func (a *App) seerrGrabbed(is seerrIssue, rec *seerrUpgradeRecord) {
	comment := rec.Lost.Comment
	rec.adoptLost()
	rec.Stage = "grabbed"
	a.seerrComment(is.ID, comment)
	metrics.Inc("curator_actions_total", "action", "seerr_upgrade_grabbed")
}

// lostGrabWorked reports whether the lost grab's download is in Radarr's queue or its file is there. An earlier download
// that stands still in the queue doesn't count.
func (rec *seerrUpgradeRecord) lostGrabWorked(m radarrMovie, moving bool) bool {
	found := *rec
	found.adoptLost()
	return found.hasUpgrade(m, false) || (moving && !rec.ProgressAt.Before(rec.Lost.At))
}

// fileInArchive reports whether the movie's file in Radarr is itself in the archive.
func (a *App) fileInArchive(m radarrMovie) bool {
	if !m.HasFile || m.MovieFile == nil {
		return false
	}
	_, ok := a.inArchive(m.MovieFile.Path)
	return ok
}

// declineArchived ends the work on a movie whose file in Radarr is in the archive.
func (a *App) declineArchived(is seerrIssue, rec *seerrUpgradeRecord) {
	if a.Config.DryRun {
		a.logDryRun(is.ID, "Seerr upgrades: would decline issue %d: %s is in the archive", is.ID, rec.Title)
		return
	}
	if a.finishEpisode(is, rec, "declined", fmt.Sprintf("%s is in the archive, which I never change. Nothing was changed.", rec.Title)) {
		log.Printf("Seerr upgrades: %s is in the archive; nothing to do for issue %d", rec.Title, is.ID)
		rec.Remove = rec.Added
	}
}

func describeHave(v mediaVersion, ok bool) string {
	if !ok {
		return "unknown"
	}
	return v.String()
}

// willArchive reports whether the archive step (movies.go) moves the movie out of Radarr once it has a file.
func (a *App) willArchive(m radarrMovie) (bool, error) {
	if a.Config.MovieArchiveDir == "" {
		return false, nil
	}
	why, err := a.archiveMark(m)
	return why != "", err
}

// hasUpgrade reports whether the movie's file came after the grab and beats every version there was. One below the
// grabbed release's resolution (Radarr found it on its own, or the release claimed too much) counts only when overdue,
// because the release may still be downloading. Records without Kept only know the time of the grab.
func (rec *seerrUpgradeRecord) hasUpgrade(m radarrMovie, overdue bool) bool {
	if !m.HasFile || m.MovieFile == nil || !m.MovieFile.DateAdded.After(rec.GrabbedAt) {
		return false
	}
	if rec.Kept == nil {
		return true
	}
	v := mediaVersion{Resolution: m.MovieFile.Quality.Quality.Resolution, Size: m.MovieFile.Size}
	return v.beats(rec.Kept.Best) && (overdue || v.Resolution >= rec.Kept.Resolution)
}

// seerrResolve closes the issue, then says why. When Seerr fails, the record stays as it is for the next run.
func (a *App) seerrResolve(is seerrIssue, rec *seerrUpgradeRecord, action, msg string) error {
	if err := a.Seerr.ResolveIssue(is.ID); err != nil {
		return err
	}
	a.seerrComment(is.ID, msg)
	rec.Stage, rec.Finished = "done", a.now()
	metrics.Inc("curator_actions_total", "action", action)
	return nil
}

// seerrUpgradeDownload returns the movie as Radarr has it, and whether the download is still in the queue and moved
// within seerrUpgradeWait. The queue is read first, so an import in between isn't taken for a lost download.
func (a *App) seerrUpgradeDownload(rec *seerrUpgradeRecord) (m radarrMovie, moving bool, err error) {
	items, err := a.Radarr.Queue()
	if err != nil {
		return m, false, err
	}
	queued, left := false, 0.0
	for _, q := range items {
		if q.MovieID == rec.RadarrID {
			queued, left = true, left+q.SizeLeft
		}
	}
	if queued && (left != rec.SizeLeft || rec.ProgressAt.IsZero()) { // first seen counts too, even with nothing left
		rec.SizeLeft, rec.ProgressAt = left, a.now()
	}
	moving = queued && a.now().Sub(rec.ProgressAt) <= seerrUpgradeWait
	err = a.Radarr.do("GET", fmt.Sprintf("/api/v3/movie/%d", rec.RadarrID), nil, &m)
	return m, moving, err
}

// seerrUpgradeCheck: done once the movie has left Radarr (the archive step removes it after copying), or has its new
// file and stays there. It also looks for a late download while searching again, and reports whether that search may go
// on.
func (a *App) seerrUpgradeCheck(is seerrIssue, rec *seerrUpgradeRecord) (search bool) {
	if a.Config.DryRun {
		a.logDryRun(is.ID, "Seerr upgrades: would check the download of %s for issue %d", rec.Title, is.ID)
		return false
	}
	finish := func(msg string) {
		if err := a.seerrResolve(is, rec, "seerr_upgrade_done", msg); err != nil {
			log.Printf("Seerr upgrades: resolving issue %d: %v (trying again next run)", is.ID, err)
		}
	}
	m, moving, err := a.seerrUpgradeDownload(rec)
	if isNotFound(err) {
		log.Printf("Seerr upgrades: %s has left Radarr; resolving issue %d", rec.Title, is.ID)
		release, unsure := rec.Release, rec.Kept != nil // it wasn't marked for the archive at the grab
		if g := rec.Lost; g != nil {
			release, unsure = g.Release, g.Kept != nil || g.HadFile // the archive step may have taken the old file
		}
		if unsure {
			finish(fmt.Sprintf("%s is no longer in Radarr (archived, or deleted after watching), so I stopped here. Report a new Video issue to look for a better version again.", rec.Title))
			return false
		}
		finish(fmt.Sprintf("Done: the new version of %s (%s) is in the archive next to the old one; Jellyfin shows both as versions of the film. Delete the old file whenever you like.", rec.Title, release))
		return false
	}
	if err != nil {
		log.Printf("Seerr upgrades: %s: %v", rec.Title, err)
		return false
	}
	if rec.Lost != nil {
		switch {
		case rec.lostGrabWorked(m, moving):
			log.Printf("Seerr upgrades: %s: Radarr did grab %s", rec.Title, rec.Lost.Release)
			a.seerrGrabbed(is, rec)
		case rec.Release == "":
			return true
		}
	}
	overdue := !moving && a.now().Sub(rec.GrabbedAt) > seerrUpgradeWait
	if rec.hasUpgrade(m, overdue) {
		archived, err := a.willArchive(m)
		if err != nil {
			log.Printf("Seerr upgrades: %s: %v (trying again next run)", rec.Title, err)
			return false
		}
		if !archived {
			log.Printf("Seerr upgrades: %s has a new file (%s); resolving issue %d", rec.Title, m.MovieFile.Path, is.ID)
			replaced := ""
			if rec.Kept != nil && rec.Kept.Replaces {
				replaced = "; it replaced the old one"
			}
			finish(fmt.Sprintf("Done: %s has a better file (%s)%s.", rec.Title, filepath.Base(m.MovieFile.Path), replaced))
			return false
		}
		if overdue {
			log.Printf("Seerr upgrades: %s has its new file; waiting for the archive step", rec.Title)
		}
		return false
	}
	if overdue && rec.Stage == "grabbed" {
		log.Printf("Seerr upgrades: %s: download of %s stopped or is gone; searching again", rec.Title, rec.Release)
		a.seerrComment(is.ID, fmt.Sprintf("The download of %s didn't finish; looking for another release.", rec.Release))
		rec.Stage, rec.LastSearch = "searching", time.Time{}
		return false
	}
	return overdue
}

// radarrMovieFor returns the Radarr movie for the issue's film, adding it (unmonitored, upgrade profile, archive and
// reporter tags) when it isn't there. added reports that curator added it. On an error the movie has at most its title
// and year, for the comments.
func (a *App) radarrMovieFor(is seerrIssue) (m radarrMovie, added bool, err error) {
	var found []radarrMovie
	if err := a.Radarr.do("GET", fmt.Sprintf("/api/v3/movie?tmdbId=%d", is.Media.TmdbID), nil, &found); err != nil {
		return radarrMovie{}, false, err
	}
	if len(found) > 0 {
		return found[0], false, nil
	}
	var lookup map[string]any
	if err := a.Radarr.do("GET", fmt.Sprintf("/api/v3/movie/lookup/tmdb?tmdbId=%d", is.Media.TmdbID), nil, &lookup); err != nil {
		return radarrMovie{}, false, err
	}
	film := radarrMovie{TmdbID: is.Media.TmdbID}
	film.Title, _ = lookup["title"].(string)
	if year, ok := lookup["year"].(float64); ok {
		film.Year = int(year)
	}
	profile, root, tags, err := a.seerrUpgradeTargets(is)
	if err != nil || a.Config.DryRun {
		return film, false, err
	}
	lookup["qualityProfileId"], lookup["rootFolderPath"], lookup["tags"] = profile, root, tags
	lookup["monitored"], lookup["minimumAvailability"] = false, "released"
	lookup["addOptions"] = map[string]any{"searchForMovie": false, "monitor": "none"}
	if err := a.Radarr.do("POST", "/api/v3/movie", lookup, &m); err != nil {
		return film, false, err
	}
	log.Printf("Seerr upgrades: added %s (%d) to Radarr for issue %d (unmonitored, tagged %v)", m.Title, m.Year, is.ID, tags)
	// Only after the add, so a failed one leaves the exclusion alone: Radarr checks exclusions for import lists and
	// collections, not here. One that can't be lifted does no harm while the movie is in Radarr.
	if err := a.liftExclusion(is.Media.TmdbID); err != nil {
		log.Printf("Seerr upgrades: %s: lifting the import exclusion: %v", m.Title, err)
	}
	return m, true, nil
}

// liftExclusion deletes a film's import exclusion in Radarr, if it has one.
func (a *App) liftExclusion(tmdbID int) error {
	var excl []struct {
		ID     int `json:"id"`
		TmdbID int `json:"tmdbId"`
	}
	if err := a.Radarr.do("GET", "/api/v3/exclusions", nil, &excl); err != nil {
		return err
	}
	for _, e := range excl {
		if e.TmdbID == tmdbID {
			if err := a.Radarr.do("DELETE", fmt.Sprintf("/api/v3/exclusions/%d", e.ID), nil, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// seerrUpgradeTargets: quality profile id, root folder and tags (archive tag and the reporter's USER_FOLDERS tag, created
// if missing; a dry run leaves missing ones out) for a movie added for an upgrade.
func (a *App) seerrUpgradeTargets(is seerrIssue) (int, string, []int, error) {
	var profiles []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	if err := a.Radarr.do("GET", "/api/v3/qualityprofile", nil, &profiles); err != nil {
		return 0, "", nil, err
	}
	profile := 0
	for _, p := range profiles {
		if strings.EqualFold(p.Name, a.Config.SeerrUpgradeProfile) {
			profile = p.ID
		}
	}
	if profile == 0 {
		return 0, "", nil, fmt.Errorf("quality profile %q not in Radarr", a.Config.SeerrUpgradeProfile)
	}
	var roots []struct {
		Path string `json:"path"`
	}
	if err := a.Radarr.do("GET", "/api/v3/rootfolder", nil, &roots); err != nil {
		return 0, "", nil, err
	}
	if len(roots) == 0 {
		return 0, "", nil, fmt.Errorf("radarr has no root folder")
	}
	root := roots[0].Path
	tagMap, err := a.Radarr.TagMap()
	if err != nil {
		return 0, "", nil, err
	}
	var tags []int
	want := []string{a.Config.MovieArchiveTag}
	for key := range a.Config.UserFolders {
		if n, err := strconv.Atoi(strings.SplitN(key, "-", 2)[0]); err == nil && n == is.CreatedBy.ID {
			want = append(want, key)
		}
	}
	for _, label := range want {
		if label == "" {
			continue
		}
		id := -1
		for tid, l := range tagMap {
			if strings.EqualFold(l, label) {
				id = tid
			}
		}
		if id < 0 && a.Config.DryRun {
			log.Printf("[dry run] Seerr upgrades: would create the tag %s in Radarr", label)
			continue
		}
		if id < 0 {
			var t SonarrTag
			if err := a.Radarr.do("POST", "/api/v3/tag", map[string]string{"label": label}, &t); err != nil {
				return 0, "", nil, err
			}
			id = t.ID
		}
		if !slices.Contains(tags, id) {
			tags = append(tags, id)
		}
	}
	return profile, root, tags, nil
}

// seerrUpgradeRestore removes a movie curator added, with a download that is stuck, and restores its import exclusion.
// A movie whose download arrived stays for the archive step; one that may still arrive is looked at again until
// seerrUpgradeWait after the grab or its last progress (also when it isn't in the queue: that is empty for a moment
// after a grab or a restart of Radarr). Until Radarr confirms, rec stays marked and the next run tries again. Another
// issue working on the movie takes it over.
func (a *App) seerrUpgradeRestore(issue int, rec *seerrUpgradeRecord, l *seerrUpgradeLog) {
	for id, o := range l.items {
		if o.RadarrID == rec.RadarrID && (o.Stage == "searching" || o.Stage == "grabbed") {
			log.Printf("Seerr upgrades: %s stays in Radarr for issue %d", rec.Title, id)
			o.Added, rec.Remove = true, false
			return
		}
	}
	if a.Config.DryRun {
		if !l.loggedToday(issue, a.now()) {
			a.logDryRun(issue, "Seerr upgrades: would remove %s from Radarr again, unless its download arrives", rec.Title)
		}
		return
	}
	// also without a grab of its own: an earlier issue's download may still be running
	m, _, err := a.seerrUpgradeDownload(rec)
	if err != nil && !isNotFound(err) {
		log.Printf("Seerr upgrades: %s: %v (trying again next run)", rec.Title, err)
		return
	}
	if err == nil {
		if rec.hasUpgrade(m, true) && !a.fileInArchive(m) {
			log.Printf("Seerr upgrades: %s stays in Radarr for the archive step: its new file is there", rec.Title)
			rec.Remove = false
			return
		}
		if a.now().Sub(rec.GrabbedAt) <= seerrUpgradeWait || a.now().Sub(rec.ProgressAt) <= seerrUpgradeWait {
			return
		}
		if err := a.removeMovieDownloads("Seerr upgrades: "+rec.Title, rec.RadarrID); err != nil {
			log.Printf("Seerr upgrades: %s stays in Radarr: %v (trying again next run)", rec.Title, err)
			return
		}
	}
	err = a.Radarr.do("DELETE", fmt.Sprintf("/api/v3/movie/%d?deleteFiles=false&addImportExclusion=true", rec.RadarrID), nil, nil)
	switch {
	case isNotFound(err):
		log.Printf("Seerr upgrades: %s has already left Radarr", rec.Title)
	case err != nil:
		log.Printf("Seerr upgrades: removing %s from Radarr again: %v (trying again next run)", rec.Title, err)
		return
	default:
		log.Printf("Seerr upgrades: removed %s from Radarr again (exclusion restored)", rec.Title)
	}
	rec.Remove = false
}

// upgradeLimit is the end of "looking for it" in a comment: " <before> 14 days", or nothing when curator never gives up.
func (a *App) upgradeLimit(before string) string {
	if a.Config.SeerrUpgradeDays <= 0 {
		return ""
	}
	return fmt.Sprintf(" %s %d days", before, a.Config.SeerrUpgradeDays)
}

// seerrComment comments on an issue and reports whether that worked (in a dry run it is only logged).
func (a *App) seerrComment(id int, msg string) bool {
	if a.Config.DryRun {
		log.Printf("[dry run] Seerr upgrades: would comment on issue %d: %s", id, msg)
		return true
	}
	if err := a.Seerr.CommentIssue(id, msg); err != nil {
		log.Printf("Seerr upgrades: commenting on issue %d: %v", id, err)
		return false
	}
	return true
}
