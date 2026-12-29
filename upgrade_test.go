package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func rel(title string, score int, approved bool, res int, rejections ...string) arrRelease {
	r := arrRelease{GUID: title, IndexerID: 1, Title: title, Size: int64(score+1000) << 20, Approved: approved,
		Rejections: rejections, CustomFormatScore: score}
	r.Quality.Quality.Resolution = res
	return r
}

func TestFallbackRelease(t *testing.T) {
	floor := "560.0 MB is smaller than minimum allowed 780.0 MB (for 65min)"
	cases := []struct {
		name string
		rs   []arrRelease
		want string
	}{
		{"best under the floor", []arrRelease{
			rel("MeGusta", -490, false, 1080, floor),
			rel("CAKES", 200, false, 1080, floor),
			rel("720p WEB-DL", 370, false, 720, "WEBDL-720p is not wanted in profile"),
			rel("blocklisted", 300, false, 1080, floor, "Release is blocklisted"),
		}, "CAKES"},
		{"720p when nothing 1080p", []arrRelease{
			rel("480p", 0, false, 480, "SDTV is not wanted in profile"),
			rel("720p small", 50, false, 720, "HDTV-720p is not wanted in profile", floor),
			rel("720p WEB-DL", 370, false, 720, "WEBDL-720p is not wanted in profile"),
			rel("other show", 500, false, 720, "Unknown Series"),
		}, "720p WEB-DL"},
		{"nothing usable", []arrRelease{
			rel("480p", 0, false, 480, "SDTV is not wanted in profile"),
			rel("AV1", 0, false, 1080, "Custom Formats AV1 have score -10000 below minimum"),
		}, ""},
	}
	for _, c := range cases {
		got := ""
		if rs := fallbackReleases(c.rs, 720); len(rs) > 0 {
			got = rs[0].Title
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// a 4K-only profile falls back to 1080p, not past it to 720p (Blue Planet III, 2026-11-12)
	uhd := []arrRelease{
		rel("720p WEB-DL", 270, false, 720, "WEBDL-720p is not wanted in profile"),
		rel("1080p MeGusta", -490, false, 1080, "HDTV-1080p is not wanted in profile"),
		rel("1080p WEB-DL", 270, false, 1080, "WEBDL-1080p is not wanted in profile"),
	}
	if got := fallbackReleases(uhd, 1080); len(got) != 2 || got[0].Title != "1080p WEB-DL" || got[0].Relaxed != "1080p" {
		t.Errorf("4K profile: got %v, want 1080p WEB-DL, then 1080p MeGusta", got)
	}
	if got := fallbackReleases(uhd, 0); len(got) != 0 {
		t.Errorf("no quality fallback: got %v", got)
	}
}

func TestProfileFallback(t *testing.T) {
	q := func(res int, allowed bool) map[string]any {
		return map[string]any{"quality": map[string]any{"resolution": res}, "allowed": allowed, "items": []any{}}
	}
	group := func(allowed bool, res ...int) map[string]any {
		var items []any
		for _, r := range res {
			items = append(items, q(r, allowed))
		}
		return map[string]any{"name": "group", "allowed": allowed, "items": items}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{
			{"id": 4, "cutoffFormatScore": 200, "items": []any{q(0, false), q(720, false), group(true, 1080, 1080)}},
			{"id": 5, "cutoffFormatScore": 0, "items": []any{q(1080, false), q(2160, true), q(2160, true)}},
			{"id": 7, "cutoffFormatScore": 350, "items": []any{q(720, false), group(true, 1080, 2160)}},
			{"id": 2, "cutoffFormatScore": 0, "items": []any{q(480, true), q(720, false)}},
		})
	}))
	defer srv.Close()
	ps, err := NewArr(srv.URL, "key").qualityProfiles()
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]arrProfile{4: {200, 720}, 5: {0, 1080}, 7: {350, 720}, 2: {0, 0}}
	for id, w := range want {
		if ps[id] != w {
			t.Errorf("profile %d: got %+v, want %+v", id, ps[id], w)
		}
	}
}

func TestSearchEvery(t *testing.T) {
	w := 14 * 24 * time.Hour
	for _, c := range []struct {
		age, want time.Duration
	}{{time.Hour, 30 * time.Minute}, {20 * time.Hour, time.Hour}, {5 * 24 * time.Hour, 6 * time.Hour}, {60 * 24 * time.Hour, 24 * time.Hour}} {
		if got := searchEvery(c.age, w); got != c.want {
			t.Errorf("age %s: every %s, want %s", c.age, got, c.want)
		}
	}
}

type fakeUpgradeArr struct {
	mu       sync.Mutex
	searched []string
	grabbed  []string
	queued   []map[string]any // grabs show up in the queue, as in Sonarr
}

func TestUpgradeSearch(t *testing.T) {
	now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	file := func(path string, score int) map[string]any {
		return map[string]any{"path": path, "customFormatScore": score, "qualityCutoffNotMet": false}
	}
	ep := func(id, e int, aired string, f map[string]any) map[string]any {
		return map[string]any{"id": id, "seasonNumber": 2, "episodeNumber": e, "airDateUtc": aired, "monitored": true,
			"hasFile": f != nil, "episodeFile": f, "series": map[string]any{"title": "Dark Matter (2024)", "qualityProfileId": 4}}
	}
	calendar := []map[string]any{
		ep(1, 8, at(20*time.Hour), file("/downloads/ravi/tv/Dark Matter/S02E08.mkv", -490)),  // re-encode: upgrade
		ep(2, 7, at(9*24*time.Hour), file("/downloads/ravi/tv/Dark Matter/S02E07.mkv", 300)), // good: done
		ep(3, 6, at(2*time.Hour), nil), // missing, new: no fallback yet
		ep(4, 5, at(30*time.Hour), file("/downloads/ravi/tv/Dark Matter/S02E05.mkv", -490)), // watched
		ep(5, 4, at(40*time.Hour), file("/downloads/ravi/tv/Dark Matter/S02E04.mkv", -490)), // downloading
		ep(6, 9, now.Add(time.Hour).Format(time.RFC3339), nil),                              // not aired
	}
	missing := []map[string]any{ep(7, 1, at(400*24*time.Hour), nil)} // old and missing: fallback after 2 days
	f := &fakeUpgradeArr{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		floor := "500 MB is smaller than minimum allowed 780.0 MB (for 65min)"
		switch {
		case r.URL.Path == "/api/v3/qualityprofile":
			json.NewEncoder(w).Encode([]map[string]any{{"id": 4, "cutoffFormatScore": 200}})
		case r.URL.Path == "/api/v3/calendar":
			json.NewEncoder(w).Encode(calendar)
		case r.URL.Path == "/api/v3/wanted/missing":
			json.NewEncoder(w).Encode(map[string]any{"records": missing})
		case r.URL.Path == "/api/v3/queue":
			json.NewEncoder(w).Encode(map[string]any{"records": append([]map[string]any{{"id": 9, "episodeId": 5, "title": "S02E04"}}, f.queued...)})
		case r.URL.Path == "/api/v3/release" && r.Method == http.MethodGet:
			id := r.URL.Query().Get("episodeId")
			f.searched = append(f.searched, id)
			var rs []arrRelease
			switch id {
			case "1":
				rs = []arrRelease{rel("TBK", 280, true, 1080), rel("POOTLED", -20, true, 1080)}
			case "3", "7":
				rs = []arrRelease{rel("small-"+id, -490, false, 1080, floor)}
			}
			json.NewEncoder(w).Encode(rs)
		case r.URL.Path == "/api/v3/release" && r.Method == http.MethodPost:
			var body struct {
				GUID string `json:"guid"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			f.grabbed = append(f.grabbed, body.GUID)
			if body.GUID == "TBK" {
				f.queued = append(f.queued, map[string]any{"id": 10, "episodeId": 1, "title": "S02E08"})
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newTestApp(t)
	a.Now = func() time.Time { return now }
	a.Config.UpgradeWindow, a.Config.UpgradeFallback, a.Config.UpgradeMaxSearches = 14*24*time.Hour, 48*time.Hour, 6
	a.Config.UpgradeStateFile = filepath.Join(t.TempDir(), "upgrades.json")
	a.Sonarr = NewSonarr(srv.URL, "k")
	a.Queue.Add(WatchEvent{Source: "jellyfin", Type: "episode", Series: "Dark Matter (2024)", Season: 2, Episode: 5}, now)

	a.UpgradeSearch()
	sort.Strings(f.searched)
	if strings.Join(f.searched, ",") != "1,3,7" || strings.Join(f.grabbed, ",") != "TBK" {
		t.Fatalf("first run: searched %v grabbed %v, want 1,3,7 searched and TBK grabbed", f.searched, f.grabbed)
	}

	// 40 minutes later: only the new missing episode (every 30 min) is due again
	f.searched, f.grabbed = nil, nil
	now = now.Add(40 * time.Minute)
	a.UpgradeSearch()
	if strings.Join(f.searched, ",") != "3" || len(f.grabbed) != 0 {
		t.Fatalf("second run: searched %v grabbed %v, want only 3 and no grab", f.searched, f.grabbed)
	}

	// two days later the old missing episode (tracked since the first run) falls back to the release under the
	// floor; episode 3 aired 2 h before the first run, so it's past 48 h too. Episode 1 is downloading, episode 6 has
	// aired meanwhile (searched, nothing found). State survives a restart.
	f.searched, f.grabbed = nil, nil
	now = now.Add(48 * time.Hour)
	b := newTestApp(t)
	b.Now, b.Config, b.Sonarr = a.Now, a.Config, a.Sonarr
	b.Queue = a.Queue
	b.UpgradeSearch()
	sort.Strings(f.grabbed)
	sort.Strings(f.searched)
	if strings.Join(f.searched, ",") != "3,6,7" || strings.Join(f.grabbed, ",") != "small-3,small-7" {
		t.Fatalf("fallback run: searched %v grabbed %v, want small-3 and small-7", f.searched, f.grabbed)
	}

	// the per-run limit
	f.searched, f.grabbed = nil, nil
	now = now.Add(48 * time.Hour)
	b.Config.UpgradeMaxSearches = 1
	b.UpgradeSearch()
	if len(f.searched) != 1 {
		t.Fatalf("limit: searched %v, want 1", f.searched)
	}
}

// One failed request must not reset the schedule: the records of what couldn't be listed stay as they are, and
// everything else is searched and cleaned up as usual (CUR-41).
func TestUpgradeSearchKeepsRecordsWhenAListFails(t *testing.T) {
	for _, c := range []struct {
		name, fault string
		kept        []string // records of what couldn't be listed
		during      string   // searched while the request fails
		after       string   // searched by the next good run
	}{
		{"nothing fails", "", nil, "episodeId=3,movieId=4", ""},
		{"Sonarr calendar", "/sonarr/api/v3/calendar", []string{"sonarr:1", "sonarr:2"}, "movieId=4", "episodeId=3"},
		{"Sonarr queue", "/sonarr/api/v3/queue", []string{"sonarr:1", "sonarr:2"}, "movieId=4", "episodeId=3"},
		{"Jellyfin", "/jellyfin/Users", []string{"sonarr:1", "sonarr:2"}, "movieId=4", "episodeId=3"},
		{"Radarr movies", "/radarr/api/v3/movie", []string{"radarr:1", "radarr:2", "radarr:3"}, "episodeId=3", "movieId=4"},
		{"Radarr queue", "/radarr/api/v3/queue", []string{"radarr:1", "radarr:2", "radarr:3"}, "episodeId=3", "movieId=4"},
		{"one movie's file", "/radarr/api/v3/moviefile", []string{"radarr:3"}, "episodeId=3,movieId=4", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
			old, recent := now.Add(-60*24*time.Hour).Format(time.RFC3339), now.Add(-5*24*time.Hour).Format(time.RFC3339)
			episodes, movies := []int{1, 2}, []int{1, 2, 3} // movie 3 has a file below the cutoff, the rest is missing
			fault := ""
			var searched []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == fault {
					http.Error(w, "down", http.StatusServiceUnavailable)
					return
				}
				list := []map[string]any{}
				switch r.URL.Path {
				case "/sonarr/api/v3/qualityprofile", "/radarr/api/v3/qualityprofile":
					list = append(list, map[string]any{"id": 4, "cutoffFormatScore": 200})
				case "/sonarr/api/v3/wanted/missing":
					for _, id := range episodes {
						list = append(list, map[string]any{"id": id, "seasonNumber": 1, "episodeNumber": id, "airDateUtc": old,
							"monitored": true, "series": map[string]any{"title": "Show", "qualityProfileId": 4}})
					}
					json.NewEncoder(w).Encode(map[string]any{"records": list})
					return
				case "/radarr/api/v3/movie":
					for _, id := range movies {
						m := map[string]any{"id": id, "tmdbId": id, "title": "Movie", "monitored": true, "isAvailable": true,
							"added": old, "qualityProfileId": 4}
						if id == 3 {
							m["hasFile"], m["added"] = true, recent
						}
						list = append(list, m)
					}
				case "/radarr/api/v3/moviefile":
					list = append(list, map[string]any{"path": "/movies/Movie.mkv", "customFormatScore": -490})
				case "/sonarr/api/v3/queue", "/radarr/api/v3/queue":
					json.NewEncoder(w).Encode(map[string]any{"records": list})
					return
				case "/sonarr/api/v3/release", "/radarr/api/v3/release":
					searched = append(searched, r.URL.RawQuery)
				}
				json.NewEncoder(w).Encode(list) // empty: the calendar, Jellyfin's users and sessions
			}))
			defer srv.Close()

			a := newTestApp(t)
			a.Now = func() time.Time { return now }
			a.Config.UpgradeWindow, a.Config.UpgradeFallback, a.Config.UpgradeMaxSearches = 14*24*time.Hour, 48*time.Hour, 9
			a.Config.UpgradeStateFile = filepath.Join(t.TempDir(), "upgrades.json")
			a.Sonarr, a.Radarr = NewSonarr(srv.URL+"/sonarr", "k"), NewArr(srv.URL+"/radarr", "k")
			a.Jellyfin = NewJellyfin(srv.URL+"/jellyfin", "k")
			run := func(want string) map[string]upgradeRecord {
				t.Helper()
				searched = nil
				a.UpgradeSearch()
				sort.Strings(searched)
				if got := strings.Join(searched, ","); got != want {
					t.Errorf("searched %q, want %q", got, want)
				}
				return loadUpgradeLog(a.Config.UpgradeStateFile).items
			}
			before := run("episodeId=1,episodeId=2,movieId=1,movieId=2,movieId=3")

			// 20 minutes later nothing searched before is due; one item per app is finished and one is new
			now = now.Add(20 * time.Minute)
			episodes, movies, fault = []int{1, 3}, []int{1, 3, 4}, c.fault
			during := run(c.during)
			for _, k := range c.kept {
				if during[k] != before[k] {
					t.Errorf("failed run: record %s is %+v, want %+v", k, during[k], before[k])
				}
			}
			for _, k := range []string{"sonarr:2", "radarr:2"} {
				if _, ok := during[k]; ok && !slices.Contains(c.kept, k) {
					t.Errorf("failed run: finished record %s is still there", k)
				}
			}

			now, fault = now.Add(5*time.Minute), ""
			after := run(c.after)
			for _, k := range []string{"sonarr:1", "radarr:1", "radarr:3"} {
				if after[k] != before[k] {
					t.Errorf("next good run: record %s is %+v, want %+v", k, after[k], before[k])
				}
			}
			if len(after) != 5 {
				t.Errorf("next good run: records %v, want sonarr:1, 3 and radarr:1, 3, 4", after)
			}
		})
	}
}

// upgradeApp returns an app whose Sonarr has these calendar and missing episodes and finds no releases, and the
// episode ids it was asked to search for.
func upgradeApp(t *testing.T, now time.Time, calendar, missing []map[string]any) (*App, *[]string) {
	t.Helper()
	searched := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/qualityprofile":
			json.NewEncoder(w).Encode([]map[string]any{{"id": 4, "cutoffFormatScore": 200}})
		case "/api/v3/calendar":
			json.NewEncoder(w).Encode(calendar)
		case "/api/v3/wanted/missing":
			json.NewEncoder(w).Encode(map[string]any{"records": missing})
		case "/api/v3/queue":
			json.NewEncoder(w).Encode(map[string]any{"records": []any{}})
		case "/api/v3/release":
			*searched = append(*searched, r.URL.Query().Get("episodeId"))
			json.NewEncoder(w).Encode([]any{})
		}
	}))
	t.Cleanup(srv.Close)
	a := newTestApp(t)
	a.Now = func() time.Time { return now }
	a.Config.UpgradeWindow, a.Config.UpgradeFallback, a.Config.UpgradeMaxSearches = 14*24*time.Hour, 48*time.Hour, 6
	a.Config.UpgradeStateFile = filepath.Join(t.TempDir(), "upgrades.json")
	a.Sonarr = NewSonarr(srv.URL, "k")
	return a, searched
}

// jellyfinPlayed returns a Jellyfin whose only user has played these episodes and which plays nothing now.
func jellyfinPlayed(t *testing.T, episodes ...map[string]any) *Jellyfin {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users":
			json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1"}})
		case "/Users/u1/Items":
			json.NewEncoder(w).Encode(map[string]any{"Items": episodes})
		default:
			json.NewEncoder(w).Encode([]any{}) // sessions
		}
	}))
	t.Cleanup(srv.Close)
	return NewJellyfin(srv.URL, "k")
}

func TestUpgradeSkipsEpisodesPlayedInJellyfin(t *testing.T) {
	now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
	ep := func(id, e int) map[string]any {
		return map[string]any{"id": id, "seasonNumber": 38, "episodeNumber": e, "airDateUtc": now.Add(-30 * 24 * time.Hour).Format(time.RFC3339),
			"monitored": true, "hasFile": false, "series": map[string]any{"title": "The Simpsons", "qualityProfileId": 4}}
	}
	a, searched := upgradeApp(t, now, nil, []map[string]any{ep(1, 2), ep(2, 3)})
	a.Jellyfin = jellyfinPlayed(t, map[string]any{"SeriesName": "The Simpsons", "ParentIndexNumber": 38, "IndexNumber": 2})
	a.UpgradeSearch()
	if strings.Join(*searched, ",") != "2" {
		t.Errorf("searched %v, want only S38E03 (S38E02 was played: watched and deleted, not fetched again)", *searched)
	}
}

// A viewing of a double episode is recorded under one of its numbers, but the whole file was watched.
func TestUpgradeSkipsWatchedDoubleEpisode(t *testing.T) {
	now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
	ep := func(e, fileID int) map[string]any { // fileID 0: missing
		m := map[string]any{"id": e, "seasonNumber": 1, "episodeNumber": e, "airDateUtc": now.Add(-20 * time.Hour).Format(time.RFC3339),
			"monitored": true, "hasFile": fileID != 0, "episodeFileId": fileID,
			"series": map[string]any{"title": "Severance", "qualityProfileId": 4}}
		if fileID != 0 {
			m["episodeFile"] = map[string]any{"id": fileID, "path": fmt.Sprintf("/tv/file%d.mkv", fileID), "customFormatScore": -490}
		}
		return m
	}
	double := []map[string]any{ep(1, 11), ep(2, 11), ep(3, 13)} // E01-E02 in one file, E03 in its own
	missing := []map[string]any{ep(1, 0), ep(2, 0), ep(3, 0)}
	played := func(e int) map[string]any {
		return map[string]any{"SeriesName": "Severance", "ParentIndexNumber": 1, "IndexNumber": e}
	}
	playedRange := played(1)
	playedRange["IndexNumberEnd"] = 2
	for _, tc := range []struct {
		name     string
		episodes []map[string]any
		queued   int            // episode in the grace queue (0: none)
		played   map[string]any // episode played in Jellyfin (nil: none)
		want     string
	}{
		{"nothing watched", double, 0, nil, "1,2,3"},
		{"first half in the grace queue", double, 1, nil, "3"},
		{"second half in the grace queue", double, 2, nil, "3"},
		{"first half played in Jellyfin", double, 0, played(1), "3"},
		{"second half played in Jellyfin", double, 0, played(2), "3"},
		{"other file watched", double, 3, nil, "1,2"},
		{"missing ones, one watched", missing, 1, nil, "2,3"},
		{"missing ones, range played in Jellyfin", missing, 0, playedRange, "3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, searched := upgradeApp(t, now, tc.episodes, nil)
			if tc.queued != 0 {
				a.Queue.Add(WatchEvent{Source: "plex", Type: "episode", Series: "Severance", Season: 1, Episode: tc.queued}, now)
			}
			if tc.played != nil {
				a.Jellyfin = jellyfinPlayed(t, tc.played)
			}
			a.UpgradeSearch()
			if got := strings.Join(*searched, ","); got != tc.want {
				t.Errorf("searched %q, want %q", got, tc.want)
			}
		})
	}
}

// Plex and Jellyfin may spell a show differently from Sonarr; the cleanup finds it then, so its viewings count here too.
func TestUpgradeSkipsWatchedEpisodeOfShowSpelledDifferently(t *testing.T) {
	now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ watched, sonarr, want string }{
		{"Pokémon", "Pokemon", "2"},
		{"Pokemon", "Pokémon", "2"},
		{"Love & Death", "Love and Death", "2"},
		{"Love and Death", "Love & Death", "2"},
		{"Love & Death", "Love Death", "2"},
		{"Love and Death", "Love Death", "1,2"}, // another show
		{"Pokémon (1997)", "Pokemon (2023)", "1,2"},
	} {
		var missing []map[string]any
		for e := 1; e <= 2; e++ {
			missing = append(missing, map[string]any{"id": e, "seasonNumber": 1, "episodeNumber": e, "monitored": true,
				"airDateUtc": now.Add(-20 * time.Hour).Format(time.RFC3339), "series": map[string]any{"title": tc.sonarr, "qualityProfileId": 4}})
		}
		for _, from := range []string{"grace queue", "Jellyfin"} {
			t.Run(tc.watched+" as "+tc.sonarr+" from "+from, func(t *testing.T) {
				a, searched := upgradeApp(t, now, nil, missing)
				if from == "Jellyfin" {
					a.Jellyfin = jellyfinPlayed(t, map[string]any{"SeriesName": tc.watched, "ParentIndexNumber": 1, "IndexNumber": 1})
				} else {
					a.Queue.Add(WatchEvent{Source: "plex", Type: "episode", Series: tc.watched, Season: 1, Episode: 1}, now)
				}
				a.UpgradeSearch()
				sort.Strings(*searched)
				if got := strings.Join(*searched, ","); got != tc.want {
					t.Errorf("searched %q, want %q", got, tc.want)
				}
			})
		}
	}
}

// While a server doesn't say what it plays, an upgrade could replace the file being watched; a missing one can't be.
func TestUpgradeSearchWithoutPlayingCheck(t *testing.T) {
	now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
	status := http.StatusServiceUnavailable
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(`{"MediaContainer":{"size":0}}`))
	}))
	defer px.Close()
	ep := func(id int, f map[string]any) map[string]any {
		return map[string]any{"id": id, "seasonNumber": 2, "episodeNumber": id, "airDateUtc": now.Add(-20 * time.Hour).Format(time.RFC3339),
			"monitored": true, "hasFile": f != nil, "episodeFile": f, "series": map[string]any{"title": "Dark Matter", "qualityProfileId": 4}}
	}
	withFile := ep(1, map[string]any{"path": "/tv/S02E01.mkv", "customFormatScore": -490})
	a, searched := upgradeApp(t, now, []map[string]any{withFile, ep(2, nil)}, nil)
	a.Plex = NewPlex(px.URL, "/data")
	a.UpgradeSearch()
	if strings.Join(*searched, ",") != "2" {
		t.Fatalf("no answer: searched %v, want only the missing episode 2", *searched)
	}
	status = http.StatusOK
	a.UpgradeSearch()
	if strings.Join(*searched, ",") != "2,1" {
		t.Fatalf("answered: searched %v, want episode 1 right after", *searched)
	}
}

// After UPGRADE_WINDOW, a file below its cutoff is searched once per UPGRADE_LATE_INTERVAL until it is watched.
func TestUpgradeSearchAfterWindow(t *testing.T) {
	const day = 24 * time.Hour
	start := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
	now := start
	at := func(age time.Duration) string { return start.Add(-age).Format(time.RFC3339) }
	ep := func(id int, age time.Duration, score int) map[string]any { // score 0: missing
		e := map[string]any{"id": id, "seasonNumber": 1, "episodeNumber": id, "airDateUtc": at(age), "monitored": true,
			"hasFile": score != 0, "series": map[string]any{"title": "Severance", "qualityProfileId": 7}}
		if score != 0 {
			e["episodeFile"] = map[string]any{"path": fmt.Sprintf("/tv/S01E%02d.mkv", id), "customFormatScore": score}
		}
		return e
	}
	episodes := []map[string]any{
		ep(1, 10*day, 200), // inside the window
		ep(2, 30*day, 200), // late
		ep(3, 40*day, 350), // late, at the cutoff
		ep(4, 41*day, 200), // late, watched
		ep(5, 42*day, 200), // late, playing
		ep(6, 43*day, 200), // late, downloading
		ep(7, 44*day, 0),   // old and missing, in the wanted list
		ep(8, 45*day, 0),   // old and missing, past the wanted list's page
	}
	movie := func(id int, age time.Duration) map[string]any {
		return map[string]any{"id": id, "tmdbId": 100 + id, "title": "Movie", "year": 2026, "monitored": true,
			"isAvailable": true, "hasFile": true, "added": at(age), "qualityProfileId": 7}
	}
	var searched []string
	arr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var out any
		switch r.URL.Path {
		case "/api/v3/qualityprofile":
			out = []map[string]any{{"id": 7, "cutoffFormatScore": 350}}
		case "/api/v3/calendar":
			from, err := time.Parse(time.RFC3339, q.Get("start"))
			if err != nil {
				t.Error(err)
			}
			in := []map[string]any{}
			for _, e := range episodes {
				if aired, _ := time.Parse(time.RFC3339, e["airDateUtc"].(string)); !aired.Before(from) {
					in = append(in, e)
				}
			}
			out = in
		case "/api/v3/wanted/missing":
			out = map[string]any{"records": episodes[6:7]}
		case "/api/v3/movie":
			out = []map[string]any{movie(1, 5*day), movie(2, 50*day), movie(3, 51*day), movie(4, 52*day)}
		case "/api/v3/moviefile":
			score := 200
			if q.Get("movieId") == "4" { // at the cutoff
				score = 350
			}
			out = []map[string]any{{"path": "/movies/" + q.Get("movieId") + ".mkv", "customFormatScore": score}}
		case "/api/v3/queue":
			out = map[string]any{"records": []map[string]any{{"id": 9, "episodeId": 6}}}
		case "/api/v3/release":
			if id := q.Get("movieId"); id != "" {
				searched = append(searched, "m"+id)
			} else {
				searched = append(searched, "e"+q.Get("episodeId"))
			}
			out = []any{}
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer arr.Close()
	playedMoviesFail := false
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out any
		switch {
		case r.URL.Path == "/Sessions":
			out = []map[string]any{{"NowPlayingItem": map[string]any{"Path": "/tv/S01E05.mkv"}}}
		case r.URL.Path == "/Users":
			out = []map[string]any{{"Id": "u1"}}
		case strings.Contains(r.URL.Query().Get("IncludeItemTypes"), "Episode"):
			out = map[string]any{"Items": []map[string]any{{"SeriesName": "Severance", "ParentIndexNumber": 1, "IndexNumber": 4}}}
		case playedMoviesFail:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		default:
			out = map[string]any{"Items": []map[string]any{{"ProviderIds": map[string]string{"Tmdb": "103"}}}}
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer jf.Close()

	newApp := func(late time.Duration, limit int) *App {
		a := newTestApp(t)
		a.Now = func() time.Time { return now }
		a.Config.UpgradeWindow, a.Config.UpgradeFallback = 14*day, 2*day
		a.Config.UpgradeLateInterval, a.Config.UpgradeMaxSearches = late, limit
		a.Config.UpgradeStateFile = filepath.Join(t.TempDir(), "upgrades.json")
		a.Sonarr, a.Radarr, a.Jellyfin = NewSonarr(arr.URL, "k"), NewArr(arr.URL, "k"), NewJellyfin(jf.URL, "k")
		return a
	}
	run := func(a *App, when, want string) {
		t.Helper()
		searched = nil
		a.UpgradeSearch()
		if got := strings.Join(searched, ","); got != want {
			t.Errorf("%s: searched %s, want %s", when, got, want)
		}
	}

	run(newApp(0, 20), "turned off", "m1,e1,e7")
	run(newApp(7*day, 2), "limit reached", "m1,e1")

	a := newApp(7*day, 20)
	run(a, "first run", "m1,e1,e2,e7,m2")
	now = start.Add(day)
	run(a, "a day later", "m1,e1,e7")
	now = start.Add(6 * day) // episode 1 has left the window; it was last searched on day 1
	run(a, "day 6", "m1,e7")
	playedMoviesFail = true
	now = start.Add(7 * day)
	run(a, "day 7, played movies unknown", "m1,e2,e7")
	playedMoviesFail = false
	now = now.Add(time.Hour)
	run(a, "an hour later", "m2")
	now = start.Add(8 * day)
	run(a, "day 8", "m1,e1,e7")
}

// failingReleases puts a server in front of the app's Sonarr that answers searches and grabs itself: with the status
// fail returns for the method and episode id (a grab has none), else with one approved release.
func failingReleases(t *testing.T, a *App, searched *[]string, fail func(method, id string) int) {
	t.Helper()
	backend, err := url.Parse(a.Sonarr.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(backend)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/release" {
			proxy.ServeHTTP(w, r)
			return
		}
		id := r.URL.Query().Get("episodeId")
		if r.Method == http.MethodGet {
			*searched = append(*searched, id)
		}
		if code := fail(r.Method, id); code != 0 {
			w.WriteHeader(code)
			return
		}
		json.NewEncoder(w).Encode([]arrRelease{rel("Severance.2160p", 500, true, 2160)})
	}))
	t.Cleanup(srv.Close)
	a.Sonarr = NewSonarr(srv.URL, "k")
}

// lateEpisode has a file below its cutoff and is past UPGRADE_WINDOW.
func lateEpisode(id int, now time.Time, age time.Duration) map[string]any {
	return map[string]any{"id": id, "seasonNumber": 1, "episodeNumber": id, "airDateUtc": now.Add(-age).Format(time.RFC3339),
		"monitored": true, "hasFile": true, "series": map[string]any{"title": "Severance", "qualityProfileId": 4},
		"episodeFile": map[string]any{"path": fmt.Sprintf("/tv/S01E%02d.mkv", id), "customFormatScore": 100}}
}

// A search or grab Sonarr doesn't answer is tried again after 30 minutes, then after twice as long each time, at most
// the usual interval; one it refuses waits the usual interval.
func TestUpgradeSearchFailedSearchOrGrab(t *testing.T) {
	const late = 168 * time.Hour
	for _, tc := range []struct {
		name   string
		method string // GET searches, POST grabs
		code   int
		waits  []time.Duration
	}{
		{"search outage", http.MethodGet, http.StatusServiceUnavailable, []time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour}},
		{"grab outage", http.MethodPost, http.StatusServiceUnavailable, []time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour}},
		{"search refused", http.MethodGet, http.StatusBadRequest, []time.Duration{late, late}},
		{"grab refused", http.MethodPost, http.StatusBadRequest, []time.Duration{late, late}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
			a, searched := upgradeApp(t, now, []map[string]any{lateEpisode(1, now, 30*24*time.Hour)}, nil)
			a.Now = func() time.Time { return now }
			a.Config.UpgradeLateInterval = late
			failing := true
			failingReleases(t, a, searched, func(method, _ string) int {
				if failing && method == tc.method {
					return tc.code
				}
				return 0
			})
			runs := func(when string, want int) {
				t.Helper()
				*searched = nil
				a.UpgradeSearch()
				if len(*searched) != want {
					t.Fatalf("%s: %d searches, want %d", when, len(*searched), want)
				}
			}
			runs("first run", 1)
			for i, wait := range tc.waits {
				now = now.Add(wait - time.Minute)
				runs(fmt.Sprintf("just before wait %d (%s)", i+1, wait), 0)
				now = now.Add(time.Minute)
				failing = i < len(tc.waits)-1
				runs(fmt.Sprintf("after wait %d (%s)", i+1, wait), 1)
			}
			now = now.Add(late - time.Minute) // the last search worked: back to the usual interval
			runs("just before the usual interval", 0)
			now = now.Add(time.Minute)
			runs("after the usual interval", 1)
		})
	}
}

// When the app refuses a grab, the next acceptable release is tried; when it doesn't answer, none is.
func TestUpgradeRefusedGrab(t *testing.T) {
	const gone, down = http.StatusConflict, http.StatusServiceUnavailable
	const floor, not720 = "560.0 MB is smaller than minimum allowed 780.0 MB", "WEBDL-720p is not wanted in profile"
	starved := func(title string) arrRelease {
		r := rel(title, 300, true, 1080)
		r.ReleaseGroup = "TinyRip"
		return r
	}
	var approved []arrRelease
	for i := range 6 {
		approved = append(approved, rel(fmt.Sprintf("r%d", i+1), 100, true, 1080))
	}
	fallbacks := []arrRelease{rel("720p", 400, false, 720, not720), rel("unknown", 500, false, 1080, "Unknown Series"),
		rel("small 720p", 50, false, 720, floor), rel("small 1080p", 100, false, 1080, floor)}
	for _, tc := range []struct {
		name     string
		releases []arrRelease
		answers  map[string]int // to grabs, by release (none: it works)
		tried    string
		outage   bool
	}{
		{"next approved", approved, map[string]int{"r1": gone}, "r1,r2", false},
		{"starved groups last", []arrRelease{starved("s1"), approved[0], starved("s2"), approved[1]},
			map[string]int{"r1": gone, "r2": gone, "s1": gone}, "r1,r2,s1,s2", false},
		{"no fallback when one was approved", append([]arrRelease{approved[0]}, fallbacks...), map[string]int{"r1": gone}, "r1", false},
		{"next fallback, each once", fallbacks, map[string]int{"small 1080p": gone, "small 720p": gone, "720p": gone},
			"small 1080p,small 720p,720p", false},
		{"outage", approved, map[string]int{"r1": down}, "r1", true},
		{"outage after a refusal", approved, map[string]int{"r1": gone, "r2": down}, "r1,r2", true},
		{"at most 5", approved, map[string]int{"r1": gone, "r2": gone, "r3": gone, "r4": gone, "r5": gone}, "r1,r2,r3,r4,r5", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tried []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					json.NewEncoder(w).Encode(tc.releases)
					return
				}
				var body arrRelease
				json.NewDecoder(r.Body).Decode(&body)
				tried = append(tried, body.GUID)
				if code := tc.answers[body.GUID]; code != 0 {
					w.WriteHeader(code)
				}
			}))
			defer srv.Close()
			a := newTestApp(t)
			a.Config.GroupStatsFile, a.Config.ImportMinMBPerMin = filepath.Join(t.TempDir(), "groups.json"), 12
			a.groupStats().Groups["tinyrip"] = []float64{5, 5, 5}
			err := a.upgradeOne(NewArr(srv.URL, "k"), upgradeItem{App: "Sonarr", Name: "Show S01E05", Query: "episodeId=5", Fallback: 720}, true)
			if got := strings.Join(tried, ","); got != tc.tried {
				t.Errorf("tried %s, want %s", got, tc.tried)
			}
			if errors.Is(err, errOutage) != tc.outage {
				t.Errorf("error %v, want an outage: %v", err, tc.outage)
			}
		})
	}
}

// The wait after a failure never exceeds the item's usual interval.
func TestUpgradeRetryWait(t *testing.T) {
	for _, tc := range []struct {
		failures    int
		every, want time.Duration
	}{
		{0, 24 * time.Hour, 24 * time.Hour},
		{1, 24 * time.Hour, 30 * time.Minute},
		{3, 24 * time.Hour, 2 * time.Hour},
		{7, 24 * time.Hour, 24 * time.Hour},
		{1000, 168 * time.Hour, 168 * time.Hour},
		{2, 30 * time.Minute, 30 * time.Minute},
	} {
		if got := (upgradeRecord{Failures: tc.failures}).wait(tc.every); got != tc.want {
			t.Errorf("%d failures, every %s: wait %s, want %s", tc.failures, tc.every, got, tc.want)
		}
	}
}

// The newest items come first; when they fail on every run, the older ones still get their turn.
func TestUpgradeSearchFailingItemsLeaveSlots(t *testing.T) {
	now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
	var eps []map[string]any
	for id := 1; id <= 12; id++ { // 1 is the newest
		eps = append(eps, lateEpisode(id, now, time.Duration(30+id)*24*time.Hour))
	}
	a, searched := upgradeApp(t, now, eps, nil)
	a.Now = func() time.Time { return now }
	a.Config.UpgradeLateInterval, a.Config.UpgradeMaxSearches = 168*time.Hour, 2
	failingReleases(t, a, searched, func(_, id string) int {
		if n, _ := strconv.Atoi(id); n >= 1 && n <= 8 { // more than fit in the runs of the first wait
			return http.StatusServiceUnavailable
		}
		return 0
	})
	for range 24 { // 4 hours of runs
		a.UpgradeSearch()
		now = now.Add(10 * time.Minute)
	}
	for _, id := range []string{"9", "10", "11", "12"} {
		if !slices.Contains(*searched, id) {
			t.Errorf("episode %s never searched: %v", id, *searched)
		}
	}
}

// useArchive sets every archive folder and a protected one, and returns a folder in each.
func useArchive(a *App) []string {
	a.Config.ArchiveDir, a.Config.AnimeArchiveDir, a.Config.MovieArchiveDir = "/video/Series", "/video/Anime", "/video/Movies"
	a.Config.ProtectedDirs = []string{"/downloads/keep"}
	return []string{"/video/Series/X", "/video/Anime/X", "/video/Movies", "/downloads/keep/X"}
}

// The apps delete the old file when they import a better one, so files in the archive are never searched for. Missing
// items have no file to lose.
func TestUpgradeSearchLeavesArchiveAlone(t *testing.T) {
	now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
	a := newTestApp(t)
	var episodes, movies []map[string]any
	files := map[string]string{} // by movie id
	add := func(id int, dir string) {
		e := lateEpisode(id, now, time.Duration(id)*24*time.Hour)
		m := map[string]any{"id": id, "title": "Film", "year": 1999, "monitored": true, "isAvailable": true,
			"hasFile": dir != "", "added": e["airDateUtc"], "qualityProfileId": 4}
		if dir == "" {
			e["hasFile"] = false
			delete(e, "episodeFile")
		} else {
			files[strconv.Itoa(id)] = dir + "/file.mkv"
			e["episodeFile"].(map[string]any)["path"] = dir + "/file.mkv"
		}
		episodes, movies = append(episodes, e), append(movies, m)
	}
	add(1, "/downloads/ravi/X")
	add(2, "")
	for i, dir := range useArchive(a) {
		add(3+i, dir)
	}
	var searched []string
	grabs := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			grabs++
			return
		}
		q := r.URL.Query()
		var out any
		switch r.URL.Path {
		case "/api/v3/qualityprofile":
			out = []map[string]any{{"id": 4, "cutoffFormatScore": 200}}
		case "/api/v3/calendar":
			out = episodes
		case "/api/v3/movie":
			out = movies
		case "/api/v3/moviefile":
			out = []map[string]any{{"path": files[q.Get("movieId")], "customFormatScore": 100}}
		case "/api/v3/release":
			searched = append(searched, r.URL.RawQuery)
			out = []arrRelease{rel("better", 500, true, 2160)}
		default:
			out = map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	a.Now = func() time.Time { return now }
	a.Config.UpgradeWindow, a.Config.UpgradeMaxSearches = 14*24*time.Hour, 20
	a.Config.UpgradeStateFile = filepath.Join(t.TempDir(), "upgrades.json")
	a.Sonarr, a.Radarr = NewSonarr(srv.URL, "k"), NewArr(srv.URL, "k")
	a.UpgradeSearch()
	sort.Strings(searched)
	if got := strings.Join(searched, " "); got != "episodeId=1 episodeId=2 movieId=1 movieId=2" || grabs != 4 {
		t.Errorf("searched %q, %d grabs, want only the download (1) and the missing one (2) of each app", got, grabs)
	}
}

// Queued movies count as watched by the cleanup's rule: TMDB id, else title and year (CUR-156).
func TestUpgradeSearchSkipsQueuedMovies(t *testing.T) {
	now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
	movie := func(id, tmdb int, title string, year int) map[string]any {
		return map[string]any{"id": id, "tmdbId": tmdb, "title": title, "year": year, "monitored": true, "isAvailable": true,
			"hasFile": true, "added": now.Add(-24 * time.Hour).Format(time.RFC3339), "qualityProfileId": 4}
	}
	var searched []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("movieId")
		var out any = map[string]any{}
		switch r.URL.Path {
		case "/api/v3/qualityprofile":
			out = []map[string]any{{"id": 4, "cutoffFormatScore": 200}}
		case "/api/v3/movie":
			out = []map[string]any{movie(1, 77, "Heat", 1995), movie(2, 78, "Heat", 1986), movie(3, 79, "Ronin", 1998)}
		case "/api/v3/moviefile":
			out = []map[string]any{{"path": "/downloads/" + id + ".mkv", "customFormatScore": 100}}
		case "/api/v3/release":
			searched = append(searched, id)
			out = []any{}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	for _, c := range []struct {
		name string
		tmdb int
	}{{"with a TMDB id", 77}, {"without a TMDB id", 0}} {
		searched = nil
		a := newTestApp(t)
		a.Now = func() time.Time { return now }
		a.Config.UpgradeWindow, a.Config.UpgradeMaxSearches = 14*24*time.Hour, 20
		a.Config.UpgradeStateFile = filepath.Join(t.TempDir(), "upgrades.json")
		a.Radarr = NewArr(srv.URL, "k")
		a.Queue.Add(WatchEvent{Source: "plex", Type: "movie", Title: "Heat", Year: 1995, TmdbID: c.tmdb}, now)
		a.UpgradeSearch()
		sort.Strings(searched)
		if got := strings.Join(searched, ","); got != "2,3" {
			t.Errorf("queued %s: searched movies %s, want 2,3 (1 is waiting to be deleted)", c.name, got)
		}
	}
}

// A movie played in Jellyfin without a TMDB id is matched like a favourite: file name, else title and year (CUR-179).
func TestUpgradePlayedMovieWithoutTmdbID(t *testing.T) {
	now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
	movie := func(id int, title string, year int, hasFile bool) map[string]any {
		m := map[string]any{"id": id, "tmdbId": 70 + id, "title": title, "year": year, "monitored": true, "isAvailable": true,
			"hasFile": hasFile, "added": now.Add(-60 * 24 * time.Hour).Format(time.RFC3339), "qualityProfileId": 4}
		if hasFile {
			m["movieFile"] = map[string]any{"path": fmt.Sprintf("/movies/%d.mkv", id)}
		}
		return m
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out any
		switch r.URL.Path {
		case "/api/v3/qualityprofile":
			out = []map[string]any{{"id": 4, "cutoffFormatScore": 200}}
		case "/api/v3/movie":
			out = []map[string]any{movie(1, "Heat", 1995, true), movie(2, "Heat", 1986, true), movie(3, "Ronin", 1998, true),
				movie(4, "Heat", 2013, false)}
		case "/api/v3/moviefile":
			out = []map[string]any{{"path": "/movies/" + r.URL.Query().Get("movieId") + ".mkv", "customFormatScore": 100}}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		name   string
		played map[string]any
		want   string // ids still searched
	}{
		{"TMDB id", map[string]any{"Name": "Heat", "ProviderIds": map[string]string{"Tmdb": "71"}}, "2,3,4"},
		{"title and year", map[string]any{"Name": "Heat", "ProductionYear": 1995}, "2,3,4"},
		{"file name", map[string]any{"Name": "ronin.x264", "Path": "/data/movies/3.mkv"}, "1,2,4"},
		{"title of several: only the missing one is searched", map[string]any{"Name": "Heat"}, "3,4"},
		{"another year", map[string]any{"Name": "Ronin", "ProductionYear": 2024}, "1,2,3,4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp(t)
			a.Config.UpgradeWindow, a.Config.UpgradeLateInterval = 14*24*time.Hour, 7*24*time.Hour
			a.Radarr, a.Jellyfin = NewArr(srv.URL, "k"), jellyfinPlayed(t, tc.played)
			items, err := a.radarrUpgradeItems(now)
			if err != nil {
				t.Fatal(err)
			}
			var open []string
			for _, it := range items {
				if !it.Watched {
					open = append(open, strings.TrimPrefix(it.Key, "radarr:"))
				}
			}
			if got := strings.Join(open, ","); got != tc.want {
				t.Errorf("searches %q, want %q", got, tc.want)
			}
		})
	}
}

// Jellyfin lists a loose episode file as an Episode without a series, a Movie or a Video (CUR-179).
func TestUpgradeSkipsPlayedLooseEpisode(t *testing.T) {
	now := time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC)
	calendar := []map[string]any{lateEpisode(1, now, 60*24*time.Hour), lateEpisode(2, now, 61*24*time.Hour), lateEpisode(3, now, 62*24*time.Hour)}
	for _, tc := range []struct{ itemType, title, extra, want string }{
		{"Episode", "Severance.S01E02.1080p", "", "1,3"},
		{"Movie", "Severance.S01E02.1080p", "", "1,3"},
		{"Video", "Severance.S01E02.1080p", "", "1,3"},
		{"Video", "Severance.S01E02-E03.1080p", "", "1"},
		{"Video", "Severance.S01E02", "DeletedScene", "1,2,3"},
		{"Video", "Severance.S01E02-deleted", "", "1,2,3"},
		{"Episode", "Half Loop", "", "1,2,3"},
	} {
		t.Run(tc.itemType+" "+tc.title+" "+tc.extra, func(t *testing.T) {
			a, searched := upgradeApp(t, now, calendar, nil)
			a.Config.UpgradeLateInterval = 7 * 24 * time.Hour
			a.Jellyfin = jellyfinPlayed(t, map[string]any{"Type": tc.itemType, "Name": tc.title, "ExtraType": tc.extra})
			a.UpgradeSearch()
			if got := strings.Join(*searched, ","); got != tc.want {
				t.Errorf("searched %q, want %q", got, tc.want)
			}
		})
	}
}
