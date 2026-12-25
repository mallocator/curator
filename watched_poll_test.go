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

// fakeServers serves Jellyfin's played episodes and Plex's watched episodes from editable lists.
type fakeServers struct {
	mu       sync.Mutex
	jellyfin []map[string]any // Items for user "mallox", served by their Type
	plex     []map[string]any // Metadata of the one show section
	down     []string         // what fails: "jellyfin" or "plex", or only "jellyfin movies" or "plex movies"
}

func (f *fakeServers) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// fails answers with an error when the server, or its movies when the request asks for them, is down.
func (f *fakeServers) fails(w http.ResponseWriter, server string, movies bool) bool {
	down := slices.Contains(f.down, server) || movies && slices.Contains(f.down, server+" movies")
	if down {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}
	return down
}

func (f *fakeServers) start(t *testing.T) (jf, px *httptest.Server) {
	jf = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.fails(w, "jellyfin", strings.Contains(r.URL.Query().Get("IncludeItemTypes"), "Movie")) {
			return
		}
		switch {
		case r.URL.Path == "/Users":
			json.NewEncoder(w).Encode([]map[string]string{{"Id": "u1", "Name": "mallox"}})
		case strings.HasSuffix(r.URL.Path, "/Items"):
			types := strings.Split(r.URL.Query().Get("IncludeItemTypes"), ",")
			items := []map[string]any{}
			for _, it := range f.jellyfin {
				if slices.Contains(types, it["Type"].(string)) {
					items = append(items, it)
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"Items": items})
		default:
			http.NotFound(w, r)
		}
	}))
	px = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.fails(w, "plex", r.URL.Query().Get("type") == "1") {
			return
		}
		if r.URL.Path == "/library/sections" {
			json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Directory": []map[string]string{{"key": "2", "type": "show"}, {"key": "1", "type": "movie"}}}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": f.plex}})
	}))
	t.Cleanup(jf.Close)
	t.Cleanup(px.Close)
	return jf, px
}

func jfEpisode(id, series string, s, e int, at time.Time) map[string]any {
	return map[string]any{"Id": id, "Type": "Episode", "Name": "Ep", "SeriesName": series, "ParentIndexNumber": s, "IndexNumber": e,
		"UserData": map[string]any{"LastPlayedDate": at.UTC().Format("2006-01-02T15:04:05.0000000Z")}}
}

func plexEpisode(rk, series string, s, e int, at time.Time) map[string]any {
	return map[string]any{"ratingKey": rk, "title": "Ep", "grandparentTitle": series, "parentIndex": s, "index": e, "lastViewedAt": at.Unix(),
		"viewCount": 1, "guid": "plex://episode/" + rk} // Plex sends "guid" (string) on every item
}

func pollApp(t *testing.T, jf, px *httptest.Server, now time.Time) *App {
	dir := t.TempDir()
	q, err := LoadQueue(filepath.Join(dir, "pending.json"))
	if err != nil {
		t.Fatal(err)
	}
	return &App{
		Config: Config{WatchedLookback: 48 * time.Hour, WatchedMaxAge: 4 * time.Hour, WatchedBurstMax: 3, WatchedSeenFile: filepath.Join(dir, "seen.json")},
		Queue:  q, Jellyfin: NewJellyfin(jf.URL, "k"), Plex: NewPlex(px.URL, "/volume1/Video"),
		Now: func() time.Time { return now },
	}
}

func queued(a *App) []string {
	var out []string
	for _, it := range a.Queue.Items() {
		out = append(out, fmt.Sprintf("%s S%02dE%02d %s", it.Series, it.Season, it.Episode, it.WatchedAt.UTC().Format("15:04")))
	}
	return out
}

func TestWatchedPoll(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	f := &fakeServers{
		jellyfin: []map[string]any{jfEpisode("j1", "Bake Off", 17, 1, now.Add(-30*time.Hour))},
		plex:     []map[string]any{plexEpisode("p1", "Scrubs", 2, 3, now.Add(-2*time.Hour))},
	}
	jf, px := f.start(t)
	a := pollApp(t, jf, px, now)

	// first run: baseline only
	a.WatchedPoll()
	if got := queued(a); len(got) != 0 {
		t.Fatalf("first run queued %v, want nothing", got)
	}

	// a new Jellyfin mark (the missed webhook) and a re-report of the known ones
	f.mu.Lock()
	f.jellyfin = append([]map[string]any{jfEpisode("j3", "Bake Off", 17, 3, now.Add(-time.Hour))}, f.jellyfin...)
	f.mu.Unlock()
	a.WatchedPoll()
	if got := queued(a); len(got) != 1 || got[0] != "Bake Off S17E03 11:00" {
		t.Fatalf("queued %v, want only Bake Off S17E03 with its watch time", got)
	}

	// a mass sync: 4 new marks at once (burst max 3) are held, and stay held on the next poll
	f.mu.Lock()
	for i := 1; i <= 4; i++ {
		f.plex = append(f.plex, plexEpisode(fmt.Sprintf("f%d", i), "Futurama", 1, i, now.Add(-time.Minute)))
	}
	f.mu.Unlock()
	a.WatchedPoll()
	a.WatchedPoll()
	if got := queued(a); len(got) != 1 {
		t.Fatalf("burst queued episodes: %v", got)
	}

	// a mark that shows up already a day old was synced (WatchState copies the original date): ignored
	f.mu.Lock()
	f.jellyfin = append(f.jellyfin, jfEpisode("j5", "The Simpsons", 38, 2, now.Add(-23*time.Hour)))
	f.mu.Unlock()
	a.WatchedPoll()
	if got := queued(a); len(got) != 1 {
		t.Fatalf("synced mark queued: %v", got)
	}

	// marks older than the lookback never count
	f.mu.Lock()
	f.jellyfin = append(f.jellyfin, jfEpisode("j0", "Old Show", 1, 1, now.Add(-72*time.Hour)))
	f.mu.Unlock()
	a.WatchedPoll()
	if got := queued(a); len(got) != 1 {
		t.Fatalf("old mark queued: %v", got)
	}

	// a second viewing of an episode is a new mark (date changed) and queues it again once handled
	a.Queue.Remove(a.Queue.Items()[0])
	f.mu.Lock()
	f.jellyfin[0] = jfEpisode("j3", "Bake Off", 17, 3, now.Add(-10*time.Minute))
	f.mu.Unlock()
	a.WatchedPoll()
	if got := queued(a); len(got) != 1 || got[0] != "Bake Off S17E03 11:50" {
		t.Fatalf("rewatch: queued %v", got)
	}
}

// Plex sets lastViewedAt as soon as playback starts: only a finished viewing counts, also when an earlier one was
// finished, and an item first seen half-watched counts once it is finished.
func TestWatchedPollSkipsUnfinishedPlexItems(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	movie := func(at time.Time) map[string]any {
		return map[string]any{"ratingKey": "m1", "type": "movie", "title": "Runner", "year": 2026, "lastViewedAt": at.Unix(), "viewCount": 1}
	}
	episode := func(at time.Time) map[string]any { return plexEpisode("p1", "Scrubs", 2, 3, at) }
	for _, kind := range []struct {
		name string
		item func(at time.Time) map[string]any
	}{{"movie", movie}, {"episode", episode}} {
		for _, earlier := range []int{0, 1} { // finished viewings before this one
			t.Run(fmt.Sprintf("%s, %d finished before", kind.name, earlier), func(t *testing.T) {
				f := &fakeServers{}
				jf, px := f.start(t)
				a := pollApp(t, jf, px, now)
				a.Config.MovieDeleteUsers = []string{"mallox"}
				a.WatchedPoll() // baseline

				half := kind.item(now.Add(-time.Hour))
				half["viewOffset"] = 2400000
				delete(half, "viewCount") // Plex leaves it out at 0
				if earlier > 0 {
					half["viewCount"] = earlier
				}
				f.mu.Lock()
				f.plex = []map[string]any{half}
				f.mu.Unlock()
				a.WatchedPoll()
				if items := a.Queue.Items(); len(items) != 0 {
					t.Fatalf("half-watched: queued %+v, want nothing", items)
				}

				// finished; the same date shows that the half-watched item wasn't recorded as seen
				done := kind.item(now.Add(-time.Hour))
				done["viewCount"] = earlier + 1
				f.mu.Lock()
				f.plex = []map[string]any{done}
				f.mu.Unlock()
				a.WatchedPoll()
				if items := a.Queue.Items(); len(items) != 1 {
					t.Fatalf("finished: queued %+v, want the %s", items, kind.name)
				}
			})
		}
	}
}

// An episode's extra is a Video named after the episode: watching it must not queue the episode.
func TestWatchedPollSkipsExtras(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		title, extraType string
		want             []string
	}{
		{"Show S17E01-behindthescenes", "BehindTheScenes", nil},
		{"Show S17E01", "DeletedScene", nil},
		{"Show S17E01-deleted", "", nil},
		{"Show S17E01 1080p", "", []string{"Show S17E01 11:00"}},
	} {
		t.Run(tc.title+" "+tc.extraType, func(t *testing.T) {
			f := &fakeServers{}
			jf, px := f.start(t)
			a := pollApp(t, jf, px, now)
			a.WatchedPoll() // baseline
			item := map[string]any{"Id": "x", "Type": "Video", "Name": tc.title,
				"UserData": map[string]any{"LastPlayedDate": now.Add(-time.Hour).Format(time.RFC3339Nano)}}
			if tc.extraType != "" {
				item["ExtraType"] = tc.extraType
			}
			f.mu.Lock()
			f.jellyfin = []map[string]any{item}
			f.mu.Unlock()
			a.WatchedPoll()
			if got := queued(a); fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("queued %v, want %v", got, tc.want)
			}
		})
	}
}

// A damaged seen file must be reported and start over like a first run; a missing one is a first run without an error.
func TestWatchedPollSeenFile(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, content string
		reason        string // in the log; empty: no error expected
	}{
		{"missing", "", ""},
		{"cut off", `{"x":1`, "unexpected end of JSON input"},
		{"null", "null", "holds null"},
		{"wrong type", `{"x":"y"}`, "cannot unmarshal string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeServers{jellyfin: []map[string]any{jfEpisode("j1", "Bake Off", 17, 1, now.Add(-time.Hour))}}
			jf, px := f.start(t)
			a := pollApp(t, jf, px, now)
			if tc.content != "" {
				if err := os.WriteFile(a.Config.WatchedSeenFile, []byte(tc.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			logged := captureLog(t)

			a.WatchedPoll()
			if got := queued(a); len(got) != 0 {
				t.Fatalf("queued %v, want nothing", got)
			}
			prefix := "reading " + a.Config.WatchedSeenFile + ": "
			if tc.reason == "" {
				if strings.Contains(logged.String(), prefix) {
					t.Fatalf("a missing file was logged as an error:\n%s", logged)
				}
			} else if _, after, ok := strings.Cut(logged.String(), prefix); !ok || !strings.Contains(after, tc.reason) {
				t.Fatalf("log misses %q with %q:\n%s", prefix, tc.reason, logged)
			}

			f.mu.Lock()
			f.jellyfin = append(f.jellyfin, jfEpisode("j2", "Bake Off", 17, 2, now.Add(-30*time.Minute)))
			f.mu.Unlock()
			a.WatchedPoll()
			if got := queued(a); len(got) != 1 || got[0] != "Bake Off S17E02 11:30" {
				t.Fatalf("queued %v, want only the new mark", got)
			}
		})
	}
}

// A server that doesn't answer the first poll in full has its first run later, also after a restart in between: the
// marks it had until then are recorded, not queued. The other server's new marks are queued meanwhile.
func TestWatchedPollFirstRunPerServer(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		down []string
		want []string // queued while down still fails
	}{
		{"both answer", nil, []string{"Bake Off S17E02 11:30", "Scrubs S02E04 11:30"}},
		{"plex down", []string{"plex"}, []string{"Bake Off S17E02 11:30"}},
		{"jellyfin down", []string{"jellyfin"}, []string{"Scrubs S02E04 11:30"}},
		{"both down", []string{"jellyfin", "plex"}, nil},
		{"plex without its movies", []string{"plex movies"}, []string{"Bake Off S17E02 11:30"}},
		{"jellyfin without its movies", []string{"jellyfin movies"}, []string{"Scrubs S02E04 11:30"}},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restart %v", tc.name, restart), func(t *testing.T) {
				f := &fakeServers{
					jellyfin: []map[string]any{jfEpisode("j1", "Bake Off", 17, 1, now.Add(-2*time.Hour))},
					plex:     []map[string]any{plexEpisode("p1", "Scrubs", 2, 3, now.Add(-3*time.Hour))},
					down:     tc.down,
				}
				jf, px := f.start(t)
				a := pollApp(t, jf, px, now)
				a.Config.WatchedBurstMax = 10 // so the burst limit doesn't hide a wrongly queued mark
				poll := func(when string, want []string) {
					t.Helper()
					a.WatchedPoll()
					got := queued(a)
					slices.Sort(got)
					if !slices.Equal(got, want) {
						t.Fatalf("%s: queued %v, want %v", when, got, want)
					}
					if restart {
						a = &App{Config: a.Config, Queue: a.Queue, Jellyfin: a.Jellyfin, Plex: a.Plex, Now: a.Now}
					}
				}
				poll("first poll", nil)

				f.set(func() {
					f.jellyfin = append(f.jellyfin, jfEpisode("j2", "Bake Off", 17, 2, now.Add(-30*time.Minute)))
					f.plex = append(f.plex, plexEpisode("p2", "Scrubs", 2, 4, now.Add(-30*time.Minute)))
				})
				poll("still down", tc.want)

				f.set(func() { f.down = nil })
				poll("first full answer", tc.want)

				f.set(func() {
					f.jellyfin = append(f.jellyfin, jfEpisode("j3", "Bake Off", 17, 3, now.Add(-10*time.Minute)))
					f.plex = append(f.plex, plexEpisode("p3", "Scrubs", 2, 5, now.Add(-10*time.Minute)))
				})
				want := append([]string{"Bake Off S17E03 11:50", "Scrubs S02E05 11:50"}, tc.want...)
				slices.Sort(want)
				poll("new marks", want)
			})
		}
	}
}

// A first run is over only once its marks are saved: until then a restart would have to start it again.
func TestWatchedPollFirstRunLastsUntilSaved(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	f := &fakeServers{}
	jf, px := f.start(t)
	a := pollApp(t, jf, px, now)
	blockSave(t, a, a.Config.WatchedSeenFile)
	a.WatchedPoll()

	f.set(func() { f.plex = []map[string]any{plexEpisode("p1", "Scrubs", 2, 3, now.Add(-time.Hour))} })
	a.WatchedPoll()
	if got := queued(a); len(got) != 0 {
		t.Fatalf("not saved yet: queued %v, want nothing", got)
	}

	if err := os.Remove(a.Config.WatchedSeenFile + ".tmp"); err != nil {
		t.Fatal(err)
	}
	a.WatchedPoll()
	f.set(func() { f.plex = append(f.plex, plexEpisode("p2", "Scrubs", 2, 4, now.Add(-time.Hour))) })
	a.WatchedPoll()
	if got := queued(a); len(got) != 1 || got[0] != "Scrubs S02E04 11:00" {
		t.Fatalf("saved: queued %v, want only the new mark", got)
	}
}

// A seen file from before first runs were kept per server has only marks, or none: both servers' first runs are over.
func TestWatchedPollKeepsExistingSeenFile(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	known := now.Add(-2 * time.Hour)
	f := &fakeServers{
		jellyfin: []map[string]any{jfEpisode("j1", "Bake Off", 17, 1, known), jfEpisode("j2", "Bake Off", 17, 2, now.Add(-time.Hour))},
		plex:     []map[string]any{plexEpisode("p1", "Scrubs", 2, 3, now.Add(-time.Hour))},
	}
	jf, px := f.start(t)
	for name, tc := range map[string]struct {
		content string
		want    []string
	}{
		"with marks": {fmt.Sprintf(`{"jellyfin|mallox|j1|%d":%d}`, known.Unix(), known.Unix()), []string{"Bake Off S17E02 11:00", "Scrubs S02E03 11:00"}},
		"empty":      {"{}", []string{"Bake Off S17E01 10:00", "Bake Off S17E02 11:00", "Scrubs S02E03 11:00"}},
	} {
		t.Run(name, func(t *testing.T) {
			a := pollApp(t, jf, px, now)
			if err := os.WriteFile(a.Config.WatchedSeenFile, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			a.WatchedPoll()
			got := queued(a)
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("queued %v, want %v", got, tc.want)
			}
		})
	}
}

// The servers show a loose episode file as a movie titled like its release name: it counts as the episode, with and
// without MOVIE_DELETE_USERS. Real movies count only with it, and without it they don't add to the burst.
func TestWatchedPollQueuesLooseEpisodes(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	at := now.Add(-time.Hour)
	jfItem := func(itemType string) func(id, title string) map[string]any {
		return func(id, title string) map[string]any {
			return map[string]any{"Id": id, "Type": itemType, "Name": title,
				"UserData": map[string]any{"LastPlayedDate": at.Format(time.RFC3339Nano)}}
		}
	}
	jfItems := func(f *fakeServers) *[]map[string]any { return &f.jellyfin }
	plexMovie := func(id, title string) map[string]any {
		return map[string]any{"ratingKey": id, "type": "movie", "title": title, "lastViewedAt": at.Unix(), "viewCount": 1}
	}
	for _, server := range []struct {
		name, source string
		item         func(id, title string) map[string]any
		items        func(f *fakeServers) *[]map[string]any
		movies       bool // an item with another title is a movie
	}{
		{"jellyfin Movie", "jellyfin", jfItem("Movie"), jfItems, true},
		{"jellyfin Video", "jellyfin", jfItem("Video"), jfItems, false},
		{"jellyfin Episode without a series", "jellyfin", jfItem("Episode"), jfItems, false},
		{"plex", "plex", plexMovie, func(f *fakeServers) *[]map[string]any { return &f.plex }, true},
	} {
		for _, tc := range []struct {
			name   string
			users  []string
			others int // items with another title, watched along with the episode
		}{
			{"with MOVIE_DELETE_USERS", []string{"mallox"}, 1},
			{"without MOVIE_DELETE_USERS", nil, 4}, // more than the burst limit of 3
		} {
			t.Run(server.name+" "+tc.name, func(t *testing.T) {
				f := &fakeServers{}
				jf, px := f.start(t)
				a := pollApp(t, jf, px, now)
				a.Config.MovieDeleteUsers = tc.users
				a.WatchedPoll() // baseline

				watched := []map[string]any{server.item("e1", "Bake Off S17E01 1080p")}
				for i := range tc.others {
					watched = append(watched, server.item(fmt.Sprintf("m%d", i), fmt.Sprintf("Runner %c", 'A'+i)))
				}
				f.mu.Lock()
				*server.items(f) = watched
				f.mu.Unlock()
				a.WatchedPoll()

				var episodes, movies []PendingItem
				for _, it := range a.Queue.Items() {
					if it.Kind == "movie" {
						movies = append(movies, it)
					} else {
						episodes = append(episodes, it)
					}
				}
				if len(episodes) != 1 || episodes[0].Series != "Bake Off" || episodes[0].Season != 17 || episodes[0].Episode != 1 ||
					!episodes[0].WatchedAt.Equal(at) || episodes[0].Source != server.source+"-poll" {
					t.Errorf("episodes queued: %+v, want Bake Off S17E01", episodes)
				}
				want := 0
				if tc.users != nil && server.movies {
					want = tc.others
				}
				if len(movies) != want {
					t.Errorf("movies queued: %+v, want %d", movies, want)
				}
			})
		}
	}
}

// The watched poll reads every Plex library; the collection only counts those below PLEX_COLLECTION_ROOT.
func TestPlexLibraryOutsideCollectionRoot(t *testing.T) {
	at := time.Date(2026, 10, 9, 11, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			fmt.Fprint(w, `{"MediaContainer":{"Directory":[
				{"key":"1","type":"movie","Location":[{"path":"/volume1/Video/Movies"}]},
				{"key":"2","type":"movie","Location":[{"path":"/volume1/Downloads/movies"}]},
				{"key":"3","type":"show","Location":[{"path":"/volume1/Downloads/series"}]}]}}`)
		case "/library/sections/1/all":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"m1","type":"movie","title":"Heat","Guid":[{"id":"tmdb://949"}]}]}}`)
		case "/library/sections/2/all":
			fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"m2","type":"movie","title":"Ronin","year":1998,
				"viewCount":1,"lastViewedAt":%d,"Guid":[{"id":"tmdb://8195"}]}]}}`, at.Unix())
		case "/library/sections/3/all":
			fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"e1","title":"Ep","grandparentTitle":"Scrubs",
				"parentIndex":2,"index":3,"viewCount":1,"lastViewedAt":%d}]}}`, at.Unix())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	p := NewPlex(srv.URL, "/volume1/Video")

	movies, err := p.WatchedMovies(at.Add(-time.Hour))
	if err != nil || len(movies) != 1 || movies[0].TmdbID != 8195 {
		t.Errorf("watched movies %v (%v), want Ronin from the library outside the root", movies, err)
	}
	episodes, err := p.WatchedEpisodes(at.Add(-time.Hour))
	if err != nil || len(episodes) != 1 || episodes[0].Series != "Scrubs" {
		t.Errorf("watched episodes %v (%v), want Scrubs from the library outside the root", episodes, err)
	}
	owned, err := p.CollectionMovies()
	if err != nil || len(owned) != 1 || !owned[949] {
		t.Errorf("collection %v (%v), want only 949 from the library below the root", owned, err)
	}
}
