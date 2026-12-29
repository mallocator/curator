package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRadarrMovies serves a small Radarr: tags, the movie list, and movie deletion.
type fakeRadarrMovies struct {
	mu         sync.Mutex
	movies     []map[string]any
	deleted    []string         // movie ids
	collection []collectionFilm // what Radarr lists for any collection

	queue        []queueItem // the downloads
	queueStatus  int         // answer to the queue call; 0 works
	removeStatus int         // answer to removing a download; 0 works
	removed      []string    // queue ids
}

func movieApp(t *testing.T) (*App, *fakeRadarrMovies, string) {
	t.Helper()
	dl := t.TempDir()
	file := func(p string) string {
		full := filepath.Join(dl, p)
		os.MkdirAll(filepath.Dir(full), 0755)
		os.WriteFile(full, []byte("movie"), 0644)
		return full
	}
	f := &fakeRadarrMovies{movies: []map[string]any{
		{"id": 1, "tmdbId": 1377237, "title": "Runner", "year": 2026, "tags": []int{1}, "hasFile": true,
			"movieFile": map[string]any{"path": file("ravi/movies/Runner (2026)/Runner (2026) (WEBDL-1080p).mkv"), "size": 5}},
		{"id": 2, "tmdbId": 222, "title": "Keeper", "year": 2025, "tags": []int{1, 9}, "hasFile": true,
			"movieFile": map[string]any{"path": file("ravi/movies/Keeper (2025)/Keeper (2025).mkv"), "size": 5}},
		{"id": 3, "tmdbId": 333, "title": "Her Film", "year": 2024, "tags": []int{2}, "hasFile": true,
			"movieFile": map[string]any{"path": file("alice/movies/Her Film (2024)/Her Film (2024).mkv"), "size": 5}},
		{"id": 4, "tmdbId": 444, "title": "Masterplan", "year": 2026, "tags": []int{1}, "hasFile": true,
			"movieFile": map[string]any{"path": file("ravi/movies/Masterplan (2026)/Masterplan (2026).mkv"), "size": 5}},
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.URL.Path == "/api/v3/tag":
			json.NewEncoder(w).Encode([]SonarrTag{{ID: 1, Label: "1-mallox"}, {ID: 2, Label: "2-alice"}, {ID: 9, Label: "archive"}})
		case r.URL.Path == "/api/v3/movie" && r.Method == http.MethodGet:
			json.NewEncoder(w).Encode(f.movies)
		case r.URL.Path == "/api/v3/queue" && f.queueStatus != 0:
			http.Error(w, "boom", f.queueStatus)
		case r.URL.Path == "/api/v3/queue":
			json.NewEncoder(w).Encode(map[string]any{"records": f.queue})
		case strings.HasPrefix(r.URL.Path, "/api/v3/queue/") && r.Method == http.MethodDelete && f.removeStatus != 0:
			http.Error(w, "boom", f.removeStatus)
		case strings.HasPrefix(r.URL.Path, "/api/v3/queue/") && r.Method == http.MethodDelete:
			if q := r.URL.Query(); q.Get("removeFromClient") != "true" || q.Get("blocklist") != "false" || q.Get("skipRedownload") != "true" {
				t.Errorf("queue delete query %s", r.URL.RawQuery)
			}
			id := strings.TrimPrefix(r.URL.Path, "/api/v3/queue/")
			f.removed = append(f.removed, id)
			f.queue = slices.DeleteFunc(f.queue, func(q queueItem) bool { return fmt.Sprint(q.ID) == id })
		case r.URL.Path == "/api/v3/collection":
			json.NewEncoder(w).Encode([]map[string]any{{"movies": f.collection}})
		case strings.HasPrefix(r.URL.Path, "/api/v3/movie/") && r.Method == http.MethodDelete:
			if r.URL.Query().Get("deleteFiles") != "true" || r.URL.Query().Get("addImportExclusion") != "true" {
				t.Errorf("delete query %s", r.URL.RawQuery)
			}
			id := strings.TrimPrefix(r.URL.Path, "/api/v3/movie/")
			f.deleted = append(f.deleted, id)
			f.movies = slices.DeleteFunc(f.movies, func(m map[string]any) bool { return fmt.Sprint(m["id"]) == id })
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	a := newTestApp(t)
	a.Radarr = NewArr(srv.URL, "k")
	a.Config.UserFolders = map[string]string{"1-mallox": filepath.Join(dl, "ravi"), "2-alice": filepath.Join(dl, "alice")}
	a.Config.Watchers = houseWatchers
	a.Config.MovieDeleteUsers = []string{"1-mallox"}
	a.Config.MovieArchiveTag = "archive"
	a.Config.MovieSubdir = "movies"
	a.Config.DeleteRoots = []string{dl}
	return a, f, dl
}

func watchMovie(a *App, user, title string, year, tmdb int, ago time.Duration) {
	a.watchedAt(WatchEvent{Source: "jellyfin", Type: "movie", Title: title, Year: year, TmdbID: tmdb, User: user}, a.now().Add(-ago))
}

func (f *fakeRadarrMovies) deletedIDs() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.deleted, ",")
}

func TestWatchedMovieDeletedAfterGrace(t *testing.T) {
	a, f, _ := movieApp(t)
	watchMovie(a, "mallox", "Runner", 2026, 1377237, 2*time.Hour)
	a.ProcessDue()
	if f.deletedIDs() != "" || len(a.Queue.Items()) != 1 {
		t.Fatalf("within the grace period: deleted %q, queue %+v", f.deletedIDs(), a.Queue.Items())
	}
	later := a.now().Add(23 * time.Hour)
	a.Now = func() time.Time { return later }
	a.ProcessDue()
	if f.deletedIDs() != "1" || len(a.Queue.Items()) != 0 {
		t.Fatalf("after the grace period: deleted %q, queue %+v", f.deletedIDs(), a.Queue.Items())
	}
}

// Without a TMDB id the title decides, compared like show names.
func TestWatchedMovieSpelledDifferently(t *testing.T) {
	for _, c := range []struct {
		watched string
		year    int
		radarr  string // the title of movie 1, from 2026
		want    string
	}{
		{"Amélie", 2026, "Amelie", "1"},
		{"Amelie", 2026, "Amélie", "1"},
		{"Fast & Furious", 2026, "Fast and Furious", "1"},
		{"Fast and Furious", 2026, "Fast & Furious", "1"},
		{"Amélie", 2001, "Amelie", ""},                 // of another year
		{"Fast and Furious", 2026, "Fast Furious", ""}, // another movie
		{"Mästerplan", 2026, "Masterplan", ""},         // two movies match: neither is touched
	} {
		t.Run(fmt.Sprintf("%s (%d) as %s", c.watched, c.year, c.radarr), func(t *testing.T) {
			a, f, _ := movieApp(t)
			f.movies[0]["title"] = c.radarr
			watchMovie(a, "mallox", c.watched, c.year, 0, 30*time.Hour)
			a.ProcessDue()
			if got := f.deletedIDs(); got != c.want {
				t.Errorf("deleted %q, want %q", got, c.want)
			}
		})
	}
}

func TestWatchedMovieKept(t *testing.T) {
	cases := []struct {
		name, user, title string
		year, tmdb        int
	}{
		{"tagged archive", "mallox", "Keeper", 2025, 222},
		{"Alice's folder, deletion only for Ravi", "Alice", "Her Film", 2024, 333},
		{"Ravi's movie, watched only by Alice", "Alice", "Runner", 2026, 1377237},
		{"unknown viewer", "", "Runner", 2026, 1377237},
		{"not in Radarr (archive)", "mallox", "Heat", 1995, 949},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, f, _ := movieApp(t)
			watchMovie(a, c.user, c.title, c.year, c.tmdb, 30*time.Hour)
			a.ProcessDue()
			if f.deletedIDs() != "" {
				t.Fatalf("deleted %q", f.deletedIDs())
			}
			if len(a.Queue.Items()) != 0 {
				t.Fatalf("a kept movie leaves the queue: %+v", a.Queue.Items())
			}
		})
	}
}

func TestMovieDeletionTellsUsersWithTheSameNameApart(t *testing.T) {
	for _, tc := range []struct{ name, deleteUsers, viewer, want string }{
		{"owner watched", "2-alex", "alex", "1"},
		{"namesake watched", "2-alex,5-alex", "alex5", ""},
		{"deletion only for the namesake", "5-alex", "alex", ""},
		{"a plain name could be either", "alex", "alex", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, f, dl := movieApp(t)
			a.Config.UserFolders = map[string]string{"2-alex": filepath.Join(dl, "ravi"), "5-alex": filepath.Join(dl, "alice")}
			a.Config.Watchers = map[string]string{"alex": "2-alex", "alex5": "5-alex"}
			a.Config.MovieDeleteUsers = strings.Split(tc.deleteUsers, ",")
			watchMovie(a, tc.viewer, "Runner", 2026, 1377237, 30*time.Hour)
			a.ProcessDue()
			if f.deletedIDs() != tc.want {
				t.Fatalf("deleted %q, want %q", f.deletedIDs(), tc.want)
			}
		})
	}
}

// Radarr stores its tags in lower case, whatever the setting says.
func TestWatchedMovieArchivedWhateverTheTagsCase(t *testing.T) {
	a, f, _ := movieApp(t)
	a.Config.MovieArchiveTag = "Archive"
	a.Config.MovieArchiveDir = t.TempDir()
	watchMovie(a, "mallox", "Keeper", 2025, 222, 25*time.Hour)
	a.ProcessDue()
	if f.deletedIDs() != "" {
		t.Fatalf("deleted %q instead of leaving it for the archive", f.deletedIDs())
	}
	a.ArchiveMovies()
	if _, err := os.Stat(filepath.Join(a.Config.MovieArchiveDir, "Keeper (2025).mkv")); err != nil {
		t.Errorf("not archived: %v", err)
	}
}

func TestMovieMatchedByTitleWithoutTmdb(t *testing.T) {
	a, f, _ := movieApp(t)
	watchMovie(a, "mallox", "Masterplan", 2026, 0, 25*time.Hour)
	a.ProcessDue()
	if f.deletedIDs() != "4" {
		t.Fatalf("deleted %q, want Masterplan (4)", f.deletedIDs())
	}
}

// TestMovieMatchedByYearInTitle: the server gives no TMDB id and the year, if any, only in the title.
func TestMovieMatchedByYearInTitle(t *testing.T) {
	for name, c := range map[string]struct {
		watched string
		year    int
		film    string // Radarr's title and year for film 1
		filmOf  int
		deleted string
	}{
		"another film of the same name":           {"Runner (2001)", 0, "Runner", 2026, ""},
		"the film itself":                         {"Runner (2001)", 0, "Runner", 2001, "1"},
		"the server's year wins over the title's": {"Runner (2001)", 2026, "Runner", 2026, "1"},
		"a real title with a year":                {"Runner (2001)", 0, "Runner (2001)", 2026, "1"},
		"another year in the real title":          {"Runner (2001)", 0, "Runner (2010)", 2026, ""},
		"no year at all":                          {"Runner", 0, "Runner", 2026, "1"},
	} {
		t.Run(name, func(t *testing.T) {
			a, f, _ := movieApp(t)
			f.movies[0]["title"], f.movies[0]["year"] = c.film, c.filmOf
			watchMovie(a, "mallox", c.watched, c.year, 0, 25*time.Hour)
			a.ProcessDue()
			if f.deletedIDs() != c.deleted || len(a.Queue.Items()) != 0 {
				t.Fatalf("deleted %q, want %q; queue %+v", f.deletedIDs(), c.deleted, a.Queue.Items())
			}
		})
	}
}

// Two films that differ only by the year in the title are two queue entries, each with its own watchers.
func TestQueueKeepsMoviesWithTheYearInTheTitleApart(t *testing.T) {
	a, f, _ := movieApp(t)
	watchMovie(a, "alice", "Runner (2026)", 0, 0, 26*time.Hour)
	watchMovie(a, "mallox", "Runner (2001)", 0, 0, 25*time.Hour)
	if items := a.Queue.Items(); len(items) != 2 {
		t.Fatalf("queue %+v, want 2 entries", items)
	}
	a.ProcessDue()
	if f.deletedIDs() != "" {
		t.Fatalf("deleted %q: its owner watched the other film", f.deletedIDs())
	}
}

func TestMovieDeletionOff(t *testing.T) {
	a, f, _ := movieApp(t)
	a.Config.MovieDeleteUsers = nil
	watchMovie(a, "mallox", "Runner", 2026, 1377237, 30*time.Hour)
	a.ProcessDue()
	if f.deletedIDs() != "" || len(a.Queue.Items()) != 0 {
		t.Fatalf("without MOVIE_DELETE_USERS nothing is queued or deleted: deleted %q, queue %+v", f.deletedIDs(), a.Queue.Items())
	}
}

func TestMovieDeletionDryRun(t *testing.T) {
	a, f, _ := movieApp(t)
	a.Config.DryRun = true
	watchMovie(a, "mallox", "Runner", 2026, 1377237, 30*time.Hour)
	a.ProcessDue()
	if f.deletedIDs() != "" {
		t.Fatalf("dry run deleted %q", f.deletedIDs())
	}
	wantHandledAfterDryRun(t, a, 1)
	if f.deletedIDs() != "1" {
		t.Fatalf("after the dry run: deleted %q, want Runner (1)", f.deletedIDs())
	}
}

func TestMovieWebhooksCarryTmdb(t *testing.T) {
	a, _, _ := movieApp(t)
	rec := httptest.NewRecorder()
	a.handleJellyfin(rec, jellyfinRequest(`{"NotificationType":"PlaybackStop","ItemType":"Movie","Name":"Runner","Year":2026,`+
		`"Provider_tmdb":"1377237","PlayedToCompletion":true,"NotificationUsername":"mallox"}`))
	rec = httptest.NewRecorder()
	a.handlePlex(rec, plexRequest(t, `{"event":"media.scrobble","Account":{"title":"mallocator"},"Metadata":{"type":"movie",`+
		`"title":"Masterplan","year":2026,"guid":"plex://movie/5d776","Guid":[{"id":"imdb://tt1"},{"id":"tmdb://444"}]}}`))
	var got []string
	for _, it := range a.Queue.Items() {
		got = append(got, fmt.Sprintf("%s tmdb %d by %s", it, it.TmdbID, it.Watchers[0].User))
	}
	sort.Strings(got) // queued at the same moment: no fixed order
	want := "Masterplan (2026) tmdb 444 by mallocator|Runner (2026) tmdb 1377237 by mallox"
	if strings.Join(got, "|") != want {
		t.Fatalf("queue %q, want %q", strings.Join(got, "|"), want)
	}
}

// Jellyfin lists a film's extras as Video, often with the film's title and year, and an Episode without a series carries
// an episode's TMDB id: watching one must not delete the film it resembles.
func TestJellyfinItemsThatAreNoMoviesKeepTheFilm(t *testing.T) {
	for name, tc := range map[string]struct {
		itemType, title string
		year            int
		tmdb            string
		deleted         string
		marker          string
	}{
		"movie":                       {"Movie", "Runner", 2026, "1377237", "1", "Runner.json"},
		"video without id and year":   {"Video", "Runner", 0, "", "", "Runner.json"},
		"video with the film's year":  {"Video", "Runner", 2026, "", "", "Runner.json"},
		"episode without a series":    {"Episode", "Pilot", 0, "1377237", "", "Pilot.json"},
		"episode named like the film": {"Episode", "Runner", 2026, "", "", "Runner.json"},
	} {
		item := map[string]any{"Id": "x", "Type": tc.itemType, "Name": tc.title, "ProviderIds": map[string]string{"Tmdb": tc.tmdb}}
		hook := map[string]any{"NotificationType": "PlaybackStop", "ItemType": tc.itemType, "Name": tc.title,
			"Provider_tmdb": tc.tmdb, "PlayedToCompletion": true, "NotificationUsername": "mallox"}
		if tc.year != 0 {
			item["ProductionYear"], hook["Year"] = tc.year, tc.year
		}
		check := func(t *testing.T, a *App, f *fakeRadarrMovies) {
			t.Helper()
			if got := len(a.Queue.Items()); (got == 1) != (tc.deleted != "") {
				t.Errorf("queue %+v", a.Queue.Items())
			}
			later := time.Now().Add(30 * time.Hour)
			a.Now = func() time.Time { return later }
			a.ProcessDue()
			if f.deletedIDs() != tc.deleted {
				t.Errorf("deleted %q, want %q", f.deletedIDs(), tc.deleted)
			}
		}
		t.Run("webhook "+name, func(t *testing.T) {
			a, f, _ := movieApp(t)
			body, _ := json.Marshal(hook)
			a.handleJellyfin(httptest.NewRecorder(), jellyfinRequest(string(body)))
			if _, err := os.Stat(filepath.Join(a.Config.OutputDir, tc.marker)); err != nil {
				t.Errorf("marker file: %v", err)
			}
			check(t, a, f)
		})
		t.Run("poll "+name, func(t *testing.T) {
			a, f, _ := movieApp(t)
			item["UserData"] = map[string]any{"LastPlayedDate": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)}
			jf, _ := (&fakeServers{jellyfin: []map[string]any{item}}).start(t)
			a.Config.WatchedLookback, a.Config.WatchedMaxAge, a.Config.WatchedBurstMax = 48*time.Hour, 4*time.Hour, 3
			a.Config.WatchedSeenFile = filepath.Join(t.TempDir(), "seen.json")
			if err := os.WriteFile(a.Config.WatchedSeenFile, []byte("{}"), 0o644); err != nil { // not the first run
				t.Fatal(err)
			}
			a.Jellyfin = NewJellyfin(jf.URL, "k")
			a.WatchedPoll()
			a.Jellyfin = nil // the fake has no sessions: the playing check would keep every film
			check(t, a, f)
		})
	}
}

func TestQueueFileKeepsMovies(t *testing.T) {
	a, _, _ := movieApp(t)
	watchMovie(a, "mallox", "Runner", 2026, 1377237, time.Hour)
	q, err := LoadQueue(a.Queue.path)
	if err != nil {
		t.Fatal(err)
	}
	items := q.Items()
	if len(items) != 1 || items[0].Kind != "movie" || items[0].TmdbID != 1377237 || items[0].String() != "Runner (2026)" {
		t.Fatalf("reloaded %+v", items)
	}
}

func TestWatchedPollQueuesMovies(t *testing.T) {
	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			json.NewEncoder(w).Encode([]map[string]string{{"Id": "u1", "Name": "mallox"}})
		case strings.HasSuffix(r.URL.Path, "/Items") && r.URL.Query().Get("IncludeItemTypes") == "Movie,Video":
			json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{
				{"Id": "m1", "Type": "Movie", "Name": "Runner", "ProductionYear": 2026, "ProviderIds": map[string]string{"Tmdb": "1377237"},
					"UserData": map[string]any{"LastPlayedDate": now.Add(-time.Hour).Format(time.RFC3339Nano)}},
			}})
		default:
			json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		}
	}))
	defer jf.Close()
	dir := t.TempDir()
	q, _ := LoadQueue(filepath.Join(dir, "pending.json"))
	os.WriteFile(filepath.Join(dir, "seen.json"), []byte("{}"), 0644) // not the first run
	a := &App{Config: Config{WatchedLookback: 48 * time.Hour, WatchedMaxAge: 4 * time.Hour, WatchedBurstMax: 3,
		WatchedSeenFile: filepath.Join(dir, "seen.json"), GracePeriod: 24 * time.Hour, MovieDeleteUsers: []string{"1-mallox"}},
		Queue: q, Jellyfin: NewJellyfin(jf.URL, "k"), Now: func() time.Time { return now }}
	a.WatchedPoll()
	items := a.Queue.Items()
	if len(items) != 1 || items[0].Kind != "movie" || items[0].TmdbID != 1377237 || items[0].Source != "jellyfin-poll" {
		t.Fatalf("queue %+v", items)
	}
}

// Plex items carry "guid" (a string) next to "Guid"; v2.18.0 failed on that, so every poll with a watched movie
// (and every Plex webhook) was rejected.
func TestPlexWatchedMoviesWithGuidString(t *testing.T) {
	now := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/library/sections" {
			json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Directory": []map[string]string{{"key": "1", "type": "movie"}}}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []map[string]any{
			{"ratingKey": "7", "type": "movie", "title": "Genius", "year": 2016, "lastViewedAt": now.Add(-time.Hour).Unix(),
				"viewCount": 1, "guid": "plex://movie/5d776", "Guid": []map[string]string{{"id": "imdb://tt1"}, {"id": "tmdb://339397"}}},
		}}})
	}))
	defer px.Close()
	got, err := NewPlex(px.URL, "/volume1/Video").WatchedMovies(now.Add(-48 * time.Hour))
	if err != nil || len(got) != 1 || got[0].TmdbID != 339397 || got[0].Title != "Genius" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// playingServer is a media server that can be asked whether it plays a file; playing and idle are its answers.
type playingServer struct {
	name, path, playing, idle string
	use                       func(a *App, url string)
}

// playingServers are Plex and Jellyfin, playing file or nothing.
func playingServers(file string) []playingServer {
	return []playingServer{
		{"plex", "/status/sessions", `{"MediaContainer":{"Metadata":[{"Media":[{"Part":[{"file":"` + file + `"}]}]}]}}`,
			`{"MediaContainer":{"size":0}}`, func(a *App, url string) { a.Plex = NewPlex(url, "/data") }},
		{"jellyfin", "/Sessions", `[{"NowPlayingItem":{"Path":"` + file + `"}}]`, `[]`,
			func(a *App, url string) { a.Jellyfin = NewJellyfin(url, "k") }},
	}
}

// start runs the server for a; answer gives the status and body for each request.
func (s playingServer) start(t *testing.T, a *App, answer func() (int, string)) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != s.path {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		status, body := answer()
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	s.use(a, srv.URL)
}

// A server that doesn't answer the playing check may be playing the movie: it stays, however long that takes, until
// every configured server says it isn't.
func TestMovieWaitsForPlayingCheck(t *testing.T) {
	failures := []struct {
		name, body string
		status     int
	}{
		{"503", "", http.StatusServiceUnavailable},
		{"401", "", http.StatusUnauthorized},
		{"broken answer", `{"MediaContainer":`, http.StatusOK},
	}
	for _, s := range playingServers("/data/Runner (2026) (WEBDL-1080p).mkv") {
		for _, fail := range failures {
			t.Run(s.name+" "+fail.name, func(t *testing.T) {
				status, body := fail.status, fail.body
				a, f, _ := movieApp(t)
				s.start(t, a, func() (int, string) { return status, body })
				watchMovie(a, "mallox", "Runner", 2026, 1377237, 30*time.Hour)
				kept := func(when string) {
					t.Helper()
					items := a.Queue.Items()
					if f.deletedIDs() != "" || len(items) != 1 || items[0].Attempts != 0 {
						t.Fatalf("%s: deleted %q, queue %+v; want it queued without attempts", when, f.deletedIDs(), items)
					}
				}
				for range maxAttempts + 1 {
					a.ProcessDue()
				}
				kept("no answer")
				status, body = http.StatusOK, s.playing
				a.ProcessDue()
				kept("playing")
				body = s.idle
				a.ProcessDue()
				if f.deletedIDs() != "1" || len(a.Queue.Items()) != 0 {
					t.Fatalf("idle: deleted %q, queue %+v; want it deleted", f.deletedIDs(), a.Queue.Items())
				}
			})
		}
	}
}

// favoriteApp is movieApp with mallox's Jellyfin favourites, as the JSON of their items.
func favoriteApp(t *testing.T, favorites string) (*App, *fakeRadarrMovies) {
	t.Helper()
	a, f, _ := movieApp(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users":
			w.Write([]byte(`[{"Id":"u1","Name":"mallox"}]`))
		case "/Users/u1/Items":
			if !strings.Contains(r.URL.Query().Get("Fields"), "Path") {
				t.Errorf("Jellyfin leaves the path out unless asked: %s", r.URL.RawQuery)
			}
			fmt.Fprintf(w, `{"Items":[%s]}`, favorites)
		default:
			w.Write([]byte(`[]`)) // no sessions
		}
	}))
	t.Cleanup(srv.Close)
	a.Jellyfin = NewJellyfin(srv.URL, "k")
	a.Config.JellyfinArchiveUsers = []string{"mallox"}
	a.Config.MovieArchiveTag = "no such tag"
	a.Config.MovieArchiveDir = t.TempDir()
	return a, f
}

// A ♥ on a movie Jellyfin has no TMDB id for counts too: matched by file name, else by title and year.
func TestFavoriteWithoutTmdbIsArchived(t *testing.T) {
	for name, tc := range map[string]struct{ favorite, deleted, archived string }{
		"title and year":      {`{"Name":"Runner","ProductionYear":2026,"ProviderIds":{}}`, "", "1"},
		"year in the name":    {`{"Name":"runner (2026)"}`, "", "1"},
		"no year":             {`{"Name":"Runner"}`, "", "1"},
		"empty TMDB id":       {`{"Name":"Runner","ProductionYear":2026,"ProviderIds":{"Tmdb":""}}`, "", "1"},
		"file name":           {`{"Name":"x","Path":"/media/Runner (2026)/runner (2026) (WEBDL-1080p).mkv"}`, "", "1"},
		"file before title":   {`{"Name":"Masterplan","Path":"/media/Runner (2026) (WEBDL-1080p).mkv"}`, "", "1"},
		"another year":        {`{"Name":"Runner","ProductionYear":1987}`, "1", ""},
		"not in Radarr":       {`{"Name":"Heat","ProductionYear":1995,"Path":"/archive/Heat (1995).mkv"}`, "1", ""},
		"another TMDB id":     {`{"Name":"Runner","ProductionYear":2026,"ProviderIds":{"Tmdb":"5"}}`, "1", ""},
		"no favourite at all": {``, "1", ""},
	} {
		t.Run(name, func(t *testing.T) {
			a, f := favoriteApp(t, tc.favorite)
			watchMovie(a, "mallox", "Runner", 2026, 1377237, 25*time.Hour)
			a.ProcessDue()
			if f.deletedIDs() != tc.deleted || len(a.Queue.Items()) != 0 {
				t.Fatalf("after watching: deleted %q, want %q; queue %+v", f.deletedIDs(), tc.deleted, a.Queue.Items())
			}
			f.deleted = nil
			a.ArchiveMovies()
			files, _ := os.ReadDir(a.Config.MovieArchiveDir)
			if f.deletedIDs() != tc.archived || (len(files) == 1) != (tc.archived != "") {
				t.Fatalf("archived %q as %v, want %q", f.deletedIDs(), files, tc.archived)
			}
		})
	}
}

// A ♥ that could mean more than one movie keeps them all, watched ones queued, until Jellyfin tells which it is.
func TestUnclearFavoriteKeepsMovies(t *testing.T) {
	a, f := favoriteApp(t, `{"Name":"Runner","Path":"/media/loose.mkv"}`)
	f.movies[3]["title"], f.movies[3]["year"] = "Runner", 1987
	before, logged := counterValue(gaveUpSeries), captureLog(t)
	watchMovie(a, "mallox", "Runner", 2026, 1377237, 25*time.Hour)
	checkOften(a)
	wantStillQueued(t, a, before)
	if !strings.Contains(logged.String(), `favourite "Runner" (/media/loose.mkv)`) {
		t.Errorf("the log of the cleanup doesn't name the favourite:\n%s", logged)
	}
	logged.Reset()
	a.ArchiveMovies()
	if !strings.Contains(logged.String(), `favourite "Runner" (/media/loose.mkv)`) {
		t.Errorf("the log of the archive step doesn't name the favourite:\n%s", logged)
	}
	if files, _ := os.ReadDir(a.Config.MovieArchiveDir); f.deletedIDs() != "" || len(files) != 0 {
		t.Fatalf("removed %q, archived %v", f.deletedIDs(), files)
	}

	f.movies[3]["title"] = "Masterplan"
	a.ProcessDue()
	a.ArchiveMovies()
	if f.deletedIDs() != "1" || len(a.Queue.Items()) != 0 {
		t.Fatalf("once clear: archived %q, queue %+v", f.deletedIDs(), a.Queue.Items())
	}
}
