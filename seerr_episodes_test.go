package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// episodeEnv is a Seerr and a Sonarr with one show (Dark Matter, TVDB 1, TMDB 2) and one episode, S02E08 (ID 8).
type episodeEnv struct {
	mu       sync.Mutex
	issues   []map[string]any
	comments []string // "<issue>: <text>"
	resolved []string
	file     *SonarrEpisodeFile
	folder   string
	history  []arrEvent
	queue    []map[string]any
	releases []arrRelease
	failed   []string // history IDs marked failed
	tried    []string // releases curator asked Sonarr to grab
	grabbed  []string // those Sonarr accepted
	searches int
	down     map[string]bool // "METHOD /path prefix" that answers 503
	noGrab   map[string]int  // release -> status its grab answers with
}

// importedEvent is an import in Sonarr's history; one by hand has no download client.
func importedEvent(id int, date, download, client string) arrEvent {
	e := arrEvent{ID: id, EventType: "downloadFolderImported", Date: date, DownloadID: download}
	e.Data.DownloadClient = client
	return e
}

func newEpisodeEnv(t *testing.T) (*episodeEnv, *App, *time.Time) {
	env := &episodeEnv{folder: "/downloads/ravi/Dark Matter", down: map[string]bool{},
		file: &SonarrEpisodeFile{ID: 100, Path: "/downloads/ravi/Dark Matter/S02E08.mkv", Size: 500, SceneName: "Dark.Matter.S02E08.1080p-BAD", CustomFormatScore: 50},
		history: []arrEvent{
			{ID: 7, EventType: "grabbed", Date: "2026-10-16T10:00:00Z", DownloadID: "OLD", SourceTitle: "Dark.Matter.S02E08.720p-OLD"},
			{ID: 9, EventType: "grabbed", Date: "2026-10-16T12:00:00Z", DownloadID: "BAD", SourceTitle: "Dark.Matter.S02E08.1080p-BAD"},
			importedEvent(11, "2026-10-16T13:00:00Z", "BAD", "qBittorrent"),
		}}
	srv := httptest.NewServer(env.handler(t))
	t.Cleanup(srv.Close)
	a, now := newUpgradeApp(t, srv.URL)
	a.Radarr, a.Jellyfin = nil, nil // shows don't need them
	a.Sonarr = NewSonarr(srv.URL, "k")
	a.Config.DeleteRoots, a.Config.ArchiveDir = []string{"/downloads"}, "/volume1/Video/Series"
	env.issues = []map[string]any{episodeIssue(5, 2, 8)}
	return env, a, now
}

func (env *episodeEnv) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		defer env.mu.Unlock()
		call := r.Method + " " + r.URL.Path
		for d := range env.down {
			if strings.HasPrefix(call, d) {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
		}
		write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		id := strings.Split(r.URL.Path, "/")
		switch {
		case call == "GET /api/v1/issue":
			write(map[string]any{"pageInfo": map[string]any{"results": len(env.issues)}, "results": append([]map[string]any{}, env.issues...)})
		case strings.HasSuffix(call, "/comment"):
			env.comments = append(env.comments, fmt.Sprintf("%s: %s", id[4], body["message"]))
		case strings.HasSuffix(call, "/resolved"):
			env.resolved = append(env.resolved, id[4])
			env.issues = slices.DeleteFunc(env.issues, func(is map[string]any) bool { return fmt.Sprint(is["id"]) == id[4] })
		case call == "GET /api/v3/series":
			write([]map[string]any{{"id": 3, "title": "Other", "tvdbId": 9, "tmdbId": 9}, {"id": 4, "title": "Dark Matter", "tvdbId": 1, "tmdbId": 2, "path": env.folder}})
		case call == "GET /api/v3/episode":
			ep := map[string]any{"id": 8, "seasonNumber": 2, "episodeNumber": 8}
			if env.file != nil {
				ep["hasFile"], ep["episodeFileId"] = true, env.file.ID
			}
			write([]map[string]any{ep})
		case strings.HasPrefix(call, "GET /api/v3/episodefile/"):
			write(env.file)
		case call == "GET /api/v3/queue":
			write(map[string]any{"records": env.queue})
		case call == "GET /api/v3/history":
			write(map[string]any{"records": env.history})
		case strings.HasPrefix(call, "POST /api/v3/history/failed/"):
			env.failed = append(env.failed, id[5])
			grab := env.history[slices.IndexFunc(env.history, func(h arrEvent) bool { return strconv.Itoa(h.ID) == id[5] })]
			env.history = append(env.history, arrEvent{ID: 12, EventType: "downloadFailed", Date: "2026-10-27T02:00:00Z", DownloadID: grab.DownloadID})
		case call == "GET /api/v3/release":
			env.searches++
			write(env.releases)
		case call == "POST /api/v3/release":
			guid := body["guid"].(string)
			env.tried = append(env.tried, guid)
			if code := env.noGrab[guid]; code != 0 {
				http.Error(w, "no", code)
				return
			}
			env.grabbed = append(env.grabbed, guid)
		default: // also every deletion
			t.Errorf("unexpected %s", call)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}
}

func episodeIssue(id, season, episode int) map[string]any {
	return map[string]any{"id": id, "issueType": 1, "status": 1, "problemSeason": season, "problemEpisode": episode,
		"media": map[string]any{"tmdbId": 2, "tvdbId": 1, "mediaType": "tv"}, "createdBy": map[string]any{"id": 2}}
}

func epRel(title string, score int, rejections ...string) arrRelease {
	r := upRel(title, 1080, 2, len(rejections) == 0)
	r.CustomFormatScore, r.Rejections = score, rejections
	return r
}

// want compares what curator did so far.
func (env *episodeEnv) want(t *testing.T, step string, failed, grabbed, resolved []string, comments ...string) {
	t.Helper()
	if !slices.Equal(env.failed, failed) || !slices.Equal(env.grabbed, grabbed) || !slices.Equal(env.resolved, resolved) {
		t.Errorf("%s: failed %v grabbed %v resolved %v, want %v %v %v", step, env.failed, env.grabbed, env.resolved, failed, grabbed, resolved)
	}
	ok := len(env.comments) == len(comments)
	for i := 0; ok && i < len(comments); i++ {
		ok = strings.Contains(env.comments[i], comments[i])
	}
	if !ok {
		t.Fatalf("%s: comments %q, want %q", step, env.comments, comments)
	}
}

const scoreRejection = "Existing file on disk has a equal or higher Custom Format score: 50"

func TestSeerrEpisodeReplaced(t *testing.T) {
	env, a, now := newEpisodeEnv(t)
	env.releases = []arrRelease{
		epRel("Dark Matter S02E08 1080p-BAD", 60),                      // the reported one, from another indexer
		epRel("blocked", 60, scoreRejection, "Release is blocklisted"), // not only the existing file
		epRel("worse", 40, scoreRejection),
		epRel("lower quality", 60, "Existing file on disk is of equal or higher preference: WEBDL-1080p v1"),
		epRel("good", 50, scoreRejection, "Existing file meets cutoff: WEBDL-1080p"),
		epRel("later", 90),
	}
	nine := []string{"9"}

	a.SeerrUpgrades()
	env.want(t, "reported", nine, nil, nil, "Looking for another copy of Dark Matter S02E08")
	*now = now.Add(15 * time.Minute)
	env.queue = []map[string]any{{"episodeId": 8}} // Sonarr's own search found something
	a.SeerrUpgrades()
	if env.searches != 0 {
		t.Errorf("searched while a download is in the queue")
	}
	env.queue = nil // it came to nothing
	a.SeerrUpgrades()
	env.want(t, "searched", nine, []string{"good"}, nil, "Looking", "Downloading another copy of Dark Matter S02E08: good")
	a.SeerrUpgrades()
	env.file.ID = 101 // Sonarr read the same file again
	a.SeerrUpgrades()
	env.want(t, "same file", nine, []string{"good"}, nil, "Looking", "Downloading")

	*now = now.Add(25 * time.Hour) // "good" never arrived: the next one, not the same again
	b, _ := newUpgradeApp(t, a.Seerr.BaseURL)
	b.Radarr, b.Jellyfin, b.Sonarr, b.Config, b.Now = nil, nil, a.Sonarr, a.Config, a.Now // a restart in between
	b.SeerrUpgrades()
	env.want(t, "next day", nine, []string{"good", "later"}, nil, "Looking", "Downloading", "later")

	env.file = &SonarrEpisodeFile{ID: 102, Path: "/downloads/ravi/Dark Matter/S02E08 new.mkv", Size: 900}
	b.SeerrUpgrades()
	b.SeerrUpgrades()
	env.want(t, "imported", nine, []string{"good", "later"}, []string{"5"}, "Looking", "Downloading", "later", "Done: Dark Matter S02E08 has a new file (S02E08 new.mkv)")
}

func TestSeerrEpisodeGivesUpOnce(t *testing.T) {
	env, a, now := newEpisodeEnv(t)
	a.SeerrUpgrades()
	a.SeerrUpgrades()
	*now = now.Add(15 * 24 * time.Hour)
	env.queue = []map[string]any{{"episodeId": 8}} // still downloading: a little longer
	a.SeerrUpgrades()
	env.want(t, "downloading", []string{"9"}, nil, nil, "Looking")
	env.queue = nil
	for range 3 { // also after the state of finished issues would be forgotten
		a.SeerrUpgrades()
		*now = now.Add(seerrUpgradeKeep)
	}
	env.want(t, "gave up", []string{"9"}, nil, nil, "Looking", "No other copy of Dark Matter S02E08 turned up in 14 days")
	env.issues = nil
	a.SeerrUpgrades()
	if n := len(a.seerrUpgradeLog().items); n != 0 {
		t.Errorf("%d entries left after the issue was closed", n)
	}
}

func TestSeerrEpisodeDryRunDoesNotCount(t *testing.T) {
	env, a, now := newEpisodeEnv(t)
	a.SeerrUpgrades()
	a.Config.DryRun = true
	a.SeerrUpgrades()
	*now = now.Add(15 * 24 * time.Hour)
	a.Config.DryRun = false
	a.SeerrUpgrades()
	env.want(t, "after the dry run", []string{"9"}, nil, nil, "Looking")
	if env.searches != 1 {
		t.Errorf("%d searches after the dry run, want 1", env.searches)
	}
}

func TestSeerrEpisodeNothingToReplace(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(*episodeEnv)
		want  string
	}{
		"whole season":      {func(e *episodeEnv) { e.issues = []map[string]any{episodeIssue(5, 2, 0)} }, "only replace single episodes"},
		"whole show":        {func(e *episodeEnv) { e.issues = []map[string]any{episodeIssue(5, 0, 0)} }, "only replace single episodes"},
		"unknown episode":   {func(e *episodeEnv) { e.issues = []map[string]any{episodeIssue(5, 2, 9)} }, "doesn't know Dark Matter S02E09"},
		"no file":           {func(e *episodeEnv) { e.file = nil }, "has no file"},
		"archived file":     {func(e *episodeEnv) { e.file.Path = "/volume1/Video/Series/Dark Matter/S02E08.mkv" }, "in the archive"},
		"archived show":     {func(e *episodeEnv) { e.folder = "/volume1/Video/Series/Dark Matter" }, "in the archive"},
		"outside the roots": {func(e *episodeEnv) { e.file.Path = "/elsewhere/S02E08.mkv" }, "in the archive"},
		"show not in Sonarr": {func(e *episodeEnv) {
			e.issues[0]["media"] = map[string]any{"tmdbId": 77, "tvdbId": 0, "mediaType": "tv"}
		}, "isn't in Sonarr"},
	} {
		t.Run(name, func(t *testing.T) {
			env, a, now := newEpisodeEnv(t)
			c.setup(env)
			env.releases = []arrRelease{epRel("good", 60)}
			for range 3 {
				a.SeerrUpgrades()
				*now = now.Add(25 * time.Hour)
			}
			env.want(t, name, nil, nil, nil, c.want)
		})
	}
}

func TestSeerrEpisodeRetriesAfterErrors(t *testing.T) {
	for _, down := range []string{"GET /api/v3/series", "GET /api/v3/episode", "GET /api/v3/queue", "GET /api/v3/history", "POST /api/v3/history/failed", "POST /api/v1/issue/5/comment"} {
		t.Run(down, func(t *testing.T) {
			env, a, _ := newEpisodeEnv(t)
			env.down[down] = true
			a.SeerrUpgrades()
			if len(env.comments) != 0 {
				t.Errorf("comments %q", env.comments)
			}
			delete(env.down, down)
			a.SeerrUpgrades()
			env.want(t, "back", []string{"9"}, nil, nil, "Looking")
		})
	}
	env, a, now := newEpisodeEnv(t)
	env.releases = []arrRelease{epRel("good", 60)}
	a.SeerrUpgrades()
	env.down["GET /api/v3/release"] = true
	a.SeerrUpgrades()
	delete(env.down, "GET /api/v3/release")
	*now = now.Add(15 * time.Minute)
	a.SeerrUpgrades()
	env.want(t, "search failed", []string{"9"}, []string{"good"}, nil, "Looking", "Downloading")
	env.file = &SonarrEpisodeFile{ID: 102, Path: "new.mkv"}
	env.down["POST /api/v1/issue/5/resolved"] = true
	a.SeerrUpgrades()
	env.want(t, "not resolved", []string{"9"}, []string{"good"}, nil, "Looking", "Downloading")
	delete(env.down, "POST /api/v1/issue/5/resolved")
	a.SeerrUpgrades()
	env.want(t, "resolved", []string{"9"}, []string{"good"}, []string{"5"}, "Looking", "Downloading", "Done")
}

func TestSeerrEpisodeFailedGrab(t *testing.T) {
	const down, refused = http.StatusServiceUnavailable, http.StatusConflict
	all := []string{"one", "two", "three", "four", "five", "six", "seven"}
	for name, c := range map[string]struct {
		noGrab  map[string]int
		tried   []string // in the first search
		grabbed []string
		retry   bool // on the next run instead of a day later
	}{
		"outage":                 {map[string]int{"one": down}, all[:1], nil, true},
		"refused, then outage":   {map[string]int{"one": refused, "two": down}, all[:2], nil, true},
		"outage at the last try": {map[string]int{"one": refused, "two": refused, "three": refused, "four": refused, "five": down}, all[:5], nil, true},
		"refused, then grabbed":  {map[string]int{"one": refused}, all[:2], all[1:2], false},
		"all refused":            {map[string]int{"one": refused, "two": refused, "three": refused, "four": refused, "five": refused}, all[:5], nil, false},
		"no other copy to grab":  {nil, nil, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			env, a, now := newEpisodeEnv(t)
			a.SeerrUpgrades() // reports the episode
			rec := a.seerrUpgradeLog().items[5]
			last := now.Add(-25 * time.Hour)
			rec.LastSearch = last
			if env.noGrab = c.noGrab; c.noGrab != nil {
				for _, title := range all {
					env.releases = append(env.releases, epRel(title, 60))
				}
			}
			a.SeerrUpgrades()
			if !slices.Equal(env.tried, c.tried) || !slices.Equal(env.grabbed, c.grabbed) {
				t.Errorf("tried %v, grabbed %v, want %v, %v", env.tried, env.grabbed, c.tried, c.grabbed)
			}
			if rec.Stage != "searching" || rec.LastSearch.Equal(last) != c.retry {
				t.Errorf("record %+v, want a retry on the next run: %v", rec, c.retry)
			}

			env.tried, env.noGrab, env.releases = nil, nil, []arrRelease{epRel("one", 60)}
			*now = now.Add(15 * time.Minute)
			a.SeerrUpgrades()
			if len(env.tried) == 1 != c.retry {
				t.Errorf("next run: tried %v, want a grab: %v", env.tried, c.retry)
			}
			if c.grabbed == nil && !c.retry {
				*now = now.Add(24 * time.Hour)
				a.SeerrUpgrades()
				if !slices.Equal(env.tried, all[:1]) {
					t.Errorf("a day later: tried %v, want %v", env.tried, all[:1])
				}
			}
		})
	}
}

// A grab without an answer that worked: Sonarr's queue shows the download, so nothing else is grabbed.
func TestSeerrEpisodeGrabWithoutAnswerWorked(t *testing.T) {
	env, a, now := newEpisodeEnv(t)
	a.SeerrUpgrades() // reports the episode
	env.releases = []arrRelease{epRel("one", 60), epRel("two", 60)}
	env.noGrab = map[string]int{"one": http.StatusGatewayTimeout}
	a.SeerrUpgrades()
	env.noGrab, env.queue = nil, []map[string]any{{"id": 1, "episodeId": 8}}
	*now = now.Add(25 * time.Hour)
	a.SeerrUpgrades()
	if !slices.Equal(env.tried, []string{"one"}) {
		t.Errorf("tried %v, want only the first release", env.tried)
	}
}

// Sonarr records the only open grab as the download of a file imported by hand: that copy may still be downloading.
func TestSeerrEpisodeImportedByHand(t *testing.T) {
	env, a, _ := newEpisodeEnv(t)
	env.history = []arrEvent{
		{ID: 9, EventType: "grabbed", Date: "2026-10-16T12:00:00Z", DownloadID: "BETTER", SourceTitle: "better"},
		importedEvent(11, "2026-10-16T13:00:00Z", "BETTER", ""),
	}
	env.releases = []arrRelease{epRel("better", 60)}
	a.SeerrUpgrades()
	env.want(t, "reported", nil, nil, nil, "Looking")
	a.SeerrUpgrades() // the download is gone from the queue: its release may be grabbed again
	env.want(t, "searched", nil, []string{"better"}, nil, "Looking", "Downloading")
}

func TestSeerrEpisodeTwoIssues(t *testing.T) {
	env, a, _ := newEpisodeEnv(t)
	env.issues = append(env.issues, episodeIssue(6, 2, 8))
	env.releases = []arrRelease{epRel("good", 60), epRel("second", 60)}
	a.SeerrUpgrades()
	a.SeerrUpgrades()
	env.want(t, "both", []string{"9"}, []string{"good"}, nil, "5: Looking", "6: Looking", "5: Downloading")
	env.file = &SonarrEpisodeFile{ID: 102, Path: "/downloads/new.mkv"}
	a.SeerrUpgrades()
	env.want(t, "imported", []string{"9"}, []string{"good"}, []string{"5", "6"}, "5: L", "6: L", "5: Dow", "5: Done", "6: Done")
}

// After reopening, the file that is there now is the bad one; the releases tried before stay out.
func TestSeerrEpisodeReopened(t *testing.T) {
	env, a, now := newEpisodeEnv(t)
	env.releases = []arrRelease{epRel("Dark.Matter.S02E08.1080p-BAD", 60), epRel("good", 60), epRel("third", 60)}
	a.SeerrUpgrades()
	a.SeerrUpgrades()
	env.file = &SonarrEpisodeFile{ID: 102, Path: "/downloads/ravi/Dark Matter/S02E08 new.mkv", Size: 900, SceneName: "good"}
	env.history = append(env.history, arrEvent{ID: 20, EventType: "grabbed", Date: "2026-10-26T10:00:00Z", DownloadID: "GOOD", SourceTitle: "good"},
		importedEvent(21, "2026-10-26T11:00:00Z", "GOOD", "qBittorrent"))
	a.SeerrUpgrades()
	env.want(t, "resolved", []string{"9"}, []string{"good"}, []string{"5"}, "Looking", "Downloading", "Done")

	*now = now.Add(48 * time.Hour)
	env.issues = []map[string]any{episodeIssue(5, 2, 8)}
	a.SeerrUpgrades()
	a.SeerrUpgrades()
	env.want(t, "reopened", []string{"9", "20"}, []string{"good", "third"}, []string{"5"}, "Looking", "Downloading", "Done", "Looking", "third")

	env.issues = nil // closed by hand
	a.SeerrUpgrades()
	env.issues = []map[string]any{episodeIssue(5, 2, 8)}
	env.releases = append(env.releases, epRel("fourth", 60))
	a.SeerrUpgrades()
	a.SeerrUpgrades()
	env.want(t, "reopened again", []string{"9", "20"}, []string{"good", "third", "fourth"}, []string{"5"},
		"Looking", "Downloading", "Done", "Looking", "third", "Looking", "fourth")
}

func TestSeerrEpisodeLeftAlone(t *testing.T) {
	env, a, _ := newEpisodeEnv(t)
	env.issues[0]["issueType"] = 2 // audio
	a.SeerrUpgrades()
	env.issues[0]["issueType"] = 1
	a.Config.DryRun = true
	a.SeerrUpgrades()
	env.want(t, "audio issue, dry run", nil, nil, nil)
	a.Config.DryRun = false
	a.SeerrUpgrades()
	env.issues = nil // closed by hand
	a.SeerrUpgrades()
	env.want(t, "closed", []string{"9"}, nil, nil, "Looking")
	if st := a.seerrUpgradeLog().items[5].Stage; st != "closed" || env.searches != 0 {
		t.Errorf("stage %q, %d searches", st, env.searches)
	}
}

func TestFileGrab(t *testing.T) {
	grabbed := func(id int, date, download string) arrEvent {
		return arrEvent{ID: id, EventType: "grabbed", Date: date, DownloadID: download}
	}
	imported := importedEvent(3, "2", "A", "qBittorrent")
	byHand, guessed := importedEvent(4, "4", "", ""), importedEvent(4, "4", "B", "")
	for name, c := range map[string]struct {
		hist []arrEvent
		want int
	}{
		"a newer grab is still downloading":    {[]arrEvent{grabbed(1, "1", "A"), imported, grabbed(2, "3", "B")}, 1},
		"imported by hand":                     {[]arrEvent{grabbed(1, "1", "A"), imported, byHand}, 0},
		"by hand, Sonarr guesses the download": {[]arrEvent{grabbed(1, "1", "A"), imported, grabbed(2, "3", "B"), guessed}, 0},
		"no import on record":                  {[]arrEvent{grabbed(1, "1", "A"), grabbed(2, "3", "B")}, 2},
		"empty":                                {nil, 0},
	} {
		if grab, failed := fileGrab(c.hist); grab.ID != c.want || failed {
			t.Errorf("%s: grab %d (failed %v), want %d", name, grab.ID, failed, c.want)
		}
	}
}
