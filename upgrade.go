package main

import (
	"cmp"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Upgrade search: Sonarr and Radarr only see new releases through RSS, and the sources with the best releases
// (aggregators like Knaben) have none. So curator searches for new episodes and movies itself, on a schedule that
// follows release patterns, and uses what it knows that the apps don't (what was watched, what is playing):
//   - candidates: episodes aired and movies added/available within UPGRADE_WINDOW that are missing or whose file is
//     below the profile's cutoff (format score or quality), plus older missing ones (searched daily);
//   - searched every 30 min for the first 6 h, hourly until 2 days, every 6 h until UPGRADE_WINDOW;
//   - after the window, files below the cutoff are searched every UPGRADE_LATE_INTERVAL until they are watched;
//   - the app decides: curator grabs the first approved release of an interactive search (the app's own order);
//   - when the app refuses a grab (the indexer no longer has the release), the next one is tried (grabFirst);
//   - fallback: with no file and nothing approved after UPGRADE_FALLBACK, the best release rejected only for the size
//     floor is grabbed, else the best one a resolution step below the profile's lowest (720p for a 1080p profile,
//     1080p for a 4K-only one). Upgrades continue after that until the window ends;
//   - watched items (grace queue, Jellyfin played marks, episodes just unmonitored (unmonitored.go); one watched
//     episode of a file counts for all of them) and files being played are skipped (all files while Jellyfin or Plex
//     doesn't say what it plays); at most UPGRADE_MAX_SEARCHES searches per run;
//   - files in the archive are skipped (inArchive): the app deletes the old file when it imports a better one;
//   - a search or grab the app doesn't answer is tried again sooner than the usual interval (upgradeRecord.wait);
//   - groups whose imports measured starved (imports.go) come after those of other groups (starvedLast).

type arrRelease struct {
	GUID              string   `json:"guid"`
	IndexerID         int      `json:"indexerId"`
	Indexer           string   `json:"indexer"`
	Title             string   `json:"title"`
	Size              int64    `json:"size"`
	Approved          bool     `json:"approved"`
	Rejections        []string `json:"rejections"`
	CustomFormatScore int      `json:"customFormatScore"`
	Seeders           int      `json:"seeders"`
	ReleaseGroup      string   `json:"releaseGroup"`
	Quality           struct {
		Quality struct {
			Name       string `json:"name"`
			Resolution int    `json:"resolution"`
		} `json:"quality"`
	} `json:"quality"`
	Relaxed string `json:"-"` // what the fallback overlooks to take it (fallbackReleases)
}

// searchClient: interactive searches wait for every indexer (FlareSolverr challenges take tens of seconds).
var searchClient = &http.Client{Timeout: 4 * time.Minute}

// Releases runs an interactive search ("episodeId=1" or "movieId=2"). The app returns its preferred release first.
func (a *Arr) Releases(query string) ([]arrRelease, error) {
	c := *a
	c.Client = searchClient
	var rs []arrRelease
	err := c.do("GET", "/api/v3/release?"+query, nil, &rs)
	return rs, err
}

// Grab sends a release from the last search to the download client, whatever the app's verdict on it.
func (a *Arr) Grab(r arrRelease) error {
	c := *a
	c.Client = searchClient
	return c.do("POST", "/api/v3/release", map[string]any{"guid": r.GUID, "indexerId": r.IndexerID}, nil)
}

// maxGrabs: how many releases of one search curator tries to grab.
const maxGrabs = 5

// grabFirst grabs the first of rs, at most maxGrabs tries, that the app doesn't refuse, and returns it. When the app
// doesn't answer (errOutage), it stops and returns that release with the error: the grab may have worked. The error is
// that of the last grab; each is logged after prefix.
func (a *Arr) grabFirst(rs []arrRelease, prefix string) (r arrRelease, err error) {
	for _, r = range rs[:min(len(rs), maxGrabs)] {
		if err = a.Grab(r); err == nil {
			return r, nil
		}
		log.Printf("%s: grabbing %s: %v", prefix, r.Title, err)
		if errors.Is(err, errOutage) {
			return r, err
		}
	}
	return arrRelease{}, err
}

// arrProfile is what the upgrade search needs from a quality profile.
type arrProfile struct {
	Cutoff   int // cutoff format score
	Fallback int // resolution the fallback may take: one step below the lowest allowed (0: none)
}

type profileItem struct {
	Allowed bool `json:"allowed"`
	Quality struct {
		Resolution int `json:"resolution"`
	} `json:"quality"`
	Items []profileItem `json:"items"`
}

// resolutionSteps: the resolutions releases come in, highest first.
var resolutionSteps = []int{2160, 1080, 720, 576, 480}

// qualityProfiles returns each quality profile's cutoff format score and fallback resolution.
func (a *Arr) qualityProfiles() (map[int]arrProfile, error) {
	var ps []struct {
		ID                int           `json:"id"`
		CutoffFormatScore int           `json:"cutoffFormatScore"`
		Items             []profileItem `json:"items"`
	}
	if err := a.do("GET", "/api/v3/qualityprofile", nil, &ps); err != nil {
		return nil, err
	}
	m := map[int]arrProfile{}
	for _, p := range ps {
		lowest := 0
		for _, it := range p.Items {
			if !it.Allowed {
				continue
			}
			res := []int{it.Quality.Resolution} // a single quality, or a group's members
			for _, q := range it.Items {
				res = append(res, q.Quality.Resolution)
			}
			for _, r := range res {
				if r > 0 && (lowest == 0 || r < lowest) {
					lowest = r
				}
			}
		}
		fb := 0
		for _, step := range resolutionSteps {
			if step < lowest {
				fb = step
				break
			}
		}
		m[p.ID] = arrProfile{Cutoff: p.CutoffFormatScore, Fallback: fb}
	}
	return m, nil
}

func sizeFloor(m string) bool { return strings.Contains(m, "is smaller than minimum allowed") }
func notWanted(m string) bool { return strings.Contains(m, "is not wanted in profile") }

// fallbackReleases returns what to take when nothing is acceptable, best first: the releases whose only problem is the
// size floor, then those at resolution res (the profile's fallback; 0: none) rejected only for their quality (and
// size). Best = format score, then size.
func fallbackReleases(rs []arrRelease, res int) []arrRelease {
	var floor, lower []arrRelease
	for _, r := range rs {
		rejectedOnly := func(ok func(m string) bool) bool {
			return !slices.ContainsFunc(r.Rejections, func(m string) bool { return !ok(m) })
		}
		switch {
		case r.Approved || len(r.Rejections) == 0:
		case rejectedOnly(sizeFloor):
			r.Relaxed = "under the size floor"
			floor = append(floor, r)
		case res > 0 && r.Quality.Quality.Resolution == res &&
			rejectedOnly(func(m string) bool { return sizeFloor(m) || notWanted(m) }):
			r.Relaxed = fmt.Sprintf("%dp", res)
			lower = append(lower, r)
		}
	}
	for _, c := range [][]arrRelease{floor, lower} {
		slices.SortStableFunc(c, func(x, y arrRelease) int {
			return cmp.Or(cmp.Compare(y.CustomFormatScore, x.CustomFormatScore), cmp.Compare(y.Size, x.Size))
		})
	}
	return append(floor, lower...)
}

// upgradeItem is an episode or movie the upgrade search looks after.
type upgradeItem struct {
	Key     string // "sonarr:<episode id>", "radarr:<movie id>"
	App     string
	Query   string // interactive search query
	Name    string
	Since   time.Time // aired, or added/available
	Late    bool      // has a file and is past UPGRADE_WINDOW: searched every UPGRADE_LATE_INTERVAL
	HasFile bool
	File    string // base name of the current file
	Score   int    // the current file's format score
	Watched bool
	Unknown bool // its file couldn't be read this run: not searched, its record stays
	// resolution the fallback may take (arrProfile.Fallback)
	Fallback int
}

func (it upgradeItem) state() string {
	if !it.HasFile {
		return "missing"
	}
	return fmt.Sprintf("score %d", it.Score)
}

// searchEvery follows release patterns: WEB-DLs within hours, repacks and good encodes within two days.
func searchEvery(age, window time.Duration) time.Duration {
	switch {
	case age < 6*time.Hour:
		return 30 * time.Minute
	case age < 48*time.Hour:
		return time.Hour
	case age < window:
		return 6 * time.Hour
	}
	return 24 * time.Hour
}

type upgradeRecord struct {
	FirstSeen  time.Time `json:"first_seen"`
	LastSearch time.Time `json:"last_search,omitzero"`
	Searches   int       `json:"searches,omitempty"`
	Failures   int       `json:"failures,omitempty"` // searches or grabs in a row the app didn't answer (errOutage)
}

// wait returns how long after LastSearch the item is due again: the usual interval, or less after an outage. The wait
// doubles with each failure, so items that keep failing don't take the slots of the others on every run.
func (r upgradeRecord) wait(every time.Duration) time.Duration {
	if r.Failures == 0 {
		return every
	}
	return min(every, 30*time.Minute<<min(r.Failures-1, 10))
}

// upgradeLog persists when each item was first seen and last searched (UPGRADE_STATE_FILE).
type upgradeLog struct {
	mu    sync.Mutex
	path  string
	items map[string]upgradeRecord
}

func loadUpgradeLog(path string) *upgradeLog {
	l := &upgradeLog{path: path, items: map[string]upgradeRecord{}}
	readState("Upgrades", path, &l.items)
	return l
}

func (l *upgradeLog) save() { writeState("Upgrades", l.path, l.items) }

func (a *App) upgradeLog() *upgradeLog {
	a.upgradesOnce.Do(func() { a.upgrades = loadUpgradeLog(a.Config.UpgradeStateFile) })
	return a.upgrades
}

// UpgradeSearch runs one round of the upgrade search over Sonarr and Radarr.
func (a *App) UpgradeSearch() {
	now := a.now()
	playing, playingErr := a.playingFiles()
	if playingErr != nil {
		log.Printf("Upgrades: can't tell what is playing, searching only for missing items: %v", playingErr)
	}
	var items []upgradeItem
	apps := map[string]*Arr{}
	failed := map[string]bool{} // apps that couldn't be listed, by record prefix: their records stay as they are
	queued := map[string]bool{}
	list := func(name string, app *Arr, candidates func(time.Time) ([]upgradeItem, error)) {
		its, err := candidates(now)
		var q []queueItem
		if err == nil {
			q, err = app.Queue() // without the queue, a search could grab a second copy of something downloading
		}
		if err != nil {
			log.Printf("Upgrades (%s): %v", name, err)
			failed[strings.ToLower(name)] = true
			return
		}
		apps[name] = app
		items = append(items, its...)
		for _, it := range q {
			if it.EpisodeID > 0 {
				queued[fmt.Sprintf("sonarr:%d", it.EpisodeID)] = true
			}
			if it.MovieID > 0 && name == "Radarr" {
				queued[fmt.Sprintf("radarr:%d", it.MovieID)] = true
			}
		}
	}
	if a.Sonarr != nil {
		list("Sonarr", a.Sonarr.arr(), a.sonarrUpgradeItems)
	}
	if a.Radarr != nil {
		list("Radarr", a.Radarr, a.radarrUpgradeItems)
	}

	ul := a.upgradeLog()
	ul.mu.Lock()
	defer ul.mu.Unlock()
	keep := map[string]bool{}
	var due []upgradeItem
	for _, it := range items {
		keep[it.Key] = true
		if it.Unknown {
			continue
		}
		rec, ok := ul.items[it.Key]
		if !ok {
			rec = upgradeRecord{FirstSeen: now}
			ul.items[it.Key] = rec
		}
		every := searchEvery(now.Sub(it.Since), a.Config.UpgradeWindow)
		if it.Late {
			every = a.Config.UpgradeLateInterval
		}
		switch {
		case it.Watched, queued[it.Key], it.HasFile && (playingErr != nil || playing[strings.ToLower(it.File)]):
			continue
		case !rec.LastSearch.IsZero() && now.Sub(rec.LastSearch) < rec.wait(every):
			continue
		}
		due = append(due, it)
	}
	for k := range ul.items {
		if app, _, _ := strings.Cut(k, ":"); !keep[k] && !failed[app] {
			delete(ul.items, k) // done (good file, watched and deleted, or out of the window)
		}
	}
	// newest first: they are what's about to be watched, and their releases change fastest
	sort.SliceStable(due, func(i, j int) bool { return due[i].Since.After(due[j].Since) })
	metrics.SetGroup("upgrades", map[string]float64{
		series("curator_upgrade_candidates", "state", "tracked"): float64(len(items)),
		series("curator_upgrade_candidates", "state", "due"):     float64(len(due)),
	})
	a.debugf("Upgrades: %d tracked, %d due", len(items), len(due))
	for i, it := range due {
		if i >= a.Config.UpgradeMaxSearches {
			break
		}
		rec := ul.items[it.Key]
		rec.LastSearch, rec.Searches = now, rec.Searches+1
		fallback := !it.HasFile && now.Sub(later(it.Since, rec.FirstSeen)) >= a.Config.UpgradeFallback
		if err := a.upgradeOne(apps[it.App], it, fallback); errors.Is(err, errOutage) {
			rec.Failures++
		} else {
			rec.Failures = 0
		}
		ul.items[it.Key] = rec
	}
	ul.save()
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// upgradeOne searches for one item and grabs what the app approves, or the fallback. The error is that of a failed
// search, or of the last grab when none worked; already logged.
func (a *App) upgradeOne(app *Arr, it upgradeItem, fallback bool) error {
	metrics.Inc("curator_upgrade_searches_total", "app", strings.ToLower(it.App))
	rs, err := app.Releases(it.Query)
	if err != nil {
		log.Printf("Upgrades (%s): searching %s: %v", it.App, it.Name, err)
		return err
	}
	var picks []arrRelease
	for _, r := range rs {
		if r.Approved {
			picks = append(picks, r)
		}
	}
	picks = a.starvedLast(picks)
	reason := "upgrade"
	if !it.HasFile {
		reason = "new"
	}
	if len(picks) == 0 && fallback {
		picks, reason = fallbackReleases(rs, it.Fallback), "fallback"
	}
	if len(picks) == 0 {
		a.debugf("Upgrades (%s): %s (%s): nothing better among %d releases", it.App, it.Name, it.state(), len(rs))
		return nil
	}
	pick := picks[0]
	if !a.Config.DryRun {
		if pick, err = app.grabFirst(picks, fmt.Sprintf("Upgrades (%s): %s", it.App, it.Name)); err != nil {
			return err
		}
	}
	if pick.Relaxed != "" {
		log.Printf("Upgrades (%s): nothing acceptable for %s after %s; falling back to a release %s", it.App, it.Name,
			a.Config.UpgradeFallback, pick.Relaxed)
	}
	if a.Config.DryRun {
		log.Printf("[dry run] Upgrades (%s): would grab %s for %s (%s, score %d)", it.App, pick.Title, it.Name, it.state(), pick.CustomFormatScore)
		return nil
	}
	log.Printf("Upgrades (%s): grabbed %s for %s (%s -> score %d, %s, %d MB, %s)", it.App, pick.Title, it.Name, it.state(),
		pick.CustomFormatScore, pick.Quality.Quality.Name, pick.Size>>20, pick.Indexer)
	metrics.Inc("curator_actions_total", "action", "upgrade_grabbed", "reason", reason)
	return nil
}

type sonarrCalendarEpisode struct {
	ID            int    `json:"id"`
	SeasonNumber  int    `json:"seasonNumber"`
	EpisodeNumber int    `json:"episodeNumber"`
	AirDateUtc    string `json:"airDateUtc"`
	Monitored     bool   `json:"monitored"`
	HasFile       bool   `json:"hasFile"`
	EpisodeFileID int    `json:"episodeFileId"` // 0: no file; the episodes of a double episode share one
	Series        struct {
		Title            string `json:"title"`
		Year             int    `json:"year"`
		QualityProfileID int    `json:"qualityProfileId"`
		Monitored        bool   `json:"monitored"`
	} `json:"series"`
	EpisodeFile *struct {
		Path                string `json:"path"`
		CustomFormatScore   int    `json:"customFormatScore"`
		QualityCutoffNotMet bool   `json:"qualityCutoffNotMet"`
	} `json:"episodeFile"`
}

// sonarrUpgradeItems: monitored episodes aired within the window that are missing or below cutoff, older missing
// ones, and with UPGRADE_LATE_INTERVAL older ones below cutoff.
func (a *App) sonarrUpgradeItems(now time.Time) ([]upgradeItem, error) {
	unmonitored := a.unmonitored.all() // before the lists: Sonarr may monitor these again by mistake
	profiles, err := a.Sonarr.qualityProfiles()
	if err != nil {
		return nil, err
	}
	start := now.Add(-a.Config.UpgradeWindow)
	if a.Config.UpgradeLateInterval > 0 {
		// every aired episode: Sonarr's "Cutoff Unmet" list ignores format scores, which is what 4K wins on
		start = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	q := url.Values{"start": {start.UTC().Format(time.RFC3339)}, "end": {now.UTC().Format(time.RFC3339)},
		"unmonitored": {"false"}, "includeSeries": {"true"}, "includeEpisodeFile": {"true"}}
	var eps []sonarrCalendarEpisode
	if err := a.Sonarr.do("GET", "/api/v3/calendar?"+q.Encode(), nil, &eps); err != nil {
		return nil, err
	}
	var missing struct {
		Records []sonarrCalendarEpisode `json:"records"`
	}
	if err := a.Sonarr.do("GET", "/api/v3/wanted/missing?pageSize=200&monitored=true&includeSeries=true&sortKey=airDateUtc&sortDirection=descending", nil, &missing); err != nil {
		return nil, err
	}
	watched := watchedEpisodes{} // the grace queue, plus anything any Jellyfin user marked played (WatchState mirrors Plex)
	for _, p := range a.Queue.Items() {
		if p.Kind != "movie" {
			watched.add(p.Series, p.Season, p.Episode)
		}
	}
	if a.Jellyfin != nil {
		if err := a.Jellyfin.addPlayedEpisodes(watched); err != nil {
			return nil, err // without it, a watched and deleted episode could be fetched again
		}
	}
	isWatched := func(e sonarrCalendarEpisode) bool {
		return watched.has(e.Series.Title, e.Series.Year, e.SeasonNumber, e.EpisodeNumber)
	}
	watchedFiles := map[int]bool{} // a viewing of a double episode is recorded under one of its numbers
	for _, e := range eps {
		if e.EpisodeFileID != 0 && isWatched(e) {
			watchedFiles[e.EpisodeFileID] = true
		}
	}
	seen := map[int]bool{}
	var items []upgradeItem
	for i, e := range append(eps, missing.Records...) {
		aired, err := time.Parse(time.RFC3339, e.AirDateUtc)
		if seen[e.ID] || err != nil || aired.After(now) || !e.Monitored {
			continue
		}
		late := now.Sub(aired) > a.Config.UpgradeWindow
		if late && !e.HasFile && i < len(eps) {
			continue // older missing ones come from the wanted list, which is limited
		}
		seen[e.ID] = true
		it := upgradeItem{Key: fmt.Sprintf("sonarr:%d", e.ID), App: "Sonarr", Query: fmt.Sprintf("episodeId=%d", e.ID),
			Name: fmt.Sprintf("%s S%02dE%02d", e.Series.Title, e.SeasonNumber, e.EpisodeNumber), Since: aired,
			Fallback: profiles[e.Series.QualityProfileID].Fallback}
		if e.HasFile && e.EpisodeFile != nil {
			if _, ok := a.inArchive(e.EpisodeFile.Path); ok {
				continue
			}
			if !e.EpisodeFile.QualityCutoffNotMet && e.EpisodeFile.CustomFormatScore >= profiles[e.Series.QualityProfileID].Cutoff {
				continue
			}
			if late && a.Config.UpgradeLateInterval <= 0 {
				continue // old files are upgraded by the app's RSS sync only
			}
			it.Late = late
			it.HasFile, it.Score, it.File = true, e.EpisodeFile.CustomFormatScore, filepath.Base(e.EpisodeFile.Path)
		} else if e.HasFile {
			continue
		}
		_, justUnmonitored := unmonitored[e.ID]
		it.Watched = isWatched(e) || watchedFiles[e.EpisodeFileID] || justUnmonitored
		items = append(items, it)
	}
	return items, nil
}

type radarrUpgradeMovie struct {
	radarrMovie
	Monitored        bool   `json:"monitored"`
	IsAvailable      bool   `json:"isAvailable"`
	Added            string `json:"added"`
	DigitalRelease   string `json:"digitalRelease"`
	PhysicalRelease  string `json:"physicalRelease"`
	QualityProfileID int    `json:"qualityProfileId"`
}

type radarrMovieFile struct {
	Path                string `json:"path"`
	CustomFormatScore   int    `json:"customFormatScore"`
	QualityCutoffNotMet bool   `json:"qualityCutoffNotMet"`
}

// radarrUpgradeItems: monitored, available movies that are missing, or that became available (or were added)
// within the window (with UPGRADE_LATE_INTERVAL: at any time) and are below cutoff.
func (a *App) radarrUpgradeItems(now time.Time) ([]upgradeItem, error) {
	profiles, err := a.Radarr.qualityProfiles()
	if err != nil {
		return nil, err
	}
	var movies []radarrUpgradeMovie
	if err := a.Radarr.do("GET", "/api/v3/movie", nil, &movies); err != nil {
		return nil, err
	}
	var played markedMovies
	playedKnown := true
	if a.Jellyfin != nil {
		if played, err = a.Jellyfin.PlayedMovies(); err != nil {
			log.Printf("Upgrades (Radarr): %v", err) // without it, watched movies in the window may be upgraded too
			playedKnown = false
		}
	}
	known := make([]radarrMovie, len(movies))
	for i, m := range movies {
		known[i] = m.radarrMovie
	}
	watched, unclear := played.inRadarr(known)
	for _, p := range a.Queue.Items() { // watched and waiting to be deleted: matched as the cleanup does
		if p.Kind != "movie" {
			continue
		}
		if m := findRadarrMovie(known, p); m != nil {
			watched[m.ID] = true
		}
	}
	var items []upgradeItem
	for _, m := range movies {
		if !m.Monitored || !m.IsAvailable {
			continue
		}
		since := time.Time{}
		for _, s := range []string{m.Added, m.DigitalRelease, m.PhysicalRelease} {
			if t, err := time.Parse(time.RFC3339, s); err == nil && !t.After(now) {
				since = later(since, t)
			}
		}
		if since.IsZero() {
			continue
		}
		it := upgradeItem{Key: fmt.Sprintf("radarr:%d", m.ID), App: "Radarr", Query: fmt.Sprintf("movieId=%d", m.ID),
			Name: fmt.Sprintf("%s (%d)", m.Title, m.Year), Since: since, Watched: watched[m.ID],
			Fallback: profiles[m.QualityProfileID].Fallback}
		if m.HasFile {
			it.Late = now.Sub(since) > a.Config.UpgradeWindow
			if it.Late && a.Config.UpgradeLateInterval <= 0 {
				continue
			}
			_, maybe := unclear[m.ID]
			it.Watched = it.Watched || maybe || it.Late && !playedKnown // may be watched: wait for the next run
			var files []radarrMovieFile
			if err := a.Radarr.do("GET", fmt.Sprintf("/api/v3/moviefile?movieId=%d", m.ID), nil, &files); err != nil {
				log.Printf("Upgrades (Radarr): %v", err)
				it.Unknown = true
				items = append(items, it)
				continue
			}
			if len(files) == 0 {
				continue
			}
			f := files[0]
			if _, ok := a.inArchive(f.Path); ok {
				continue
			}
			if !f.QualityCutoffNotMet && f.CustomFormatScore >= profiles[m.QualityProfileID].Cutoff {
				continue
			}
			it.HasFile, it.Score, it.File = true, f.CustomFormatScore, filepath.Base(f.Path)
		}
		items = append(items, it)
	}
	return items, nil
}

// watchedEpisodes holds the years in the names of the watched shows (0: none), by watchedKeys.
type watchedEpisodes map[string][]int

// watchedKeys returns an episode's key for each spelling of its show. Two shows are the same (sameShow) if they share
// one of these keys.
func watchedKeys(series string, season, episode int) [2]string {
	name, _ := splitYear(series)
	keys := showSpellings(name)
	for i, spelling := range keys {
		keys[i] = fmt.Sprintf("%d|%s|%d|%d", i, spelling, season, episode)
	}
	return keys
}

func (w watchedEpisodes) add(series string, season, episode int) {
	_, year := splitYear(series)
	for _, k := range watchedKeys(series, season, episode) {
		w[k] = append(w[k], year)
	}
}

// has reports whether the episode of a Sonarr show was, or may have been, watched: only two different years tell
// shows with the same name apart.
func (w watchedEpisodes) has(title string, year, season, episode int) bool {
	if _, y := splitYear(title); y != 0 {
		year = y
	}
	for _, k := range watchedKeys(title, season, episode) {
		if slices.ContainsFunc(w[k], func(y int) bool { return y == 0 || year == 0 || y == year }) {
			return true
		}
	}
	return false
}

// addPlayedEpisodes adds the episodes any Jellyfin user has played. A loose file is an Episode without a series, a Movie
// or a Video: it counts when its title names the episode. Extras don't count (jellyfinItem).
func (j *Jellyfin) addPlayedEpisodes(watched watchedEpisodes) error {
	users, err := j.users()
	if err != nil {
		return err
	}
	for _, u := range users {
		var items struct {
			Items []struct {
				Type        string `json:"Type"`
				ExtraType   string `json:"ExtraType"`
				Name        string `json:"Name"`
				SeriesName  string `json:"SeriesName"`
				ParentIndex int    `json:"ParentIndexNumber"`
				Index       int    `json:"IndexNumber"`
				IndexEnd    int    `json:"IndexNumberEnd"` // last episode of a double episode, else 0
			} `json:"Items"`
		}
		q := url.Values{"Recursive": {"true"}, "IncludeItemTypes": {"Episode,Movie,Video"}, "IsPlayed": {"true"}}
		if err := j.get("/Users/"+u.ID+"/Items?"+q.Encode(), &items); err != nil {
			return err
		}
		for _, it := range items.Items {
			if it.ExtraType != "" {
				continue
			}
			if it.SeriesName == "" {
				e := jellyfinItem(it.Type, it.Name)
				if e.Type != "episode" {
					continue
				}
				it.SeriesName, it.ParentIndex, it.Index = e.Series, e.Season, e.Episode
				_, _, _, it.IndexEnd, _ = parseRelease(it.Name)
			}
			for e := it.Index; e <= max(it.Index, it.IndexEnd); e++ {
				watched.add(it.SeriesName, it.ParentIndex, e)
			}
		}
	}
	return nil
}

// PlayedMovies returns the movies any Jellyfin user has played.
func (j *Jellyfin) PlayedMovies() (markedMovies, error) {
	users, err := j.users()
	if err != nil {
		return markedMovies{}, err
	}
	played := markedMovies{tmdb: map[int]bool{}}
	for _, u := range users {
		if err := j.addMarkedMovies(&played, u.ID, "IsPlayed", "true"); err != nil {
			return markedMovies{}, err
		}
	}
	return played, nil
}

// playingFiles returns the base names (lower case) of the files Jellyfin and Plex are playing right now. With an error
// a configured server didn't answer: a file that isn't in the result may be playing too.
func (a *App) playingFiles() (map[string]bool, error) {
	files := map[string]bool{}
	var errs []error
	if a.Jellyfin != nil {
		var sessions []struct {
			NowPlaying *struct {
				Path string `json:"Path"`
			} `json:"NowPlayingItem"`
		}
		if err := a.Jellyfin.get("/Sessions?activeWithinSeconds=300", &sessions); err != nil {
			errs = append(errs, err)
		}
		for _, s := range sessions {
			if s.NowPlaying != nil && s.NowPlaying.Path != "" {
				files[strings.ToLower(filepath.Base(s.NowPlaying.Path))] = true
			}
		}
	}
	if a.Plex != nil {
		var sessions struct {
			MediaContainer struct {
				Metadata []struct {
					Media []struct {
						Part []struct {
							File string `json:"file"`
						} `json:"Part"`
					} `json:"Media"`
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		if err := a.Plex.get("/status/sessions", &sessions); err != nil {
			errs = append(errs, err)
		}
		for _, m := range sessions.MediaContainer.Metadata {
			for _, md := range m.Media {
				for _, p := range md.Part {
					files[strings.ToLower(filepath.Base(p.File))] = true
				}
			}
		}
	}
	return files, errors.Join(errs...)
}
