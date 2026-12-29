package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeSimkl struct {
	mu       sync.Mutex
	refreshs int
	gotToken string
	items    string // the all-items answer; empty: the house rules list below
}

func newFakeSimkl(t *testing.T) (*fakeSimkl, *httptest.Server) {
	f := &fakeSimkl{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/oauth2/token":
			r.ParseForm()
			if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "refresh-1" || r.Form.Get("client_id") != "cid" {
				http.Error(w, "bad", http.StatusBadRequest)
				return
			}
			f.refreshs++
			json.NewEncoder(w).Encode(map[string]any{"access_token": "access-2", "expires_in": 604800, "token_type": "bearer"})
		case "/sync/all-items/":
			f.gotToken = r.Header.Get("Authorization")
			if f.items != "" {
				w.Write([]byte(f.items))
				return
			}
			w.Write([]byte(`{
			 "movies":[
			  {"status":"completed","movie":{"title":"Seen It","ids":{"tmdb":101}}},
			  {"status":"dropped","movie":{"title":"Dropped It","ids":{"tmdb":102}}},
			  {"status":"completed","last_watched_at":"2026-07-20T20:00:00Z","movie":{"title":"Cinema","ids":{"tmdb":103}}},
			  {"status":"completed","last_watched_at":"2026-08-01T20:00:00Z","movie":{"title":"Copy Wanted","ids":{"tmdb":107}}},
			  {"status":"plantowatch","movie":{"title":"Want Again","ids":{"tmdb":104}}},
			  {"status":"watching","movie":{"title":"Own It","ids":{"tmdb":105}}},
			  {"status":"plantowatch","movie":{"title":"Not Yet","ids":{"tmdb":106}}}],
			 "shows":[
			  {"status":"watching","show":{"title":"Netflix Show","ids":{"tmdb":201}}},
			  {"status":"completed","show":{"title":"Old Show","ids":{"tmdb":202}}},
			  {"status":"watching","show":{"title":"Sonarr Show","ids":{"tmdb":203}}},
			  {"status":"plantowatch","show":{"title":"Maybe","ids":{"tmdb":204}}},
			  {"status":"dropped","show":{"title":"Bad Show","ids":{"tmdb":205}}}],
			 "anime":[{"status":"hold","show":{"title":"Paused","ids":{"tmdb":301}}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

// fakeServices plays Seerr, Sonarr and Radarr on one server.
type fakeServices struct {
	available  []string // TMDB IDs of the movies in the Jellyfin library
	mu         sync.Mutex
	blocklist  map[string]bool // "movie:101"
	posted     []string
	deleted    []string
	exclusions []int
	moviePuts  map[string]map[string]any
}

func newFakeServices(t *testing.T) (*fakeServices, *httptest.Server) {
	f := &fakeServices{available: []string{"105"}, blocklist: map[string]bool{"tv:202": true, "movie:104": true, "movie:101": true, "movie:103": true}, moviePuts: map[string]map[string]any{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		p := r.URL.Path
		switch {
		case p == "/api/v1/blocklist" && r.Method == http.MethodGet:
			var res []map[string]any
			for k := range f.blocklist {
				typ, id, _ := strings.Cut(k, ":")
				var n int
				fmt.Sscan(id, &n)
				res = append(res, map[string]any{"tmdbId": n, "mediaType": typ})
			}
			json.NewEncoder(w).Encode(map[string]any{"pageInfo": map[string]any{"results": len(res)}, "results": res})
		case p == "/api/v1/blocklist" && r.Method == http.MethodPost:
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			k := fmt.Sprintf("%v:%v", b["mediaType"], b["tmdbId"])
			f.posted = append(f.posted, k)
			f.blocklist[k] = true
			w.WriteHeader(http.StatusCreated)
		case strings.HasPrefix(p, "/api/v1/blocklist/") && r.Method == http.MethodDelete:
			k := r.URL.Query().Get("mediaType") + ":" + strings.TrimPrefix(p, "/api/v1/blocklist/")
			f.deleted = append(f.deleted, k)
			delete(f.blocklist, k)
		case p == "/api/v1/discover/trending":
			json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		case strings.HasPrefix(p, "/api/v1/movie/"):
			status := 0
			if slices.Contains(f.available, strings.TrimPrefix(p, "/api/v1/movie/")) {
				status = 5
			}
			json.NewEncoder(w).Encode(map[string]any{"title": "T" + strings.TrimPrefix(p, "/api/v1/movie/"), "releaseDate": "2020-01-01",
				"mediaInfo": map[string]any{"status": status}})
		case p == "/api/v3/series":
			json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "title": "Sonarr Show", "tmdbId": 203}})
		case p == "/api/v3/movie" && r.Method == http.MethodGet:
			json.NewEncoder(w).Encode([]map[string]any{
				// watched 2026-07-20, digital release 2026-09-29: cinema
				{"id": 7, "title": "Cinema", "tmdbId": 103, "monitored": true, "hasFile": false, "digitalRelease": "2026-09-29T00:00:00Z", "physicalRelease": "2026-11-17T00:00:00Z"},
				// watched 2026-08-01, released on disc long before: a copy is wanted
				{"id": 11, "title": "Copy Wanted", "tmdbId": 107, "monitored": true, "hasFile": false, "physicalRelease": "2010-11-24T00:00:00Z"},
				// completed without a watch date, but already released: left alone
				{"id": 10, "title": "Seen It", "tmdbId": 101, "monitored": true, "hasFile": false, "digitalRelease": "2010-07-22T00:00:00Z"},
				{"id": 8, "title": "Own It", "tmdbId": 105, "monitored": true, "hasFile": false},
				{"id": 9, "title": "Not Yet", "tmdbId": 106, "monitored": true, "hasFile": false},
			})
		case strings.HasPrefix(p, "/api/v3/movie/") && r.Method == http.MethodPut:
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			f.moviePuts[p] = b
		case p == "/api/v3/exclusions" && r.Method == http.MethodGet:
			json.NewEncoder(w).Encode([]map[string]any{})
		case p == "/api/v3/exclusions" && r.Method == http.MethodPost:
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			f.exclusions = append(f.exclusions, int(b["tmdbId"].(float64)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func writeToken(t *testing.T, dir string, obtained time.Time) string {
	p := filepath.Join(dir, "simkl.json")
	data, _ := json.Marshal(simklToken{AccessToken: "access-1", RefreshToken: "refresh-1", ExpiresIn: 604800, ObtainedAt: obtained.Unix()})
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func simklApp(t *testing.T, obtained time.Time) (*App, *fakeSimkl, *fakeServices, string) {
	fsimkl, ssrv := newFakeSimkl(t)
	old := simklAPI
	simklAPI = ssrv.URL
	t.Cleanup(func() { simklAPI = old })
	fsvc, vsrv := newFakeServices(t)
	a := newTestApp(t)
	tokenFile := writeToken(t, t.TempDir(), obtained)
	a.Simkl = NewSimkl("cid", tokenFile)
	a.Seerr = NewSeerr(vsrv.URL, "k", 1)
	a.Sonarr = NewSonarr(vsrv.URL, "k")
	a.Radarr = NewArr(vsrv.URL, "k")
	return a, fsimkl, fsvc, tokenFile
}

func TestSimklSyncAppliesHouseRules(t *testing.T) {
	a, fsimkl, fsvc, _ := simklApp(t, time.Now())
	a.SimklSync()
	sort.Strings(fsvc.posted)
	if got := fmt.Sprint(fsvc.posted); got != "[movie:102 tv:205]" { // 101, 103, 107 are in Radarr
		t.Errorf("blocklisted %s (want the dropped movie and the dropped show only; watching/hold/completed shows stay requestable)", got)
	}
	sort.Strings(fsvc.deleted)
	if fmt.Sprint(fsvc.deleted) != "[movie:101 movie:103 movie:104 tv:202]" {
		t.Errorf("unblocked %v, want completed movies, the movie back on plan to watch and the completed show requestable", fsvc.deleted)
	}
	if fmt.Sprint(fsvc.exclusions) != "[105]" {
		t.Errorf("exclusions %v, want the wanted movie that's already in the collection", fsvc.exclusions)
	}
	if len(fsvc.moviePuts) != 1 || fsvc.moviePuts["/api/v3/movie/8"]["monitored"] != false {
		t.Errorf("radarr puts %v, want only Own It (in collection) unmonitored; all completed movies stay monitored", fsvc.moviePuts)
	}
	if fsimkl.refreshs != 0 || fsimkl.gotToken != "Bearer access-1" {
		t.Errorf("refreshs %d token %q", fsimkl.refreshs, fsimkl.gotToken)
	}
}

// Simkl lists anime seasons as separate titles that can share the show's TMDB ID, and anime films in the same list
// with either a movie ID or the parent show's.
func TestSimklSyncAnimeSeasonsAndFilms(t *testing.T) {
	entry := func(status, animeType string) string {
		return fmt.Sprintf(`{"status":%q,"anime_type":%q,"show":{"title":"Titan","ids":{"tmdb":"1429"}}}`, status, animeType)
	}
	for name, tc := range map[string]struct {
		anime           []string
		blocked         bool // on the blocklist before the first sync
		posted, deleted string
	}{
		"dropped season first":           {[]string{entry("dropped", "tv"), entry("watching", "tv")}, false, "[]", "[]"},
		"dropped season last":            {[]string{entry("completed", "tv"), entry("dropped", "tv")}, false, "[]", "[]"},
		"existing block removed once":    {[]string{entry("dropped", "tv"), entry("watching", "tv")}, true, "[]", "[tv:1429]"},
		"all seasons dropped":            {[]string{entry("dropped", "tv"), entry("dropped", "tv")}, false, "[tv:1429]", "[]"},
		"dropped film":                   {[]string{entry("dropped", "movie")}, false, "[]", "[]"},
		"completed film":                 {[]string{entry("completed", "movie")}, true, "[]", "[]"},
		"completed film, dropped season": {[]string{entry("completed", "movie"), entry("dropped", "tv")}, false, "[tv:1429]", "[]"},
	} {
		t.Run(name, func(t *testing.T) {
			a, fsimkl, fsvc, _ := simklApp(t, time.Now())
			fsimkl.items = `{"anime":[` + strings.Join(tc.anime, ",") + `]}`
			fsvc.blocklist = map[string]bool{}
			if tc.blocked {
				fsvc.blocklist["tv:1429"] = true
			}
			for range 4 {
				a.SimklSync()
			}
			if posted, deleted := fmt.Sprint(fsvc.posted), fmt.Sprint(fsvc.deleted); posted != tc.posted || deleted != tc.deleted {
				t.Errorf("four syncs blocklisted %s and unblocked %s, want %s and %s", posted, deleted, tc.posted, tc.deleted)
			}
		})
	}
}

func TestSimklTokenRenewedBeforeExpiry(t *testing.T) {
	a, fsimkl, _, tokenFile := simklApp(t, time.Now().Add(-6*24*time.Hour-time.Hour)) // < 1 day left
	a.SimklSync()
	if fsimkl.refreshs != 1 || fsimkl.gotToken != "Bearer access-2" {
		t.Fatalf("refreshs %d token %q", fsimkl.refreshs, fsimkl.gotToken)
	}
	var tok simklToken
	data, _ := os.ReadFile(tokenFile)
	json.Unmarshal(data, &tok)
	if tok.AccessToken != "access-2" || tok.RefreshToken != "refresh-1" || time.Since(time.Unix(tok.ObtainedAt, 0)) > time.Minute {
		t.Fatalf("saved token %+v (refresh token must be kept when Simkl doesn't send a new one)", tok)
	}
	if st, _ := os.Stat(tokenFile); st.Mode().Perm() != 0600 {
		t.Fatalf("token file mode %v", st.Mode().Perm())
	}
	a.SimklSync() // fresh now: no second refresh
	if fsimkl.refreshs != 1 {
		t.Fatalf("refreshed again: %d", fsimkl.refreshs)
	}
}

func TestSimklSyncDryRun(t *testing.T) {
	a, _, fsvc, _ := simklApp(t, time.Now())
	a.Config.DryRun = true
	a.SimklSync()
	if len(fsvc.posted)+len(fsvc.deleted)+len(fsvc.exclusions)+len(fsvc.moviePuts) != 0 {
		t.Fatalf("dry run changed things: %v %v %v %v", fsvc.posted, fsvc.deleted, fsvc.exclusions, fsvc.moviePuts)
	}
}

func TestSimklSyncRetriesWhenAServiceFails(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(failing.Close)
	for name, breakIt := range map[string]func(a *App){
		"managedMedia":    func(a *App) { a.Sonarr = NewSonarr(failing.URL, "k") },
		"Seerr Blocklist": func(a *App) { a.Seerr = NewSeerr(failing.URL, "k", 1) },
	} {
		a, _, fsvc, _ := simklApp(t, time.Now())
		breakIt(a)
		if a.SimklSync() {
			t.Errorf("%s failing: SimklSync returned true, want false (retry soon)", name)
		}
		if len(fsvc.posted)+len(fsvc.deleted)+len(fsvc.exclusions)+len(fsvc.moviePuts) != 0 {
			t.Errorf("%s failing: sync changed things: %v %v %v %v", name, fsvc.posted, fsvc.deleted, fsvc.exclusions, fsvc.moviePuts)
		}
	}
}

func TestSimklMissingTokenFile(t *testing.T) {
	a, fsimkl, fsvc, tokenFile := simklApp(t, time.Now())
	os.Remove(tokenFile)
	a.SimklSync()
	if fsimkl.gotToken != "" || len(fsvc.posted) != 0 {
		t.Fatal("sync must stop without a token")
	}
}

func TestSimklCollectionRuleUsesPlex(t *testing.T) {
	a, _, fsvc, _ := simklApp(t, time.Now())
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/library/sections" {
			fmt.Fprint(w, `{"MediaContainer":{"Directory":[{"key":"4","type":"movie","Location":[{"path":"/volume1/Video/Movies"}]}]}}`)
			return
		}
		fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"Guid":[{"id":"tmdb://106"}]}]}}`)
	}))
	defer plex.Close()
	a.Plex = NewPlex(plex.URL, "/volume1/Video")
	a.SimklSync()
	if fsvc.moviePuts["/api/v3/movie/9"]["monitored"] != false {
		t.Errorf("Not Yet (tmdb 106) is in Plex's collection and should be unmonitored; puts %v", fsvc.moviePuts)
	}
}

func TestSimklRulesActOncePerMovie(t *testing.T) {
	a, _, fsvc, _ := simklApp(t, time.Now())
	a.Config.SimklRulesFile = filepath.Join(t.TempDir(), "rules.json")
	a.SimklSync()
	if len(fsvc.moviePuts) != 1 || len(fsvc.exclusions) != 1 {
		t.Fatalf("first run: puts %v exclusions %v", fsvc.moviePuts, fsvc.exclusions)
	}
	// The owner monitors both movies again and deletes the exclusion (the fake keeps reporting them monitored and
	// unexcluded): the rules must not undo that.
	fsvc.moviePuts, fsvc.exclusions = map[string]map[string]any{}, nil
	a.SimklSync()
	if len(fsvc.moviePuts) != 0 || len(fsvc.exclusions) != 0 {
		t.Errorf("second run touched handled movies again: puts %v exclusions %v", fsvc.moviePuts, fsvc.exclusions)
	}
}

func TestRuleMemorySeedsFromRadarr(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rules.json")
	movies := []map[string]any{
		{"tmdbId": float64(1), "monitored": false, "hasFile": false}, // unmonitored earlier (e.g. Spider-Man)
		{"tmdbId": float64(2), "monitored": true, "hasFile": false},
		{"tmdbId": float64(3), "monitored": false, "hasFile": true},
	}
	m, err := loadRuleMemory(p, movies, map[int]bool{9: true})
	if err != nil || len(m.Unmonitored) != 1 || m.Unmonitored[1] == "" || m.Excluded[9] == "" {
		t.Fatalf("seed %+v", m)
	}
	if again, err := loadRuleMemory(p, nil, nil); err != nil || again.Unmonitored[1] == "" || again.Excluded[9] == "" {
		t.Fatalf("not persisted: %+v", again)
	}
}

// failingProxy puts a proxy in front of a service that answers code to the requests fails picks, or breaks off the
// connection when code is 0. It returns the proxy's URL.
func failingProxy(t *testing.T, service string, code int, fails func(*http.Request) bool) string {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !fails(r) {
			http.Redirect(w, r, service+r.URL.RequestURI(), http.StatusTemporaryRedirect)
			return
		}
		if code == 0 {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(proxy.Close)
	return proxy.URL
}

// failRadarr makes Radarr answer 503 to the requests fails picks.
func failRadarr(t *testing.T, a *App, fails func(*http.Request) bool) {
	t.Helper()
	a.Radarr = NewArr(failingProxy(t, a.Radarr.BaseURL, http.StatusServiceUnavailable, fails), "k")
}

// blockSave makes saving the memory file fail, also as root: a directory is where its temp file goes.
func blockSave(t *testing.T, _ *App, path string) {
	t.Helper()
	if err := os.Mkdir(path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
}

// Movies 105 and 106 are in the collection and wait in Radarr. Radarr answers the reads, but not the first exclusion
// (POST), the first unmonitoring (PUT) or any change.
func TestSimklCollectionRuleRetriesWhatRadarrRefused(t *testing.T) {
	first := func(method string) func(*http.Request) bool {
		var seen atomic.Int32
		return func(r *http.Request) bool { return r.Method == method && seen.Add(1) == 1 }
	}
	all := func(r *http.Request) bool { return r.Method != http.MethodGet }
	for name, tc := range map[string]struct {
		fails                 func(*http.Request) bool
		code                  int // 0: no answer
		exclusions, moviePuts int
		done                  bool // SimklSync's answer; false: retry soon
	}{
		"exclusion, Radarr down":   {first("POST"), 503, 1, 2, false},
		"exclusion, no answer":     {first("POST"), 0, 1, 2, false},
		"exclusion, movie refused": {first("POST"), 400, 1, 2, true},
		"unmonitor, Radarr down":   {first("PUT"), 503, 2, 1, false},
		"unmonitor, no answer":     {first("PUT"), 0, 2, 1, false},
		"unmonitor, movie refused": {first("PUT"), 404, 2, 1, true},
		"all changes, Radarr down": {all, 503, 0, 0, false},
		"all changes, all refused": {all, 400, 0, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			a, _, fsvc, _ := simklApp(t, time.Now())
			fsvc.available = append(fsvc.available, "106")
			a.Config.SimklRulesFile = filepath.Join(t.TempDir(), "rules.json")
			radarr := a.Radarr
			a.Radarr = NewArr(failingProxy(t, radarr.BaseURL, tc.code, tc.fails), "k")
			if done := a.SimklSync(); done != tc.done {
				t.Errorf("SimklSync returned %v, want %v", done, tc.done)
			}
			if len(fsvc.exclusions) != tc.exclusions || len(fsvc.moviePuts) != tc.moviePuts {
				t.Errorf("exclusions %v, puts %v, want %d and %d", fsvc.exclusions, fsvc.moviePuts, tc.exclusions, tc.moviePuts)
			}
			a.Radarr = radarr
			if !a.SimklSync() || len(fsvc.exclusions) != 2 || len(fsvc.moviePuts) != 2 {
				t.Errorf("next sync: exclusions %v, puts %v, want 2 of each", fsvc.exclusions, fsvc.moviePuts)
			}
		})
	}
}

func TestSimklCollectionRuleSkippedWithoutItsRecords(t *testing.T) {
	const cut = `{"unmonitored":{"105":"2026-12-01 al`
	write := func(t *testing.T, _ *App, path string) {
		if err := os.WriteFile(path, []byte(cut), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		breakIt func(t *testing.T, a *App, path string)
		logged  string // what the log has to name
		file    string // content afterwards; empty: no regular file
	}{
		"damaged memory": {write, "rules.json", cut},
		"unreadable memory": {func(t *testing.T, _ *App, path string) {
			if err := os.Mkdir(path, 0700); err != nil { // reading a directory fails, also as root
				t.Fatal(err)
			}
		}, "rules.json", ""},
		"exclusions unanswered": {func(t *testing.T, a *App, _ string) {
			failRadarr(t, a, func(r *http.Request) bool {
				return r.URL.Path == "/api/v3/exclusions" && r.Method == http.MethodGet
			})
		}, "exclusions", ""},
		"unsavable memory": {func(t *testing.T, a *App, path string) {
			if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			blockSave(t, a, path)
		}, "rules.json", "{}"},
		"unsavable memory, first run": {blockSave, "rules.json", ""},
	} {
		t.Run(name, func(t *testing.T) {
			a, _, fsvc, _ := simklApp(t, time.Now())
			a.Config.SimklRulesFile = filepath.Join(t.TempDir(), "rules.json")
			tc.breakIt(t, a, a.Config.SimklRulesFile)
			logs := captureLog(t)
			if a.SimklSync() {
				t.Error("SimklSync returned true, want false (retry soon)")
			}
			if len(fsvc.moviePuts)+len(fsvc.exclusions) != 0 {
				t.Errorf("collection rule ran: puts %v exclusions %v", fsvc.moviePuts, fsvc.exclusions)
			}
			if len(fsvc.posted) != 2 || len(fsvc.deleted) != 4 {
				t.Errorf("Seerr's blocklist not synced: blocklisted %v, unblocked %v", fsvc.posted, fsvc.deleted)
			}
			if data, _ := os.ReadFile(a.Config.SimklRulesFile); string(data) != tc.file {
				t.Errorf("memory file is now %q, want %q", data, tc.file)
			}
			if !strings.Contains(logs.String(), tc.logged) {
				t.Errorf("log doesn't name %s: %s", tc.logged, logs.String())
			}
		})
	}
}

// Wanted are 104, 105 (available in Seerr, waiting in Radarr) and 106. Seerr answers 500 when its own TMDB lookup of a
// title fails, also for a title TMDB no longer has.
func TestSimklSyncWhenOwnedMoviesCantBeLookedUp(t *testing.T) {
	seerrStatus := func(code int, paths ...string) func(*testing.T, *App) {
		return func(t *testing.T, a *App) {
			seerr := failingProxy(t, a.Seerr.BaseURL, code, func(r *http.Request) bool {
				return slices.ContainsFunc(paths, func(p string) bool { return strings.HasPrefix(r.URL.Path, p) })
			})
			a.Seerr = NewSeerr(seerr, "k", 1)
		}
	}
	for name, tc := range map[string]struct {
		breakIt func(*testing.T, *App)
		done    bool   // SimklSync's answer; false: retry soon
		handled int    // movies excluded, and unmonitored
		logged  string // in exactly one log line
	}{
		"Plex down": {func(t *testing.T, a *App) {
			plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			t.Cleanup(plex.Close)
			a.Plex = NewPlex(plex.URL, "/volume1/Video")
		}, false, 1, "plex GET"},
		"Seerr down for all":      {seerrStatus(503, "/api/v1/movie/"), false, 0, "seerr GET"},
		"Seerr down for some":     {seerrStatus(503, "/api/v1/movie/104", "/api/v1/movie/106"), false, 1, "seerr GET"},
		"Seerr can't reach TMDB":  {seerrStatus(500, "/api/v1/movie/", "/api/v1/discover/trending"), false, 0, "seerr GET"},
		"Seerr can't look up any": {seerrStatus(500, "/api/v1/movie/"), true, 0, "seerr GET"},
		"Seerr can't look up one": {seerrStatus(500, "/api/v1/movie/106"), true, 1, "seerr GET"},
		"Seerr doesn't know one":  {seerrStatus(404, "/api/v1/movie/106"), true, 1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			a, _, fsvc, _ := simklApp(t, time.Now())
			tc.breakIt(t, a)
			logs := captureLog(t)
			if done := a.SimklSync(); done != tc.done {
				t.Errorf("SimklSync returned %v, want %v", done, tc.done)
			}
			if len(fsvc.exclusions) != tc.handled || len(fsvc.moviePuts) != tc.handled {
				t.Errorf("exclusions %v, puts %v, want %d of each", fsvc.exclusions, fsvc.moviePuts, tc.handled)
			}
			if tc.logged != "" && strings.Count(logs.String(), tc.logged) != 1 {
				t.Errorf("want one log line with %q: %s", tc.logged, logs.String())
			}
		})
	}
}

// Seerr answers the reads but not one of the blocklist changes: the dropped movie 102, or the completed movie 101.
func TestSimklSyncWhenSeerrRefusesABlocklistChange(t *testing.T) {
	block := func(r *http.Request) bool {
		body, _ := io.ReadAll(r.Body)
		return r.Method == http.MethodPost && strings.Contains(string(body), `"tmdbId":102`)
	}
	unblock := func(r *http.Request) bool {
		return r.Method == http.MethodDelete && r.URL.Path == "/api/v1/blocklist/101"
	}
	for name, tc := range map[string]struct {
		fails func(*http.Request) bool
		code  int  // 0: no answer
		done  bool // SimklSync's answer; false: retry soon
	}{
		"block, Seerr down":      {block, 503, false},
		"block, Seerr error":     {block, 500, false},
		"block, no answer":       {block, 0, false},
		"block, title refused":   {block, 409, true},
		"unblock, Seerr down":    {unblock, 503, false},
		"unblock, Seerr error":   {unblock, 500, false},
		"unblock, no answer":     {unblock, 0, false},
		"unblock, title refused": {unblock, 404, true},
	} {
		t.Run(name, func(t *testing.T) {
			a, _, fsvc, _ := simklApp(t, time.Now())
			services := a.Seerr.BaseURL
			a.Seerr = NewSeerr(failingProxy(t, services, tc.code, tc.fails), "k", 1)
			if done := a.SimklSync(); done != tc.done {
				t.Errorf("SimklSync returned %v, want %v", done, tc.done)
			}
			if n := len(fsvc.posted) + len(fsvc.deleted); n != 5 {
				t.Errorf("blocklisted %v, unblocked %v, want the 5 other titles handled", fsvc.posted, fsvc.deleted)
			}
			if len(fsvc.exclusions) != 1 || len(fsvc.moviePuts) != 1 {
				t.Errorf("collection rule: exclusions %v, puts %v, want 1 of each", fsvc.exclusions, fsvc.moviePuts)
			}
			a.Seerr = NewSeerr(services, "k", 1)
			if !a.SimklSync() || len(fsvc.posted) != 2 || len(fsvc.deleted) != 4 {
				t.Errorf("next sync: blocklisted %v, unblocked %v, want the failed title handled too", fsvc.posted, fsvc.deleted)
			}
		})
	}
}
