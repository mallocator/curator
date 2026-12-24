package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeArr serves tags and items for one kind ("series" or "movie") and records PUTs.
type fakeArr struct {
	mu    sync.Mutex
	kind  string
	items []map[string]any
	puts  map[string]map[string]any // path?query -> body

	created  []string // tag labels created via POST
	noMallox bool     // tag list lacks "1-mallox"
	moves    bool     // a PUT changes the item, as in the real app
}

func newFakeArr(t *testing.T, kind string, items []map[string]any) (*fakeArr, *httptest.Server) {
	f := &fakeArr{kind: kind, items: items, puts: map[string]map[string]any{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.URL.Path == "/api/v3/tag" && r.Method == http.MethodPost:
			var t SonarrTag
			json.NewDecoder(r.Body).Decode(&t)
			t.ID = 100 + len(f.created)
			f.created = append(f.created, t.Label)
			json.NewEncoder(w).Encode(t)
		case r.URL.Path == "/api/v3/tag":
			tags := []SonarrTag{{ID: 1, Label: "delete-after-watch"}, {ID: 2, Label: "2-alice"},
				{ID: 4, Label: "2 - alice"}, {ID: 6, Label: "5-alice"}, {ID: 5, Label: "7-guest"}}
			if !f.noMallox {
				tags = append(tags, SonarrTag{ID: 3, Label: "1-mallox"})
			}
			json.NewEncoder(w).Encode(tags)
		case r.URL.Path == "/api/v3/"+kind && r.Method == http.MethodGet:
			json.NewEncoder(w).Encode(f.items)
		case strings.HasPrefix(r.URL.Path, "/api/v3/"+kind+"/") && r.Method == http.MethodPut:
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.puts[r.URL.Path+"?"+r.URL.RawQuery] = body
			for i, it := range f.items {
				if f.moves && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/%v", it["id"])) {
					f.items[i] = body
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func routeApp(t *testing.T) *App {
	a := newTestApp(t)
	a.Config.UserFolders = map[string]string{"alice": "/downloads/alice", "mallox": "/downloads/ravi"}
	a.Config.TVSubdir, a.Config.MovieSubdir = "tv", "movies"
	return a
}

func TestRouteMovesSeriesToRequesterFolder(t *testing.T) {
	a := routeApp(t)
	fs, srv := newFakeArr(t, "series", []map[string]any{
		{"id": 10, "title": "Bridgerton", "path": "/downloads/ravi/tv/Bridgerton", "tags": []int{1, 2}},  // Alice: move
		{"id": 11, "title": "Old Tag", "path": "/downloads/ravi/tv/Old Tag", "tags": []int{4}},           // "2 - alice": move
		{"id": 12, "title": "Severance", "path": "/downloads/ravi/tv/Severance", "tags": []int{3}},       // mallox, already right
		{"id": 13, "title": "The Simpsons", "path": "/downloads/ravi/tv/The Simpsons", "tags": []int{1}}, // no user tag
		{"id": 14, "title": "Guest Show", "path": "/downloads/ravi/tv/Guest Show", "tags": []int{5}},     // unmapped user
		{"id": 15, "title": "Grey's", "path": "/downloads/alice/tv/Grey's", "tags": []int{2}},            // already right
		{"id": 16, "title": "Mine", "path": "/downloads/alice/tv/Mine", "tags": []int{3}},                // mallox: move back
	})
	a.Sonarr = NewSonarr(srv.URL, "k")
	a.Route()
	want := map[string]string{
		"/api/v3/series/10?moveFiles=true": "/downloads/alice/tv/Bridgerton",
		"/api/v3/series/11?moveFiles=true": "/downloads/alice/tv/Old Tag",
		"/api/v3/series/16?moveFiles=true": "/downloads/ravi/tv/Mine",
	}
	if len(fs.puts) != len(want) {
		t.Fatalf("puts %v", fs.puts)
	}
	for k, path := range want {
		body, ok := fs.puts[k]
		if !ok || body["path"] != path || body["rootFolderPath"] != path[:strings.LastIndex(path, "/")] {
			t.Errorf("%s: got %v", k, body)
		}
		if body["title"] == nil {
			t.Errorf("%s: PUT must send the full object, got %v", k, body)
		}
	}
}

func TestRouteMoviesUseMovieSubdir(t *testing.T) {
	a := routeApp(t)
	fr, srv := newFakeArr(t, "movie", []map[string]any{
		{"id": 3, "title": "Koln 75", "path": "/downloads/ravi/movies/Koln 75 (2025)", "tags": []int{2}},
	})
	a.Radarr = NewArr(srv.URL, "k")
	a.Route()
	if fr.puts["/api/v3/movie/3?moveFiles=true"]["path"] != "/downloads/alice/movies/Koln 75 (2025)" {
		t.Fatalf("puts %v", fr.puts)
	}
}

// Tagged items in the archive or a protected folder stay where they are; one in a default downloads folder is moved.
func TestRouteLeavesArchiveAlone(t *testing.T) {
	for _, tc := range []struct{ kind, subdir string }{{"series", "tv"}, {"movie", "movies"}} {
		t.Run(tc.kind, func(t *testing.T) {
			a := routeApp(t)
			a.Config.ArchiveDir, a.Config.AnimeArchiveDir, a.Config.MovieArchiveDir = "/video/Series", "/video/Anime", "/video/Movies"
			a.Config.ProtectedDirs = []string{"/video/Family", "/downloads/keep"}
			f, srv := newFakeArr(t, tc.kind, []map[string]any{
				{"id": 1, "title": "A", "path": "/video/Series/A", "tags": []int{2}},
				{"id": 2, "title": "B", "path": "/video/Anime/B", "tags": []int{2}},
				{"id": 3, "title": "C", "path": "/video/Movies/C", "tags": []int{2}},
				{"id": 4, "title": "D", "path": "/video/Family/D", "tags": []int{2}},
				{"id": 5, "title": "E", "path": "/downloads/keep/E", "tags": []int{2}},
				{"id": 6, "title": "F", "path": "/downloads/" + tc.subdir + "/F", "tags": []int{2}},
			})
			if tc.kind == "series" {
				a.Sonarr = NewSonarr(srv.URL, "k")
			} else {
				a.Radarr = NewArr(srv.URL, "k")
			}
			a.Route()
			moved := f.puts["/api/v3/"+tc.kind+"/6?moveFiles=true"]
			if len(f.puts) != 1 || moved["path"] != "/downloads/alice/"+tc.subdir+"/F" {
				t.Fatalf("only F should move, puts %v", f.puts)
			}
		})
	}
}

func TestRouteDryRunAndDisabled(t *testing.T) {
	a := routeApp(t)
	a.Config.DryRun = true
	fs, srv := newFakeArr(t, "series", []map[string]any{{"id": 10, "title": "X", "path": "/downloads/ravi/tv/X", "tags": []int{2}}})
	a.Sonarr = NewSonarr(srv.URL, "k")
	a.Route()
	a.Config.DryRun = false
	a.Config.UserFolders = nil // no mapping: routing off
	a.Route()
	if len(fs.puts) != 0 {
		t.Fatalf("puts %v", fs.puts)
	}
}

func TestSonarrWebhookTriggersRoute(t *testing.T) {
	a := routeApp(t)
	fs, srv := newFakeArr(t, "series", []map[string]any{{"id": 10, "title": "X", "path": "/downloads/ravi/tv/X", "tags": []int{2}}})
	a.Sonarr = NewSonarr(srv.URL, "k")
	rec := httptest.NewRecorder()
	a.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sonarr", strings.NewReader(`{"eventType":"SeriesAdd"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	for i := 0; i < 50; i++ {
		fs.mu.Lock()
		n := len(fs.puts)
		fs.mu.Unlock()
		if n == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("webhook did not route the new series")
}

func TestRouteTagsUntaggedItemsByFolder(t *testing.T) {
	a := routeApp(t)
	a.Config.UserFolders = map[string]string{"2-alice": "/downloads/alice", "1-mallox": "/downloads/ravi"}
	fs, srv := newFakeArr(t, "series", []map[string]any{
		{"id": 20, "title": "The Simpsons", "path": "/downloads/ravi/tv/The Simpsons", "tags": []int{1}}, // -> 1-mallox
		{"id": 21, "title": "Her Show", "path": "/downloads/alice/tv/Her Show", "tags": []int{}},         // -> 2-alice
		{"id": 22, "title": "Elsewhere", "path": "/downloads/sonarr/Elsewhere", "tags": []int{}},         // not a user folder
		{"id": 23, "title": "Tagged", "path": "/downloads/alice/tv/Tagged", "tags": []int{2}},            // already tagged
	})
	a.Sonarr = NewSonarr(srv.URL, "k")
	a.Route()
	if len(fs.puts) != 2 {
		t.Fatalf("puts %v", fs.puts)
	}
	if got := fs.puts["/api/v3/series/20?"]; got == nil || fmt.Sprint(got["tags"]) != "[1 3]" || got["path"] != "/downloads/ravi/tv/The Simpsons" {
		t.Errorf("simpsons: %v", got)
	}
	if got := fs.puts["/api/v3/series/21?"]; got == nil || fmt.Sprint(got["tags"]) != "[2]" {
		t.Errorf("her show: %v", got)
	}
	if len(fs.created) != 0 {
		t.Errorf("existing tags must be reused, created %v", fs.created)
	}
}

// An item requested by a user without a folder stays as it is in another user's folder, and moves once they have one.
func TestRouteLeavesItemsOfUnmappedUsersAlone(t *testing.T) {
	for _, tc := range []struct{ kind, subdir string }{{"series", "tv"}, {"movie", "movies"}} {
		t.Run(tc.kind, func(t *testing.T) {
			a := routeApp(t)
			a.Config.UserFolders = map[string]string{"2-alice": "/downloads/alice", "1-mallox": "/downloads/ravi"}
			f, srv := newFakeArr(t, tc.kind, []map[string]any{
				{"id": 14, "title": "Guest", "path": "/downloads/ravi/" + tc.subdir + "/Guest", "tags": []int{1, 5}},
			})
			f.moves = true
			if tc.kind == "series" {
				a.Sonarr = NewSonarr(srv.URL, "k")
			} else {
				a.Radarr = NewArr(srv.URL, "k")
			}
			a.Route()
			if len(f.puts) != 0 {
				t.Fatalf("the guest has no folder, puts %v", f.puts)
			}
			a.Config.UserFolders["7-guest"] = "/downloads/guest"
			a.Route()
			moved := f.puts["/api/v3/"+tc.kind+"/14?moveFiles=true"]
			if len(f.puts) != 1 || moved["path"] != "/downloads/guest/"+tc.subdir+"/Guest" || fmt.Sprint(moved["tags"]) != "[1 5]" {
				t.Fatalf("should move to the guest's folder, puts %v", f.puts)
			}
		})
	}
}

func TestRouteCreatesMissingUserTag(t *testing.T) {
	a := routeApp(t)
	a.Config.UserFolders = map[string]string{"2-alice": "/downloads/alice", "1-mallox": "/downloads/ravi"}
	fr, srv := newFakeArr(t, "movie", []map[string]any{
		{"id": 5, "title": "Lee", "path": "/downloads/ravi/movies/Lee (2024)", "tags": []int{}},
	})
	fr.noMallox = true
	a.Radarr = NewArr(srv.URL, "k")
	a.Route()
	if fmt.Sprint(fr.created) != "[1-mallox]" || fmt.Sprint(fr.puts["/api/v3/movie/5?"]["tags"]) != "[100]" {
		t.Fatalf("created %v puts %v", fr.created, fr.puts)
	}
}

func TestRouteTagDryRun(t *testing.T) {
	a := routeApp(t)
	a.Config.DryRun = true
	a.Config.UserFolders = map[string]string{"2-alice": "/downloads/alice"}
	fs, srv := newFakeArr(t, "series", []map[string]any{{"id": 21, "title": "Her Show", "path": "/downloads/alice/tv/Her Show", "tags": []int{}}})
	a.Sonarr = NewSonarr(srv.URL, "k")
	a.Route()
	if len(fs.puts) != 0 || len(fs.created) != 0 {
		t.Fatalf("puts %v created %v", fs.puts, fs.created)
	}
}

func TestRouteWithSeerrStyleKeysStillMoves(t *testing.T) {
	a := routeApp(t)
	a.Config.UserFolders = map[string]string{"2-alice": "/downloads/alice", "1-mallox": "/downloads/ravi"}
	fs, srv := newFakeArr(t, "series", []map[string]any{{"id": 10, "title": "X", "path": "/downloads/ravi/tv/X", "tags": []int{4}}}) // "2 - alice"
	a.Sonarr = NewSonarr(srv.URL, "k")
	a.Route()
	if fs.puts["/api/v3/series/10?moveFiles=true"]["path"] != "/downloads/alice/tv/X" {
		t.Fatalf("puts %v", fs.puts)
	}
}

func TestRouteTellsUsersWithTheSameNameApart(t *testing.T) {
	a := routeApp(t)
	a.Config.UserFolders = map[string]string{"2-alice": "/downloads/a2", "5-alice": "/downloads/a5"}
	fs, srv := newFakeArr(t, "series", []map[string]any{
		{"id": 10, "title": "Two", "path": "/downloads/tv/Two", "tags": []int{2}},
		{"id": 11, "title": "Two, old tag", "path": "/downloads/tv/Two, old tag", "tags": []int{4}},
		{"id": 12, "title": "Five", "path": "/downloads/a2/tv/Five", "tags": []int{6}},
	})
	fs.moves = true
	a.Sonarr = NewSonarr(srv.URL, "k")
	want := []string{"/downloads/a2/tv/Two", "/downloads/a2/tv/Two, old tag", "/downloads/a5/tv/Five"}
	for run := range 50 {
		a.Route()
		for i, path := range want {
			if fs.items[i]["path"] != path {
				t.Fatalf("run %d: %v is in %v, want %s", run+1, fs.items[i]["title"], fs.items[i]["path"], path)
			}
		}
	}
}

func TestUserKey(t *testing.T) {
	for _, tc := range []struct {
		keys, label, want string
	}{
		{"2-alex,5-alex", "5-alex", "5-alex"},
		{"2-alex,5-alex", "2 - Alex", "2-alex"},
		{"2-alex,5-alex", "3-alex", ""},
		{"2-alex,5-alex", "alex", ""}, // could be either
		{"2-alex", "3-alex", ""},      // another Seerr user
		{"2-alex", "alex", "2-alex"},
		{"alex", "3-alex", "alex"},
		{"alex,2-alex", "2-alex", "2-alex"},
		{"alex,2-alex", "3-alex", "alex"},
		{"alex,2-alex", "alex", "alex"},
		{"2-alex", "2-sam", ""},
	} {
		a := newTestApp(t)
		a.Config.UserFolders = map[string]string{}
		for _, k := range strings.Split(tc.keys, ",") {
			a.Config.UserFolders[k] = "/downloads/" + k
		}
		if got := a.userKey(tc.label); got != tc.want {
			t.Errorf("keys %s: userKey(%q) = %q, want %q", tc.keys, tc.label, got, tc.want)
		}
	}
}
