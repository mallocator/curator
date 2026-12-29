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

// fakeSonarr serves a tiny Sonarr: The Simpsons (delete-after-watch), Futurama (archive), Family Guy (no tag).
type fakeSonarr struct {
	mu        sync.Mutex
	files     map[int]SonarrEpisodeFile // episode file id -> file
	deleted   []int
	unmonitor []int
	monitored map[int]bool // by episode id, once it was changed
	calls     []string     // the changes asked for, in order, also those answered with an error
	fail      bool
	series    []map[string]any
	episodes  map[int][]SonarrEpisode
	queue     []queueItem // the downloads

	queueStatus     int           // answer to the queue call; 0 works
	onQueue         func()        // runs after each answered queue call
	unmonitorStatus int           // answer to the unmonitor call; 0 works
	unmonitorDelay  time.Duration // before the unmonitor call is answered
	deleteStatus    int           // answer to deleting a file; 0 works
}

func newFakeSonarr(t *testing.T, mediaDir string) (*fakeSonarr, *httptest.Server) {
	t.Helper()
	write := func(name, content string) string {
		p := filepath.Join(mediaDir, name)
		os.MkdirAll(filepath.Dir(p), 0755)
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	f := &fakeSonarr{monitored: map[int]bool{}, files: map[int]SonarrEpisodeFile{
		11: {ID: 11, Path: write("tv/The Simpsons/Season 38/The Simpsons - S38E02.mkv", "simpsons"), Size: 8},
		21: {ID: 21, Path: write("tv/Futurama/Season 11/Futurama - S11E10.mkv", "futurama!"), Size: 9},
		31: {ID: 31, Path: write("tv/Family Guy/Season 24/Family Guy - S24E01.mkv", "fg"), Size: 2},
		61: {ID: 61, Path: write("tv/Bob's Burgers/Season 16/Bob's Burgers - S16E05.mkv", "bob"), Size: 3},
		71: {ID: 71, Path: write("tv/Bluey/Season 1/Bluey - S01E01-E02.mkv", "bluey"), Size: 5},
		81: {ID: 81, Path: write("tv/Hilda/Season 1/Hilda - S01E01-E02.mkv", "hilda"), Size: 5},
	}}
	f.series = []map[string]any{
		{"id": 1, "title": "The Simpsons", "path": "/downloads/tv/The Simpsons", "tags": []int{7}, "monitored": true},
		{"id": 2, "title": "Futurama", "path": "/downloads/tv/Futurama", "tags": []int{8}, "monitored": true,
			"alternateTitles": []map[string]any{{"title": "Futurama (Hulu)"}}},
		{"id": 3, "title": "Family Guy", "path": "/downloads/tv/Family Guy", "tags": []int{}},
		{"id": 4, "title": "Frieren", "path": "/downloads/tv/Frieren", "tags": []int{8}, "seriesType": "anime", "monitored": true},
		{"id": 5, "title": "Grey's Anatomy", "path": "/downloads/tv/Grey's Anatomy", "tags": []int{7}}, // import list, unmonitored
		{"id": 6, "title": "Bob's Burgers", "path": "/downloads/tv/Bob's Burgers", "tags": []int{7, 8}, "monitored": true},
		{"id": 7, "title": "Bluey", "path": "/downloads/tv/Bluey", "tags": []int{7}, "monitored": true},
		{"id": 8, "title": "Hilda", "path": "/downloads/tv/Hilda", "tags": []int{8}, "monitored": true},
	}
	f.episodes = map[int][]SonarrEpisode{
		1: {{ID: 101, SeasonNumber: 38, EpisodeNumber: 2, HasFile: true, EpisodeFileID: 11}},
		2: {{ID: 201, SeasonNumber: 11, EpisodeNumber: 10, HasFile: true, EpisodeFileID: 21}},
		3: {{ID: 301, SeasonNumber: 24, EpisodeNumber: 1, HasFile: true, EpisodeFileID: 31}},
		6: {{ID: 601, SeasonNumber: 16, EpisodeNumber: 5, HasFile: true, EpisodeFileID: 61}},
		7: doubleEpisode(701, 71),
		8: doubleEpisode(801, 81),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("X-Api-Key") != "key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if f.fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		enc := json.NewEncoder(w)
		switch {
		case r.URL.Path == "/api/v3/series":
			enc.Encode(f.series)
		case r.URL.Path == "/api/v3/tag":
			enc.Encode([]SonarrTag{{ID: 7, Label: "delete-after-watch"}, {ID: 8, Label: "archive"}})
		case r.URL.Path == "/api/v3/queue":
			if f.queueStatus != 0 {
				http.Error(w, "boom", f.queueStatus)
				return
			}
			enc.Encode(map[string]any{"records": f.queue})
			if f.onQueue != nil {
				f.onQueue()
			}
		case r.URL.Path == "/api/v3/episode":
			var id int
			fmt.Sscan(r.URL.Query().Get("seriesId"), &id)
			eps := slices.Clone(f.episodes[id])
			for i, e := range eps {
				if monitored, ok := f.monitored[e.ID]; ok {
					eps[i].Monitored = monitored
				}
			}
			enc.Encode(eps)
		case r.URL.Path == "/api/v3/episode/monitor" && r.Method == http.MethodPut:
			f.calls = append(f.calls, "unmonitor")
			time.Sleep(f.unmonitorDelay)
			if f.unmonitorStatus != 0 {
				http.Error(w, "boom", f.unmonitorStatus)
				return
			}
			var body struct {
				EpisodeIDs []int `json:"episodeIds"`
				Monitored  bool  `json:"monitored"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if !body.Monitored {
				f.unmonitor = append(f.unmonitor, body.EpisodeIDs...)
			}
			for _, id := range body.EpisodeIDs {
				f.monitored[id] = body.Monitored
			}
			w.WriteHeader(http.StatusAccepted)
		case strings.HasPrefix(r.URL.Path, "/api/v3/episode/"):
			var id int
			fmt.Sscan(strings.TrimPrefix(r.URL.Path, "/api/v3/episode/"), &id)
			monitored, ok := f.monitored[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			enc.Encode(SonarrEpisode{ID: id, Monitored: monitored})
		case strings.HasPrefix(r.URL.Path, "/api/v3/episodefile/"):
			var id int
			fmt.Sscan(strings.TrimPrefix(r.URL.Path, "/api/v3/episodefile/"), &id)
			file, ok := f.files[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			if r.Method == http.MethodDelete {
				f.calls = append(f.calls, "delete")
				if f.deleteStatus != 0 {
					http.Error(w, "boom", f.deleteStatus)
					return
				}
				os.Remove(file.Path)
				delete(f.files, id)
				f.deleted = append(f.deleted, id)
				return
			}
			enc.Encode(file)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

// doubleEpisode is a season whose first two episodes share one file; the third has its own, the fourth has none.
func doubleEpisode(firstID, fileID int) []SonarrEpisode {
	return []SonarrEpisode{
		{ID: firstID, SeasonNumber: 1, EpisodeNumber: 1, HasFile: true, EpisodeFileID: fileID},
		{ID: firstID + 1, SeasonNumber: 1, EpisodeNumber: 2, HasFile: true, EpisodeFileID: fileID},
		{ID: firstID + 2, SeasonNumber: 1, EpisodeNumber: 3, HasFile: true, EpisodeFileID: fileID + 1},
		{ID: firstID + 3, SeasonNumber: 1, EpisodeNumber: 4},
	}
}

func appWithSonarr(t *testing.T) (*App, *fakeSonarr) {
	a := newTestApp(t)
	fs, srv := newFakeSonarr(t, t.TempDir())
	a.Sonarr = NewSonarr(srv.URL, "key")
	return a, fs
}

func watch(a *App, series string, season, episode int, ago time.Duration) {
	a.Queue.Add(WatchEvent{Source: "plex", Type: "episode", Series: series, Season: season, Episode: episode}, a.now().Add(-ago))
}

func TestDeleteAfterWatch(t *testing.T) {
	a, fs := appWithSonarr(t)
	path := fs.files[11].Path
	watch(a, "The Simpsons", 38, 2, 25*time.Hour)
	a.ProcessDue()
	if fmt.Sprint(fs.deleted) != "[11]" || fmt.Sprint(fs.unmonitor) != "[101]" {
		t.Fatalf("deleted %v, unmonitored %v", fs.deleted, fs.unmonitor)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("file should be gone")
	}
	if len(a.Queue.Items()) != 0 {
		t.Fatalf("queue %+v", a.Queue.Items())
	}
}

func TestArchiveCopiesThenDeletes(t *testing.T) {
	a, fs := appWithSonarr(t)
	watch(a, "Futurama", 11, 10, 30*time.Hour)
	a.ProcessDue()
	dst := filepath.Join(a.Config.ArchiveDir, "Futurama", "Futurama - S11E10.mkv") // flat show folder
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "futurama!" {
		t.Fatalf("archived copy: %q %v", data, err)
	}
	if fmt.Sprint(fs.deleted) != "[21]" || fmt.Sprint(fs.unmonitor) != "[201]" {
		t.Fatalf("deleted %v, unmonitored %v", fs.deleted, fs.unmonitor)
	}
	if _, err := os.Stat(dst + ".partial"); !os.IsNotExist(err) {
		t.Fatal("temp file left behind")
	}
}

// One file holds two episodes: watching either half takes the file from both, so both are unmonitored. The rest of the
// season stays monitored.
func TestDoubleEpisodeUnmonitorsBoth(t *testing.T) {
	for _, tc := range []struct {
		name, series             string
		episode                  int
		wantDeleted, wantUnmonit string
	}{
		{"delete, first half", "Bluey", 1, "[71]", "[701 702]"},
		{"delete, second half", "Bluey", 2, "[71]", "[701 702]"},
		{"archive, first half", "Hilda", 1, "[81]", "[801 802]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, fs := appWithSonarr(t)
			watch(a, tc.series, 1, tc.episode, 25*time.Hour)
			a.ProcessDue()
			if fmt.Sprint(fs.deleted) != tc.wantDeleted || fmt.Sprint(fs.unmonitor) != tc.wantUnmonit {
				t.Fatalf("deleted %v, unmonitored %v; want %s and %s", fs.deleted, fs.unmonitor, tc.wantDeleted, tc.wantUnmonit)
			}
			if len(a.Queue.Items()) != 0 {
				t.Fatalf("queue %+v", a.Queue.Items())
			}
		})
	}
}

func TestArchiveWinsOverDeleteTag(t *testing.T) {
	a, fs := appWithSonarr(t)
	watch(a, "Bob's Burgers", 16, 5, 30*time.Hour)
	a.ProcessDue()
	dst := filepath.Join(a.Config.ArchiveDir, "Bob's Burgers", "Bob's Burgers - S16E05.mkv")
	if data, err := os.ReadFile(dst); err != nil || string(data) != "bob" {
		t.Fatalf("both tags set: want the archive copy, got %q %v", data, err)
	}
	if fmt.Sprint(fs.deleted) != "[61]" {
		t.Fatalf("deleted %v", fs.deleted)
	}
}

func TestAlternateTitleMatches(t *testing.T) {
	a, fs := appWithSonarr(t)
	watch(a, "Futurama (Hulu)", 11, 10, 30*time.Hour)
	a.ProcessDue()
	if fmt.Sprint(fs.deleted) != "[21]" {
		t.Fatalf("deleted %v", fs.deleted)
	}
}

func TestGracePeriodNotOver(t *testing.T) {
	a, fs := appWithSonarr(t)
	watch(a, "The Simpsons", 38, 2, 23*time.Hour)
	a.ProcessDue()
	if len(fs.deleted) != 0 || len(a.Queue.Items()) != 1 {
		t.Fatalf("deleted %v, queue %+v", fs.deleted, a.Queue.Items())
	}
}

func TestUntaggedAndUnknownShowsAreKept(t *testing.T) {
	a, fs := appWithSonarr(t)
	watch(a, "Family Guy", 24, 1, 48*time.Hour)
	watch(a, "MobLand", 2, 3, 48*time.Hour) // not in Sonarr (still on qBittorrent RSS rules)
	a.ProcessDue()
	if len(fs.deleted) != 0 {
		t.Fatalf("deleted %v", fs.deleted)
	}
	if len(a.Queue.Items()) != 0 {
		t.Fatalf("handled items should leave the queue: %+v", a.Queue.Items())
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	a, fs := appWithSonarr(t)
	a.Config.DryRun = true
	watch(a, "The Simpsons", 38, 2, 25*time.Hour)
	watch(a, "Futurama", 11, 10, 25*time.Hour)
	a.ProcessDue()
	if len(fs.deleted) != 0 || len(fs.unmonitor) != 0 {
		t.Fatalf("deleted %v, unmonitored %v", fs.deleted, fs.unmonitor)
	}
	if _, err := os.Stat(filepath.Join(a.Config.ArchiveDir, "Futurama")); !os.IsNotExist(err) {
		t.Fatal("dry run must not archive")
	}
	wantHandledAfterDryRun(t, a, 2)
	if len(fs.deleted) != 2 {
		t.Fatalf("after the dry run: deleted %v, want both episodes", fs.deleted)
	}
}

// wantHandledAfterDryRun runs more dry checks than an item has attempts: all items stay queued without attempts and are
// logged once. Then it switches DRY_RUN off and wants the next check to empty the queue.
func wantHandledAfterDryRun(t *testing.T, a *App, items int) {
	t.Helper()
	a.dryRunLogged = nil // as after a restart: earlier checks don't count
	logs := captureLog(t)
	checkOften(a)
	queued := a.Queue.Items()
	if len(queued) != items {
		t.Fatalf("dry run: queue %+v, want %d item(s)", queued, items)
	}
	for _, it := range queued {
		if n := strings.Count(logs.String(), "[dry run] "+it.String()+":"); n != 1 || it.Attempts != 0 {
			t.Errorf("%s: logged %d times, %d attempts; want once and none", it, n, it.Attempts)
		}
	}
	a.Config.DryRun = false
	a.ProcessDue()
	if left := a.Queue.Items(); len(left) != 0 {
		t.Fatalf("after the dry run: queue %+v", left)
	}
}

func TestQueueSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending.json")
	q, _ := LoadQueue(path)
	at := time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)
	q.Add(WatchEvent{Series: "The Simpsons", Season: 38, Episode: 2, Source: "plex"}, at)
	q2, err := LoadQueue(path)
	if err != nil {
		t.Fatal(err)
	}
	items := q2.Items()
	if len(items) != 1 || !items[0].WatchedAt.Equal(at) {
		t.Fatalf("reloaded %+v", items)
	}
	if due := q2.Due(at.Add(24*time.Hour), 24*time.Hour); len(due) != 1 {
		t.Fatalf("due %+v", due)
	}
}

func TestTagAction(t *testing.T) {
	for _, tc := range []struct {
		labels []string
		want   string
	}{
		{nil, ""},
		{[]string{"4k", "anime"}, ""},
		{[]string{"delete-after-watch"}, "delete"},
		{[]string{"archive"}, "archive"},
		{[]string{"delete-after-watch", "archive"}, "archive"}, // archive wins: keeping is the safer choice
		{[]string{"archive", "delete-after-watch"}, "archive"},
		{[]string{"4k", "delete-after-watch", "anime"}, "delete"},
	} {
		if got := tagAction(tc.labels, "delete-after-watch", "archive"); got != tc.want {
			t.Errorf("tagAction(%q) = %q, want %q", tc.labels, got, tc.want)
		}
		if got := tagAction(tc.labels, "Delete-After-Watch", "Archive"); got != tc.want { // Sonarr's labels are lower case
			t.Errorf("tagAction(%q) with capitals in the settings = %q, want %q", tc.labels, got, tc.want)
		}
	}
}

// playedEpisode is a watched episode that is due, in each way curator handles one.
type playedEpisode struct {
	name     string
	file     string // base name of its file
	archived string // where it goes below ARCHIVE_DIR; "": it is deleted
	setup    func(t *testing.T) (a *App, path string)
}

func playedEpisodes() []playedEpisode {
	const futurama, kitchen = "futurama.s14e10.1080p.mkv", "Hells.Kitchen.US.S25E01.1080p.mkv"
	sonarr := func(series string, season, episode, fileID int) func(t *testing.T) (*App, string) {
		return func(t *testing.T) (*App, string) {
			t.Helper()
			a, fs := appWithSonarr(t)
			watch(a, series, season, episode, 25*time.Hour)
			return a, fs.files[fileID].Path
		}
	}
	byName := func(series string, season, episode int, file string) func(t *testing.T) (*App, string) {
		return func(t *testing.T) (*App, string) {
			t.Helper()
			a, dl := nameRuleApp(t)
			path := filepath.Join(dl, file)
			if err := os.WriteFile(path, []byte("episode"), 0o644); err != nil {
				t.Fatal(err)
			}
			watch(a, series, season, episode, 25*time.Hour)
			return a, path
		}
	}
	return []playedEpisode{
		{"Sonarr, delete", "The Simpsons - S38E02.mkv", "", sonarr("The Simpsons", 38, 2, 11)},
		{"Sonarr, archive", "Futurama - S11E10.mkv", "Futurama/Futurama - S11E10.mkv", sonarr("Futurama", 11, 10, 21)},
		{"by name, delete", kitchen, "", byName("Hell's Kitchen (US)", 25, 1, kitchen)},
		{"by name, archive", futurama, "Futurama/" + futurama, byName("Futurama", 14, 10, futurama)},
	}
}

// wantEpisode checks whether the episode waits in the queue with its file and no attempt used, or is done, and
// whether the archive has a copy.
func wantEpisode(t *testing.T, when string, a *App, ep playedEpisode, path string, waiting, copied bool) {
	t.Helper()
	items := a.Queue.Items()
	if waiting && (len(items) != 1 || items[0].Attempts != 0) || !waiting && len(items) != 0 {
		t.Fatalf("%s: queue %+v, want waiting without attempts: %v", when, items, waiting)
	}
	if _, err := os.Stat(path); (err == nil) != waiting {
		t.Fatalf("%s: file: %v, want it there: %v", when, err, waiting)
	}
	if ep.archived == "" {
		return
	}
	if _, err := os.Stat(filepath.Join(a.Config.ArchiveDir, ep.archived)); (err == nil) != copied {
		t.Fatalf("%s: archive copy: %v, want one: %v", when, err, copied)
	}
}

// A due episode that is playing, or may be because a server doesn't say, stays until every server says it isn't.
func TestEpisodeWaitsForPlayingCheck(t *testing.T) {
	for _, ep := range playedEpisodes() {
		for _, s := range playingServers("/data/" + ep.file) {
			t.Run(ep.name+", "+s.name, func(t *testing.T) {
				a, path := ep.setup(t)
				status, body := http.StatusServiceUnavailable, ""
				s.start(t, a, func() (int, string) { return status, body })
				checkOften(a)
				wantEpisode(t, "no answer", a, ep, path, true, false)
				status, body = http.StatusOK, s.playing
				checkOften(a)
				wantEpisode(t, "playing", a, ep, path, true, false)
				body = s.idle
				a.ProcessDue()
				wantEpisode(t, "idle", a, ep, path, false, true)
			})
		}
	}
}

// Copying to the archive can take minutes: an episode someone starts meanwhile is copied, but its file stays until
// playback ends.
func TestEpisodeStartedDuringArchiveCopy(t *testing.T) {
	for _, ep := range playedEpisodes() {
		if ep.archived == "" {
			continue
		}
		for _, s := range playingServers("/data/" + ep.file) {
			t.Run(ep.name+", "+s.name, func(t *testing.T) {
				a, path := ep.setup(t)
				playing := true
				s.start(t, a, func() (int, string) {
					_, err := os.Stat(filepath.Join(a.Config.ArchiveDir, ep.archived))
					if err == nil && playing {
						return http.StatusOK, s.playing
					}
					return http.StatusOK, s.idle
				})
				checkOften(a)
				wantEpisode(t, "playing since the copy", a, ep, path, true, true)
				playing = false
				a.ProcessDue()
				wantEpisode(t, "idle", a, ep, path, false, true)
			})
		}
	}
}
