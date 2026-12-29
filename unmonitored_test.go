package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// refreshOverwrites is Sonarr's series refresh writing back the episodes it read before curator unmonitored them.
func refreshOverwrites(fs *fakeSonarr, ids ...int) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, id := range ids {
		fs.monitored[id] = true
	}
}

func wantMonitored(t *testing.T, fs *fakeSonarr, want bool, ids ...int) {
	t.Helper()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, id := range ids {
		if fs.monitored[id] != want {
			t.Errorf("episode %d: monitored %v, want %v", id, fs.monitored[id], want)
		}
	}
}

// A series refresh that runs during the delete monitors the watched episodes again (CUR-174).
func TestUnmonitorsAgainAfterSeriesRefresh(t *testing.T) {
	a, fs := appWithSonarr(t)
	now := time.Now()
	a.Now = func() time.Time { return now }
	watch(a, "Bluey", 1, 1, 25*time.Hour)
	a.ProcessDue()
	wantMonitored(t, fs, false, 701, 702)

	a.CheckUnmonitored() // the refresh is still running
	refreshOverwrites(fs, 701, 702)
	now = now.Add(5 * time.Minute)
	fs.unmonitorStatus = http.StatusServiceUnavailable
	a.CheckUnmonitored()
	wantMonitored(t, fs, true, 701, 702)
	fs.unmonitorStatus = 0
	a.CheckUnmonitored() // an outage doesn't end the check
	wantMonitored(t, fs, false, 701, 702)

	refreshOverwrites(fs, 701) // the second time it's the owner
	a.CheckUnmonitored()
	wantMonitored(t, fs, true, 701)
}

// Later than a refresh can take, monitoring the episode is the owner's choice.
func TestUnmonitorCheckEnds(t *testing.T) {
	a, fs := appWithSonarr(t)
	now := time.Now()
	a.Now = func() time.Time { return now }
	watch(a, "The Simpsons", 38, 2, 25*time.Hour)
	a.ProcessDue()
	now = now.Add(unmonitorCheckFor)
	a.CheckUnmonitored()
	refreshOverwrites(fs, 101)
	a.CheckUnmonitored()
	wantMonitored(t, fs, true, 101)
}

// An episode Sonarr no longer has isn't asked for again.
func TestUnmonitorCheckForgetsRemovedEpisode(t *testing.T) {
	a, _ := appWithSonarr(t)
	a.unmonitored.add([]int{999}, a.now())
	a.CheckUnmonitored()
	if left := a.unmonitored.all(); len(left) != 0 {
		t.Fatalf("still checking %v", left)
	}
}

// The upgrade search can run between the refresh and the next check: it leaves the episode alone.
func TestUpgradeSkipsJustUnmonitoredEpisode(t *testing.T) {
	a := newTestApp(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/wanted/missing" {
			fmt.Fprint(w, "[]")
			return
		}
		var records []map[string]any
		for _, id := range []int{1, 2} {
			records = append(records, map[string]any{"id": id, "seasonNumber": 52, "episodeNumber": id, "monitored": true,
				"airDateUtc": a.now().Add(-48 * time.Hour).Format(time.RFC3339), "series": map[string]any{"title": "Saturday Night Live"}})
		}
		json.NewEncoder(w).Encode(map[string]any{"records": records})
	}))
	defer srv.Close()
	a.Sonarr = NewSonarr(srv.URL, "key")
	a.unmonitored.add([]int{1}, a.now())
	items, err := a.sonarrUpgradeItems(a.now())
	if err != nil || len(items) != 2 || !items[0].Watched || items[1].Watched {
		t.Fatalf("items %+v, error %v; want only the first skipped as watched", items, err)
	}
}

// namedEpisodes is an app whose Sonarr monitors The Simpsons S38E05 to E07 without files (ids 105 to 107), and the
// folder with the given downloads. rule is "tag" (Sonarr's delete tag), "archive tag", "DELETE_SHOWS" or "ARCHIVE_SHOWS".
func namedEpisodes(t *testing.T, rule string, files ...string) (*App, *fakeSonarr, string) {
	t.Helper()
	a, fs := appWithSonarr(t)
	dl := t.TempDir()
	a.Config.SearchDirs = []string{dl}
	switch rule {
	case "archive tag":
		fs.series[0]["tags"] = []int{8}
	case "DELETE_SHOWS":
		fs.series[0]["tags"] = []int{}
		a.Config.DeleteShows = []string{"The Simpsons"}
	case "ARCHIVE_SHOWS":
		a.Config.ArchiveShows = []string{"The Simpsons"}
	}
	for n := 5; n <= 7; n++ {
		fs.episodes[1] = append(fs.episodes[1], SonarrEpisode{ID: 100 + n, SeasonNumber: 38, EpisodeNumber: n, Monitored: true})
	}
	for _, f := range files {
		writeTestFile(t, filepath.Join(dl, f), "x")
	}
	watch(a, "The Simpsons", 38, 5, 25*time.Hour)
	return a, fs, dl
}

var namedRules = []string{"tag", "archive tag", "DELETE_SHOWS", "ARCHIVE_SHOWS"}

// Sonarr has no file for the episode, so its file is found by name: once that is gone, Sonarr would download the
// episode again if it still monitored it (CUR-177).
func TestUnmonitorsEpisodeFoundByName(t *testing.T) {
	for _, rule := range namedRules {
		for _, tc := range []struct {
			files []string
			want  string
		}{
			{[]string{"The.Simpsons.S38E05.1080p.mkv"}, "[105]"},
			{[]string{"The.Simpsons.S38E05.720p.mkv", "The.Simpsons.S38E05.1080p.mkv"}, "[105]"},
			{[]string{"The.Simpsons.S38E05-E06.1080p.mkv"}, "[105 106]"},
		} {
			t.Run(fmt.Sprint(rule, " ", tc.files), func(t *testing.T) {
				a, fs, dl := namedEpisodes(t, rule, tc.files...)
				a.ProcessDue()
				if left := filesBelow(t, dl); len(left) != 0 || len(a.Queue.Items()) != 0 {
					t.Fatalf("files left %v, queue %+v", left, a.Queue.Items())
				}
				if got := fmt.Sprint(fs.unmonitor); got != tc.want {
					t.Fatalf("unmonitored %s, want %s", got, tc.want)
				}
				refreshOverwrites(fs, 105)
				a.CheckUnmonitored()
				wantMonitored(t, fs, false, 105)
			})
		}
	}
}

// While Sonarr doesn't answer the unmonitor call the file stays; a refusal uses an attempt.
func TestFileFoundByNameStaysWhileUnmonitorFails(t *testing.T) {
	for _, rule := range namedRules {
		for status, attempts := range map[int]int{http.StatusServiceUnavailable: 0, http.StatusBadRequest: 1} {
			t.Run(fmt.Sprint(rule, " ", status), func(t *testing.T) {
				a, fs, dl := namedEpisodes(t, rule, "The.Simpsons.S38E05.1080p.mkv")
				fs.unmonitorStatus = status
				a.ProcessDue()
				items := a.Queue.Items()
				if len(filesBelow(t, dl)) != 1 || len(items) != 1 || items[0].Attempts != attempts {
					t.Fatalf("files %v, queue %+v; want the file and %d attempts", filesBelow(t, dl), items, attempts)
				}
				if left := a.unmonitored.all(); len(left) != 0 {
					t.Errorf("reads back %v, which it didn't unmonitor", left)
				}
				fs.unmonitorStatus = 0
				a.ProcessDue()
				if len(filesBelow(t, dl)) != 0 || len(a.Queue.Items()) != 0 {
					t.Fatalf("Sonarr answers again: files %v, queue %+v", filesBelow(t, dl), a.Queue.Items())
				}
			})
		}
	}
}

// Without a removal the episode stays monitored.
func TestKeptFileFoundByNameStaysMonitored(t *testing.T) {
	const file = "The.Simpsons.S38E05.1080p.mkv"
	for _, tc := range []struct {
		name  string
		files []string
		setup func(t *testing.T, a *App, dl string)
	}{
		{"no file", nil, func(*testing.T, *App, string) {}},
		{"dry run", []string{file}, func(_ *testing.T, a *App, _ string) { a.Config.DryRun = true }},
		{"outside DELETE_ROOTS", []string{file}, func(t *testing.T, a *App, _ string) { a.Config.DeleteRoots = []string{t.TempDir()} }},
		{"playing", []string{file}, func(t *testing.T, a *App, _ string) {
			s := playingServers("/data/" + file)[0]
			s.start(t, a, func() (int, string) { return http.StatusOK, s.playing })
		}},
		{"not watched by its owner", []string{file}, func(_ *testing.T, a *App, dl string) {
			a.Config.UserFolders = map[string]string{"1-mallox": dl}
			a.Config.Watchers = houseWatchers
			watchBy(a, "Alice", "The Simpsons", 38, 5, 25*time.Hour)
		}},
	} {
		for _, rule := range namedRules {
			if tc.name == "not watched by its owner" && strings.Contains(strings.ToLower(rule), "archive") {
				continue // archiving doesn't ask for the owner
			}
			t.Run(tc.name+", "+rule, func(t *testing.T) {
				a, fs, dl := namedEpisodes(t, rule, tc.files...)
				tc.setup(t, a, dl)
				a.ProcessDue()
				if left := filesBelow(t, dl); len(left) != len(tc.files) || len(fs.calls) != 0 {
					t.Fatalf("files %v, changes in Sonarr %v; want %v and none", left, fs.calls, tc.files)
				}
			})
		}
	}
}

// Sonarr has files for the episodes of an untagged show that DELETE_SHOWS lists: those whose file goes are unmonitored,
// one with another file stays monitored.
func TestUnmonitorsEpisodeWhoseSonarrFileIsFoundByName(t *testing.T) {
	const file = "The.Simpsons.S38E05-E06.1080p.mkv"
	a, fs, dl := namedEpisodes(t, "DELETE_SHOWS", file)
	fs.files[12] = SonarrEpisodeFile{ID: 12, Path: filepath.Join(dl, file)}
	fs.files[13] = SonarrEpisodeFile{ID: 13, Path: "/downloads/tv/The Simpsons/S38E06.mkv"}
	eps := fs.episodes[1]
	for i, fileID := range map[int]int{1: 12, 2: 13} {
		eps[i].HasFile, eps[i].EpisodeFileID = true, fileID
	}
	a.ProcessDue()
	if left := filesBelow(t, dl); len(left) != 0 || fmt.Sprint(fs.unmonitor) != "[105]" {
		t.Fatalf("files left %v, unmonitored %v; want only 105", left, fs.unmonitor)
	}
}
