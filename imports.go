package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Import checks: what actually arrived, measured on the file instead of the release name.
//   - every file imported within UPGRADE_WINDOW is measured (MB per minute of runtime) and exported as a metric;
//   - a file whose picture is smaller than its quality claims (a "1080p" release that is 720p) is mislabeled: its
//     grab is marked failed in the app, which blocklists the release and searches again (the file stays until the
//     replacement arrives). Once per file, and never for one in the archive, which the replacement would delete;
//   - each release group's measured MB/min is kept (last 20 files). The upgrade search passes over approved releases
//     of groups that reliably deliver less than IMPORT_MIN_MB_PER_MIN when the app approved something else too, which
//     catches re-encoders the format lists don't know yet.

type importFile struct {
	Key        string // "sonarr:<file id>", "radarr:<file id>"
	App        string
	Name       string
	Path       string
	Group      string
	Size       int64
	Added      time.Time
	Resolution int // the quality's claimed vertical resolution
	MediaInfo  struct {
		RunTime    string `json:"runTime"`
		Resolution string `json:"resolution"` // "1920x1080"
	}
	HistoryQuery string // Sonarr "history?episodeId=1&pageSize=50" (paged), Radarr "history/movie?movieId=2" (a list)
	DownloadID   string // Sonarr: the download this file was imported from, empty when imported by hand; Radarr: see radarrDownload
}

// minutes parses Sonarr/Radarr runtimes ("1:04:32", "44:10").
func minutes(rt string) float64 {
	parts := strings.Split(rt, ":")
	var total float64
	for _, p := range parts {
		v, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return 0
		}
		total = total*60 + v
	}
	if len(parts) == 3 || len(parts) == 2 {
		return total / 60 // seconds -> minutes
	}
	return 0
}

func (f importFile) mbPerMin() float64 {
	m := minutes(f.MediaInfo.RunTime)
	if m < 5 {
		return 0
	}
	return float64(f.Size) / (1 << 20) / m
}

// mislabeled: the picture is much smaller than the quality's resolution in both dimensions (wide and 4:3 crops
// keep one full dimension).
func (f importFile) mislabeled() bool {
	w, h, ok := strings.Cut(f.MediaInfo.Resolution, "x")
	width, err1 := strconv.Atoi(w)
	height, err2 := strconv.Atoi(h)
	if !ok || err1 != nil || err2 != nil || width == 0 || f.Resolution == 0 {
		return false
	}
	switch f.Resolution {
	case 1080:
		return width < 1600 && height < 900
	case 2160:
		return width < 3000 && height < 1600
	}
	return false
}

type groupStats struct {
	mu      sync.Mutex
	path    string
	Groups  map[string][]float64 `json:"groups"` // lower-case group -> MB/min of its last files
	Files   map[string]int64     `json:"files"`  // measured files (unix time first seen), so each counts once
	Flagged map[string]int64     `json:"flagged"`
}

func loadGroupStats(path string) *groupStats {
	g := &groupStats{path: path, Groups: map[string][]float64{}, Files: map[string]int64{}, Flagged: map[string]int64{}}
	readState("Imports", path, g)
	for _, m := range []*map[string]int64{&g.Files, &g.Flagged} {
		if *m == nil {
			*m = map[string]int64{}
		}
	}
	if g.Groups == nil {
		g.Groups = map[string][]float64{}
	}
	return g
}

func (g *groupStats) saveLocked() { writeState("Imports", g.path, g) }

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if len(s) == 0 {
		return 0
	}
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

// starved reports a group whose measured files (at least 3) are mostly under min MB/min.
func (g *groupStats) starved(group string, min float64) bool {
	if g == nil || group == "" || min <= 0 {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	v := g.Groups[strings.ToLower(group)]
	return len(v) >= 3 && median(v) < min
}

// starvedLast moves the releases of starved groups behind the others; both keep their order.
func (a *App) starvedLast(rs []arrRelease) []arrRelease {
	g := a.groupStats()
	var good, starved []arrRelease
	for _, r := range rs {
		if g.starved(r.ReleaseGroup, a.Config.ImportMinMBPerMin) {
			starved = append(starved, r)
		} else {
			good = append(good, r)
		}
	}
	if len(good) > 0 {
		for _, r := range starved {
			a.debugf("Imports: %s comes after the releases of other groups: %s's files measured under %.0f MB/min", r.Title,
				r.ReleaseGroup, a.Config.ImportMinMBPerMin)
		}
	}
	return append(good, starved...)
}

func (a *App) groupStats() *groupStats {
	a.groupsOnce.Do(func() { a.groups = loadGroupStats(a.Config.GroupStatsFile) })
	return a.groups
}

// CheckImports measures recent imports, flags mislabeled ones and updates the group statistics.
func (a *App) CheckImports() {
	now := a.now()
	var files []importFile
	type source struct {
		name string
		app  *Arr
		get  func(time.Time) ([]importFile, error)
	}
	var sources []source
	if a.Sonarr != nil {
		sources = append(sources, source{"Sonarr", a.Sonarr.arr(), a.sonarrImports})
	}
	if a.Radarr != nil {
		sources = append(sources, source{"Radarr", a.Radarr, a.radarrImports})
	}
	apps := map[string]*Arr{}
	for _, s := range sources {
		apps[s.name] = s.app
		fs, err := s.get(now)
		if err != nil {
			log.Printf("Imports (%s): %v", s.name, err)
			continue
		}
		files = append(files, fs...)
	}
	g := a.groupStats()
	g.mu.Lock()
	defer g.mu.Unlock()
	gauges := map[string]float64{}
	low := map[string]map[string]bool{"sonarr": {}, "radarr": {}} // app -> file keys: a double episode's file comes twice
	for _, f := range files {
		mbm := f.mbPerMin()
		app := strings.ToLower(f.App)
		if mbm > 0 {
			gauges[series("curator_recent_import_mb_per_minute", "app", app, "item", f.Name, "group", f.Group)] = mbm
			if a.Config.ImportMinMBPerMin > 0 && mbm < a.Config.ImportMinMBPerMin {
				low[app][f.Key] = true
			}
			if _, done := g.Files[f.Key]; !done && f.Group != "" {
				k := strings.ToLower(f.Group)
				g.Groups[k] = append(g.Groups[k], mbm)
				if n := len(g.Groups[k]); n > 20 {
					g.Groups[k] = g.Groups[k][n-20:]
				}
			}
		}
		if _, done := g.Files[f.Key]; !done {
			g.Files[f.Key] = now.Unix()
		}
		if _, done := g.Flagged[f.Key]; f.mislabeled() && !done && f.HistoryQuery != "" {
			if a.flagMislabeled(apps[f.App], f) {
				g.Flagged[f.Key] = now.Unix()
			}
		}
	}
	for k, v := range low {
		gauges[series("curator_recent_imports_below_floor", "app", k)] = float64(len(v))
	}
	for grp, v := range g.Groups {
		if len(v) >= 3 {
			gauges[series("curator_group_mb_per_minute", "group", grp)] = median(v)
		}
	}
	metrics.SetGroup("imports", gauges)
	for _, m := range []map[string]int64{g.Files, g.Flagged} {
		for k, t := range m {
			if now.Sub(time.Unix(t, 0)) > 90*24*time.Hour {
				delete(m, k)
			}
		}
	}
	g.saveLocked()
}

// arrEvent is one entry of an app's history.
type arrEvent struct {
	ID          int    `json:"id"`
	EventType   string `json:"eventType"`
	Date        string `json:"date"`
	DownloadID  string `json:"downloadId"`
	SourceTitle string `json:"sourceTitle"`
	Data        struct {
		FileID         string `json:"fileId"`         // imports
		DownloadClient string `json:"downloadClient"` // imports: empty when imported by hand
	} `json:"data"`
}

// history reads "history?episodeId=1&pageSize=50" (Sonarr, paged) or "history/movie?movieId=2" (Radarr, a list).
func (s *Arr) history(query string) ([]arrEvent, error) {
	var raw json.RawMessage
	if err := s.do("GET", "/api/v3/"+query, nil, &raw); err != nil {
		return nil, err
	}
	var hist []arrEvent
	if err := json.Unmarshal(raw, &hist); err == nil {
		return hist, nil
	}
	var page struct {
		Records []arrEvent `json:"records"`
	}
	err := json.Unmarshal(raw, &page)
	return page.Records, err
}

// markFailed marks a grab in the history as failed: the app blocklists its release and searches again.
func (s *Arr) markFailed(id int) error {
	return s.do("POST", fmt.Sprintf("/api/v3/history/failed/%d", id), nil, nil)
}

// radarrDownload returns the download the file was imported from. A file found on disk has no import on record; for one
// imported by hand Radarr may record a grab still downloading as its download, but no download client. Both return "".
func radarrDownload(hist []arrEvent, f importFile) string {
	for _, h := range hist {
		if h.EventType == "downloadFolderImported" && "radarr:"+h.Data.FileID == f.Key && h.Data.DownloadClient != "" {
			return h.DownloadID
		}
	}
	return ""
}

// flagMislabeled marks the grab of the file's own download as failed: the app blocklists that release and searches
// again. A newer grab may be a better copy still downloading; a file without a download has no grab to mark.
func (a *App) flagMislabeled(app *Arr, f importFile) bool {
	if _, ok := a.inArchive(f.Path); ok {
		log.Printf("Imports (%s): %s is mislabeled (%s for %dp) but in the archive, left alone", f.App, f.Name, f.MediaInfo.Resolution, f.Resolution)
		return true
	}
	hist, err := app.history(f.HistoryQuery)
	if err != nil {
		log.Printf("Imports (%s): history of %s: %v", f.App, f.Name, err)
		return false
	}
	if f.App == "Radarr" {
		f.DownloadID = radarrDownload(hist, f)
	}
	grab, failed := fileGrab(slices.DeleteFunc(hist, func(h arrEvent) bool {
		return h.DownloadID == "" || h.DownloadID != f.DownloadID
	}))
	if failed { // by hand, or with another episode of the same season pack
		log.Printf("Imports (%s): %s is mislabeled (%s for %dp), its download is already marked failed", f.App, f.Name, f.MediaInfo.Resolution, f.Resolution)
		return true
	}
	if grab.ID == 0 {
		log.Printf("Imports (%s): %s is mislabeled (%s for %dp) but has no grab to mark failed", f.App, f.Name, f.MediaInfo.Resolution, f.Resolution)
		return true
	}
	if a.Config.DryRun {
		log.Printf("[dry run] Imports (%s): would mark %s failed (picture %s, released as %dp)", f.App, f.Name, f.MediaInfo.Resolution, f.Resolution)
		return false // not recorded: acted on once dry run is off
	}
	if err := app.markFailed(grab.ID); err != nil {
		log.Printf("Imports (%s): marking %s failed: %v", f.App, f.Name, err)
		return false
	}
	log.Printf("Imports (%s): %s is mislabeled (picture %s, released as %dp); marked failed: blocklisted, searching again",
		f.App, f.Name, f.MediaInfo.Resolution, f.Resolution)
	metrics.Inc("curator_actions_total", "action", "import_mislabeled", "reason", strings.ToLower(f.App))
	return true
}

type arrFileResource struct {
	ID           int    `json:"id"`
	Path         string `json:"path"`
	Size         int64  `json:"size"`
	DateAdded    string `json:"dateAdded"`
	ReleaseGroup string `json:"releaseGroup"`
	Quality      struct {
		Quality struct {
			Resolution int `json:"resolution"`
		} `json:"quality"`
	} `json:"quality"`
	MediaInfo struct {
		RunTime    string `json:"runTime"`
		Resolution string `json:"resolution"`
	} `json:"mediaInfo"`
}

func (r arrFileResource) importFile(key, app, name, history string) (importFile, bool) {
	added, err := time.Parse(time.RFC3339, r.DateAdded)
	if err != nil {
		return importFile{}, false
	}
	f := importFile{Key: key, App: app, Name: name, Path: r.Path, Group: r.ReleaseGroup, Size: r.Size, Added: added,
		Resolution: r.Quality.Quality.Resolution, HistoryQuery: history}
	f.MediaInfo.RunTime, f.MediaInfo.Resolution = r.MediaInfo.RunTime, r.MediaInfo.Resolution
	return f, true
}

// sonarrImports reads the import history, not the calendar: that one selects by air date and misses late upgrades and
// old seasons. Files come per series: a replaced or deleted one is absent there, while asking for its ID is an error.
func (a *App) sonarrImports(now time.Time) ([]importFile, error) {
	q := url.Values{"date": {now.Add(-a.Config.UpgradeWindow).UTC().Format(time.RFC3339)}, "eventType": {"downloadFolderImported"},
		"includeSeries": {"true"}, "includeEpisode": {"true"}}
	var events []struct {
		EpisodeID  int                    `json:"episodeId"`
		DownloadID string                 `json:"downloadId"`
		SeriesID   int                    `json:"seriesId"`
		Series     struct{ Title string } `json:"series"`
		Episode    struct {
			SeasonNumber  int `json:"seasonNumber"`
			EpisodeNumber int `json:"episodeNumber"`
		} `json:"episode"`
		Data struct {
			FileID string `json:"fileId"`
		} `json:"data"`
	}
	if err := a.Sonarr.do("GET", "/api/v3/history/since?"+q.Encode(), nil, &events); err != nil {
		return nil, err
	}
	files := map[string]arrFileResource{} // by file ID
	read := map[int]bool{}                // series
	var out []importFile
	for _, e := range events {
		if !read[e.SeriesID] {
			read[e.SeriesID] = true
			var fs []arrFileResource
			if err := a.Sonarr.do("GET", fmt.Sprintf("/api/v3/episodefile?seriesId=%d", e.SeriesID), nil, &fs); err != nil {
				return nil, err
			}
			for _, f := range fs {
				files[strconv.Itoa(f.ID)] = f
			}
		}
		file, ok := files[e.Data.FileID]
		if !ok {
			continue
		}
		name := fmt.Sprintf("%s S%02dE%02d", e.Series.Title, e.Episode.SeasonNumber, e.Episode.EpisodeNumber)
		if f, ok := file.importFile("sonarr:"+e.Data.FileID, "Sonarr", name,
			fmt.Sprintf("history?episodeId=%d&pageSize=50", e.EpisodeID)); ok && now.Sub(f.Added) <= a.Config.UpgradeWindow {
			f.DownloadID = e.DownloadID
			out = append(out, f)
		}
	}
	return out, nil
}

func (a *App) radarrImports(now time.Time) ([]importFile, error) {
	var movies []struct {
		ID        int              `json:"id"`
		Title     string           `json:"title"`
		Year      int              `json:"year"`
		MovieFile *arrFileResource `json:"movieFile"`
	}
	if err := a.Radarr.do("GET", "/api/v3/movie", nil, &movies); err != nil {
		return nil, err
	}
	var out []importFile
	for _, m := range movies {
		if m.MovieFile == nil {
			continue
		}
		if f, ok := m.MovieFile.importFile(fmt.Sprintf("radarr:%d", m.MovieFile.ID), "Radarr", fmt.Sprintf("%s (%d)", m.Title, m.Year),
			fmt.Sprintf("history/movie?movieId=%d", m.ID)); ok && now.Sub(f.Added) <= a.Config.UpgradeWindow {
			out = append(out, f)
		}
	}
	return out, nil
}
