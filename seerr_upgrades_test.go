package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func upRel(title string, res int, gb float64, approved bool) arrRelease {
	r := arrRelease{GUID: title, Title: title, Size: int64(gb * (1 << 30)), Approved: approved}
	r.Quality.Quality.Resolution = res
	return r
}

func TestBetterThan(t *testing.T) {
	have := []mediaVersion{{1080, 8 << 30}, {720, 2 << 30}}
	cases := []struct {
		r    arrRelease
		want bool
	}{
		{upRel("2160p", 2160, 15, true), true},
		{upRel("1080p bigger", 1080, 12.5, true), true}, // >= 1.5 x 8 GB
		{upRel("1080p slightly bigger", 1080, 9, true), false},
		{upRel("720p", 720, 6, true), false},
	}
	for _, c := range cases {
		if got := betterThan(c.r, have); got != c.want {
			t.Errorf("%s: better = %v, want %v", c.r.Title, got, c.want)
		}
	}
	if !betterThan(upRel("anything", 480, 1, true), nil) {
		t.Error("with no known version any release is better")
	}
	rs := betterReleases([]arrRelease{upRel("2160p not approved", 2160, 20, false), upRel("1080p", 1080, 9, true), upRel("2160p", 2160, 18, true)}, have)
	if len(rs) != 1 || rs[0].Title != "2160p" {
		t.Errorf("better: %v, want the approved 2160p release", rs)
	}
	if resolutionClass(800, 1920) != 1080 || resolutionClass(1600, 3840) != 2160 || resolutionClass(536, 1280) != 720 {
		t.Error("resolution classes from frame size")
	}
}

// fakeUpgradeEnv serves Seerr, Radarr and Jellyfin for the upgrade flow and records what curator did.
type fakeUpgradeEnv struct {
	mu          sync.Mutex
	issues      []map[string]any
	comments    []string
	resolved    []int
	movies      map[int]map[string]any // radarr id -> movie
	exclusions  []map[string]any
	releases    []arrRelease
	queue       []map[string]any // radarr's downloads
	grabbed     []string
	refuse      map[string]int // release guid -> status a grab of it is answered with
	lost        bool           // grabs work, but are answered with a 504
	tried       []string       // releases curator tried to grab, also the refused ones
	deleted     []string
	tagsCreated []string
	versions    []map[string]any // jellyfin media sources
	favorites   []map[string]any // jellyfin items user mallox marked
	fail        map[string]int   // "METHOD path" -> status it answers with instead
	writes      []string         // requests to Radarr other than GET, also the failed ones
}

func newFakeUpgradeEnv(t *testing.T) (*fakeUpgradeEnv, *httptest.Server) {
	env := &fakeUpgradeEnv{movies: map[int]map[string]any{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		defer env.mu.Unlock()
		p := r.URL.Path
		write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Method != http.MethodGet && strings.HasPrefix(p, "/api/v3/") {
			env.writes = append(env.writes, r.Method+" "+p)
		}
		if code := env.fail[r.Method+" "+p]; code != 0 {
			w.WriteHeader(code)
			write(map[string]any{})
			return
		}
		switch {
		case p == "/api/v1/issue":
			write(map[string]any{"pageInfo": map[string]any{"results": len(env.issues)}, "results": append([]map[string]any{}, env.issues...)})
		case strings.HasSuffix(p, "/comment"):
			env.comments = append(env.comments, body["message"].(string))
		case strings.HasSuffix(p, "/resolved"):
			env.resolved = append(env.resolved, 1)
			env.issues = slices.DeleteFunc(env.issues, func(is map[string]any) bool { return p == fmt.Sprintf("/api/v1/issue/%v/resolved", is["id"]) })
		case p == "/api/v3/movie" && r.Method == "GET":
			var out []map[string]any
			for _, m := range env.movies {
				if r.URL.Query().Get("tmdbId") == "" || jsonInt(m["tmdbId"]) == atoi(r.URL.Query().Get("tmdbId")) {
					out = append(out, m)
				}
			}
			write(out)
		case p == "/api/v3/movie" && r.Method == "POST":
			body["id"] = 99
			env.movies[99] = body
			write(body)
		case strings.HasPrefix(p, "/api/v3/movie/lookup/tmdb"):
			write(map[string]any{"title": "Face/Off", "year": 1997, "tmdbId": 754})
		case strings.HasPrefix(p, "/api/v3/movie/") && r.Method == "GET":
			id := atoi(strings.TrimPrefix(p, "/api/v3/movie/"))
			if m, ok := env.movies[id]; ok {
				write(m)
			} else {
				http.Error(w, "not found", 404)
			}
		case strings.HasPrefix(p, "/api/v3/movie/") && r.Method == "DELETE":
			env.deleted = append(env.deleted, p+"?"+r.URL.RawQuery)
			id := atoi(strings.TrimPrefix(p, "/api/v3/movie/"))
			if m := env.movies[id]; m != nil && r.URL.Query().Get("addImportExclusion") == "true" {
				env.exclusions = append(env.exclusions, map[string]any{"id": 17, "tmdbId": m["tmdbId"]})
			}
			delete(env.movies, id)
		case p == "/api/v3/queue":
			write(map[string]any{"records": env.queue})
		case strings.HasPrefix(p, "/api/v3/queue/") && r.Method == "DELETE":
			id := atoi(strings.TrimPrefix(p, "/api/v3/queue/"))
			env.queue = slices.DeleteFunc(env.queue, func(q map[string]any) bool { return q["id"] == id })
		case p == "/api/v3/exclusions":
			write(env.exclusions)
		case strings.HasPrefix(p, "/api/v3/exclusions/") && r.Method == "DELETE":
			env.exclusions = nil
		case p == "/api/v3/qualityprofile":
			write([]map[string]any{{"id": 4, "name": "HD-1080p"}, {"id": 7, "name": "4K preferred"}})
		case p == "/api/v3/rootfolder":
			write([]map[string]any{{"path": "/downloads/ravi/movies"}})
		case p == "/api/v3/tag" && r.Method == "GET":
			tags := []map[string]any{{"id": 1, "label": "1-mallox"}, {"id": 2, "label": "2-alice"}}
			for _, label := range env.tagsCreated {
				tags = append(tags, map[string]any{"id": 3, "label": label})
			}
			write(tags)
		case p == "/api/v3/tag" && r.Method == "POST":
			env.tagsCreated = append(env.tagsCreated, body["label"].(string))
			write(map[string]any{"id": 3, "label": body["label"]})
		case p == "/api/v3/release" && r.Method == "GET":
			write(env.releases)
		case p == "/api/v3/release" && r.Method == "POST":
			guid := body["guid"].(string)
			env.tried = append(env.tried, guid)
			if code := env.refuse[guid]; code != 0 {
				w.WriteHeader(code)
				return
			}
			env.grabbed = append(env.grabbed, guid)
			if env.lost {
				w.WriteHeader(http.StatusGatewayTimeout)
			}
		case p == "/Users":
			write([]map[string]any{{"Id": "kid", "Name": "kid", "Policy": map[string]any{"IsAdministrator": false}},
				{"Id": "admin", "Name": "mallox", "Policy": map[string]any{"IsAdministrator": true}}})
		case p == "/Users/admin/Items" && r.URL.Query().Get("Filters") == "IsFavorite":
			write(map[string]any{"Items": env.favorites})
		case p == "/Users/admin/Items":
			write(map[string]any{"Items": []map[string]any{{"Path": "/volume1/Video/Movies/Face Off (1997).mkv",
				"ProviderIds": map[string]string{"Tmdb": "754"}, "MediaSources": env.versions}}})
		default:
			t.Errorf("unexpected %s %s", r.Method, p)
			http.Error(w, "unexpected", 500)
		}
	}))
	t.Cleanup(srv.Close)
	return env, srv
}

func jsonInt(v any) int {
	f, _ := v.(float64)
	if i, ok := v.(int); ok {
		return i
	}
	return int(f)
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func newUpgradeApp(t *testing.T, url string) (*App, *time.Time) {
	a := newTestApp(t)
	now := time.Date(2026, 10, 25, 2, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return now }
	a.Seerr = NewSeerr(url, "k", 1)
	a.Radarr = NewArr(url, "k")
	a.Jellyfin = NewJellyfin(url, "k")
	a.Config.SeerrUpgradeProfile, a.Config.SeerrUpgradeDays = "4K preferred", 14
	a.Config.SeerrUpgradeStateFile = filepath.Join(t.TempDir(), "seerr-upgrades.json")
	a.Config.MovieArchiveTag, a.Config.MovieArchiveHostPath = "archive", "/volume1/Video/Movies"
	a.Config.MovieArchiveDir = "/archive/movies"
	a.Config.UserFolders = map[string]string{"1-mallox": "/downloads/ravi", "2-alice": "/downloads/alice"}
	return a, &now
}

func videoIssue(id, tmdb, user int) map[string]any {
	return map[string]any{"id": id, "issueType": 1, "status": 1, "media": map[string]any{"tmdbId": tmdb, "mediaType": "movie"},
		"createdBy": map[string]any{"id": user, "displayName": "x"}}
}

// archivedMovie sets up issue 5 for Face/Off, which Radarr no longer has: the archive step left its exclusion.
func archivedMovie(t *testing.T) (*fakeUpgradeEnv, *App, *time.Time) {
	t.Helper()
	env, srv := newFakeUpgradeEnv(t)
	a, now := newUpgradeApp(t, srv.URL)
	env.issues = []map[string]any{videoIssue(5, 754, 2)}
	env.exclusions = []map[string]any{{"id": 16, "tmdbId": 754}}
	return env, a, now
}

func TestSeerrUpgradeArchivedMovie(t *testing.T) {
	env, srv := newFakeUpgradeEnv(t)
	a, _ := newUpgradeApp(t, srv.URL)
	env.issues = []map[string]any{videoIssue(5, 754, 2),
		{"id": 6, "issueType": 2, "status": 1, "media": map[string]any{"tmdbId": 754, "mediaType": "movie"}}, // audio: ignored
		{"id": 7, "issueType": 1, "status": 1, "media": map[string]any{"tmdbId": 1399, "mediaType": "tv"}}}   // show: ignored
	env.exclusions = []map[string]any{{"id": 16, "tmdbId": 754}}
	env.versions = []map[string]any{{"Size": 8 << 30, "MediaStreams": []map[string]any{{"Type": "Video", "Height": 800, "Width": 1920}}}}
	env.releases = []arrRelease{upRel("FaceOff.2160p.notapproved", 2160, 30, false), upRel("FaceOff.1080p", 1080, 9, true), upRel("FaceOff.2160p", 2160, 25, true)}

	a.SeerrUpgrades()
	if len(env.exclusions) != 0 || env.movies[99] == nil {
		t.Fatalf("exclusion lifted and movie added: exclusions %v movies %v", env.exclusions, env.movies)
	}
	m := env.movies[99]
	if m["monitored"] != false || jsonInt(m["qualityProfileId"]) != 7 || m["rootFolderPath"] != "/downloads/ravi/movies" {
		t.Errorf("added movie settings: %v", m)
	}
	if tags := m["tags"].([]any); len(tags) != 2 || jsonInt(tags[0]) != 3 || jsonInt(tags[1]) != 2 {
		t.Errorf("tags %v, want the archive tag (created) and the reporter's 2-alice", tags)
	}
	if len(env.tagsCreated) != 1 || env.tagsCreated[0] != "archive" {
		t.Errorf("tags created %v", env.tagsCreated)
	}
	if len(env.grabbed) != 1 || env.grabbed[0] != "FaceOff.2160p" {
		t.Fatalf("grabbed %v, want the approved 2160p release", env.grabbed)
	}
	if len(env.comments) != 1 || !strings.Contains(env.comments[0], "Downloading a better version") || !strings.Contains(env.comments[0], "1080p, 8.0 GB") {
		t.Errorf("comments %v", env.comments)
	}
	// still downloading: nothing happens
	a.SeerrUpgrades()
	if len(env.comments) != 1 || len(env.resolved) != 0 {
		t.Errorf("no news while downloading: %v %v", env.comments, env.resolved)
	}
	// the archive step removed it from Radarr: done
	delete(env.movies, 99)
	a.SeerrUpgrades()
	if len(env.resolved) != 1 || !strings.Contains(env.comments[len(env.comments)-1], "Done") {
		t.Errorf("resolved %v comments %v", env.resolved, env.comments)
	}
}

func TestSeerrUpgradeGivesUpAndRestores(t *testing.T) {
	env, srv := newFakeUpgradeEnv(t)
	a, now := newUpgradeApp(t, srv.URL)
	env.issues = []map[string]any{videoIssue(8, 754, 1)}
	env.versions = []map[string]any{{"Size": 20 << 30, "MediaStreams": []map[string]any{{"Type": "Video", "Height": 2160, "Width": 3840}}}}
	env.releases = []arrRelease{upRel("FaceOff.2160p.small", 2160, 15, true)}

	a.SeerrUpgrades()
	a.SeerrUpgrades() // same day: no second search, no second comment
	if len(env.grabbed) != 0 || len(env.comments) != 1 || !strings.Contains(env.comments[0], "nothing better is available") {
		t.Fatalf("grabbed %v comments %v", env.grabbed, env.comments)
	}
	*now = now.Add(15 * 24 * time.Hour)
	a.SeerrUpgrades()
	if len(env.deleted) != 1 || !strings.Contains(env.deleted[0], "addImportExclusion=true") || env.movies[99] != nil {
		t.Errorf("movie curator added is removed again with its exclusion: %v", env.deleted)
	}
	if !strings.Contains(env.comments[len(env.comments)-1], "stopped looking") {
		t.Errorf("comments %v", env.comments)
	}
}

// The first comment names how long curator looks, and no number of days when it never gives up.
func TestSeerrUpgradeCommentNamesDays(t *testing.T) {
	for days, want := range map[int][2]string{
		0:  {"I'll look again every day.", "Looking for another copy of Dark Matter S02E08. The"},
		14: {"I'll look again every day for 14 days.", "Looking for another copy of Dark Matter S02E08 for up to 14 days. The"},
	} {
		env, srv := newFakeUpgradeEnv(t)
		a, _ := newUpgradeApp(t, srv.URL)
		a.Config.SeerrUpgradeDays = days
		env.issues = []map[string]any{videoIssue(8, 754, 1)}
		a.SeerrUpgrades()
		if len(env.comments) != 1 || !strings.HasSuffix(env.comments[0], want[0]) {
			t.Errorf("%d days: movie comments %q, want one ending in %q", days, env.comments, want[0])
		}

		episodes, b, _ := newEpisodeEnv(t)
		b.Config.SeerrUpgradeDays = days
		b.SeerrUpgrades()
		episodes.want(t, "first comment", []string{"9"}, nil, nil, want[1])
	}
}

// A refused first comment is posted by the next daily search, and only once.
func TestSeerrUpgradeRetriesFirstComment(t *testing.T) {
	env, srv := newFakeUpgradeEnv(t)
	a, now := newUpgradeApp(t, srv.URL)
	env.issues = []map[string]any{videoIssue(5, 754, 2)}
	env.fail = map[string]int{"POST /api/v1/issue/5/comment": http.StatusInternalServerError}
	a.SeerrUpgrades()
	env.fail = nil
	for day, want := range []int{0, 1, 1} { // day 0: the search isn't repeated for the comment
		a.SeerrUpgrades()
		if len(env.comments) != want {
			t.Fatalf("day %d: comments %q, want %d", day, env.comments, want)
		}
		*now = now.Add(24 * time.Hour)
	}
	if !strings.Contains(env.comments[0], "nothing better is available") {
		t.Errorf("comments %q", env.comments)
	}
}

func TestSeerrUpgradeIssueClosedByHand(t *testing.T) {
	env, srv := newFakeUpgradeEnv(t)
	a, _ := newUpgradeApp(t, srv.URL)
	env.issues = []map[string]any{videoIssue(9, 754, 1)}
	env.releases = nil
	a.SeerrUpgrades()
	env.issues = nil // closed in Seerr
	a.SeerrUpgrades()
	if len(env.deleted) != 1 {
		t.Errorf("movie added for a closed issue is removed again: %v", env.deleted)
	}
	if st := a.seerrUpgradeLog().items[9].Stage; st != "closed" {
		t.Errorf("stage %q", st)
	}
}

// endSearch lets curator add Face/Off for issue 5, then ends the search while Radarr answers the removal with status
// code. It returns with the movie still in Radarr and curator restarted.
func endSearch(t *testing.T, closed bool, code int) (*fakeUpgradeEnv, *App, *time.Time) {
	t.Helper()
	env, a, now := archivedMovie(t)
	a.SeerrUpgrades()
	env.fail = map[string]int{"DELETE /api/v3/movie/99": code}
	env.writes = nil
	if closed {
		env.issues = nil
	} else {
		*now = now.Add(15 * 24 * time.Hour)
	}
	a.SeerrUpgrades()
	if len(env.writes) != 1 || env.movies[99] == nil || len(env.exclusions) != 0 {
		t.Fatalf("removal refused: writes %v movies %v exclusions %v", env.writes, env.movies, env.exclusions)
	}
	a.seerrUpgradesOnce, a.seerrUpgrades = sync.Once{}, nil
	return env, a, now
}

func TestSeerrUpgradeRetriesRemoval(t *testing.T) {
	for _, tc := range []struct {
		name     string
		closed   bool // by hand, instead of giving up
		comments int
	}{
		{"gave up", false, 2},
		{"closed by hand", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, a, now := endSearch(t, tc.closed, http.StatusServiceUnavailable)
			env.issues = nil
			*now = now.Add(seerrUpgradeKeep + time.Hour) // still down when finished entries are forgotten
			a.SeerrUpgrades()
			radarr := a.Radarr
			a.Radarr, a.Sonarr = nil, NewSonarr(radarr.BaseURL, "k") // Radarr taken out of the settings: it waits
			a.SeerrUpgrades()
			a.Radarr = radarr
			if rec := a.seerrUpgradeLog().items[5]; rec == nil || rec.Stage != "closed" {
				t.Fatalf("record %+v, want it kept as closed", rec)
			}

			env.fail = nil
			a.SeerrUpgrades()
			a.SeerrUpgrades()
			if len(env.deleted) != 1 || !strings.Contains(env.deleted[0], "addImportExclusion=true") || len(env.movies) != 0 || len(env.exclusions) != 1 {
				t.Errorf("deleted %v movies %v exclusions %v, want one removal with the exclusion", env.deleted, env.movies, env.exclusions)
			}
			if len(env.comments) != tc.comments {
				t.Errorf("comments %q, want %d", env.comments, tc.comments)
			}
		})
	}
}

func TestSeerrUpgradeRemovalEndsWhenMovieIsGone(t *testing.T) {
	env, a, _ := endSearch(t, true, http.StatusServiceUnavailable)
	delete(env.movies, 99)
	env.fail["DELETE /api/v3/movie/99"] = http.StatusNotFound
	a.SeerrUpgrades()
	a.SeerrUpgrades()
	if len(env.writes) != 2 {
		t.Errorf("writes %v, want no removal after the 404", env.writes)
	}
}

// wantTakenOver checks that the movie is still in Radarr for the running search and removed when that gives up.
func wantTakenOver(t *testing.T, env *fakeUpgradeEnv, a *App, now *time.Time) {
	t.Helper()
	if len(env.deleted) != 0 || env.movies[99] == nil {
		t.Fatalf("new search: deleted %v movies %v", env.deleted, env.movies)
	}
	*now = now.Add(15 * 24 * time.Hour)
	a.SeerrUpgrades()
	if len(env.deleted) != 1 || len(env.exclusions) != 1 {
		t.Errorf("gave up again: deleted %v exclusions %v", env.deleted, env.exclusions)
	}
}

// A new issue for a movie still to be removed takes the movie over: it stays while that search runs, and goes with it.
func TestSeerrUpgradeNewIssueTakesOverRemoval(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed by hand %v", closed), func(t *testing.T) {
			env, a, now := endSearch(t, closed, http.StatusServiceUnavailable)
			env.fail = nil
			env.issues = append(env.issues, videoIssue(6, 754, 2))
			a.SeerrUpgrades()
			a.SeerrUpgrades()
			wantTakenOver(t, env, a, now)
		})
	}
}

func TestSeerrUpgradeReopenedIssue(t *testing.T) {
	for name, end := range map[string]func(*fakeUpgradeEnv, *App, *time.Time){
		"closed by hand": func(env *fakeUpgradeEnv, _ *App, _ *time.Time) { env.issues = nil },
		"resolved by curator": func(env *fakeUpgradeEnv, a *App, now *time.Time) {
			env.movies[1404] = radarrFile(2160, 24, now.Add(time.Hour), 2)
			a.SeerrUpgrades()
			if len(env.resolved) != 1 || len(env.issues) != 0 {
				t.Fatalf("resolved %v issues %v", env.resolved, env.issues)
			}
		},
		"closed, then the download arrived": func(env *fakeUpgradeEnv, a *App, now *time.Time) {
			env.issues = nil
			a.SeerrUpgrades()
			env.movies[1404] = radarrFile(2160, 24, now.Add(time.Hour), 2)
			env.queue = []map[string]any{{"id": 1, "movieId": 1404, "sizeleft": 0}} // for a moment after the import
		},
		"closed, then the download stopped": func(env *fakeUpgradeEnv, a *App, now *time.Time) {
			env.queue = []map[string]any{{"id": 1, "movieId": 1404, "sizeleft": 5000}}
			a.SeerrUpgrades()
			env.issues = nil
			a.SeerrUpgrades()
			*now = now.Add(4 * 24 * time.Hour)
		},
		"closed after giving up": func(env *fakeUpgradeEnv, a *App, now *time.Time) {
			*now = now.Add(4 * 24 * time.Hour) // the download never arrived
			a.SeerrUpgrades()
			*now = now.Add(15 * 24 * time.Hour)
			a.SeerrUpgrades()
			if st := a.seerrUpgradeLog().items[5].Stage; st != "gave_up" {
				t.Fatalf("stage %q", st)
			}
			env.issues = nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			env, a, now := grabForRadarrMovie(t, nil, 2)
			end(env, a, now)
			a.SeerrUpgrades() // sees it closed
			a.seerrUpgradesOnce, a.seerrUpgrades = sync.Once{}, nil
			env.releases = []arrRelease{upRel("FaceOff.2160p.better", 2160, 50, true)}
			env.issues = []map[string]any{videoIssue(5, 754, 2)}
			comments := len(env.comments)
			a.SeerrUpgrades()
			if len(env.grabbed) != 2 || env.grabbed[1] != "FaceOff.2160p.better" || len(env.comments) != comments+1 {
				t.Errorf("grabbed %v comments %q, want a new search", env.grabbed, env.comments)
			}
		})
	}
}

// Closed by mistake and reopened while the download runs: that download goes on, and no second one is grabbed.
func TestSeerrUpgradeReopenedDuringDownload(t *testing.T) {
	for name, left := range map[string]int{"downloading": 5000, "waiting for the import": 0} {
		t.Run(name, func(t *testing.T) {
			env, a, now := archivedMovie(t)
			env.releases = []arrRelease{upRel("FaceOff.2160p", 2160, 25, true)}
			a.SeerrUpgrades()
			issues := env.issues
			env.issues = nil
			a.SeerrUpgrades() // sees it closed
			a.seerrUpgradesOnce, a.seerrUpgrades = sync.Once{}, nil
			*now = now.Add(4 * 24 * time.Hour)
			env.issues, env.releases = issues, []arrRelease{upRel("FaceOff.2160p.better", 2160, 50, true)}
			env.queue = []map[string]any{{"id": 1, "movieId": 99, "sizeleft": left}}
			env.fail = map[string]int{"GET /api/v3/queue": http.StatusServiceUnavailable}
			a.SeerrUpgrades()
			if len(env.grabbed) != 1 || len(env.comments) != 1 {
				t.Fatalf("queue unknown: grabbed %v comments %q, want it to wait", env.grabbed, env.comments)
			}
			env.fail = nil
			a.SeerrUpgrades()
			a.SeerrUpgrades()
			env.queue = nil
			archiveFaceOff(env)
			a.SeerrUpgrades()
			if len(env.grabbed) != 1 || len(env.resolved) != 1 || len(env.movies) != 0 || len(env.exclusions) != 1 {
				t.Errorf("grabbed %v resolved %v movies %v exclusions %v", env.grabbed, env.resolved, env.movies, env.exclusions)
			}
			if len(env.comments) != 2 || !strings.HasPrefix(env.comments[1], "Done") {
				t.Errorf("comments %q", env.comments)
			}
		})
	}
}

// An issue nobody closed stays finished, also when Seerr can't be asked in between.
func TestSeerrUpgradeOpenIssueStaysFinished(t *testing.T) {
	for _, stage := range []string{"gave_up", "declined"} {
		t.Run(stage, func(t *testing.T) {
			env, srv := newFakeUpgradeEnv(t)
			a, now := newUpgradeApp(t, srv.URL)
			env.issues = []map[string]any{videoIssue(5, 754, 2)}
			if stage == "declined" {
				env.movies[1404] = radarrFile(1080, 8, *now, 2)
				env.movies[1404]["movieFile"].(map[string]any)["path"] = "/archive/movies/Face Off (1997).mkv"
			}
			a.SeerrUpgrades()
			*now = now.Add(15 * 24 * time.Hour)
			a.SeerrUpgrades()
			comments := len(env.comments)
			env.movies[1404] = radarrFile(1080, 8, *now, 2)
			env.releases = []arrRelease{upRel("FaceOff.2160p", 2160, 25, true)}
			for _, answer := range []int{0, http.StatusServiceUnavailable, http.StatusOK, 0} { // 200: without a list
				env.fail = map[string]int{"GET /api/v1/issue": answer}
				a.SeerrUpgrades()
				*now = now.Add(seerrUpgradeKeep)
			}
			if st := a.seerrUpgradeLog().items[5].Stage; st != stage || len(env.grabbed) != 0 || len(env.comments) != comments {
				t.Errorf("stage %q grabbed %v comments %q", st, env.grabbed, env.comments)
			}
		})
	}
}

// The movie curator added stays while the reopened issue is worked on, and goes when that search ends.
func TestSeerrUpgradeReopenedTakesOverRemoval(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed by hand %v", closed), func(t *testing.T) {
			env, a, now := endSearch(t, closed, http.StatusServiceUnavailable)
			env.issues = nil
			a.SeerrUpgrades() // still can't be removed
			env.fail = map[string]int{"GET /api/v3/movie": http.StatusServiceUnavailable}
			env.issues = []map[string]any{videoIssue(5, 754, 2)}
			a.SeerrUpgrades()
			env.fail = nil
			a.SeerrUpgrades()
			wantTakenOver(t, env, a, now)
		})
	}
}

func TestSeerrUpgradeDryRunKeepsRemovalPending(t *testing.T) {
	env, a, _ := endSearch(t, true, http.StatusServiceUnavailable)
	env.fail = nil
	a.Config.DryRun = true
	a.SeerrUpgrades()
	if len(env.deleted) != 0 {
		t.Fatalf("dry run deleted %v", env.deleted)
	}
	a.Config.DryRun = false
	a.SeerrUpgrades()
	if len(env.deleted) != 1 {
		t.Errorf("after the dry run: deleted %v", env.deleted)
	}
}

// The import exclusion of an archived film stays until Radarr has the movie, whichever step before that fails.
func TestSeerrUpgradeKeepsExclusionWhenAddingFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fail  string // request Radarr answers with an error
		title string // what the last comment calls the movie
	}{
		{"missing profile", "", "Face/Off (1997)"},
		{"lookup", "GET /api/v3/movie/lookup/tmdb", "this movie"},
		{"profiles", "GET /api/v3/qualityprofile", "Face/Off (1997)"},
		{"root folders", "GET /api/v3/rootfolder", "Face/Off (1997)"},
		{"tags", "GET /api/v3/tag", "Face/Off (1997)"},
		{"creating a tag", "POST /api/v3/tag", "Face/Off (1997)"},
		{"add", "POST /api/v3/movie", "Face/Off (1997)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, a, now := archivedMovie(t)
			if tc.fail == "" {
				a.Config.SeerrUpgradeProfile = "not in Radarr"
			} else {
				env.fail = map[string]int{tc.fail: http.StatusInternalServerError}
			}

			a.SeerrUpgrades()
			if len(env.exclusions) != 1 || len(env.movies) != 0 {
				t.Fatalf("exclusions %v movies %v, want the exclusion kept", env.exclusions, env.movies)
			}

			*now = now.Add(15 * 24 * time.Hour)
			a.SeerrUpgrades()
			if len(env.exclusions) != 1 {
				t.Errorf("after giving up: exclusions %v", env.exclusions)
			}
			if len(env.comments) != 1 || !strings.HasPrefix(env.comments[0], "No better version of "+tc.title+" turned up in 14 days") {
				t.Errorf("comments %q, want one that names %s", env.comments, tc.title)
			}
		})
	}
}

func TestSeerrUpgradeExclusionLiftedAndRestored(t *testing.T) {
	env, a, now := archivedMovie(t)

	a.SeerrUpgrades()
	if len(env.exclusions) != 0 || env.movies[99] == nil {
		t.Fatalf("added: exclusions %v movies %v", env.exclusions, env.movies)
	}
	*now = now.Add(15 * 24 * time.Hour)
	a.SeerrUpgrades()
	if len(env.exclusions) != 1 || len(env.movies) != 0 {
		t.Errorf("gave up: exclusions %v movies %v", env.exclusions, env.movies)
	}
}

// When only lifting the exclusion fails, the movie still counts as added by curator: the search goes on and giving up
// removes it.
func TestSeerrUpgradeLiftingExclusionFails(t *testing.T) {
	for _, fail := range []string{"GET /api/v3/exclusions", "DELETE /api/v3/exclusions/16"} {
		t.Run(fail, func(t *testing.T) {
			env, a, _ := archivedMovie(t)
			env.releases = []arrRelease{upRel("FaceOff.2160p", 2160, 25, true)}
			env.fail = map[string]int{fail: http.StatusInternalServerError}

			a.SeerrUpgrades()
			if rec := a.seerrUpgradeLog().items[5]; !rec.Added || rec.RadarrID != 99 || len(env.grabbed) != 1 {
				t.Errorf("record %+v grabbed %v", rec, env.grabbed)
			}
		})
	}
}

func TestSeerrUpgradeDryRunLeavesRadarrAlone(t *testing.T) {
	env, srv := newFakeUpgradeEnv(t)
	a, now := newUpgradeApp(t, srv.URL)
	a.Config.DryRun = true
	env.issues = []map[string]any{videoIssue(5, 754, 2)}
	env.exclusions = []map[string]any{{"id": 16, "tmdbId": 754}}
	env.releases = []arrRelease{upRel("FaceOff.2160p", 2160, 25, true)}

	logs := captureLog(t)
	a.SeerrUpgrades()
	if !strings.Contains(logs.String(), "would search a better version of Face/Off (1997)") {
		t.Errorf("logged %s", logs)
	}
	*now = now.Add(15 * 24 * time.Hour)
	a.SeerrUpgrades()
	if len(env.writes) != 0 || len(env.comments) != 0 {
		t.Errorf("dry run sent %v, commented %v", env.writes, env.comments)
	}
}

// A dry run doesn't use up SEERR_UPGRADE_DAYS, whether it saw the issue first or came in the middle of the search.
func TestSeerrUpgradeDryRunDoesNotCount(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprintf("search started before: %v", started), func(t *testing.T) {
			env, srv := newFakeUpgradeEnv(t)
			a, now := newUpgradeApp(t, srv.URL)
			env.issues = []map[string]any{videoIssue(5, 754, 2)}
			if started {
				a.SeerrUpgrades() // nothing better yet
				*now = now.Add(24 * time.Hour)
			}
			env.releases = []arrRelease{upRel("FaceOff.2160p", 2160, 25, true)}
			a.Config.DryRun = true
			logs := captureLog(t)
			for range 15 * 4 { // 15 days
				a.SeerrUpgrades()
				*now = now.Add(6 * time.Hour)
			}
			if n := strings.Count(logs.String(), "[dry run] Seerr upgrades: would search"); n != 15 {
				t.Errorf("logged %d times in 15 days, want once a day", n)
			}
			if len(env.grabbed) != 0 {
				t.Fatalf("dry run grabbed %v", env.grabbed)
			}
			a.seerrUpgradesOnce, a.seerrUpgrades = sync.Once{}, nil // changing DRY_RUN takes a restart
			a.Config.DryRun = false
			a.SeerrUpgrades()
			if len(env.grabbed) != 1 {
				t.Errorf("first run after the dry run: grabbed %v comments %v", env.grabbed, env.comments)
			}
		})
	}
}

func TestSeerrUpgradeDryRunLogsOnceADay(t *testing.T) {
	quiet := func(t *testing.T, a *App, want string) {
		t.Helper()
		a.Config.DryRun = true
		logs := captureLog(t)
		for range 3 {
			a.SeerrUpgrades()
		}
		if n := strings.Count(logs.String(), "[dry run]"); n != 1 || !strings.Contains(logs.String(), want) {
			t.Errorf("want %q once, logged:\n%s", want, logs)
		}
	}
	t.Run("download", func(t *testing.T) {
		_, a, _ := grabForRadarrMovie(t, nil, 2)
		quiet(t, a, "would check the download")
	})
	t.Run("removal", func(t *testing.T) {
		_, a, _ := endSearch(t, true, http.StatusServiceUnavailable)
		quiet(t, a, "would remove")
	})
	t.Run("episode", func(t *testing.T) {
		_, a, _ := newEpisodeEnv(t)
		quiet(t, a, "would handle issue")
	})
	t.Run("archived movie", func(t *testing.T) {
		env, srv := newFakeUpgradeEnv(t)
		a, now := newUpgradeApp(t, srv.URL)
		env.issues = []map[string]any{videoIssue(5, 754, 2)}
		m := radarrFile(1080, 8, *now)
		m["movieFile"].(map[string]any)["path"] = "/archive/movies/Face Off.mkv"
		env.movies[1404] = m
		quiet(t, a, "would decline issue")
	})
}

// Without the last comment nobody would know that curator stopped looking.
func TestSeerrUpgradeRetriesLastComment(t *testing.T) {
	env, srv := newFakeUpgradeEnv(t)
	a, now := newUpgradeApp(t, srv.URL)
	env.issues = []map[string]any{videoIssue(5, 754, 2)}
	a.SeerrUpgrades()
	*now = now.Add(15 * 24 * time.Hour)
	env.fail = map[string]int{"POST /api/v1/issue/5/comment": http.StatusInternalServerError}
	a.SeerrUpgrades()
	if st := a.seerrUpgradeLog().items[5].Stage; st != "searching" || len(env.deleted) != 0 {
		t.Fatalf("comment refused: stage %q, deleted %v", st, env.deleted)
	}
	env.fail = nil
	for range 3 {
		*now = now.Add(15 * time.Minute)
		a.SeerrUpgrades()
	}
	if len(env.comments) != 2 || !strings.Contains(env.comments[1], "stopped looking") || len(env.deleted) != 1 {
		t.Errorf("comments %v deleted %v, want one last comment and the movie removed", env.comments, env.deleted)
	}
}

func TestSeerrUpgradeWaitsForJellyfinVersions(t *testing.T) {
	for _, path := range []string{"/Users", "/Users/admin/Items"} {
		t.Run(path, func(t *testing.T) {
			env, srv := newFakeUpgradeEnv(t)
			a, now := newUpgradeApp(t, srv.URL)
			env.issues = []map[string]any{videoIssue(5, 754, 2)}
			env.versions = []map[string]any{{"Size": 8 << 30, "MediaStreams": []map[string]any{{"Type": "Video", "Height": 800, "Width": 1920}}}}
			env.releases = []arrRelease{upRel("FaceOff.720p", 720, 3, true), upRel("FaceOff.2160p", 2160, 25, true)}
			env.fail = map[string]int{"GET " + path: http.StatusServiceUnavailable}

			a.SeerrUpgrades()
			rec := a.seerrUpgradeLog().items[5]
			if len(env.grabbed) != 0 || len(env.comments) != 0 || rec.Stage != "searching" {
				t.Fatalf("versions unknown: grabbed %v comments %v stage %q", env.grabbed, env.comments, rec.Stage)
			}

			env.fail = nil
			*now = now.Add(15 * time.Minute)
			a.SeerrUpgrades()
			if len(env.grabbed) != 1 || env.grabbed[0] != "FaceOff.2160p" || rec.Stage != "grabbed" || !rec.Added {
				t.Errorf("next run: grabbed %v record %+v, want the 2160p release", env.grabbed, rec)
			}
		})
	}
}

func TestSeerrUpgradeWithoutKnownVersions(t *testing.T) {
	for name, setup := range map[string]func(*App){
		"jellyfin knows none":     func(*App) {},
		"jellyfin not configured": func(a *App) { a.Jellyfin = nil },
	} {
		t.Run(name, func(t *testing.T) {
			env, srv := newFakeUpgradeEnv(t)
			a, _ := newUpgradeApp(t, srv.URL)
			setup(a)
			env.issues = []map[string]any{videoIssue(5, 754, 2)}
			env.releases = []arrRelease{upRel("FaceOff.720p", 720, 3, true)}
			a.SeerrUpgrades()
			if len(env.grabbed) != 1 || len(env.comments) != 1 || !strings.Contains(env.comments[0], "current: unknown") {
				t.Errorf("grabbed %v comments %v, want the first approved release", env.grabbed, env.comments)
			}
		})
	}
}

func TestSeerrUpgradeOnlyStatus404IsDone(t *testing.T) {
	env, srv := newFakeUpgradeEnv(t)
	a, _ := newUpgradeApp(t, srv.URL)
	env.issues = []map[string]any{videoIssue(5, 754, 2)}
	rec := &seerrUpgradeRecord{Tmdb: 754, Title: "Face/Off (1997)", Stage: "grabbed", RadarrID: 1404, GrabbedAt: a.now(), Release: "FaceOff.2160p"}
	a.seerrUpgradeLog().items[5] = rec

	env.fail = map[string]int{"GET /api/v3/movie/1404": http.StatusServiceUnavailable}
	a.SeerrUpgrades()
	if len(env.comments) != 0 || len(env.resolved) != 0 || rec.Stage != "grabbed" {
		t.Fatalf("Radarr down: comments %v resolved %v stage %q", env.comments, env.resolved, rec.Stage)
	}

	env.fail = nil // the movie isn't in Radarr: a real 404
	a.SeerrUpgrades()
	if len(env.resolved) != 1 || rec.Stage != "done" {
		t.Errorf("movie left Radarr: resolved %v stage %q", env.resolved, rec.Stage)
	}
}

func TestSeerrUpgradeFailedSearchOrGrab(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string // GET searches, POST grabs
		code   int
		retry  bool // on the next run instead of a day later
	}{
		{"search outage", http.MethodGet, http.StatusServiceUnavailable, true},
		{"search refused", http.MethodGet, http.StatusBadRequest, false},
		{"grab outage", http.MethodPost, http.StatusServiceUnavailable, true},
		{"grab refused", http.MethodPost, http.StatusBadRequest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, srv := newFakeUpgradeEnv(t)
			a, now := newUpgradeApp(t, srv.URL)
			env.issues = []map[string]any{videoIssue(5, 754, 2)}
			env.releases = []arrRelease{upRel("FaceOff.2160p", 2160, 25, true)}
			last := now.Add(-25 * time.Hour)
			rec := &seerrUpgradeRecord{Tmdb: 754, Stage: "searching", Started: last, LastSearch: last}
			a.seerrUpgradeLog().items[5] = rec
			env.fail = map[string]int{tc.method + " /api/v3/release": tc.code}

			a.SeerrUpgrades()
			if len(env.grabbed) != 0 || len(env.comments) != 0 || rec.Stage != "searching" || rec.LastSearch.Equal(last) != tc.retry {
				t.Fatalf("request failed: grabbed %v comments %v record %+v", env.grabbed, env.comments, rec)
			}

			env.fail = nil
			*now = now.Add(15 * time.Minute)
			a.SeerrUpgrades()
			if (len(env.grabbed) == 1) != tc.retry {
				t.Errorf("next run: grabbed %v, want a search: %v", env.grabbed, tc.retry)
			}
		})
	}
}

// When Radarr refuses a grab, the next release that beats the current version is tried; when it doesn't answer, none is.
func TestSeerrUpgradeRefusedGrab(t *testing.T) {
	const gone, down = http.StatusConflict, http.StatusServiceUnavailable
	better := func(n int) (rs []arrRelease) {
		for i := range n {
			rs = append(rs, upRel(fmt.Sprintf("r%d", i+1), 2160, 25, true))
		}
		return rs
	}
	for _, tc := range []struct {
		name     string
		releases []arrRelease
		refuse   map[string]int
		tried    string
		grabbed  string
		retry    bool // on the next run instead of a day later
	}{
		{"next better one", []arrRelease{upRel("r1", 2160, 25, true), upRel("not approved", 2160, 30, false),
			upRel("not better", 1080, 9, true), upRel("r2", 2160, 20, true), upRel("r3", 2160, 22, true)},
			map[string]int{"r1": gone}, "r1,r2", "r2", false},
		{"no other better one", []arrRelease{upRel("r1", 2160, 25, true), upRel("not better", 1080, 9, true)},
			map[string]int{"r1": gone}, "r1", "", false},
		{"outage", better(2), map[string]int{"r1": down}, "r1", "", true},
		{"outage after a refusal", better(3), map[string]int{"r1": gone, "r2": down}, "r1,r2", "", true},
		{"at most 5", better(6), map[string]int{"r1": gone, "r2": gone, "r3": gone, "r4": gone, "r5": gone}, "r1,r2,r3,r4,r5", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, a, now := archivedMovie(t)
			env.versions = []map[string]any{{"Size": 8 << 30, "MediaStreams": []map[string]any{{"Type": "Video", "Height": 800, "Width": 1920}}}}
			env.releases, env.refuse = tc.releases, tc.refuse
			last := now.Add(-25 * time.Hour)
			rec := &seerrUpgradeRecord{Tmdb: 754, Stage: "searching", Started: last, LastSearch: last}
			a.seerrUpgradeLog().items[5] = rec

			a.SeerrUpgrades()
			if got := strings.Join(env.tried, ","); got != tc.tried {
				t.Errorf("tried %s, want %s", got, tc.tried)
			}
			if got := strings.Join(env.grabbed, ","); got != tc.grabbed || rec.Release != tc.grabbed {
				t.Errorf("grabbed %q, record names %q, want %q", got, rec.Release, tc.grabbed)
			}
			if tc.grabbed == "" && (len(env.comments) != 0 || rec.Stage != "searching") {
				t.Errorf("nothing grabbed: comments %v stage %s", env.comments, rec.Stage)
			}
			if tc.grabbed != "" && (len(env.comments) != 1 || !strings.Contains(env.comments[0], ": "+tc.grabbed+" (2160p, 20.0 GB")) {
				t.Errorf("comments %v, want one naming %s", env.comments, tc.grabbed)
			}
			if rec.LastSearch.Equal(last) != tc.retry {
				t.Errorf("last search %s, want a retry on the next run: %v", rec.LastSearch, tc.retry)
			}
		})
	}
}

// radarrFile is Face/Off as Radarr has it, with a file added at the given time.
func radarrFile(res int, gb float64, added time.Time, tags ...int) map[string]any {
	return map[string]any{"id": 1404, "tmdbId": 754, "title": "Face/Off", "year": 1997, "tags": tags, "hasFile": true,
		"movieFile": map[string]any{"path": fmt.Sprintf("/downloads/alice/movies/Face Off/Face Off %dp.mkv", res), "size": int64(gb * (1 << 30)),
			"dateAdded": added, "quality": map[string]any{"quality": map[string]any{"resolution": res}}}}
}

// grabForRadarrMovie runs the upgrade up to the grab for a movie Radarr already has in 1080p.
func grabForRadarrMovie(t *testing.T, setup func(*fakeUpgradeEnv, *App), tags ...int) (*fakeUpgradeEnv, *App, *time.Time) {
	t.Helper()
	env, srv := newFakeUpgradeEnv(t)
	a, now := newUpgradeApp(t, srv.URL)
	env.issues = []map[string]any{videoIssue(5, 754, 2)}
	env.movies[1404] = radarrFile(1080, 8, now.Add(-90*24*time.Hour), tags...)
	env.releases = []arrRelease{upRel("FaceOff.2160p", 2160, 25, true)}
	if setup != nil {
		setup(env, a)
	}
	a.SeerrUpgrades()
	if len(env.grabbed) != 1 || len(env.comments) != 1 {
		t.Fatalf("grabbed %v comments %v", env.grabbed, env.comments)
	}
	return env, a, now
}

func TestSeerrUpgradeMovieStaysInRadarr(t *testing.T) {
	env, a, now := grabForRadarrMovie(t, nil, 2)
	if !strings.Contains(env.comments[0], "replaces the current file") {
		t.Errorf("comment %q", env.comments[0])
	}
	a.SeerrUpgrades()
	if len(env.comments) != 1 || len(env.resolved) != 0 {
		t.Fatalf("still downloading: comments %v resolved %v", env.comments, env.resolved)
	}

	// the state survives a restart
	a.seerrUpgradesOnce, a.seerrUpgrades = sync.Once{}, nil
	env.movies[1404] = radarrFile(2160, 24, now.Add(time.Hour), 2)
	*now = now.Add(4 * 24 * time.Hour)
	a.SeerrUpgrades()
	if len(env.resolved) != 1 || len(env.grabbed) != 1 || a.seerrUpgradeLog().items[5].Stage != "done" {
		t.Fatalf("resolved %v grabbed %v record %+v", env.resolved, env.grabbed, a.seerrUpgradeLog().items[5])
	}
	if len(env.comments) != 2 || !strings.Contains(env.comments[1], "Done") || !strings.Contains(env.comments[1], "replaced the old one") {
		t.Errorf("comments %v", env.comments)
	}
	if strings.Contains(strings.Join(env.comments, " "), "archive") {
		t.Errorf("comments mention the archive: %v", env.comments)
	}
	if tags := env.movies[1404]["tags"].([]int); len(tags) != 1 || tags[0] != 2 || len(env.tagsCreated) != 0 || len(env.deleted) != 0 {
		t.Errorf("tags %v created %v deleted %v", tags, env.tagsCreated, env.deleted)
	}
}

func TestSeerrUpgradeMarkedMovieWaitsForArchive(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(*fakeUpgradeEnv, *App)
		tags  []int
	}{
		"archive tag": {func(env *fakeUpgradeEnv, _ *App) { env.tagsCreated = []string{"archive"} }, []int{2, 3}},
		"favourite": {func(env *fakeUpgradeEnv, a *App) {
			a.Config.JellyfinArchiveUsers = []string{"mallox"}
			env.favorites = []map[string]any{{"ProviderIds": map[string]string{"Tmdb": "754"}}}
		}, []int{2}},
	} {
		t.Run(name, func(t *testing.T) {
			env, a, now := grabForRadarrMovie(t, tc.setup, tc.tags...)
			if !strings.Contains(env.comments[0], "into the archive") {
				t.Errorf("comment %q", env.comments[0])
			}
			env.movies[1404] = radarrFile(2160, 24, now.Add(time.Hour), tc.tags...)
			*now = now.Add(2 * time.Hour)
			a.SeerrUpgrades()
			if len(env.resolved) != 0 {
				t.Fatal("resolved before the movie was archived")
			}
			delete(env.movies, 1404)
			a.SeerrUpgrades()
			if len(env.resolved) != 1 || !strings.Contains(env.comments[len(env.comments)-1], "is in the archive") {
				t.Errorf("resolved %v comments %v", env.resolved, env.comments)
			}
		})
	}
}

func TestSeerrUpgradeUnmarkedMovieLeavesRadarr(t *testing.T) {
	env, a, _ := grabForRadarrMovie(t, nil, 2)
	delete(env.movies, 1404) // watched and deleted, or marked and archived since the last run
	a.SeerrUpgrades()
	if len(env.resolved) != 1 || !strings.Contains(env.comments[1], "no longer in Radarr") {
		t.Errorf("resolved %v comments %v", env.resolved, env.comments)
	}
}

func TestSeerrUpgradeNotImported(t *testing.T) {
	added := time.Date(2026, 10, 25, 3, 0, 0, 0, time.UTC) // an hour after the grab
	for name, file := range map[string]map[string]any{
		"old file":                 radarrFile(1080, 8, added.Add(-90*24*time.Hour), 2),
		"old file read again":      radarrFile(1080, 8, added, 2),
		"another file, not better": radarrFile(720, 12, added, 2),
	} {
		t.Run(name, func(t *testing.T) {
			env, a, now := grabForRadarrMovie(t, nil, 2)
			env.movies[1404] = file
			*now = now.Add(4 * 24 * time.Hour)
			a.SeerrUpgrades()
			if len(env.resolved) != 0 || !strings.Contains(env.comments[1], "didn't finish") {
				t.Fatalf("resolved %v comments %v", env.resolved, env.comments)
			}
			a.SeerrUpgrades()
			if len(env.grabbed) != 2 {
				t.Errorf("grabbed %v, want a new search", env.grabbed)
			}
		})
	}
}

// A file better than the old one but below the grabbed release counts only when the release had its 3 days.
func TestSeerrUpgradeSmallerStepWaitsForRelease(t *testing.T) {
	env, a, now := grabForRadarrMovie(t, nil, 2)
	env.movies[1404] = radarrFile(1080, 9, now.Add(time.Hour), 2)
	*now = now.Add(2 * time.Hour)
	a.SeerrUpgrades()
	if len(env.resolved) != 0 {
		t.Fatal("resolved while the 2160p release is still downloading")
	}
	*now = now.Add(4 * 24 * time.Hour)
	a.SeerrUpgrades()
	if len(env.resolved) != 1 || len(env.grabbed) != 1 {
		t.Errorf("resolved %v grabbed %v comments %v", env.resolved, env.grabbed, env.comments)
	}
}

func TestSeerrUpgradeUnknownMarksWait(t *testing.T) {
	env, a, now := grabForRadarrMovie(t, nil, 2)
	env.movies[1404] = radarrFile(2160, 24, now.Add(time.Hour), 2)
	*now = now.Add(4 * 24 * time.Hour)
	env.fail = map[string]int{"GET /api/v3/tag": http.StatusServiceUnavailable}
	a.SeerrUpgrades()
	if len(env.resolved) != 0 || len(env.comments) != 1 {
		t.Fatalf("tags unknown: resolved %v comments %v", env.resolved, env.comments)
	}
	env.fail = nil
	a.SeerrUpgrades()
	if len(env.resolved) != 1 {
		t.Errorf("next run: resolved %v", env.resolved)
	}
}

func TestSeerrUpgradeRetriesResolve(t *testing.T) {
	for name, imported := range map[string]bool{"stays in Radarr": true, "left Radarr": false} {
		t.Run(name, func(t *testing.T) {
			env, a, now := grabForRadarrMovie(t, nil, 2)
			if delete(env.movies, 1404); imported {
				env.movies[1404] = radarrFile(2160, 24, now.Add(time.Hour), 2)
			}
			env.fail = map[string]int{"POST /api/v1/issue/5/resolved": http.StatusServiceUnavailable}
			a.SeerrUpgrades()
			if st := a.seerrUpgradeLog().items[5].Stage; st != "grabbed" {
				t.Fatalf("stage %q after a failed resolve", st)
			}
			env.fail = nil
			a.SeerrUpgrades()
			if len(env.resolved) != 1 || len(env.comments) != 2 || a.seerrUpgradeLog().items[5].Stage != "done" {
				t.Errorf("resolved %v comments %v, want one closing comment", env.resolved, env.comments)
			}
		})
	}
}

// A state file from before "kept" was recorded: a file newer than the grab finishes it.
func TestSeerrUpgradeOldStateFile(t *testing.T) {
	env, srv := newFakeUpgradeEnv(t)
	a, now := newUpgradeApp(t, srv.URL)
	state := `{"5": {"tmdb": 754, "title": "Face/Off (1997)", "stage": "grabbed", "radarr_id": 1404,
		"started": "2026-10-24T02:00:00Z", "last_search": "2026-10-24T02:00:00Z", "grabbed_at": "2026-10-24T02:00:00Z", "release": "FaceOff.2160p"}}`
	if err := os.WriteFile(a.Config.SeerrUpgradeStateFile, []byte(state), 0o644); err != nil {
		t.Fatal(err)
	}
	env.issues = []map[string]any{videoIssue(5, 754, 2)}
	env.movies[1404] = radarrFile(1080, 8, now.Add(-90*24*time.Hour), 2)
	a.SeerrUpgrades()
	if len(env.resolved) != 0 || len(env.comments) != 0 {
		t.Fatalf("still the old file: resolved %v comments %v", env.resolved, env.comments)
	}
	env.movies[1404] = radarrFile(2160, 24, *now, 2)
	a.SeerrUpgrades()
	if len(env.resolved) != 1 || len(env.comments) != 1 {
		t.Errorf("resolved %v comments %v", env.resolved, env.comments)
	}
}

func TestSeerrUpgradeCheckDryRun(t *testing.T) {
	env, a, _ := grabForRadarrMovie(t, nil, 2)
	delete(env.movies, 1404)
	a.Config.DryRun = true
	a.SeerrUpgrades()
	if st := a.seerrUpgradeLog().items[5].Stage; len(env.resolved) != 0 || st != "grabbed" {
		t.Errorf("dry run: resolved %v stage %q", env.resolved, st)
	}
}

// Radarr would delete the archived file when it imports the better one, with or without the archive tag.
func TestSeerrUpgradeLeavesArchivedFileAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		path string
		tags []int
	}{
		"archive folder":              {"/archive/movies/Face Off (1997).mkv", nil},
		"archive folder, archive tag": {"/archive/movies/Face Off (1997).mkv", []int{3}},
		"protected folder":            {"/downloads/keep/Face Off/Face Off.mkv", nil},
	} {
		t.Run(name, func(t *testing.T) {
			env, srv := newFakeUpgradeEnv(t)
			a, now := newUpgradeApp(t, srv.URL)
			a.Config.ProtectedDirs = []string{"/downloads/keep"}
			env.tagsCreated = []string{"archive"}
			env.issues = []map[string]any{videoIssue(5, 754, 2)}
			env.movies[1404] = radarrFile(1080, 8, now.Add(-90*24*time.Hour), tc.tags...)
			env.movies[1404]["movieFile"].(map[string]any)["path"] = tc.path
			env.releases = []arrRelease{upRel("FaceOff.2160p", 2160, 25, true)}

			a.Config.DryRun = true
			a.SeerrUpgrades()
			a.Config.DryRun = false
			env.fail = map[string]int{"POST /api/v1/issue/5/comment": http.StatusServiceUnavailable}
			a.SeerrUpgrades() // Seerr is down: the next run comments
			env.fail = nil
			a.SeerrUpgrades()
			*now = now.Add(48 * time.Hour)
			a.SeerrUpgrades()
			if len(env.writes) != 0 || len(env.resolved) != 0 {
				t.Errorf("writes to Radarr %v, resolved %v, want none", env.writes, env.resolved)
			}
			if len(env.comments) != 1 || !strings.Contains(env.comments[0], "Face/Off (1997) is in the archive") {
				t.Errorf("comments %v, want one", env.comments)
			}
		})
	}
}

// slowDownload grabs a release for an archived movie; the download then stands still, so curator searches again.
func slowDownload(t *testing.T) (*fakeUpgradeEnv, *App, *time.Time) {
	t.Helper()
	env, a, now := archivedMovie(t)
	env.releases = []arrRelease{upRel("FaceOff.2160p", 2160, 25, true)}
	a.SeerrUpgrades()
	env.releases = nil
	env.queue = []map[string]any{{"id": 1, "movieId": 99, "sizeleft": 5000}}
	a.SeerrUpgrades()
	*now = now.Add(4 * 24 * time.Hour)
	a.SeerrUpgrades()
	if rec := a.seerrUpgradeLog().items[5]; rec.Stage != "searching" || len(env.comments) != 2 || !strings.Contains(env.comments[1], "didn't finish") {
		t.Fatalf("no progress for 4 days: record %+v comments %q", rec, env.comments)
	}
	a.seerrUpgradesOnce, a.seerrUpgrades = sync.Once{}, nil // the state survives a restart
	return env, a, now
}

// archiveFaceOff does what the archive step does: the movie leaves Radarr and gets its exclusion.
func archiveFaceOff(env *fakeUpgradeEnv) {
	delete(env.movies, 99)
	env.exclusions = []map[string]any{{"id": 17, "tmdbId": 754}}
}

func TestSeerrUpgradeArrivesAfterThreeDays(t *testing.T) {
	for _, imported := range []bool{false, true} {
		t.Run(fmt.Sprintf("seen in Radarr first %v", imported), func(t *testing.T) {
			env, a, now := slowDownload(t)
			a.SeerrUpgrades() // searches again, finds nothing
			env.queue = nil
			if imported { // past SEERR_UPGRADE_DAYS too: the file is there, so it only waits for the archive step
				f := radarrFile(2160, 24, *now, 3)
				f["id"] = 99
				env.movies[99], env.tagsCreated = f, []string{"archive"}
				*now = now.Add(15 * 24 * time.Hour)
				a.SeerrUpgrades()
				if env.movies[99] == nil || len(env.resolved) != 0 {
					t.Fatalf("waiting for the archive step: movies %v resolved %v", env.movies, env.resolved)
				}
			}
			archiveFaceOff(env)
			env.fail = map[string]int{"POST /api/v1/issue/5/resolved": http.StatusServiceUnavailable}
			for range 20 {
				*now = now.Add(24 * time.Hour)
				a.SeerrUpgrades()
				env.fail = nil // Seerr was down for the first run
			}
			if len(env.movies) != 0 || len(env.exclusions) != 1 {
				t.Errorf("movies %v exclusions %v, want the movie left out of Radarr", env.movies, env.exclusions)
			}
			last := env.comments[len(env.comments)-1]
			if len(env.resolved) != 1 || !strings.HasPrefix(last, "Done") || !strings.Contains(last, "FaceOff.2160p") {
				t.Errorf("resolved %v comments %q", env.resolved, env.comments)
			}
		})
	}
}

// A movie that stays in Radarr gets its better file after the 3 days.
func TestSeerrUpgradeLateFileStaysInRadarr(t *testing.T) {
	env, a, now := grabForRadarrMovie(t, nil, 2)
	*now = now.Add(4 * 24 * time.Hour)
	a.SeerrUpgrades()
	env.movies[1404] = radarrFile(2160, 24, *now, 2)
	a.SeerrUpgrades()
	if len(env.resolved) != 1 || len(env.grabbed) != 1 || !strings.HasPrefix(env.comments[len(env.comments)-1], "Done") {
		t.Errorf("resolved %v grabbed %v comments %q", env.resolved, env.grabbed, env.comments)
	}
}

// While Radarr's queue shows progress there is no other search and no giving up; 3 days without any end that.
func TestSeerrUpgradeSlowDownloadKeepsGoing(t *testing.T) {
	for _, resumed := range []bool{false, true} { // progress all along, or again after a new search started
		t.Run(fmt.Sprintf("resumed %v", resumed), func(t *testing.T) {
			env, a, now := slowDownload(t)
			if !resumed {
				env, a, now = grabForRadarrMovie(t, nil, 2)
			}
			id := a.seerrUpgradeLog().items[5].RadarrID
			env.releases = []arrRelease{upRel("FaceOff.other", 2160, 30, true)}
			comments := len(env.comments)
			for day := range 20 {
				env.queue = []map[string]any{{"id": 1, "movieId": id, "sizeleft": 4000 - day}}
				a.SeerrUpgrades()
				*now = now.Add(24 * time.Hour)
			}
			if len(env.grabbed) != 1 || len(env.comments) != comments || env.movies[id] == nil {
				t.Fatalf("downloading: grabbed %v comments %q movies %v", env.grabbed, env.comments, env.movies)
			}
			*now = now.Add(4 * 24 * time.Hour)
			a.SeerrUpgrades()
			a.SeerrUpgrades()
			if !strings.Contains(env.comments[len(env.comments)-1], "stopped looking") {
				t.Errorf("stood still past SEERR_UPGRADE_DAYS: comments %q", env.comments)
			}
		})
	}
}

func TestSeerrUpgradeNeverArrives(t *testing.T) {
	env, a, now := slowDownload(t)
	env.queue = nil
	env.releases = []arrRelease{upRel("FaceOff.other", 2160, 30, true)}
	a.SeerrUpgrades()
	if len(env.grabbed) != 2 || env.grabbed[1] != "FaceOff.other" {
		t.Fatalf("grabbed %v, want another release", env.grabbed)
	}
	*now = now.Add(15 * 24 * time.Hour)
	a.SeerrUpgrades()
	a.SeerrUpgrades()
	if rec := a.seerrUpgradeLog().items[5]; rec.Stage != "gave_up" || len(env.movies) != 0 || len(env.exclusions) != 1 {
		t.Errorf("record %+v movies %v exclusions %v, want it given up and restored", rec, env.movies, env.exclusions)
	}
}

// An issue closed by hand during the new search leaves the movie in Radarr when its download goes on or arrived.
func TestSeerrUpgradeClosedWithLateDownload(t *testing.T) {
	for _, tc := range []struct {
		name    string
		late    func(*fakeUpgradeEnv, time.Time)
		keep    bool
		pending bool // looked at again until the download arrives or stops
	}{
		{"stands still", func(*fakeUpgradeEnv, time.Time) {}, false, false},
		{"goes on", func(env *fakeUpgradeEnv, _ time.Time) { env.queue[0]["sizeleft"] = 100 }, true, true},
		{"arrived", func(env *fakeUpgradeEnv, now time.Time) {
			f := radarrFile(2160, 24, now, 3)
			f["id"] = 99
			env.queue, env.movies[99] = nil, f
		}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, a, now := slowDownload(t)
			tc.late(env, *now)
			env.issues = nil
			env.fail = map[string]int{"GET /api/v3/queue": http.StatusServiceUnavailable}
			a.SeerrUpgrades()
			if len(env.deleted) != 0 {
				t.Fatalf("queue unknown: deleted %v", env.deleted)
			}
			env.fail = nil
			a.SeerrUpgrades()
			if rec := a.seerrUpgradeLog().items[5]; (env.movies[99] != nil) != tc.keep || rec.Remove != tc.pending || rec.Stage != "closed" {
				t.Errorf("movies %v record %+v, want the movie kept: %v, removal pending: %v", env.movies, rec, tc.keep, tc.pending)
			}
		})
	}
}

// closedWhileDownloading closes the issue of a movie curator added while its download goes on, after the grab or during
// the new search, and lets another 5 days of slow progress pass.
func closedWhileDownloading(t *testing.T, stage string) (*fakeUpgradeEnv, *App, *time.Time) {
	t.Helper()
	env, a, now := slowDownload(t)
	a.seerrUpgradeLog().items[5].Stage = stage
	env.issues = nil
	for day := range 5 {
		env.queue[0]["sizeleft"] = 4000 - day
		a.SeerrUpgrades()
		*now = now.Add(24 * time.Hour)
	}
	if env.movies[99] == nil || len(env.deleted) != 0 {
		t.Fatalf("still downloading: movies %v deleted %v", env.movies, env.deleted)
	}
	return env, a, now
}

// A movie kept for its download after the issue was closed goes, with its exclusion, once that download is lost.
func TestSeerrUpgradeClosedThenDownloadLost(t *testing.T) {
	for _, stage := range []string{"grabbed", "searching"} {
		for name, inQueue := range map[string]bool{"stalled": true, "left the queue": false} {
			t.Run(stage+", "+name, func(t *testing.T) {
				env, a, now := closedWhileDownloading(t, stage)
				if !inQueue {
					env.queue = nil
				}
				a.SeerrUpgrades() // a day after the last progress; an empty queue may be Radarr restarting
				if env.movies[99] == nil {
					t.Fatal("removed before the 3 days were over")
				}
				*now = now.Add(3 * 24 * time.Hour)
				env.fail = map[string]int{"DELETE /api/v3/movie/99": http.StatusServiceUnavailable}
				a.SeerrUpgrades()
				a.seerrUpgradesOnce, a.seerrUpgrades = sync.Once{}, nil // the state survives a restart
				env.fail = nil
				a.SeerrUpgrades()
				a.SeerrUpgrades()
				if len(env.movies) != 0 || len(env.exclusions) != 1 || len(env.deleted) != 1 || a.seerrUpgradeLog().items[5].Remove {
					t.Errorf("movies %v exclusions %v deleted %v, want it removed once with its exclusion", env.movies, env.exclusions, env.deleted)
				}
			})
		}
	}
}

// A movie curator added takes its stuck download with it when the issue is closed: Radarr couldn't import it any more.
func TestSeerrUpgradeClosedWithStuckDownload(t *testing.T) {
	for name, tc := range map[string]struct {
		breaks func(*fakeUpgradeEnv, *App, *[]Torrent)
		stays  bool // the movie, for a next run that works
		left   int  // downloads in Radarr's queue at the end; one is another movie's
	}{
		"removed":                    {func(*fakeUpgradeEnv, *App, *[]Torrent) {}, false, 1},
		"outside DELETE_ROOTS":       {func(_ *fakeUpgradeEnv, _ *App, ts *[]Torrent) { (*ts)[0].SavePath = "/elsewhere" }, false, 2},
		"dry run":                    {func(_ *fakeUpgradeEnv, a *App, _ *[]Torrent) { a.Config.DryRun = true }, true, 1},
		"qBittorrent doesn't answer": {func(_ *fakeUpgradeEnv, _ *App, ts *[]Torrent) { *ts = nil }, true, 1},
		"Radarr can't remove it": {func(env *fakeUpgradeEnv, _ *App, _ *[]Torrent) {
			env.fail = map[string]int{"DELETE /api/v3/queue/1": http.StatusInternalServerError}
		}, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			env, a, _ := slowDownload(t)
			a.Config.DeleteRoots = []string{"/downloads"}
			working := []Torrent{{Hash: "abc1", SavePath: "/downloads/torrents"}, {Hash: "abc2", SavePath: "/downloads/torrents"}}
			torrents := slices.Clone(working)
			a.Qbt = fakeTorrents(t, &torrents)
			env.queue[0]["downloadId"] = "ABC1"
			env.queue = append(env.queue, map[string]any{"id": 2, "movieId": 98, "downloadId": "ABC2", "sizeleft": 5000})
			env.issues = nil
			tc.breaks(env, a, &torrents)
			a.SeerrUpgrades()
			if tc.stays {
				if env.movies[99] == nil || len(env.deleted) != 0 || len(env.queue) != 2 {
					t.Fatalf("movies %v deleted %v queue %v, want nothing changed", env.movies, env.deleted, env.queue)
				}
				env.fail, torrents, a.Config.DryRun = nil, working, false
				a.SeerrUpgrades()
			}
			if len(env.movies) != 0 || len(env.exclusions) != 1 || len(env.queue) != tc.left || env.queue[len(env.queue)-1]["id"] != 2 {
				t.Errorf("movies %v exclusions %v queue %v, want the movie gone and %d download(s) left", env.movies, env.exclusions, env.queue, tc.left)
			}
		})
	}
}

// Once the file is there, the movie is the archive step's, however long that takes. This also holds for the download of
// an earlier issue, after a new one took the movie over.
func TestSeerrUpgradeClosedThenDownloadArrives(t *testing.T) {
	for _, takenOver := range []bool{false, true} {
		t.Run(fmt.Sprintf("taken over %v", takenOver), func(t *testing.T) {
			env, a, now := closedWhileDownloading(t, "grabbed")
			if takenOver {
				env.issues = []map[string]any{videoIssue(6, 754, 2)}
				a.SeerrUpgrades()
				env.issues = nil
				env.queue[0]["sizeleft"] = 100
				a.SeerrUpgrades()
			}
			f := radarrFile(2160, 24, *now, 3)
			f["id"] = 99
			env.queue, env.movies[99] = nil, f
			for range 10 {
				a.SeerrUpgrades()
				*now = now.Add(24 * time.Hour)
			}
			if env.movies[99] == nil || len(env.deleted) != 0 {
				t.Errorf("movies %v deleted %v, want it left to the archive step", env.movies, env.deleted)
			}
		})
	}
}

// afterLostGrab runs the upgrade up to a grab of FaceOff.2160p that worked but was answered with a 504, and restarts curator.
// Radarr then approves only another release. Face/Off is archived in 1080p, or in Radarr (with these tags) when inRadarr.
func afterLostGrab(t *testing.T, inRadarr bool, tags ...int) (*fakeUpgradeEnv, *App, *time.Time) {
	t.Helper()
	env, a, now := archivedMovie(t)
	env.versions = []map[string]any{{"Size": 8 << 30, "MediaStreams": []map[string]any{{"Type": "Video", "Height": 800, "Width": 1920}}}}
	if inRadarr {
		env.movies[1404], env.tagsCreated = radarrFile(1080, 8, now.Add(-90*24*time.Hour), tags...), []string{"archive"}
	}
	env.releases, env.lost = []arrRelease{upRel("FaceOff.2160p", 2160, 25, true)}, true
	a.SeerrUpgrades()
	if len(env.grabbed) != 1 || len(env.comments) != 0 {
		t.Fatalf("grabbed %v comments %q", env.grabbed, env.comments)
	}
	env.releases, env.lost = []arrRelease{upRel("FaceOff.other", 2160, 30, true)}, false
	a.seerrUpgradesOnce, a.seerrUpgrades = sync.Once{}, nil
	*now = now.Add(15 * time.Minute)
	return env, a, now
}

func TestSeerrUpgradeLostGrabInQueue(t *testing.T) {
	env, a, now := afterLostGrab(t, false)
	env.queue = []map[string]any{{"id": 1, "movieId": 99, "sizeleft": 5000}}
	env.fail = map[string]int{"GET /api/v3/queue": http.StatusServiceUnavailable}
	a.SeerrUpgrades()
	if len(env.tried) != 1 || len(env.comments) != 0 {
		t.Fatalf("queue unknown: tried %v comments %q, want it to wait", env.tried, env.comments)
	}
	env.fail = nil
	for range 3 {
		a.SeerrUpgrades()
		*now = now.Add(24 * time.Hour)
	}
	if len(env.tried) != 1 || len(env.comments) != 1 || !strings.HasPrefix(env.comments[0], "Downloading a better version of Face/Off (1997): FaceOff.2160p (2160p, 25.0 GB; current: 1080p, 8.0 GB)") {
		t.Fatalf("downloading: tried %v comments %q", env.tried, env.comments)
	}
	*now = now.Add(24 * time.Hour) // no progress for more than 3 days
	a.SeerrUpgrades()
	a.SeerrUpgrades()
	if len(env.tried) != 2 || len(env.comments) != 3 || !strings.Contains(env.comments[1], "FaceOff.2160p didn't finish") {
		t.Errorf("stalled: tried %v comments %q, want another release", env.tried, env.comments)
	}
}

func TestSeerrUpgradeLostGrabLeftRadarr(t *testing.T) {
	for _, tc := range []struct {
		name     string
		inRadarr bool
		tags     []int
		comment  string
	}{
		{"archived", false, nil, "Done: the new version of Face/Off (1997) (FaceOff.2160p) is in the archive"},
		// the archive step may have taken the old file: don't call that one the new version
		{"had a file, marked", true, []int{2, 3}, "Face/Off (1997) is no longer in Radarr"},
		{"had a file", true, []int{2}, "Face/Off (1997) is no longer in Radarr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, a, _ := afterLostGrab(t, tc.inRadarr, tc.tags...)
			clear(env.movies)
			env.exclusions = []map[string]any{{"id": 17, "tmdbId": 754}}
			env.fail = map[string]int{"POST /api/v1/issue/5/resolved": http.StatusServiceUnavailable}
			a.SeerrUpgrades()
			env.fail = nil
			a.SeerrUpgrades()
			a.SeerrUpgrades()
			if len(env.resolved) != 1 || len(env.tried) != 1 || len(env.movies) != 0 || len(env.exclusions) != 1 {
				t.Errorf("resolved %v tried %v movies %v exclusions %v", env.resolved, env.tried, env.movies, env.exclusions)
			}
			if len(env.comments) != 1 || !strings.HasPrefix(env.comments[0], tc.comment) {
				t.Errorf("comments %q, want %q", env.comments, tc.comment)
			}
		})
	}
}

func TestSeerrUpgradeLostGrabImported(t *testing.T) {
	env, a, now := afterLostGrab(t, true, 2)
	env.movies[1404] = radarrFile(2160, 24, now.Add(-time.Minute), 2)
	a.SeerrUpgrades()
	if len(env.resolved) != 1 || len(env.tried) != 1 || len(env.comments) != 2 || !strings.Contains(env.comments[1], "replaced the old one") {
		t.Errorf("resolved %v tried %v comments %q", env.resolved, env.tried, env.comments)
	}
}

// Without a sign of the download curator searches again, and still recognises the download when it shows up later.
func TestSeerrUpgradeLostGrabNoSign(t *testing.T) {
	env, a, now := afterLostGrab(t, false)
	other := env.releases
	env.releases = nil
	a.SeerrUpgrades()
	if len(env.comments) != 1 || !strings.Contains(env.comments[0], "nothing better is available") {
		t.Fatalf("comments %q, want a new search", env.comments)
	}
	env.releases = other
	env.queue = []map[string]any{{"id": 1, "movieId": 99, "sizeleft": 5000}}
	*now = now.Add(25 * time.Hour)
	a.SeerrUpgrades()
	if len(env.tried) != 1 || len(env.comments) != 2 || !strings.HasPrefix(env.comments[1], "Downloading") {
		t.Errorf("late in the queue: tried %v comments %q", env.tried, env.comments)
	}

	env, a, _ = afterLostGrab(t, false)
	a.SeerrUpgrades()
	if got := strings.Join(env.grabbed, ","); got != "FaceOff.2160p,FaceOff.other" {
		t.Errorf("grabbed %s, want the other release too", got)
	}
}

// An earlier download that stands still in the queue isn't taken for the lost grab.
func TestSeerrUpgradeLostGrabBesideStalledDownload(t *testing.T) {
	env, a, now := slowDownload(t)
	env.releases, env.lost = []arrRelease{upRel("FaceOff.other", 2160, 30, true)}, true
	a.SeerrUpgrades()
	env.lost = false
	*now = now.Add(15 * time.Minute)
	comments := len(env.comments)
	env.releases = nil
	a.SeerrUpgrades()
	if rec := a.seerrUpgradeLog().items[5]; rec.Stage != "searching" || strings.Contains(strings.Join(env.comments[comments:], " "), "Downloading") {
		t.Fatalf("only the old download: record %+v comments %q", rec, env.comments)
	}
	env.queue = append(env.queue, map[string]any{"id": 2, "movieId": 99, "sizeleft": 9000})
	a.SeerrUpgrades()
	if rec := a.seerrUpgradeLog().items[5]; rec.Stage != "grabbed" || rec.Release != "FaceOff.other" {
		t.Errorf("both downloads: record %+v", rec)
	}
}

// Closed by hand before the next run: as after any other grab, the movie stays while the download may still arrive, and
// a reopened issue goes on with it.
func TestSeerrUpgradeLostGrabClosedByHand(t *testing.T) {
	for _, reopened := range []bool{false, true} {
		t.Run(fmt.Sprintf("reopened %v", reopened), func(t *testing.T) {
			env, a, now := afterLostGrab(t, false)
			issues := env.issues
			env.issues = nil
			a.SeerrUpgrades() // the queue is empty for a moment
			if env.movies[99] == nil {
				t.Fatal("removed before the 3 days were over")
			}
			if reopened {
				env.issues, env.queue = issues, []map[string]any{{"id": 1, "movieId": 99, "sizeleft": 5000}}
				a.SeerrUpgrades()
				if rec := a.seerrUpgradeLog().items[5]; rec.Stage != "grabbed" || len(env.tried) != 1 {
					t.Errorf("record %+v tried %v, want it to go on", rec, env.tried)
				}
				return
			}
			*now = now.Add(4 * 24 * time.Hour)
			a.SeerrUpgrades()
			if len(env.movies) != 0 || len(env.exclusions) != 1 || len(env.tried) != 1 {
				t.Errorf("movies %v exclusions %v tried %v, want it removed", env.movies, env.exclusions, env.tried)
			}
		})
	}
}

func TestSeerrUpgradeLostGrabDryRun(t *testing.T) {
	env, a, _ := afterLostGrab(t, false)
	env.queue = []map[string]any{{"id": 1, "movieId": 99, "sizeleft": 5000}}
	env.writes, a.Config.DryRun = nil, true
	a.SeerrUpgrades()
	if len(env.writes) != 0 || len(env.comments) != 0 {
		t.Fatalf("dry run sent %v, commented %q", env.writes, env.comments)
	}
	a.seerrUpgradesOnce, a.seerrUpgrades = sync.Once{}, nil
	a.Config.DryRun = false
	a.SeerrUpgrades()
	if len(env.tried) != 1 || len(env.comments) != 1 {
		t.Errorf("after the dry run: tried %v comments %q", env.tried, env.comments)
	}
}
