package main

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const gaveUpSeries = `curator_actions_total{action="cleanup_gave_up"}`
const archivedSeries = `curator_actions_total{action="episode_archived"}`

func counterValue(series string) float64 {
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	return metrics.counters[series]
}

// captureLog collects what is logged until the test ends.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

// checkOften runs more checks than an item has attempts.
func checkOften(a *App) {
	for range maxAttempts + 2 {
		a.ProcessDue()
	}
}

// wantStillQueued fails unless one item is queued with no attempt used and nothing was given up since before.
func wantStillQueued(t *testing.T, a *App, before float64) {
	t.Helper()
	items := a.Queue.Items()
	if len(items) != 1 || items[0].Attempts != 0 {
		t.Fatalf("an outage must keep the item and its attempts: %+v", items)
	}
	if got := counterValue(gaveUpSeries); got != before {
		t.Fatalf("give-ups %v, want %v", got, before)
	}
}

func TestSonarrOutageKeepsEpisode(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for _, tc := range []struct {
		name string
		fail func(a *App, fs *fakeSonarr)
	}{
		{"answers 500", func(_ *App, fs *fakeSonarr) { fs.fail = true }},
		{"connection refused", func(a *App, _ *fakeSonarr) { a.Sonarr.BaseURL = closed.URL }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, fs := appWithSonarr(t)
			url, before := a.Sonarr.BaseURL, counterValue(gaveUpSeries)
			tc.fail(a, fs)
			watch(a, "The Simpsons", 38, 2, 25*time.Hour)
			checkOften(a)
			wantStillQueued(t, a, before)

			fs.fail, a.Sonarr.BaseURL = false, url
			a.ProcessDue()
			if len(a.Queue.Items()) != 0 || len(fs.deleted) != 1 {
				t.Fatalf("after the outage: queue %+v, deleted %v", a.Queue.Items(), fs.deleted)
			}
		})
	}
}

// Sonarr answers the lookups but not the unmonitor call: deleting the file anyway would leave a monitored episode
// without a file, which the upgrade search downloads again.
func TestUnmonitorOutageKeepsFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		series  string
		episode [2]int
		fail    func(a *App, fs *fakeSonarr)
	}{
		{"delete, 500", "The Simpsons", [2]int{38, 2}, func(_ *App, fs *fakeSonarr) { fs.unmonitorStatus = 500 }},
		{"delete, 503", "The Simpsons", [2]int{38, 2}, func(_ *App, fs *fakeSonarr) { fs.unmonitorStatus = 503 }},
		{"delete, timeout", "The Simpsons", [2]int{38, 2}, func(a *App, fs *fakeSonarr) {
			a.Sonarr.Client.Timeout, fs.unmonitorDelay = 20*time.Millisecond, 30*time.Millisecond
			fs.unmonitorStatus = 503 // nobody reads it: the change must not count as made
		}},
		{"archive, 503", "Futurama", [2]int{11, 10}, func(_ *App, fs *fakeSonarr) { fs.unmonitorStatus = 503 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, fs := appWithSonarr(t)
			logs := captureLog(t)
			before, archived := counterValue(gaveUpSeries), counterValue(archivedSeries)
			timeout := a.Sonarr.Client.Timeout
			tc.fail(a, fs)
			watch(a, tc.series, tc.episode[0], tc.episode[1], 25*time.Hour)
			checkOften(a)
			wantStillQueued(t, a, before)
			fs.mu.Lock()
			if slices.Contains(fs.calls, "delete") {
				t.Errorf("deleted without unmonitoring: %v", fs.calls)
			}
			fs.unmonitorStatus, fs.unmonitorDelay = 0, 0
			fs.mu.Unlock()
			if strings.Contains(logs.String(), "unmonitored") {
				t.Errorf("the log says unmonitored:\n%s", logs)
			}
			if got := counterValue(archivedSeries); got != archived {
				t.Errorf("counted %v archived episodes before one was finished", got-archived)
			}

			a.Sonarr.Client.Timeout = timeout
			a.ProcessDue()
			if len(a.Queue.Items()) != 0 || len(fs.deleted) != 1 || len(fs.unmonitor) == 0 {
				t.Fatalf("after the outage: queue %+v, deleted %v, unmonitored %v", a.Queue.Items(), fs.deleted, fs.unmonitor)
			}
			if !strings.Contains(logs.String(), "unmonitored") {
				t.Errorf("the log doesn't say unmonitored:\n%s", logs)
			}
		})
	}
}

// An unmonitor call Sonarr refuses (not an outage) uses an attempt; the file stays.
func TestRefusedUnmonitorCountsAttempt(t *testing.T) {
	a, fs := appWithSonarr(t)
	fs.unmonitorStatus = http.StatusBadRequest
	watch(a, "The Simpsons", 38, 2, 25*time.Hour)
	a.ProcessDue()
	if items := a.Queue.Items(); len(items) != 1 || items[0].Attempts != 1 || len(fs.deleted) != 0 {
		t.Fatalf("queue %+v, deleted %v", items, fs.deleted)
	}
}

// The delete fails after the unmonitoring worked: the next check does both again and finishes.
func TestDeleteFailsAfterUnmonitor(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		attempts int
	}{
		{"500: can't remove this file", 500, 1},
		{"503: an outage", 503, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, fs := appWithSonarr(t)
			fs.deleteStatus = tc.status
			watch(a, "Futurama", 11, 10, 25*time.Hour)
			a.ProcessDue()
			if items := a.Queue.Items(); len(items) != 1 || items[0].Attempts != tc.attempts {
				t.Fatalf("after the failed delete: queue %+v, want %d attempts", items, tc.attempts)
			}
			fs.deleteStatus = 0
			a.ProcessDue()
			if len(a.Queue.Items()) != 0 || len(fs.deleted) != 1 {
				t.Fatalf("next check: queue %+v, deleted %v", a.Queue.Items(), fs.deleted)
			}
			if want := []string{"unmonitor", "delete", "unmonitor", "delete"}; !slices.Equal(fs.calls, want) {
				t.Fatalf("calls %v, want %v", fs.calls, want)
			}
		})
	}
}

func TestRadarrOutageKeepsMovie(t *testing.T) {
	a, f, _ := movieApp(t)
	url, before := a.Radarr.BaseURL, counterValue(gaveUpSeries)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	a.Radarr.BaseURL = closed.URL
	watchMovie(a, "mallox", "Runner", 2026, 1377237, 25*time.Hour)
	checkOften(a)
	wantStillQueued(t, a, before)

	a.Radarr.BaseURL = url
	a.ProcessDue()
	if f.deletedIDs() != "1" || len(a.Queue.Items()) != 0 {
		t.Fatalf("after the outage: deleted %q, queue %+v", f.deletedIDs(), a.Queue.Items())
	}
}

func TestJellyfinOutageKeepsMovie(t *testing.T) {
	a, f, _ := movieApp(t)
	down, before := true, counterValue(gaveUpSeries)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/Users":
			w.Write([]byte(`[{"Id":"u1","Name":"mallox"}]`))
		case "/Users/u1/Items":
			w.Write([]byte(`{"Items":[]}`)) // no favourites
		default:
			w.Write([]byte(`[]`)) // no sessions
		}
	}))
	defer srv.Close()
	a.Jellyfin = NewJellyfin(srv.URL, "k")
	a.Config.JellyfinArchiveUsers = []string{"mallox"}
	watchMovie(a, "mallox", "Runner", 2026, 1377237, 25*time.Hour)
	checkOften(a)
	wantStillQueued(t, a, before)

	down = false
	a.ProcessDue()
	if f.deletedIDs() != "1" || len(a.Queue.Items()) != 0 {
		t.Fatalf("after the outage: deleted %q, queue %+v", f.deletedIDs(), a.Queue.Items())
	}
}

// A name in JELLYFIN_ARCHIVE_USERS that Jellyfin doesn't have hides that user's favourites: the movie stays queued
// until the setting is fixed.
func TestUnknownArchiveUserKeepsMovie(t *testing.T) {
	for name, tc := range map[string]struct{ favourites, deleted string }{
		"favourite":     {`{"Items":[{"ProviderIds":{"Tmdb":"1377237"}}]}`, ""},
		"not favourite": {`{"Items":[]}`, "1"},
	} {
		t.Run(name, func(t *testing.T) {
			a, f, _ := movieApp(t)
			before, logged := counterValue(gaveUpSeries), captureLog(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/Users":
					w.Write([]byte(`[{"Id":"u1","Name":"mallox"},{"Id":"u2","Name":"alice"}]`))
				case "/Users/u1/Items":
					w.Write([]byte(tc.favourites))
				case "/Users/u2/Items":
					w.Write([]byte(`{"Items":[]}`))
				default:
					w.Write([]byte(`[]`)) // no sessions
				}
			}))
			defer srv.Close()
			a.Jellyfin = NewJellyfin(srv.URL, "k")
			a.Config.JellyfinArchiveUsers = []string{"alice", "malox"}
			watchMovie(a, "mallox", "Runner", 2026, 1377237, 25*time.Hour)
			checkOften(a)
			wantStillQueued(t, a, before)
			if f.deletedIDs() != "" {
				t.Fatalf("deleted %q with an unknown archive user", f.deletedIDs())
			}
			if !strings.Contains(logged.String(), `no such Jellyfin user: "malox"`) {
				t.Fatalf("the log doesn't name the unknown user:\n%s", logged)
			}

			a.Config.JellyfinArchiveUsers = []string{"alice", "Mallox"}
			a.ProcessDue()
			if f.deletedIDs() != tc.deleted || len(a.Queue.Items()) != 0 {
				t.Fatalf("after fixing the name: deleted %q, queue %+v", f.deletedIDs(), a.Queue.Items())
			}
		})
	}
}

func TestArchiveImporterOutageKeepsEpisode(t *testing.T) {
	a, fs := appWithSonarr(t)
	before := counterValue(gaveUpSeries)
	t.Setenv("ARCHIVE_IMPORT_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	watch(a, "Futurama", 11, 10, 25*time.Hour)
	checkOften(a)
	wantStillQueued(t, a, before)
	if len(fs.deleted) != 0 {
		t.Fatalf("deleted %v without a copy", fs.deleted)
	}
}

// A copy the archive refuses is the item's own failure: it uses up the attempts and the give-up is counted.
func TestRefusedArchiveCopyGivesUp(t *testing.T) {
	a, fs := appWithSonarr(t)
	before := counterValue(gaveUpSeries)
	dst := filepath.Join(a.Config.ArchiveDir, "Futurama", "Futurama - S11E10.mkv")
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("another file"), 0o644); err != nil {
		t.Fatal(err)
	}
	watch(a, "Futurama", 11, 10, 25*time.Hour)
	for range maxAttempts - 1 {
		a.ProcessDue()
	}
	if items := a.Queue.Items(); len(items) != 1 || items[0].Attempts != maxAttempts-1 {
		t.Fatalf("before the last attempt: %+v", items)
	}
	a.ProcessDue()
	if len(a.Queue.Items()) != 0 || len(fs.deleted) != 0 {
		t.Fatalf("queue %+v, deleted %v", a.Queue.Items(), fs.deleted)
	}
	if got := counterValue(gaveUpSeries); got != before+1 {
		t.Fatalf("give-ups %v, want %v", got, before+1)
	}
}

func TestArrErrorsThatAreOutages(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		status       int
		body         string
		outage       bool
	}{
		{"lookup 500", "GET", 500, "", true},
		{"lookup 404", "GET", 404, "", false},
		{"lookup 401", "GET", 401, "", false},
		{"answer breaks off", "GET", 200, `{"id":`, true},
		{"answer isn't JSON", "GET", 200, "<html>", false},
		{"delete 500: can't remove this file", "DELETE", 500, "", false},
		{"delete 503", "DELETE", 503, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			var out map[string]any
			err := NewArr(srv.URL, "k").do(tc.method, "/x", nil, &out)
			if err == nil || errors.Is(err, errOutage) != tc.outage {
				t.Fatalf("error %v, want outage %v", err, tc.outage)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		defer srv.Close()
		defer close(release)
		arr := NewArr(srv.URL, "k")
		arr.Client.Timeout = 20 * time.Millisecond
		if err := arr.do("GET", "/x", nil, nil); !errors.Is(err, errOutage) {
			t.Fatalf("error %v, want an outage", err)
		}
	})
}

// plexLibrary is a Plex that plays nothing and has the show with TVDB id 73871 in "Futurama Complete", the collection
// "Mission: Impossible Collection" up to film 7, and the film with TMDB id 949. Requests whose path starts with *broken get
// a 500; asked counts the library requests.
func plexLibrary(t *testing.T, a *App, broken *string) (asked *int) {
	t.Helper()
	answers := map[string]string{
		"/status/sessions": `{"MediaContainer":{"size":0}}`,
		"/library/sections": `{"MediaContainer":{"Directory":[{"key":"6","type":"show","Location":[{"path":"/data/Series"}]},
			{"key":"4","type":"movie","Location":[{"path":"/data/Movies"}]}]}}`,
		"/library/sections/6/all":         `{"MediaContainer":{"Metadata":[{"ratingKey":"5","Guid":[{"id":"tvdb://73871"}]}]}}`,
		"/library/metadata/5":             `{"MediaContainer":{"Metadata":[{"Location":[{"path":"/data/Series/Futurama Complete"}]}]}}`,
		"/library/sections/4/all":         `{"MediaContainer":{"Metadata":[{"Guid":[{"id":"tmdb://949"}]}]}}`,
		"/library/sections/4/collections": `{"MediaContainer":{"Metadata":[{"ratingKey":"9","title":"Mission: Impossible Collection"}]}}`,
		"/library/collections/9/children": `{"MediaContainer":{"Metadata":[{"year":2023,"Media":[{"Part":[{"file":"/data/Movies/Mission Impossible 7 - Dead Reckoning (2023).mkv"}]}]}]}}`,
	}
	asked = new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/library/") {
			*asked++
		}
		body, ok := answers[r.URL.Path]
		switch {
		case *broken != "" && strings.HasPrefix(r.URL.Path, *broken):
			http.Error(w, "boom", http.StatusInternalServerError)
		case !ok:
			http.NotFound(w, r)
		default:
			fmt.Fprint(w, body)
		}
	}))
	t.Cleanup(srv.Close)
	a.Plex = NewPlex(srv.URL, "/data")
	return asked
}

// An episode's folder in the archive is the one Plex has: while Plex can't say, the episode waits, without using up
// its attempts, whether Sonarr knows its file or it is found by name.
func TestEpisodeWaitsForPlexFolder(t *testing.T) {
	for _, byName := range []bool{false, true} {
		t.Run(fmt.Sprintf("found by name %v", byName), func(t *testing.T) {
			a, fs := appWithSonarr(t)
			fs.series[1]["tvdbId"] = 73871
			path := fs.files[21].Path
			if byName {
				fs.episodes[2] = nil
				a.Config.SearchDirs = []string{filepath.Dir(path)}
			}
			if err := os.MkdirAll(filepath.Join(a.Config.ArchiveDir, "Futurama Complete"), 0o755); err != nil {
				t.Fatal(err)
			}
			broken, before, logs := "/library/", counterValue(gaveUpSeries), captureLog(t)
			plexLibrary(t, a, &broken)
			watch(a, "Futurama", 11, 10, 25*time.Hour)
			checkOften(a)
			wantStillQueued(t, a, before)
			if got := filesBelow(t, a.Config.ArchiveDir); len(got) != 0 {
				t.Fatalf("copied %v without knowing the folder", got)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("source: %v", err)
			}
			if !strings.Contains(logs.String(), "folder in Plex") {
				t.Errorf("the log doesn't say why it waits:\n%s", logs)
			}

			broken = ""
			a.ProcessDue()
			if _, err := os.Stat(filepath.Join(a.Config.ArchiveDir, "Futurama Complete", filepath.Base(path))); err != nil {
				t.Errorf("archive: %v", err)
			}
			if _, err := os.Stat(path); err == nil || len(a.Queue.Items()) != 0 {
				t.Errorf("source still there (%v) or queue not empty: %+v", err, a.Queue.Items())
			}
		})
	}
}

// A show Plex answers about but doesn't have goes to Sonarr's folder name.
func TestEpisodeOfShowNotInPlex(t *testing.T) {
	a, fs := appWithSonarr(t)
	fs.series[1]["tvdbId"] = 1
	broken := ""
	plexLibrary(t, a, &broken)
	watch(a, "Futurama", 11, 10, 25*time.Hour)
	a.ProcessDue()
	if _, err := os.Stat(filepath.Join(a.Config.ArchiveDir, "Futurama", "Futurama - S11E10.mkv")); err != nil || len(fs.deleted) != 1 {
		t.Errorf("archive: %v, deleted %v", err, fs.deleted)
	}
}

func TestDeletedEpisodeNeedsNoPlexFolder(t *testing.T) {
	a, fs := appWithSonarr(t)
	fs.series[0]["tvdbId"] = 71663
	broken := "/library/"
	asked := plexLibrary(t, a, &broken)
	watch(a, "The Simpsons", 38, 2, 25*time.Hour)
	a.ProcessDue()
	if len(fs.deleted) != 1 || len(a.Queue.Items()) != 0 || *asked != 0 {
		t.Errorf("deleted %v, queue %+v, %d library requests", fs.deleted, a.Queue.Items(), *asked)
	}
}

// A movie waits while Plex can't list its collection (the name) or its films (whether to merge versions in Jellyfin).
func TestMovieWaitsForPlexLibrary(t *testing.T) {
	const mission = "Mission: Impossible - The Final Reckoning"
	for _, tc := range []struct {
		name, broken, title, collection string
		year, tmdb                      int
		want                            string
		merge                           bool
	}{
		{"collection", "/library/sections/4/collections", mission, "Mission: Impossible Collection", 2025, 575265,
			"Mission Impossible 8 - The Final Reckoning (2025).mkv", false},
		{"owned films", "/library/sections/4/all", "Heat", "", 1995, 949, "Heat (1995).mkv", true},
		{"nothing fails, collection not in Plex", "", "Dune", "Dune Collection", 2021, 438631, "Dune (2021).mkv", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, f, _ := movieApp(t)
			a.Config.MovieArchiveDir = t.TempDir()
			movie := f.movies[1] // tagged for the archive
			movie["title"], movie["year"], movie["tmdbId"] = tc.title, tc.year, tc.tmdb
			movie["collection"] = map[string]any{"title": tc.collection}
			for i, year := range []int{1996, 2000, 2006, 2011, 2015, 2018, 2023} {
				f.collection = append(f.collection, collectionFilm{TmdbID: i + 1, Year: year})
			}
			f.collection = append(f.collection, collectionFilm{TmdbID: tc.tmdb, Year: tc.year})
			broken, logs := tc.broken, captureLog(t)
			plexLibrary(t, a, &broken)
			if broken != "" {
				a.ArchiveMovies()
				wantArchive(t, a)
				if f.deletedIDs() != "" {
					t.Fatalf("removed %q from Radarr", f.deletedIDs())
				}
				if !strings.Contains(logs.String(), "trying again later") {
					t.Errorf("the log doesn't say that it waits:\n%s", logs)
				}
				broken = ""
			}
			a.ArchiveMovies()
			wantArchive(t, a, tc.want+"=movie")
			if f.deletedIDs() != "2" {
				t.Errorf("removed %q from Radarr, want 2", f.deletedIDs())
			}
			var merges []string
			for name := range a.mergeLog().items {
				merges = append(merges, name)
			}
			if slices.Contains(merges, tc.want) != tc.merge {
				t.Errorf("pending merges %v, want this film there: %v", merges, tc.merge)
			}
		})
	}
}
