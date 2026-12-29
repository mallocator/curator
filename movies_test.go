package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestArchiveMoviesMovesTaggedMovies(t *testing.T) {
	dl := t.TempDir()
	write := func(p, s string) string {
		full := filepath.Join(dl, p)
		os.MkdirAll(filepath.Dir(full), 0755)
		os.WriteFile(full, []byte(s), 0644)
		return full
	}
	keep := write("ravi/movies/Heat (1995)/Heat (1995) (Bluray-1080p).mkv", "movie")
	write("ravi/movies/Heat (1995)/Heat (1995) (Bluray-1080p).en.srt", "sub")
	write("ravi/movies/Heat (1995)/Heat (1995) (Bluray-1080p).nfo", "junk")
	other := write("ravi/movies/Other (2020)/Other (2020).mkv", "other")

	var mu sync.Mutex
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/api/v3/tag":
			json.NewEncoder(w).Encode([]SonarrTag{{ID: 3, Label: "1-mallox"}, {ID: 9, Label: "archive"}})
		case r.URL.Path == "/api/v3/movie" && r.Method == http.MethodGet:
			json.NewEncoder(w).Encode([]map[string]any{
				{"id": 1, "title": "Heat", "year": 1995, "tags": []int{3, 9}, "hasFile": true, "movieFile": map[string]any{"path": keep, "size": 5}},
				{"id": 2, "title": "Other", "year": 2020, "tags": []int{3}, "hasFile": true, "movieFile": map[string]any{"path": other, "size": 5}},
				{"id": 3, "title": "Waiting", "year": 2026, "tags": []int{9}, "hasFile": false},
			})
		case strings.HasPrefix(r.URL.Path, "/api/v3/movie/") && r.Method == http.MethodDelete:
			if r.URL.Query().Get("deleteFiles") != "true" || r.URL.Query().Get("addImportExclusion") != "true" {
				t.Errorf("delete query %s", r.URL.RawQuery)
			}
			deleted = append(deleted, strings.TrimPrefix(r.URL.Path, "/api/v3/movie/"))
		case r.URL.Path == "/api/v3/queue":
			w.Write([]byte("{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newTestApp(t)
	a.Radarr = NewArr(srv.URL, "k")
	a.Config.MovieArchiveDir = t.TempDir()
	a.Config.MovieArchiveTag = "archive"
	a.Config.DeleteRoots = []string{dl}

	a.Config.DryRun = true
	a.ArchiveMovies()
	if len(deleted) != 0 {
		t.Fatal("dry run deleted")
	}
	a.Config.DryRun = false
	a.ArchiveMovies()
	for _, f := range []string{"Heat (1995).mkv", "Heat (1995).en.srt"} { // archive names: no Radarr quality suffix
		if _, err := os.Stat(filepath.Join(a.Config.MovieArchiveDir, f)); err != nil {
			t.Errorf("%s not archived: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(a.Config.MovieArchiveDir, "Heat (1995).nfo")); err == nil {
		t.Error("only the movie and its subtitles go to the archive")
	}
	if strings.Join(deleted, ",") != "1" {
		t.Errorf("removed from Radarr: %v, want only the tagged movie with a file", deleted)
	}

	// a movie outside the delete roots is left alone entirely
	deleted = nil
	a.Config.DeleteRoots = []string{"/downloads"}
	os.RemoveAll(a.Config.MovieArchiveDir)
	os.MkdirAll(a.Config.MovieArchiveDir, 0755)
	a.ArchiveMovies()
	if len(deleted) != 0 {
		t.Errorf("deleted %v outside the delete roots", deleted)
	}
	if entries, _ := os.ReadDir(a.Config.MovieArchiveDir); len(entries) != 0 {
		t.Error("copied although the source can't be removed")
	}
}

func TestArchiveNameClashCopiesNothing(t *testing.T) {
	a := newTestApp(t)
	a.Config.MovieArchiveDir = t.TempDir()
	src := filepath.Join(t.TempDir(), "Heat (1995).mkv")
	os.WriteFile(src, []byte("new copy"), 0644)
	os.WriteFile(filepath.Join(a.Config.MovieArchiveDir, "Heat (1995) [SD].mkv"), []byte("old"), 0644)
	if err := copyToArchive([]string{src}, filepath.Join(a.Config.MovieArchiveDir, "Heat (1995) [SD]")); err == nil {
		t.Error("a different file with the same name must not be overwritten")
	} else if !strings.Contains(err.Error(), "Heat (1995) [SD].mkv") {
		t.Errorf("%q doesn't name the archive file in the way", err)
	}
	if b, _ := os.ReadFile(filepath.Join(a.Config.MovieArchiveDir, "Heat (1995) [SD].mkv")); string(b) != "old" {
		t.Error("archive file changed")
	}
}

func TestArchiveMoviesFromJellyfinFavorites(t *testing.T) {
	dl := t.TempDir()
	mk := func(p string) string {
		full := filepath.Join(dl, p)
		os.MkdirAll(filepath.Dir(full), 0755)
		os.WriteFile(full, []byte("x"), 0644)
		return full
	}
	heat := mk("ravi/movies/Heat (1995)/Heat (1995).mkv")
	other := mk("alice/movies/Lee (2024)/Lee (2024).mkv")
	var mu sync.Mutex
	var deleted []string
	radarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/api/v3/tag":
			json.NewEncoder(w).Encode([]SonarrTag{{ID: 3, Label: "1-mallox"}}) // no archive tag at all
		case r.URL.Path == "/api/v3/movie" && r.Method == http.MethodGet:
			json.NewEncoder(w).Encode([]map[string]any{
				{"id": 1, "tmdbId": 949, "title": "Heat", "year": 1995, "tags": []int{3}, "hasFile": true, "movieFile": map[string]any{"path": heat}},
				{"id": 2, "tmdbId": 1, "title": "Lee", "year": 2024, "tags": []int{}, "hasFile": true, "movieFile": map[string]any{"path": other}},
			})
		case strings.HasPrefix(r.URL.Path, "/api/v3/movie/") && r.Method == http.MethodDelete:
			deleted = append(deleted, strings.TrimPrefix(r.URL.Path, "/api/v3/movie/"))
		case r.URL.Path == "/api/v3/queue":
			w.Write([]byte("{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer radarr.Close()
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), `Token="jk"`) {
			t.Errorf("auth %q", r.Header.Get("Authorization"))
		}
		switch {
		case r.URL.Path == "/Users":
			json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "mallox"}, {"Id": "u2", "Name": "Alice"}})
		case r.URL.Path == "/Users/u1/Items" && r.URL.Query().Get("Filters") == "IsFavorite":
			json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"ProviderIds": map[string]string{"Tmdb": "949"}}}})
		case r.URL.Path == "/Users/u2/Items":
			json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"ProviderIds": map[string]string{"Tmdb": "1"}}}})
		case r.URL.Path == "/Sessions":
			w.Write([]byte("[]"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer jf.Close()

	a := newTestApp(t)
	a.Radarr = NewArr(radarr.URL, "k")
	a.Jellyfin = NewJellyfin(jf.URL, "jk")
	a.Config.JellyfinArchiveUsers = []string{"mallox"}
	a.Config.MovieArchiveDir = t.TempDir()
	a.Config.MovieArchiveTag = "archive"
	a.Config.DeleteRoots = []string{dl}
	a.ArchiveMovies()
	if strings.Join(deleted, ",") != "1" {
		t.Errorf("archived %v, want only mallox's favourite (Alice's favourites don't count)", deleted)
	}
	if _, err := os.Stat(filepath.Join(a.Config.MovieArchiveDir, "Heat (1995).mkv")); err != nil {
		t.Error(err)
	}
}

// retryApp archives one tagged movie ("Heat", 1995) with a subtitle. Radarr's DELETE answers 500 the first failDeletes
// times; gone reports whether it removed the movie.
func retryApp(t *testing.T, failDeletes int) (a *App, gone func() bool) {
	t.Helper()
	dl := t.TempDir()
	movie := filepath.Join(dl, "Heat (1995) (Bluray-1080p).mkv")
	writeTestFile(t, movie, "movie")
	writeTestFile(t, filepath.Join(dl, "Heat (1995) (Bluray-1080p).en.srt"), "sub")
	var mu sync.Mutex
	removed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/api/v3/tag":
			json.NewEncoder(w).Encode([]SonarrTag{{ID: 9, Label: "archive"}})
		case r.Method == http.MethodDelete && failDeletes > 0:
			failDeletes--
			http.Error(w, "database is locked", http.StatusInternalServerError)
		case r.Method == http.MethodDelete:
			removed = true
		case r.URL.Path == "/api/v3/queue":
			w.Write([]byte("{}"))
		case removed:
			w.Write([]byte("[]"))
		default:
			json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "tmdbId": 949, "title": "Heat", "year": 1995, "tags": []int{9}, "hasFile": true,
				"movieFile": map[string]any{"path": movie}}})
		}
	}))
	t.Cleanup(srv.Close)
	a = newTestApp(t)
	a.Radarr = NewArr(srv.URL, "k")
	a.Config.MovieArchiveDir = t.TempDir()
	a.Config.MovieArchiveTag = "archive"
	a.Config.DeleteRoots = []string{dl}
	return a, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return removed
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// wantArchive checks that the movie archive holds exactly these files, as name=content.
func wantArchive(t *testing.T, a *App, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(a.Config.MovieArchiveDir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(a.Config.MovieArchiveDir, e.Name()))
		got = append(got, e.Name()+"="+string(b))
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("archive holds %q, want %q", got, want)
	}
}

func TestArchiveMoviesRetriesFailedRadarrDelete(t *testing.T) {
	a, gone := retryApp(t, 1)
	a.ArchiveMovies()
	if gone() {
		t.Fatal("the first delete should fail")
	}
	a.ArchiveMovies()
	wantArchive(t, a, "Heat (1995).en.srt=sub", "Heat (1995).mkv=movie")
	if !gone() {
		t.Error("still in Radarr after the retry")
	}
}

func TestArchiveMoviesRetriesFailedDeleteOfAnotherVersion(t *testing.T) {
	a, gone := retryApp(t, 1)
	writeTestFile(t, filepath.Join(a.Config.MovieArchiveDir, "Heat (1995).mkv"), "older") // same size, other content
	a.ArchiveMovies()
	a.ArchiveMovies()
	wantArchive(t, a, "Heat (1995) [SD].en.srt=sub", "Heat (1995) [SD].mkv=movie", "Heat (1995).mkv=older")
	if !gone() {
		t.Error("still in Radarr after the retry")
	}
}

func TestArchiveMoviesNumbersVersionsWithTheSameLabel(t *testing.T) {
	a, gone := retryApp(t, 1)
	writeTestFile(t, filepath.Join(a.Config.MovieArchiveDir, "Heat (1995).mkv"), "first version")
	writeTestFile(t, filepath.Join(a.Config.MovieArchiveDir, "Heat (1995) [SD].mkv"), "second version")
	want := []string{"Heat (1995) [SD 2].en.srt=sub", "Heat (1995) [SD 2].mkv=movie", "Heat (1995) [SD].mkv=second version", "Heat (1995).mkv=first version"}
	a.ArchiveMovies()
	wantArchive(t, a, want...)
	if gone() {
		t.Fatal("the first delete should fail")
	}
	a.ArchiveMovies() // finds the third version, adds no fourth
	wantArchive(t, a, want...)
	if !gone() {
		t.Error("still in Radarr after the retry")
	}
}

func TestArchiveMoviesRetriesFailedSubtitleCopy(t *testing.T) {
	a, gone := retryApp(t, 0)
	// A subtitle of the same size but other content passes the size check, then fails its copy after the movie's.
	sub := filepath.Join(a.Config.MovieArchiveDir, "Heat (1995).en.srt")
	writeTestFile(t, sub, "bad")
	a.ArchiveMovies()
	wantArchive(t, a, "Heat (1995).en.srt=bad", "Heat (1995).mkv=movie")
	if gone() {
		t.Fatal("removed from Radarr although the subtitle wasn't copied")
	}
	if err := os.Remove(sub); err != nil {
		t.Fatal(err)
	}
	a.ArchiveMovies()
	wantArchive(t, a, "Heat (1995).en.srt=sub", "Heat (1995).mkv=movie")
	if !gone() {
		t.Error("still in Radarr after the retry")
	}
}

func TestArchivedCopyMatchesContentUnderAnyName(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "Dune.mkv")
	writeTestFile(t, src, "movie")
	check := func(want string) {
		t.Helper()
		if got, err := archivedCopy(dir, src, "Dune (2021)"); got != want || err != nil {
			t.Errorf("got %q err=%v, want %q", got, err, want)
		}
	}
	writeTestFile(t, filepath.Join(dir, "Dune (2021).mkv"), "other") // same size
	writeTestFile(t, filepath.Join(dir, "Dune (2021).avi"), "movie") // other extension
	check("")
	// The name of the first run, when the series numbering gives another one now.
	writeTestFile(t, filepath.Join(dir, "Dune 3 - Part Three (2021).mkv"), "movie")
	check("Dune 3 - Part Three (2021)")
	// With two copies the expected name wins.
	writeTestFile(t, filepath.Join(dir, "Dune (2021).mkv"), "movie")
	check("Dune (2021)")
	if got, err := archivedCopy(filepath.Join(dir, "missing"), src, "Dune (2021)"); got != "" || err != nil {
		t.Errorf("missing archive: got %q err=%v", got, err)
	}
}

// playerServer is a Jellyfin or Plex whose playing check answers what sessions returns; mallox's Jellyfin favourite is
// "Her Film". Plex's library is empty.
func playerServer(t *testing.T, a *App, kind string, sessions func() (status int, playing string)) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users":
			fmt.Fprint(w, `[{"Id":"u1","Name":"mallox"}]`)
		case "/Users/u1/Items":
			fmt.Fprint(w, `{"Items":[{"ProviderIds":{"Tmdb":"333"}}]}`)
		case "/Sessions":
			status, file := sessions()
			w.WriteHeader(status)
			fmt.Fprintf(w, `[{"NowPlayingItem":{"Path":%q}}]`, file)
		case "/status/sessions":
			status, file := sessions()
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"Media":[{"Part":[{"file":%q}]}]}]}}`, file)
		case "/library/sections":
			fmt.Fprint(w, `{"MediaContainer":{"size":0}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	if kind == "plex" {
		a.Plex = NewPlex(srv.URL, "/data")
		return
	}
	a.Jellyfin = NewJellyfin(srv.URL, "k")
	a.Config.JellyfinArchiveUsers = []string{"mallox"}
}

// A movie marked for the archive stays, uncopied, while it is playing or a server doesn't say what it plays.
func TestArchiveMoviesWaitsWhilePlaying(t *testing.T) {
	cases := []struct {
		name, server, playing string
		status                int
		first, last           []string // movies removed from Radarr while it waits, and after a run with nothing playing
	}{
		{"tagged, playing in Jellyfin", "jellyfin", "/data/Keeper (2025).mkv", http.StatusOK, []string{"3"}, []string{"3", "2"}},
		{"tagged, playing in Plex", "plex", "/data/Keeper (2025).mkv", http.StatusOK, nil, []string{"2"}},
		{"favourite, playing in Jellyfin", "jellyfin", "/data/Her Film (2024).mkv", http.StatusOK, []string{"2"}, []string{"2", "3"}},
		{"Jellyfin doesn't answer", "jellyfin", "", http.StatusServiceUnavailable, nil, []string{"2", "3"}},
		{"Plex doesn't answer", "plex", "", http.StatusServiceUnavailable, nil, []string{"2"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, f, dl := movieApp(t)
			writeTestFile(t, filepath.Join(dl, "alice/movies/Her Film (2024)/Her Film (2024).mkv"), "her film")
			a.Config.MovieArchiveDir = t.TempDir()
			status, playing := c.status, c.playing
			playerServer(t, a, c.server, func() (int, string) { return status, playing })
			check := func(when string, want []string) {
				t.Helper()
				a.ArchiveMovies()
				if f.deletedIDs() != strings.Join(want, ",") {
					t.Fatalf("%s: removed %q from Radarr, want %v", when, f.deletedIDs(), want)
				}
				if entries, _ := os.ReadDir(a.Config.MovieArchiveDir); len(entries) != len(want) {
					t.Fatalf("%s: archive holds %v, want %d movie(s)", when, entries, len(want))
				}
			}
			check("waiting", c.first)
			status, playing = http.StatusOK, "/data/Something else.mkv"
			check("nobody plays it", c.last)
		})
	}
}

// The copy takes minutes: a movie that starts playing meanwhile keeps its file, and the next run finishes the move
// with the copy it made.
func TestArchiveMoviesPlayingStartsDuringCopy(t *testing.T) {
	for _, during := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(during), func(t *testing.T) {
			a, f, _ := movieApp(t)
			a.Config.MovieArchiveDir = t.TempDir()
			stopped := false
			playerServer(t, a, "plex", func() (int, string) {
				if _, err := os.Stat(filepath.Join(a.Config.MovieArchiveDir, "Keeper (2025).mkv")); err != nil || stopped {
					return http.StatusOK, ""
				}
				return during, "/data/Keeper (2025).mkv"
			})
			a.ArchiveMovies()
			wantArchive(t, a, "Keeper (2025).mkv=movie")
			if f.deletedIDs() != "" {
				t.Fatalf("removed %q from Radarr while it plays", f.deletedIDs())
			}
			stopped = true
			a.ArchiveMovies()
			wantArchive(t, a, "Keeper (2025).mkv=movie")
			if f.deletedIDs() != "2" {
				t.Errorf("removed %q from Radarr, want 2", f.deletedIDs())
			}
		})
	}
}

// mergeServer is a Jellyfin whose library holds the archive files that items returns, as name -> TMDB id; merges
// returns the names of each merge so far. A merge of failTmdb's versions fails.
func mergeServer(t *testing.T, a *App, failTmdb int, items func() map[string]int) (merges func() []string) {
	t.Helper()
	var mu sync.Mutex
	var done []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users":
			fmt.Fprint(w, `[{"Id":"u1","Name":"mallox","Policy":{"IsAdministrator":true}}]`)
		case "/Users/u1/Items":
			list := []map[string]any{}
			for name, id := range items() {
				list = append(list, map[string]any{"Id": url.QueryEscape(name), "Path": "/volume1/Video/Movies/" + name,
					"ProviderIds": map[string]string{"Tmdb": strconv.Itoa(id)}})
			}
			json.NewEncoder(w).Encode(map[string]any{"Items": list})
		case "/Sessions":
			w.Write([]byte("[]"))
		case "/Videos/MergeVersions":
			names := strings.Split(r.URL.Query().Get("ids"), ",")
			if items()[names[0]] == failTmdb {
				http.Error(w, "locked", http.StatusInternalServerError)
				return
			}
			slices.Sort(names)
			mu.Lock()
			defer mu.Unlock()
			done = append(done, strings.Join(names, " + "))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	a.Jellyfin = NewJellyfin(srv.URL, "k")
	a.Config.MovieArchiveHostPath = "/volume1/Video/Movies"
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(done)
	}
}

// Two older versions that were never merged don't finish the merge of the new one, which Jellyfin lists later.
func TestMergeWaitsForTheNewVersion(t *testing.T) {
	a, _ := retryApp(t, 0)
	writeTestFile(t, filepath.Join(a.Config.MovieArchiveDir, "Heat (1995).mkv"), "older")
	items := map[string]int{"Heat (1995).mkv": 949, "old2.mkv": 949}
	merges := mergeServer(t, a, -1, func() map[string]int { return items })
	a.ArchiveMovies() // archives "Heat (1995) [SD].mkv"
	a.ArchiveMovies() // merges the older two
	items = map[string]int{"Heat (1995).mkv": 949, "Heat (1995) [SD].mkv": 949}
	a.ArchiveMovies()
	a.ArchiveMovies() // finished: no further merge
	want := []string{"Heat (1995).mkv + old2.mkv", "Heat (1995) [SD].mkv + Heat (1995).mkv"}
	if got := merges(); !slices.Equal(got, want) {
		t.Errorf("merged %q, want %q", got, want)
	}
}

// restart is the app after a restart: the same settings and servers, nothing in memory.
func restart(a *App) *App {
	return &App{Config: a.Config, Queue: a.Queue, Sonarr: a.Sonarr, Radarr: a.Radarr, Jellyfin: a.Jellyfin, Simkl: a.Simkl, Seerr: a.Seerr, Now: a.Now}
}

func TestPendingMergeSurvivesRestart(t *testing.T) {
	a, _ := retryApp(t, 0)
	a.Config.MergeStateFile = filepath.Join(t.TempDir(), "merges.json")
	writeTestFile(t, filepath.Join(a.Config.MovieArchiveDir, "Heat (1995).mkv"), "older")
	items := map[string]int{"Heat (1995).mkv": 949}
	merges := mergeServer(t, a, -1, func() map[string]int { return items })
	a.ArchiveMovies()

	items = map[string]int{"Heat (1995).mkv": 949, "Heat (1995) [SD].mkv": 949}
	a = restart(a)
	a.Config.DryRun = true
	a.ArchiveMovies()
	if got := merges(); len(got) != 0 {
		t.Fatalf("a dry run merged %q", got)
	}
	a = restart(a)
	a.Config.DryRun = false
	a.ArchiveMovies()
	restart(a).ArchiveMovies() // finished: the state file no longer holds it
	if got, want := merges(), []string{"Heat (1995) [SD].mkv + Heat (1995).mkv"}; !slices.Equal(got, want) {
		t.Errorf("merged %q, want %q", got, want)
	}
}

// Radarr can remove the movie and still answer with an error; no later run sees the movie then.
func TestPendingMergeNotedBeforeRadarrRemoval(t *testing.T) {
	a, _ := retryApp(t, 1)
	writeTestFile(t, filepath.Join(a.Config.MovieArchiveDir, "Heat (1995).mkv"), "older")
	a.ArchiveMovies()
	if _, ok := a.mergeLog().items["Heat (1995) [SD].mkv"]; !ok {
		t.Errorf("pending merges %v miss the new version", a.mergeLog().items)
	}
}

// One film's failing merge doesn't stop the others; an entry goes a day after its film was archived.
func TestPendingMergesFailAndExpire(t *testing.T) {
	a, _ := retryApp(t, 0)
	items := map[string]int{"Heat (1995).mkv": 949, "Heat (1995) [4K].mkv": 949, "Ronin (1998).mkv": 8195, "Ronin (1998) [4K].mkv": 8195}
	merges := mergeServer(t, a, 949, func() map[string]int { return items })
	start := a.now()
	l := a.mergeLog()
	l.items["Heat (1995) [4K].mkv"] = pendingMerge{TmdbID: 949, Since: start}
	l.items["Ronin (1998) [4K].mkv"] = pendingMerge{TmdbID: 8195, Since: start}
	l.items["Alien (1979) [4K].mkv"] = pendingMerge{TmdbID: 348, Since: start} // never scanned

	pending := func(after time.Duration) []string {
		a.Now = func() time.Time { return start.Add(after) }
		a.mergePendingVersions()
		var names []string
		for name := range l.items {
			names = append(names, name)
		}
		slices.Sort(names)
		return names
	}
	if got, want := pending(24*time.Hour), []string{"Alien (1979) [4K].mkv", "Heat (1995) [4K].mkv"}; !slices.Equal(got, want) {
		t.Errorf("pending after 24 hours: %q, want %q", got, want)
	}
	if got, want := merges(), []string{"Ronin (1998) [4K].mkv + Ronin (1998).mkv"}; !slices.Equal(got, want) {
		t.Errorf("merged %q, want %q", got, want)
	}
	if got := pending(24*time.Hour + time.Minute); len(got) != 0 {
		t.Errorf("pending after more than 24 hours: %q", got)
	}
}
