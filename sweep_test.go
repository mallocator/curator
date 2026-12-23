package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
)

type fakeQbt struct {
	connection string // connection_status; empty: the request fails
	mu         sync.Mutex
	torrents   []Torrent
	files      map[string][]TorrentFile
	removed    []string
	logins     int
}

func newFakeQbt(t *testing.T, torrents []Torrent, files map[string][]TorrentFile) (*fakeQbt, *httptest.Server) {
	f := &fakeQbt{torrents: torrents, files: files, connection: "connected"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/auth/login":
			r.ParseForm()
			if r.Form.Get("username") != "admin" || r.Form.Get("password") != "secret" {
				t.Errorf("login form = %v", r.Form)
			}
			f.logins++
			w.WriteHeader(http.StatusNoContent) // qBittorrent 5
		case "/api/v2/torrents/info":
			json.NewEncoder(w).Encode(f.torrents)
		case "/api/v2/transfer/info":
			if f.connection == "" {
				http.Error(w, "no status", http.StatusInternalServerError)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"connection_status": f.connection})
		case "/api/v2/torrents/files":
			json.NewEncoder(w).Encode(f.files[r.URL.Query().Get("hash")])
		case "/api/v2/torrents/delete":
			r.ParseForm()
			if r.Form.Get("deleteFiles") != "true" {
				t.Errorf("deleteFiles = %q", r.Form.Get("deleteFiles"))
			}
			hash := r.Form.Get("hashes")
			f.removed = append(f.removed, hash)
			for _, tor := range f.torrents { // like qBittorrent, take what is left of the files along
				if tor.Hash == hash {
					for _, file := range f.files[hash] {
						os.Remove(filepath.Join(tor.SavePath, file.Name))
					}
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	for i := range torrents {
		if torrents[i].SavePath == "" {
			torrents[i].SavePath = "/downloads" // qBittorrent always reports one
		}
	}
	return f, srv
}

func sweepApp(t *testing.T, torrents []Torrent, files map[string][]TorrentFile, present ...string) (*App, *fakeQbt) {
	t.Helper()
	root := t.TempDir()
	for _, p := range present {
		full := filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(full), 0755)
		os.WriteFile(full, []byte("x"), 0644)
	}
	os.MkdirAll(filepath.Join(root, "ravi"), 0755)
	for i := range torrents {
		if torrents[i].SavePath == "" {
			torrents[i].SavePath = filepath.Join(root, "ravi")
		} else if !filepath.IsAbs(torrents[i].SavePath) {
			torrents[i].SavePath = filepath.Join(root, torrents[i].SavePath)
		}
	}
	fq, srv := newFakeQbt(t, torrents, files)
	a := newTestApp(t)
	a.Config.SweepRoot = root
	a.Config.SweepSkipCats = []string{"sonarr", "radarr"}
	a.Config.SweepMaxRemove = 5
	a.Qbt = newTestQbt(t, srv.URL, "admin", "secret")
	return a, fq
}

func TestSweepRemovesOnlyCompletedTorrentsWithMissingFiles(t *testing.T) {
	torrents := []Torrent{
		{Hash: "present", Name: "Present"},
		{Hash: "gone", Name: "Gone"},
		{Hash: "downloading", Name: "Downloading", AmountLeft: 100},
		{Hash: "sonarr", Name: "Sonarr", Category: "sonarr"},
		{Hash: "outside", Name: "Outside", SavePath: "/somewhere/else"},
		{Hash: "unselected", Name: "Unselected"},
	}
	files := map[string][]TorrentFile{
		"present":     {{Name: "present.mkv", Priority: 1}},
		"gone":        {{Name: "gone.mkv", Priority: 1}},
		"downloading": {{Name: "dl.mkv", Priority: 1}},
		"sonarr":      {{Name: "s.mkv", Priority: 1}},
		"outside":     {{Name: "o.mkv", Priority: 1}},
		"unselected":  {{Name: "skipped.nfo", Priority: 0}, {Name: "kept.mkv", Priority: 1}},
	}
	a, fq := sweepApp(t, torrents, files, "ravi/present.mkv", "ravi/kept.mkv")
	a.Sweep()
	if len(fq.removed) != 1 || fq.removed[0] != "gone" {
		t.Fatalf("removed %v, want [gone]", fq.removed)
	}
	if fq.logins != 1 {
		t.Errorf("logins %d", fq.logins)
	}
}

func TestSweepRemovesATorrentOnlyWithoutItsVideos(t *testing.T) {
	e1, e2, e3 := "Pack/Show.S01E01.mkv", "Pack/Show.S01E02.MKV", "Pack/Show.S01E03.mp4"
	nfo, srt := "Pack/Show.nfo", "Pack/Show.S01E01.srt"
	for _, tc := range []struct {
		name       string
		selected   []string
		unselected []string
		present    []string
		removed    bool
	}{
		{name: "one of three episodes gone", selected: []string{e1, e2, e3}, present: []string{e2, e3}},
		{name: "only the last episode left", selected: []string{e1, e2, e3, nfo}, present: []string{e3}},
		{name: "last episode gone, nfo and subtitle left", selected: []string{e1, e2, e3, nfo, srt}, present: []string{nfo, srt}, removed: true},
		{name: "only video gone", selected: []string{e1, nfo}, present: []string{nfo}, removed: true},
		{name: "only the nfo and subtitle gone", selected: []string{nfo, srt, e1}, present: []string{e1}},
		{name: "unselected video left", selected: []string{e1}, unselected: []string{e2}, present: []string{e2}, removed: true},
		{name: "no video, one file left", selected: []string{"a.flac", "b.flac"}, present: []string{"b.flac"}},
		{name: "no video, all files gone", selected: []string{"a.flac", "b.flac"}, removed: true},
		{name: "no selected video, all selected files gone", selected: []string{nfo}, unselected: []string{e1}, removed: true},
		{name: "nothing selected", unselected: []string{e1}},
		// "blocked" is a file, so looking below it fails with "not a directory" instead of "does not exist".
		{name: "a video can't be checked", selected: []string{e1, "blocked/Show.S01E02.mkv"}, present: []string{"blocked"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var files []TorrentFile
			for _, f := range tc.unselected {
				files = append(files, TorrentFile{Name: f})
			}
			for _, f := range tc.selected {
				files = append(files, TorrentFile{Name: f, Priority: 1})
			}
			present := []string{"ravi/other.txt"}
			for _, f := range tc.present {
				present = append(present, "ravi/"+f)
			}
			a, fq := sweepApp(t, []Torrent{{Hash: "pack", Name: "Pack"}}, map[string][]TorrentFile{"pack": files}, present...)
			a.Sweep()
			if removed := len(fq.removed) == 1; removed != tc.removed {
				t.Fatalf("removed %v, want removed = %v", fq.removed, tc.removed)
			}
			if tc.removed {
				return
			}
			for _, f := range present {
				if _, err := os.Stat(filepath.Join(a.Config.SweepRoot, f)); err != nil {
					t.Errorf("a kept torrent lost a file: %v", err)
				}
			}
		})
	}
}

func TestSweepLeavesTorrentsWhoseFilesMayBeElsewhere(t *testing.T) {
	for _, tc := range []struct {
		state   string
		left    int64
		removed bool
	}{
		{state: "moving"},
		{state: "moving", left: 100},
		{state: "error", left: 100},
		{state: "downloading", left: 100},
		{state: "error", removed: true},
		{state: "missingFiles", removed: true},
		{state: "missingFiles", left: 100, removed: true},
		{state: "stalledUP", removed: true},
	} {
		t.Run(fmt.Sprintf("%s, %d bytes left", tc.state, tc.left), func(t *testing.T) {
			// Only the unfinished name is on disk, so the file looks deleted.
			a, fq := sweepApp(t, []Torrent{{Hash: "m", Name: "M", State: tc.state, AmountLeft: tc.left}},
				map[string][]TorrentFile{"m": {{Name: "m.mkv", Priority: 1}}}, "ravi/m.mkv.!qB")
			a.Sweep()
			if removed := len(fq.removed) == 1; removed != tc.removed {
				t.Fatalf("removed %v, want removed = %v", fq.removed, tc.removed)
			}
		})
	}
}

func TestSweepRefusesMassRemoval(t *testing.T) {
	var torrents []Torrent
	files := map[string][]TorrentFile{}
	for _, h := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		torrents = append(torrents, Torrent{Hash: h, Name: h})
		files[h] = []TorrentFile{{Name: h + ".mkv", Priority: 1}}
	}
	a, fq := sweepApp(t, torrents, files, "ravi/other.txt")
	a.Sweep()
	if len(fq.removed) != 0 {
		t.Fatalf("removed %v; a sweep where everything looks deleted must be refused", fq.removed)
	}
}

func TestSweepAllowsLargeCleanupOfAMinority(t *testing.T) {
	var torrents []Torrent
	files := map[string][]TorrentFile{}
	var present []string
	for i := 0; i < 20; i++ {
		h := string(rune('a' + i))
		torrents = append(torrents, Torrent{Hash: h, Name: h})
		files[h] = []TorrentFile{{Name: h + ".mkv", Priority: 1}}
		if i >= 7 { // 7 of 20 deleted
			present = append(present, "ravi/"+h+".mkv")
		}
	}
	a, fq := sweepApp(t, torrents, files, present...)
	a.Sweep()
	sort.Strings(fq.removed)
	if len(fq.removed) != 7 {
		t.Fatalf("removed %v, want 7", fq.removed)
	}
}

func TestSweepSkipsEmptyRoot(t *testing.T) {
	fq, srv := newFakeQbt(t, []Torrent{{Hash: "x", SavePath: "/downloads/ravi"}}, nil)
	a := newTestApp(t)
	a.Config.SweepRoot = t.TempDir() // empty: share not mounted
	a.Qbt = newTestQbt(t, srv.URL, "", "")
	a.Sweep()
	if fq.logins != 0 || len(fq.removed) != 0 {
		t.Fatalf("logins %d removed %v", fq.logins, fq.removed)
	}
}

func TestSweepDryRun(t *testing.T) {
	a, fq := sweepApp(t, []Torrent{{Hash: "gone", Name: "Gone"}}, map[string][]TorrentFile{"gone": {{Name: "gone.mkv", Priority: 1}}}, "ravi/other.txt")
	a.Config.DryRun = true
	a.Sweep()
	if len(fq.removed) != 0 {
		t.Fatalf("removed %v", fq.removed)
	}
}

func TestLoginWithoutCredentialsIsSkipped(t *testing.T) {
	fq, srv := newFakeQbt(t, nil, nil)
	if err := newTestQbt(t, srv.URL, "", "").Login(); err != nil || fq.logins != 0 {
		t.Fatalf("err %v logins %d", err, fq.logins)
	}
}
