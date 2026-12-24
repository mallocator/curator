package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMinutesAndBitrate(t *testing.T) {
	for rt, want := range map[string]float64{"1:04:32": 64.53, "22:17": 22.28, "": 0, "x": 0} {
		if got := minutes(rt); math.Abs(got-want) > 0.01 {
			t.Errorf("minutes(%q) = %.2f, want %.2f", rt, got, want)
		}
	}
	f := importFile{Size: 560 << 20}
	f.MediaInfo.RunTime = "1:04:32"
	if got := f.mbPerMin(); math.Abs(got-8.68) > 0.01 { // Dark Matter S02E08, MeGusta
		t.Errorf("mbPerMin = %.2f", got)
	}
}

func TestMislabeled(t *testing.T) {
	for _, c := range []struct {
		res  string
		q    int
		want bool
	}{
		{"1280x720", 1080, true},
		{"1920x800", 1080, false},  // 2.40:1 film
		{"1440x1080", 1080, false}, // 4:3
		{"1920x1080", 1080, false},
		{"1920x1080", 2160, true},
		{"3840x1600", 2160, false},
		{"", 1080, false},
	} {
		f := importFile{Resolution: c.q}
		f.MediaInfo.Resolution = c.res
		if got := f.mislabeled(); got != c.want {
			t.Errorf("%s as %dp: mislabeled %v, want %v", c.res, c.q, got, c.want)
		}
	}
}

// importEvent is an import of "Show" (series 5, season 1) in Sonarr's history; one by hand has no download client.
func importEvent(episode, fileID int, download, client string) map[string]any {
	return map[string]any{"id": 1000 + fileID, "episodeId": episode, "downloadId": download, "date": "2026-10-16T13:00:00Z", "seriesId": 5, "eventType": "downloadFolderImported",
		"series": map[string]any{"title": "Show"}, "episode": map[string]any{"seasonNumber": 1, "episodeNumber": episode},
		"data": map[string]any{"fileId": strconv.Itoa(fileID), "downloadClient": client}}
}

// Episodes that aired months ago are checked when their file was imported within the window.
func TestCheckImportsOfOlderEpisodes(t *testing.T) {
	now := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
	file := func(id int, group, res string, age time.Duration) map[string]any {
		return map[string]any{"id": id, "size": 1200 << 20, "dateAdded": now.Add(-age).Format(time.RFC3339), "releaseGroup": group,
			"quality":   map[string]any{"quality": map[string]any{"resolution": 1080}},
			"mediaInfo": map[string]any{"runTime": "1:00:00", "resolution": res}}
	}
	const day = 24 * time.Hour
	sonarrDown := true
	var failed []string
	grabbed := func(id int, date, download string) map[string]any {
		return map[string]any{"id": id, "eventType": "grabbed", "date": date, "downloadId": download}
	}
	history := map[string][]any{ // by episode
		// pack A was imported, a better copy of episode 1 is still downloading
		"1": {grabbed(7, "2026-10-15T10:00:00Z", "A"), importEvent(1, 201, "A", "qBittorrent"), grabbed(8, "2026-12-22T19:00:00Z", "B")},
		"4": {grabbed(14, "2026-10-15T10:00:00Z", "A"), importEvent(4, 205, "A", "qBittorrent")},
		"5": {grabbed(15, "2026-10-15T10:00:00Z", "C"), importEvent(5, 206, "", "")},
		// imported by hand while F is still downloading: Sonarr records F as its download
		"6": {grabbed(16, "2026-10-15T10:00:00Z", "F"), importEvent(6, 207, "F", "")},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var answer any
		switch call := r.Method + " " + r.URL.Path; {
		case strings.HasPrefix(r.URL.Path, "/sonarr/") && sonarrDown:
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		case call == "GET /sonarr/api/v3/calendar": // selects by air date: none of these
			answer = []any{}
		case call == "GET /sonarr/api/v3/history/since":
			if q := r.URL.Query(); q.Get("date") != "2026-12-08T20:00:00Z" || q.Get("eventType") != "downloadFolderImported" {
				t.Errorf("history/since query %s", r.URL.RawQuery)
			}
			// 200 was replaced by 201: Sonarr no longer has that file
			answer = []any{importEvent(1, 200, "OLD", "qBittorrent"), importEvent(1, 201, "A", "qBittorrent"),
				importEvent(2, 202, "D", "qBittorrent"), importEvent(3, 203, "E", "qBittorrent"),
				importEvent(4, 205, "A", "qBittorrent"), importEvent(5, 206, "", ""), importEvent(6, 207, "F", "")}
		case call == "GET /sonarr/api/v3/episodefile" && r.URL.Query().Get("seriesId") == "5":
			answer = []any{file(201, "OldFake", "1280x720", day), file(202, "OldGood", "1920x1080", day),
				file(203, "TooOld", "1280x720", 15*day), file(204, "TooOld", "1280x720", 90*day),
				file(205, "OldFake", "1280x720", day), file(206, "ByHand", "1280x720", day),
				file(207, "ByHand", "1280x720", day)}
		case call == "GET /sonarr/api/v3/history":
			answer = map[string]any{"records": history[r.URL.Query().Get("episodeId")]}
		case strings.HasPrefix(call, "POST /sonarr/api/v3/history/failed/"):
			failed = append(failed, strings.TrimPrefix(r.URL.Path, "/sonarr/api/v3/history/failed/"))
			for _, episode := range []string{"1", "4"} { // Sonarr fails the whole download
				history[episode] = append(history[episode], map[string]any{"id": 20, "eventType": "downloadFailed", "date": "2026-12-22T20:00:00Z", "downloadId": "A"})
			}
			return
		case call == "GET /radarr/api/v3/movie":
			answer = []any{map[string]any{"id": 1, "title": "Film", "year": 1999, "movieFile": file(301, "MovieGroup", "1920x1080", day)}}
		default:
			t.Errorf("unexpected %s?%s", call, r.URL.RawQuery)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer srv.Close()
	a := newImportsApp(t, now)
	a.Sonarr, a.Radarr = NewSonarr(srv.URL+"/sonarr", "k"), NewArr(srv.URL+"/radarr", "k")

	groups := func() string {
		return strings.Join(slices.Sorted(maps.Keys(a.groupStats().Groups)), ",")
	}
	a.CheckImports()
	if got := groups(); got != "moviegroup" {
		t.Errorf("Sonarr down: measured groups %q, want only the movie's", got)
	}
	sonarrDown = false
	a.CheckImports()
	a.CheckImports()
	if got := groups(); got != "byhand,moviegroup,oldfake,oldgood" {
		t.Errorf("measured groups %q, want the movie and the episodes imported yesterday", got)
	}
	if got := strings.Join(failed, ","); got != "7" {
		t.Errorf("failed grabs %q, want only the imported pack's grab (7), once", got)
	}
	var out strings.Builder
	metrics.Write(&out)
	if want := `curator_recent_import_mb_per_minute{app="sonarr",item="Show S01E01",group="OldFake"} 20`; !strings.Contains(out.String(), want) {
		t.Errorf("metrics lack %s", want)
	}
}

// newSonarrImportsApp is an app at now with a two-week upgrade window, a 12 MB/min floor and Sonarr at url.
func newSonarrImportsApp(t *testing.T, now time.Time, url string) *App {
	t.Helper()
	a := newTestApp(t)
	a.Now = func() time.Time { return now }
	a.Config.UpgradeWindow, a.Config.ImportMinMBPerMin = 14*24*time.Hour, 12
	a.Config.GroupStatsFile = filepath.Join(t.TempDir(), "groups.json")
	a.Sonarr = NewSonarr(url, "k")
	return a
}

// Sonarr's history has one import event per episode of a double episode's file: each episode has its measured series,
// the file counts once as below the floor.
func TestCheckImportsCountsDoubleEpisodeOnce(t *testing.T) {
	now := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
	file := func(id int) map[string]any {
		return map[string]any{"id": id, "size": 300 << 20, "dateAdded": now.Add(-time.Hour).Format(time.RFC3339), "releaseGroup": "Double",
			"mediaInfo": map[string]any{"runTime": "1:00:00", "resolution": "1920x1080"}}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"/api/v3/history/since": []any{importEvent(1, 100, "D", "qBittorrent"), importEvent(2, 100, "D", "qBittorrent"),
				importEvent(3, 101, "E", "qBittorrent")},
			"/api/v3/episodefile": []any{file(100), file(101)},
		}[r.URL.Path])
	}))
	defer srv.Close()
	a := newSonarrImportsApp(t, now, srv.URL)
	a.CheckImports()
	var out strings.Builder
	metrics.Write(&out)
	for _, want := range []string{
		`curator_recent_imports_below_floor{app="sonarr"} 2`,
		`curator_recent_import_mb_per_minute{app="sonarr",item="Show S01E01",group="Double"} 5`,
		`curator_recent_import_mb_per_minute{app="sonarr",item="Show S01E02",group="Double"} 5`,
	} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("metrics lack %s", want)
		}
	}
}

// A mislabeled movie's own grab is marked failed, never another one of the same movie.
func TestCheckImportsOfMislabeledMovies(t *testing.T) {
	now := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
	event := func(id int, eventType, date, download string) map[string]any {
		return map[string]any{"id": id, "eventType": eventType, "date": date, "downloadId": download}
	}
	imported := func(date, download, client, fileID string) map[string]any {
		e := event(2, "downloadFolderImported", date, download)
		e["data"] = map[string]any{"fileId": fileID, "downloadClient": client}
		return e
	}
	fake, better := event(1, "grabbed", "2026-12-20T10:00:00Z", "FAKE"), event(3, "grabbed", "2026-12-22T19:00:00Z", "BETTER")
	fakeImport := imported("2026-12-20T11:00:00Z", "FAKE", "qBittorrent", "301")
	for name, c := range map[string]struct {
		history []any
		want    string
	}{
		"a newer grab is still downloading": {[]any{better, fakeImport, fake}, "1"},
		"already marked failed":             {[]any{better, event(4, "downloadFailed", "2026-12-21T10:00:00Z", "FAKE"), fakeImport, fake}, ""},
		"imported by hand":                  {[]any{better, imported("2026-12-22T19:30:00Z", "", "", "301"), fake}, ""},
		// Radarr takes the only grab still downloading for the one behind a file imported by hand
		"imported by hand, Radarr guesses the download":  {[]any{imported("2026-12-22T19:30:00Z", "BETTER", "", "301"), better, fake}, ""},
		"found on disk: only the previous file's import": {[]any{imported("2026-12-20T11:00:00Z", "FAKE", "qBittorrent", "300"), fake}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var failed []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if id, ok := strings.CutPrefix(r.URL.Path, "/api/v3/history/failed/"); ok && r.Method == http.MethodPost {
					failed = append(failed, id)
					return
				}
				answer := map[string]any{
					"/api/v3/history/movie": c.history,
					"/api/v3/movie": []any{map[string]any{"id": 1, "title": "Film", "year": 1999, "movieFile": map[string]any{
						"id": 301, "dateAdded": now.Add(-time.Hour).Format(time.RFC3339),
						"quality":   map[string]any{"quality": map[string]any{"resolution": 1080}},
						"mediaInfo": map[string]any{"runTime": "1:30:00", "resolution": "1280x720"}}}},
				}[r.URL.Path]
				_ = json.NewEncoder(w).Encode(answer)
			}))
			defer srv.Close()
			a := newImportsApp(t, now)
			a.Radarr = NewArr(srv.URL, "k")
			a.CheckImports()
			a.CheckImports()
			if got := strings.Join(failed, ","); got != c.want {
				t.Errorf("failed grabs %q, want %q", got, c.want)
			}
		})
	}
}

func TestCheckImportsAndStarvedGroups(t *testing.T) {
	now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
	added := now.Add(-24 * time.Hour).Format(time.RFC3339)
	epFile := func(id int, group string, size int64, res string, q int) map[string]any {
		return map[string]any{"id": id, "path": "/downloads/x.mkv", "size": size, "dateAdded": added, "releaseGroup": group,
			"quality":   map[string]any{"quality": map[string]any{"resolution": q}},
			"mediaInfo": map[string]any{"runTime": "1:00:00", "resolution": res}}
	}
	var mu sync.Mutex
	var failed []string
	var events, episodeFiles []map[string]any
	for i := 1; i <= 4; i++ {
		events = append(events, importEvent(i, 100+i, fmt.Sprintf("D%d", i), "qBittorrent"))
	}
	for i := 1; i <= 3; i++ { // three starved files from one group
		episodeFiles = append(episodeFiles, epFile(100+i, "TinyRip", 400<<20, "1920x1080", 1080))
	}
	episodeFiles = append(episodeFiles, epFile(104, "Fake", 2000<<20, "1280x720", 1080)) // a "1080p" that is 720p
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/api/v3/history/since":
			json.NewEncoder(w).Encode(events)
		case r.URL.Path == "/api/v3/episodefile":
			json.NewEncoder(w).Encode(episodeFiles)
		case r.URL.Path == "/api/v3/history": // Sonarr: paged, all event types
			if r.URL.Query().Get("episodeId") != "4" {
				t.Errorf("history query %s", r.URL.RawQuery)
			}
			json.NewEncoder(w).Encode(map[string]any{"records": []map[string]any{
				{"id": 7, "eventType": "grabbed", "date": "2026-10-16T10:00:00Z", "downloadId": "OLD"},
				{"id": 9, "eventType": "grabbed", "date": "2026-10-16T12:00:00Z", "downloadId": "D4"},
				{"id": 11, "eventType": "downloadFolderImported", "date": "2026-10-16T13:00:00Z", "downloadId": "D4",
					"data": map[string]any{"downloadClient": "qBittorrent"}}}})
		case strings.HasPrefix(r.URL.Path, "/api/v3/history/failed/") && r.Method == http.MethodPost:
			failed = append(failed, strings.TrimPrefix(r.URL.Path, "/api/v3/history/failed/"))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := newSonarrImportsApp(t, now, srv.URL)
	a.CheckImports()
	a.CheckImports() // each file counts once, each mislabeled file is flagged once
	if strings.Join(failed, ",") != "9" {
		t.Errorf("failed grabs %v, want the grab (9) of the mislabeled file, once", failed)
	}
	g := a.groupStats()
	if n := len(g.Groups["tinyrip"]); n != 3 {
		t.Errorf("TinyRip samples %d, want 3", n)
	}
	if !g.starved("TinyRip", 12) || g.starved("Fake", 12) || g.starved("Unknown", 12) {
		t.Errorf("starved: TinyRip %v Fake %v", g.starved("TinyRip", 12), g.starved("Fake", 12))
	}
	// a restart keeps the statistics
	b := newTestApp(t)
	b.Config.GroupStatsFile = a.Config.GroupStatsFile
	if !b.groupStats().starved("tinyrip", 12) {
		t.Error("group statistics not persisted")
	}

	// the upgrade search passes over the starved group when the app approved something else, not otherwise
	pick := func(rs []arrRelease) []string {
		var grabbed []string
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				json.NewEncoder(w).Encode(rs)
				return
			}
			var body struct {
				GUID string `json:"guid"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			grabbed = append(grabbed, body.GUID)
		}))
		defer s.Close()
		a.upgradeOne(NewArr(s.URL, "k"), upgradeItem{App: "Sonarr", Name: "Show S01E05", Query: "episodeId=5"}, false)
		return grabbed
	}
	tiny := rel("tiny", 100, true, 1080)
	tiny.ReleaseGroup = "TinyRip"
	other := rel("other", 50, true, 1080)
	if got := pick([]arrRelease{tiny, other}); strings.Join(got, ",") != "other" {
		t.Errorf("grabbed %v, want other (TinyRip passed over)", got)
	}
	if got := pick([]arrRelease{tiny}); strings.Join(got, ",") != "tiny" {
		t.Errorf("grabbed %v, want tiny (the only approved release)", got)
	}
	mid, worst := tiny, tiny
	mid.GUID, worst.GUID = "mid", "worst"
	if got := pick([]arrRelease{tiny, mid, worst}); strings.Join(got, ",") != "tiny" {
		t.Errorf("grabbed %v, want tiny (the app's first, all are from TinyRip)", got)
	}
	last := rel("last", 40, true, 1080)
	if got := pick([]arrRelease{tiny, mid, other, worst, last}); strings.Join(got, ",") != "other" {
		t.Errorf("grabbed %v, want other (the first from another group)", got)
	}
}

// newImportsApp is a test app at the given time that checks the imports of the last two weeks.
func newImportsApp(t *testing.T, now time.Time) *App {
	t.Helper()
	a := newTestApp(t)
	a.Now = func() time.Time { return now }
	a.Config.UpgradeWindow = 14 * 24 * time.Hour
	a.Config.GroupStatsFile = filepath.Join(t.TempDir(), "groups.json")
	return a
}

// Radarr may report a file before its runtime: it counts for its group once the runtime is there, and only once.
func TestCheckImportsMeasuresLateRuntime(t *testing.T) {
	now := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
	runtime := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var movies []any
		for id := 1; id <= 3; id++ {
			movies = append(movies, map[string]any{"id": id, "title": "Film", "year": 1990 + id, "movieFile": map[string]any{
				"id": id, "size": 100 << 20, "releaseGroup": "TinyRip", "dateAdded": now.Add(-time.Hour).Format(time.RFC3339),
				"mediaInfo": map[string]any{"runTime": runtime}}})
		}
		_ = json.NewEncoder(w).Encode(movies)
	}))
	defer srv.Close()
	a := newImportsApp(t, now)
	a.Radarr = NewArr(srv.URL, "k")
	for i, check := range []struct {
		runtime string
		want    int
	}{{"", 0}, {"1:00:00", 3}, {"1:00:00", 3}} {
		runtime = check.runtime
		a.CheckImports()
		if n := len(a.groupStats().Groups["tinyrip"]); n != check.want {
			t.Errorf("check %d (runtime %q): %d files measured, want %d", i+1, check.runtime, n, check.want)
		}
	}
	if !a.groupStats().starved("TinyRip", 12) {
		t.Error("TinyRip is not passed over")
	}
}

// Marking a grab failed makes the app fetch a replacement, so a mislabeled file in the archive is only measured.
func TestCheckImportsLeavesArchiveAlone(t *testing.T) {
	now := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
	a := newImportsApp(t, now)
	var files, imports, movies []any
	for i, dir := range append(useArchive(a), "/downloads/ravi/X") {
		id := i + 1
		file := map[string]any{"id": id, "path": dir + "/file.mkv", "size": 900 << 20, "releaseGroup": "Fake",
			"dateAdded": now.Add(-time.Hour).Format(time.RFC3339),
			"quality":   map[string]any{"quality": map[string]any{"resolution": 1080}},
			"mediaInfo": map[string]any{"runTime": "1:30:00", "resolution": "1280x720"}}
		files = append(files, file)
		imports = append(imports, importEvent(id, id, strconv.Itoa(id), "qBittorrent"))
		movies = append(movies, map[string]any{"id": id, "title": "Film", "year": 1999, "movieFile": file})
	}
	var failed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			failed = append(failed, r.URL.Path)
			return
		}
		var history []any
		if id, _ := strconv.Atoi(r.URL.Query().Get("episodeId") + r.URL.Query().Get("movieId")); id > 0 {
			history = []any{importEvent(id, id, strconv.Itoa(id), "qBittorrent"),
				map[string]any{"id": id, "eventType": "grabbed", "date": "2026-10-15T10:00:00Z", "downloadId": strconv.Itoa(id)}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"/sonarr/api/v3/history":       history,
			"/radarr/api/v3/history/movie": history,
			"/sonarr/api/v3/history/since": imports,
			"/sonarr/api/v3/episodefile":   files,
			"/radarr/api/v3/movie":         movies,
		}[r.URL.Path])
	}))
	defer srv.Close()
	a.Sonarr, a.Radarr = NewSonarr(srv.URL+"/sonarr", "k"), NewArr(srv.URL+"/radarr", "k")
	a.CheckImports()
	slices.Sort(failed)
	if got := strings.Join(failed, " "); got != "/radarr/api/v3/history/failed/5 /sonarr/api/v3/history/failed/5" {
		t.Errorf("marked failed: %q, want only the files in the downloads (5)", got)
	}
	if n := len(a.groupStats().Groups["fake"]); n != 10 {
		t.Errorf("measured %d files, want all 10", n)
	}
}
