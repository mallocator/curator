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

type fakeQueue struct {
	mu       sync.Mutex
	items    []map[string]any
	rejected []string
	removed  []string         // dropped without blocklist and re-search
	commands []map[string]any // POST /api/v3/command bodies
	imported []string         // download IDs the history has an import for
	noHist   bool             // the history request fails
	asked    int              // history requests
}

// drop takes a queue item's download off the queue with all its entries, as Sonarr stops tracking it, and reports
// whether the item was still there.
func (f *fakeQueue) drop(id string) bool {
	i := slices.IndexFunc(f.items, func(q map[string]any) bool { return fmt.Sprint(q["id"]) == id })
	if i < 0 {
		return false
	}
	download := f.items[i]["downloadId"]
	f.items = slices.DeleteFunc(slices.Clone(f.items), func(q map[string]any) bool { return q["downloadId"] == download })
	return true
}

func newFakeQueue(t *testing.T, items []map[string]any) (*fakeQueue, *httptest.Server) {
	f := &fakeQueue{items: items}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path == "/api/v3/history" {
			f.asked++
		}
		switch {
		case r.URL.Path == "/api/v3/queue" && r.Method == http.MethodGet:
			json.NewEncoder(w).Encode(map[string]any{"records": f.items})
		case r.URL.Path == "/api/v3/history" && r.Method == http.MethodGet && !f.noHist:
			q, events := r.URL.Query(), []arrEvent{}
			if q.Get("eventType") != "3" {
				t.Errorf("history query %s, want imports only", r.URL.RawQuery)
			}
			if id := q.Get("downloadId"); slices.Contains(f.imported, id) {
				events = append(events, arrEvent{ID: 1, EventType: "downloadFolderImported", DownloadID: id})
			}
			json.NewEncoder(w).Encode(map[string]any{"records": events})
		case strings.HasPrefix(r.URL.Path, "/api/v3/queue/") && r.Method == http.MethodDelete:
			q, id := r.URL.Query(), strings.TrimPrefix(r.URL.Path, "/api/v3/queue/")
			switch {
			case q.Get("removeFromClient") == "true" && q.Get("blocklist") == "true" && q.Get("skipRedownload") == "false":
				f.rejected = append(f.rejected, id)
			case q.Get("removeFromClient") == "true" && q.Get("blocklist") == "false" && q.Get("skipRedownload") == "true":
				f.removed = append(f.removed, id)
			default:
				t.Errorf("queue delete query %s", r.URL.RawQuery)
			}
			if !f.drop(id) {
				http.NotFound(w, r)
			}
		case r.URL.Path == "/api/v3/command" && r.Method == http.MethodPost:
			var c map[string]any
			json.NewDecoder(r.Body).Decode(&c)
			f.commands = append(f.commands, c)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(c)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func TestCheckDownloadsRejectsFakesAndStalled(t *testing.T) {
	now := time.Date(2026, 10, 6, 18, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) int64 { return now.Add(-d).Unix() }
	torrents := []Torrent{
		{Hash: "aaa", Name: "fake", State: "stoppedUP"},
		// no metadata: size unknown, so amount_left is 0 (as qBittorrent reports it)
		{Hash: "bbb", Name: "no metadata", State: "metaDL", AddedOn: ago(14 * time.Hour), LastActivity: ago(14 * time.Hour)},
		{Hash: "ccc", Name: "stalled lately", State: "stalledDL", AmountLeft: 1, AddedOn: ago(30 * time.Hour), LastActivity: ago(2 * time.Hour)},
		{Hash: "ddd", Name: "slow but moving", State: "downloading", AmountLeft: 1, Progress: 0.02, AddedOn: ago(20 * time.Hour), LastActivity: ago(5 * time.Minute)},
		{Hash: "eee", Name: "stalled long", State: "stalledDL", AmountLeft: 1, AddedOn: ago(40 * time.Hour), LastActivity: ago(13 * time.Hour)},
		{Hash: "fff", Name: "connected, no data", State: "downloading", AmountLeft: 1, AddedOn: ago(14 * time.Hour), LastActivity: ago(14 * time.Hour)},
		{Hash: "ggg", Name: "queued", State: "queuedDL", AmountLeft: 1, AddedOn: ago(40 * time.Hour)},
	}
	msg := func(m string) []map[string]any { return []map[string]any{{"messages": []string{m}}} }
	_, qsrv := newFakeQbt(t, torrents, nil)
	fs, ssrv := newFakeQueue(t, []map[string]any{
		{"id": 1, "title": "Ted Lasso S04E10", "downloadId": "AAA", "protocol": "torrent", "trackedDownloadState": "importPending",
			"statusMessages": msg("Caution: Found executable file with extension: '.exe'")},
		{"id": 2, "title": "Bad Monkey S01E04", "downloadId": "BBB", "protocol": "torrent", "trackedDownloadState": "downloading"},
		{"id": 3, "title": "Recent activity", "downloadId": "CCC", "protocol": "torrent", "trackedDownloadState": "downloading"},
		{"id": 4, "title": "Fine", "downloadId": "DDD", "protocol": "torrent", "trackedDownloadState": "downloading"},
		{"id": 5, "title": "Import pending, normal", "downloadId": "XXX", "protocol": "torrent", "trackedDownloadState": "importPending",
			"statusMessages": msg("Episode has a TBA title and recently aired")},
		{"id": 6, "title": "Bad Monkey S01E03", "downloadId": "FFF", "protocol": "torrent", "trackedDownloadState": "downloading"},
		{"id": 7, "title": "Waiting for a slot", "downloadId": "GGG", "protocol": "torrent", "trackedDownloadState": "downloading"},
	})
	fr, rsrv := newFakeQueue(t, []map[string]any{
		{"id": 9, "title": "Me Time", "downloadId": "EEE", "protocol": "torrent", "trackedDownloadState": "downloading"},
	})
	a := newTestApp(t)
	a.Now = func() time.Time { return now }
	a.Config.StallTimeout = 12 * time.Hour
	a.Config.SweepMaxRemove = 5
	a.Qbt = newTestQbt(t, qsrv.URL, "", "")
	a.Sonarr = NewSonarr(ssrv.URL, "k")
	a.Radarr = NewArr(rsrv.URL, "k")
	watchDownloads(a, 14*time.Hour)
	sonarrItems, radarrItems := fs.items, fr.items
	a.CheckDownloads()
	sort.Strings(fs.rejected)
	if strings.Join(fs.rejected, ",") != "1,2,6" || strings.Join(fr.rejected, ",") != "9" {
		t.Errorf("rejected sonarr %v radarr %v, want the fake and the long-stalled downloads only", fs.rejected, fr.rejected)
	}

	// dry run and the per-run limit
	fs.items, fr.items = sonarrItems, radarrItems
	fs.rejected, fr.rejected = nil, nil
	a.Config.DryRun = true
	a.CheckDownloads()
	a.Config.DryRun, a.Config.SweepMaxRemove = false, 1
	a.CheckDownloads()
	if len(fs.rejected)+len(fr.rejected) != 1 {
		t.Errorf("dry run or limit ignored: %v %v", fs.rejected, fr.rejected)
	}
}

// The Altruists S01E05, 2026-11-23: stopped in qBittorrent at 11.8 % with no seeds; nothing ever restarted it.
func TestCheckDownloadsRejectsStopped(t *testing.T) {
	now := time.Date(2026, 11, 23, 23, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) int64 { return now.Add(-d).Unix() }
	torrents := []Torrent{
		{Hash: "aaa", State: "stoppedDL", Progress: 0.118, AddedOn: ago(76 * time.Hour), LastActivity: ago(75 * time.Hour)},
		{Hash: "bbb", State: "pausedDL", Progress: 0.5, AddedOn: ago(30 * time.Hour), LastActivity: ago(25 * time.Hour)},
		{Hash: "ccc", State: "stoppedDL", Progress: 0.5, AddedOn: ago(30 * time.Hour), LastActivity: ago(20 * time.Hour)},
		{Hash: "ddd", State: "stoppedDL", Progress: 0.1, Tags: "other, keep", AddedOn: ago(76 * time.Hour), LastActivity: ago(75 * time.Hour)},
		{Hash: "eee", State: "stoppedUP", Progress: 1, AddedOn: ago(76 * time.Hour), LastActivity: ago(75 * time.Hour)},
		{Hash: "fff", State: "stalledDL", Progress: 0.1, Tags: "keep", AddedOn: ago(76 * time.Hour), LastActivity: ago(75 * time.Hour)},
	}
	_, qsrv := newFakeQbt(t, torrents, nil)
	var items []map[string]any
	for i, h := range []string{"AAA", "BBB", "CCC", "DDD", "EEE", "FFF"} {
		items = append(items, map[string]any{"id": i + 1, "title": h, "downloadId": h, "protocol": "torrent", "trackedDownloadState": "downloading"})
	}
	fs, ssrv := newFakeQueue(t, items)
	a := newTestApp(t)
	a.Now = func() time.Time { return now }
	a.Config.StallTimeout, a.Config.StoppedTimeout = 12*time.Hour, 24*time.Hour
	a.Config.SweepMaxRemove = 5
	a.Qbt = newTestQbt(t, qsrv.URL, "", "")
	a.Sonarr = NewSonarr(ssrv.URL, "k")
	watchDownloads(a, 30*time.Hour)
	queued := fs.items
	a.CheckDownloads()
	sort.Strings(fs.rejected)
	if strings.Join(fs.rejected, ",") != "1,2" {
		t.Errorf("rejected %v, want the downloads stopped for over 24 h without a keep tag", fs.rejected)
	}

	fs.items, fs.rejected = queued, nil
	a.Config.StoppedTimeout = 0
	a.CheckDownloads()
	if len(fs.rejected) != 0 {
		t.Errorf("STOPPED_TIMEOUT=0 still rejected %v", fs.rejected)
	}
}

// keep exempts a torrent from the stall rules only: a fake is still rejected.
func TestCheckDownloadsRejectsKeptFake(t *testing.T) {
	_, qsrv := newFakeQbt(t, []Torrent{{Hash: "aaa", State: "stoppedUP", Progress: 1, Tags: "keep"}}, nil)
	fs, ssrv := newFakeQueue(t, []map[string]any{
		{"id": 1, "title": "Ted Lasso S04E10", "downloadId": "AAA", "protocol": "torrent", "trackedDownloadState": "importPending",
			"statusMessages": []map[string]any{{"messages": []string{"Caution: Found executable file with extension: '.exe'"}}}},
	})
	a := newTestApp(t)
	a.Config.SweepMaxRemove = 5
	a.Qbt = newTestQbt(t, qsrv.URL, "", "")
	a.Sonarr = NewSonarr(ssrv.URL, "k")
	a.CheckDownloads()
	if strings.Join(fs.rejected, ",") != "1" {
		t.Errorf("rejected %v, want the keep-tagged fake", fs.rejected)
	}
}

// "Unable to determine if file is a sample" means the app couldn't read the running time: the file may be fine.
func TestCheckDownloadsSampleMessages(t *testing.T) {
	const undetermined = "Unable to determine if file is a sample"
	tests := []struct {
		messages []string
		reject   bool
	}{
		{[]string{undetermined}, false},
		{[]string{"Sample"}, true},
		{[]string{"Caution: Found executable file with extension: '.exe'"}, true},
		{[]string{"Found archive file, might need to be extracted"}, true},
		{[]string{"No files found are eligible for import in /downloads/x"}, true},
		{[]string{undetermined, "Sample"}, true},
		{[]string{"Sample", undetermined}, true},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.messages, "+"), func(t *testing.T) {
			items := []map[string]any{{"id": 1, "title": "Download", "downloadId": "AAA", "protocol": "torrent",
				"trackedDownloadState": "importPending", "statusMessages": []map[string]any{{"messages": tt.messages}}}}
			checkSampleCase(t, items, nil, tt.reject)
		})
	}
}

// The apps report one entry per file they didn't import, after a first entry without messages: a sample next to the
// real video says nothing about that video.
func TestCheckDownloadsSampleNextToVideo(t *testing.T) {
	const (
		undetermined = "Unable to determine if file is a sample"
		noSpace      = "Not enough free space"
		executable   = "Caution: Found executable file with extension: '.exe'"
		archive      = "Found archive file, might need to be extracted"
	)
	tests := []struct {
		name     string
		files    [][]string // the messages of each file
		imported bool       // the app imported another file of the download, which has no entry
		noHist   bool
		reject   bool
	}{
		{name: "no space, sample", files: [][]string{{noSpace}, {"Sample"}}},
		{name: "sample, no space", files: [][]string{{"Sample"}, {noSpace}}},
		{name: "undetermined, sample", files: [][]string{{undetermined}, {"Sample"}}},
		{name: "sample, undetermined", files: [][]string{{"Sample"}, {undetermined}}},
		{name: "only samples", files: [][]string{{"Sample"}, {noSpace, "Sample"}}, reject: true},
		{name: "executable", files: [][]string{{noSpace}, {"Sample"}, {executable}}, reject: true},
		{name: "archive", files: [][]string{{noSpace}, {archive}}, reject: true},
		{name: "season pack partly imported", files: [][]string{{"Sample"}}, imported: true},
		{name: "executable, partly imported", files: [][]string{{"Sample"}, {executable}}, imported: true, reject: true},
		{name: "history unavailable", files: [][]string{{"Sample"}}, noHist: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entries := []map[string]any{{"title": "One or more files expected in this release were not imported or missing", "messages": []string{}}}
			for _, m := range tt.files {
				entries = append(entries, map[string]any{"messages": m})
			}
			items := []map[string]any{{"id": 1, "title": "Download", "downloadId": "AAA", "protocol": "torrent",
				"trackedDownloadState": "importBlocked", "statusMessages": entries}}
			checkSampleCase(t, items, func(f *fakeQueue) {
				f.noHist = tt.noHist
				if tt.imported {
					f.imported = []string{"AAA"}
				}
			}, tt.reject)
		})
	}
}

// checkSampleCase sends one finished torrent's queue items through CheckDownloads, by Sonarr and by Radarr, and checks
// that each rejects the download (without removing it) exactly when reject is set. setup, if not nil, adjusts each
// app's fake queue first.
func checkSampleCase(t *testing.T, items []map[string]any, setup func(*fakeQueue), reject bool) {
	t.Helper()
	_, qsrv := newFakeQbt(t, []Torrent{{Hash: "aaa", State: "stoppedUP", Progress: 1, Size: 1 << 30}}, nil)
	fs, ssrv := newFakeQueue(t, items)
	fr, rsrv := newFakeQueue(t, items)
	a := newTestApp(t)
	a.Config.SweepMaxRemove = 5
	a.Qbt = newTestQbt(t, qsrv.URL, "", "")
	a.Sonarr = NewSonarr(ssrv.URL, "k")
	a.Radarr = NewArr(rsrv.URL, "k")
	if setup != nil {
		setup(fs)
		setup(fr)
	}
	a.CheckDownloads()
	want := ""
	if reject {
		want = "1"
	}
	for name, f := range map[string]*fakeQueue{"Sonarr": fs, "Radarr": fr} {
		if strings.Join(f.rejected, ",") != want || len(f.removed) != 0 {
			t.Errorf("%s: rejected %v removed %v, want rejected %q and none removed", name, f.rejected, f.removed, want)
		}
	}
}

// Always Sunny S18E10, 2026-10-12: Sonarr moved the file into the series folder, the database write failed ("database
// is locked"), and the queue said "No files found are eligible". Such downloads are rescanned, not blocklisted.
func TestCheckDownloadsHalfFailedImport(t *testing.T) {
	dl := filepath.Join(t.TempDir(), "sonarr")
	mk := func(rel string) {
		p := filepath.Join(dl, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mk("extras only/show.nfo")
	mk("extras only/Screens/1.jpg")
	mk("fake/show.exe")
	mk("still here.mkv")
	noFiles := []map[string]any{{"messages": []string{"No files found are eligible for import in /downloads/sonarr/x"}}}
	item := func(id int, hash, out string) map[string]any {
		return map[string]any{"id": id, "title": out, "downloadId": hash, "protocol": "torrent", "trackedDownloadState": "importBlocked",
			"outputPath": filepath.Join(dl, out), "seriesId": 4, "statusMessages": noFiles}
	}
	var torrents []Torrent
	for _, h := range []string{"a1", "a2", "a3", "a4"} {
		torrents = append(torrents, Torrent{Hash: h, State: "stoppedUP", Progress: 1, SavePath: dl, Size: 1 << 30})
	}
	// fakes whose .exe qBittorrent skipped: nothing at the output path, 0 bytes (2026-10-22/24)
	torrents = append(torrents, Torrent{Hash: "a5", State: "stoppedUP", Progress: 1, SavePath: dl, Size: 0})
	torrents = append(torrents, Torrent{Hash: "a6", State: "stoppedUP", Progress: 1, SavePath: dl, Size: 1 << 30})
	_, qsrv := newFakeQbt(t, torrents, nil)
	fs, ssrv := newFakeQueue(t, []map[string]any{
		item(1, "A1", "single file moved.mkv"),                        // gone
		item(2, "A2", "extras only"),                                  // folder without the video
		item(3, "A3", "fake"),                                         // an .exe: a real fake
		item(4, "A4", "still here.mkv"),                               // video still there: not imported for another reason
		item(5, "A5", "Dark Matter 2024 S02E09 1080p WEB H264-FLUX"),  // 0 bytes: every file skipped
		item(6, "A6", "Greys Anatomy S23E02 1080p WEB H264-EZTV.exe"), // the output path is an .exe
	})
	a := newTestApp(t)
	a.Config.SweepMaxRemove = 10
	a.Qbt = newTestQbt(t, qsrv.URL, "", "")
	a.Sonarr = NewSonarr(ssrv.URL, "k")
	a.CheckDownloads()
	sort.Strings(fs.removed)
	sort.Strings(fs.rejected)
	if strings.Join(fs.removed, ",") != "1,2" || strings.Join(fs.rejected, ",") != "3,4,5,6" {
		t.Errorf("removed %v rejected %v, want moved downloads removed and the rest rejected", fs.removed, fs.rejected)
	}
	if len(fs.commands) != 2 || fs.commands[0]["name"] != "RescanSeries" || fs.commands[0]["seriesId"] != float64(4) {
		t.Errorf("commands %v, want one RescanSeries per moved download", fs.commands)
	}
	if alreadyMoved(filepath.Join(t.TempDir(), "unmounted", "show.mkv")) {
		t.Error("a missing parent (unmounted share) must not count as moved")
	}
}

// actionCount reads curator_actions_total for one action and reason, so a test can compare before and after.
func actionCount(action, reason string) float64 {
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	return metrics.counters[series("curator_actions_total", "action", action, "reason", reason)]
}

// The safety gates: rejecting deletes the torrent's data, so a torrent qBittorrent doesn't know (its location can't
// be checked) and one outside DELETE_ROOTS are never rejected; a dry run changes nothing, also for moved downloads.
func TestCheckDownloadsGates(t *testing.T) {
	dl := filepath.Join(t.TempDir(), "sonarr")
	if err := os.MkdirAll(dl, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := []map[string]any{{"messages": []string{"Caution: Found executable file with extension: '.exe'"}}}
	noFiles := []map[string]any{{"messages": []string{"No files found are eligible for import in /downloads/sonarr/x"}}}
	_, qsrv := newFakeQbt(t, []Torrent{
		{Hash: "bbb", State: "stoppedUP", Progress: 1, SavePath: "/elsewhere", Size: 1 << 30},
		{Hash: "ccc", State: "stoppedUP", Progress: 1, SavePath: dl, Size: 1 << 30},
	}, nil)
	fs, ssrv := newFakeQueue(t, []map[string]any{
		{"id": 1, "title": "unknown to qBittorrent", "downloadId": "AAA", "protocol": "torrent", "trackedDownloadState": "importPending",
			"statusMessages": fake},
		{"id": 2, "title": "outside DELETE_ROOTS", "downloadId": "BBB", "protocol": "torrent", "trackedDownloadState": "importPending",
			"statusMessages": fake},
		{"id": 3, "title": "moved", "downloadId": "CCC", "protocol": "torrent", "trackedDownloadState": "importBlocked",
			"outputPath": filepath.Join(dl, "gone.mkv"), "seriesId": 4, "statusMessages": noFiles},
	})
	a := newTestApp(t)
	a.Config.SweepMaxRemove = 10
	a.Config.DeleteRoots = []string{dl}
	a.Config.DryRun = true
	a.Qbt = newTestQbt(t, qsrv.URL, "", "")
	a.Sonarr = NewSonarr(ssrv.URL, "k")
	a.CheckDownloads()
	if len(fs.rejected)+len(fs.removed)+len(fs.commands) != 0 {
		t.Errorf("dry run rejected %v removed %v sent %v", fs.rejected, fs.removed, fs.commands)
	}
	a.Config.DryRun = false
	a.CheckDownloads()
	if len(fs.rejected) != 0 || strings.Join(fs.removed, ",") != "3" {
		t.Errorf("rejected %v removed %v, want only the moved download removed", fs.rejected, fs.removed)
	}
}

// Sonarr lists a season pack once per episode: the download is acted on once, by the first entry that needs it.
func TestCheckDownloadsSeasonPack(t *testing.T) {
	dl := filepath.Join(t.TempDir(), "sonarr")
	if err := os.MkdirAll(dl, 0o755); err != nil {
		t.Fatal(err)
	}
	const (
		fake  = "Caution: Found executable file with extension: '.exe'"
		moved = "No files found are eligible for import"
		tba   = "Episode has a TBA title and recently aired"
		smpl  = "Sample"
	)
	// pack lists a download once per message, with IDs from first on.
	pack := func(first int, download string, messages ...string) []map[string]any {
		var items []map[string]any
		for i, m := range messages {
			items = append(items, map[string]any{"id": first + i, "title": "Show S01", "downloadId": download, "protocol": "torrent",
				"trackedDownloadState": "importBlocked", "outputPath": filepath.Join(dl, "gone"), "seriesId": 4,
				"statusMessages": []map[string]any{{"messages": []string{m}}}})
		}
		return items
	}
	tests := []struct {
		name              string
		items             []map[string]any
		dryRun            bool
		outside           bool // the torrent is outside DELETE_ROOTS
		rejected, removed string
		rescans           int
		imported          []string // download IDs with an import in the history
		noHist            bool     // the history request fails
		asked             int      // history requests
		logs              []string // one per line, "" for none
	}{
		{name: "fake", items: pack(1, "AAA", fake, fake, fake, fake), rejected: "1", logs: []string{"rejected Show S01"}},
		{name: "dry run", items: pack(1, "AAA", fake, fake, fake, fake), dryRun: true, logs: []string{"would reject Show S01"}},
		{name: "moved", items: pack(1, "AAA", moved, moved), removed: "1", rescans: 1, logs: []string{"was already moved"}},
		{name: "first entry needs nothing", items: pack(1, "AAA", tba, fake, fake), rejected: "2", logs: []string{"rejected Show S01"}},
		{name: "two packs", items: append(pack(1, "AAA", fake, fake), pack(5, "BBB", fake, fake)...), rejected: "1,5",
			logs: []string{"rejected Show S01", "rejected Show S01"}},
		{name: "outside DELETE_ROOTS", items: pack(1, "AAA", fake, fake), outside: true, logs: []string{"refusing to reject Show S01"}},
		// without a download ID there is no torrent to check, so they are left alone and don't hide the pack after them
		{name: "no download ID", items: append(pack(1, "", fake, fake), pack(5, "AAA", fake)...), rejected: "5",
			logs: []string{"rejected Show S01"}},
		{name: "samples", items: pack(1, "AAA", smpl, smpl, smpl), rejected: "1", asked: 1, logs: []string{"rejected Show S01"}},
		{name: "samples, history unavailable", items: pack(1, "AAA", smpl, smpl, smpl), noHist: true, asked: 1,
			logs: []string{"keeping Show S01, its import history can't be read"}},
		{name: "samples, partly imported", items: pack(1, "AAA", smpl, smpl, smpl), imported: []string{"AAA"}, asked: 1,
			logs: []string{""}},
		// a pack kept for its samples is still rejected for another entry's reason
		{name: "samples, partly imported, then fake", items: pack(1, "AAA", smpl, smpl, fake, smpl), imported: []string{"AAA"},
			rejected: "3", asked: 1, logs: []string{"rejected Show S01"}},
		{name: "samples, history unavailable, then fake", items: pack(1, "AAA", smpl, smpl, fake, smpl), noHist: true,
			rejected: "3", asked: 1, logs: []string{"keeping Show S01, its import history can't be read", "rejected Show S01"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, qsrv := newFakeQbt(t, []Torrent{
				{Hash: "aaa", State: "stoppedUP", Progress: 1, SavePath: dl, Size: 1 << 30},
				{Hash: "bbb", State: "stoppedUP", Progress: 1, SavePath: dl, Size: 1 << 30},
			}, nil)
			fs, ssrv := newFakeQueue(t, tt.items)
			fs.imported, fs.noHist = tt.imported, tt.noHist
			a := newTestApp(t)
			a.Config.SweepMaxRemove, a.Config.DryRun = 10, tt.dryRun
			a.Config.DeleteRoots = []string{dl}
			if tt.outside {
				a.Config.DeleteRoots = []string{t.TempDir()}
			}
			a.Qbt = newTestQbt(t, qsrv.URL, "", "")
			a.Sonarr = NewSonarr(ssrv.URL, "k")
			out := captureLog(t)
			a.CheckDownloads()
			if got := strings.Join(fs.rejected, ","); got != tt.rejected {
				t.Errorf("rejected %q, want %q", got, tt.rejected)
			}
			if got := strings.Join(fs.removed, ","); got != tt.removed || len(fs.commands) != tt.rescans {
				t.Errorf("removed %q with %d rescans, want %q with %d", got, len(fs.commands), tt.removed, tt.rescans)
			}
			if fs.asked != tt.asked {
				t.Errorf("asked the history %d times, want %d", fs.asked, tt.asked)
			}
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			if !slices.EqualFunc(lines, tt.logs, strings.Contains) {
				t.Errorf("logged %q, want lines with %q", lines, tt.logs)
			}
		})
	}
}

// The metric's reason label comes from the decision, not from the log text.
func TestCheckDownloadsMetricLabels(t *testing.T) {
	now := time.Date(2026, 11, 23, 23, 0, 0, 0, time.UTC)
	dl := filepath.Join(t.TempDir(), "sonarr")
	if err := os.MkdirAll(dl, 0o755); err != nil {
		t.Fatal(err)
	}
	_, qsrv := newFakeQbt(t, []Torrent{
		{Hash: "aaa", State: "stoppedUP", Progress: 1, SavePath: dl, Size: 1 << 30},
		{Hash: "bbb", State: "stalledDL", Progress: 0.1, AddedOn: now.Add(-40 * time.Hour).Unix(), LastActivity: now.Add(-13 * time.Hour).Unix()},
		{Hash: "ccc", State: "stoppedUP", Progress: 1, SavePath: dl, Size: 1 << 30},
	}, nil)
	_, ssrv := newFakeQueue(t, []map[string]any{
		{"id": 1, "title": "fake", "downloadId": "AAA", "protocol": "torrent", "trackedDownloadState": "importPending",
			"statusMessages": []map[string]any{{"messages": []string{"Caution: Found executable file with extension: '.exe'"}}}},
		{"id": 2, "title": "stalled", "downloadId": "BBB", "protocol": "torrent", "trackedDownloadState": "downloading"},
		{"id": 3, "title": "moved", "downloadId": "CCC", "protocol": "torrent", "trackedDownloadState": "importBlocked",
			"outputPath": filepath.Join(dl, "gone.mkv"), "seriesId": 4,
			"statusMessages": []map[string]any{{"messages": []string{"No files found are eligible for import"}}}},
	})
	a := newTestApp(t)
	a.Now = func() time.Time { return now }
	a.Config.StallTimeout = 12 * time.Hour
	a.Config.SweepMaxRemove = 10
	a.Qbt = newTestQbt(t, qsrv.URL, "", "")
	a.Sonarr = NewSonarr(ssrv.URL, "k")
	labels := [][2]string{{"download_rejected", "unusable"}, {"download_rejected", "stalled"}, {"download_rescanned", "moved"}}
	watchDownloads(a, 14*time.Hour)
	var before []float64
	for _, l := range labels {
		before = append(before, actionCount(l[0], l[1]))
	}
	a.CheckDownloads()
	for i, l := range labels {
		if got := actionCount(l[0], l[1]) - before[i]; got != 1 {
			t.Errorf("%s/%s counted %v times, want 1", l[0], l[1], got)
		}
	}
}

func TestPlexCollectionMovies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("accept %q", r.Header.Get("Accept"))
		}
		dir := func(key, typ, path string) map[string]any {
			return map[string]any{"key": key, "type": typ, "Location": []map[string]any{{"path": path}}}
		}
		movie := func(ids ...string) map[string]any {
			var g []map[string]any
			for _, id := range ids {
				g = append(g, map[string]any{"id": id})
			}
			return map[string]any{"guid": "plex://movie/5d776", "Guid": g} // Plex sends both keys
		}
		var mc any
		switch r.URL.Path {
		case "/library/sections":
			mc = map[string]any{"Directory": []any{dir("4", "movie", "/volume1/Video/Movies"), dir("15", "movie", "/volume1/Downloads/ravi"),
				dir("6", "show", "/volume1/Video/Series")}}
		case "/library/sections/4/all":
			mc = map[string]any{"Metadata": []any{movie("imdb://tt1013743", "tmdb://37834"), movie("tmdb://155"), movie()}}
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"MediaContainer": mc})
	}))
	defer srv.Close()
	ids, err := NewPlex(srv.URL, "/volume1/Video/").CollectionMovies()
	if err != nil || len(ids) != 2 || !ids[37834] || !ids[155] {
		t.Fatalf("ids %v err %v", ids, err)
	}
}
