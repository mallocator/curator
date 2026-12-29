package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// download is a torrent in Sonarr's queue; it has one entry per episode.
func download(episodeID int, left float64) queueItem {
	return queueItem{ID: episodeID, Title: "Better.Copy", DownloadID: "ABC", EpisodeID: episodeID, SizeLeft: left}
}

// downloadingApp has a watched episode that is due while Sonarr downloads something for episodeID.
func downloadingApp(t *testing.T, series string, season, episode, episodeID int) (*App, *fakeSonarr, *time.Time) {
	t.Helper()
	a, fs := appWithSonarr(t)
	now := time.Now()
	a.Now = func() time.Time { return now }
	watch(a, series, season, episode, 25*time.Hour)
	fs.queue = []queueItem{download(episodeID, 500)}
	return a, fs, &now
}

// wantWaiting runs more checks than an item has attempts: nothing may change.
func wantWaiting(t *testing.T, a *App, fs *fakeSonarr) {
	t.Helper()
	checkOften(a)
	if len(fs.calls) != 0 {
		t.Errorf("asked Sonarr for %v, want nothing", fs.calls)
	}
	if entries, err := os.ReadDir(a.Config.ArchiveDir); err == nil && len(entries) != 0 {
		t.Errorf("copied to the archive: %v", entries)
	}
	if q := a.Queue.Items(); len(q) != 1 || q[0].Attempts != 0 {
		t.Fatalf("queue %+v, want the item without attempts", q)
	}
}

func wantHandled(t *testing.T, a *App, fs *fakeSonarr, deleted string) {
	t.Helper()
	a.ProcessDue()
	if fmt.Sprint(fs.deleted) != deleted || len(a.Queue.Items()) != 0 {
		t.Fatalf("deleted %v, want %s; queue %+v", fs.deleted, deleted, a.Queue.Items())
	}
}

// A better copy that Sonarr is still downloading would bring the watched episode back (CUR-181): it is deleted, or
// archived, after its import.
func TestWaitsForRunningDownload(t *testing.T) {
	for _, tc := range []struct {
		name, series                        string
		season, episode, downloading, oldID int
	}{
		{"delete", "The Simpsons", 38, 2, 101, 11},
		{"archive", "Futurama", 11, 10, 201, 21},
		{"delete, other half of the file", "Bluey", 1, 1, 702, 71},
		{"archive, other half of the file", "Hilda", 1, 2, 801, 81},
	} {
		t.Run(tc.name+", then imported", func(t *testing.T) {
			a, fs, _ := downloadingApp(t, tc.series, tc.season, tc.episode, tc.downloading)
			wantWaiting(t, a, fs)

			better := fs.files[tc.oldID]
			os.Remove(better.Path)
			better.ID, better.Size = 99, 6
			better.Path = strings.TrimSuffix(better.Path, ".mkv") + " better.mkv"
			if err := os.WriteFile(better.Path, []byte("better"), 0o644); err != nil {
				t.Fatal(err)
			}
			delete(fs.files, tc.oldID)
			fs.files[99] = better
			for _, eps := range fs.episodes {
				for i := range eps {
					if eps[i].EpisodeFileID == tc.oldID {
						eps[i].EpisodeFileID = 99
					}
				}
			}
			fs.queue = nil
			wantHandled(t, a, fs, "[99]")
			if strings.HasPrefix(tc.name, "archive") {
				copies, _ := filepath.Glob(filepath.Join(a.Config.ArchiveDir, tc.series, "*"))
				if len(copies) != 1 {
					t.Fatalf("archived %v, want only the better copy", copies)
				}
				if data, err := os.ReadFile(copies[0]); err != nil || string(data) != "better" {
					t.Fatalf("archived %q %v, want the better copy", data, err)
				}
			}
		})
		t.Run(tc.name+", then gone", func(t *testing.T) {
			a, fs, _ := downloadingApp(t, tc.series, tc.season, tc.episode, tc.downloading)
			wantWaiting(t, a, fs)
			fs.queue = nil
			wantHandled(t, a, fs, fmt.Sprintf("[%d]", tc.oldID))
		})
	}
}

func TestDownloadWithoutProgressStopsHolding(t *testing.T) {
	for _, tc := range []struct {
		name, series                          string
		season, episode, downloading, oldFile int
	}{
		{"delete", "The Simpsons", 38, 2, 101, 11},
		{"archive", "Futurama", 11, 10, 201, 21},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, fs, now := downloadingApp(t, tc.series, tc.season, tc.episode, tc.downloading)
			logs := captureLog(t)
			wantWaiting(t, a, fs)
			*now = now.Add(2 * 24 * time.Hour)
			fs.queue[0].SizeLeft = 0 // complete, but its import is stuck: the 3 days start again
			wantWaiting(t, a, fs)

			restarted, err := LoadQueue(a.Queue.path) // a restart doesn't start them again
			if err != nil {
				t.Fatal(err)
			}
			a.Queue = restarted
			*now = now.Add(3 * 24 * time.Hour)
			wantWaiting(t, a, fs)
			if n := strings.Count(logs.String(), "waiting for"); n != 1 {
				t.Errorf("logged the wait %d times, want once:\n%s", n, logs)
			}
			*now = now.Add(time.Minute)
			wantHandled(t, a, fs, fmt.Sprintf("[%d]", tc.oldFile))
			if n := strings.Count(logs.String(), "no progress for 3 days"); n != 1 {
				t.Errorf("logged the end of the wait %d times, want once:\n%s", n, logs)
			}
		})
	}
}

func TestQueueOutageKeepsEpisode(t *testing.T) {
	a, fs, _ := downloadingApp(t, "Futurama", 11, 10, 201)
	fs.queue, fs.queueStatus = nil, http.StatusServiceUnavailable
	wantWaiting(t, a, fs)
	fs.queueStatus = 0
	wantHandled(t, a, fs, "[21]")
}

// These don't bring the watched file back: a download for another episode, and a release Sonarr only holds back
// (no download ID), which it doesn't grab once the episode is unmonitored.
func TestOtherDownloadsDontHoldEpisode(t *testing.T) {
	a, fs, _ := downloadingApp(t, "Bluey", 1, 1, 703)
	delayed := download(701, 500)
	delayed.DownloadID = ""
	fs.queue = append(fs.queue, delayed)
	wantHandled(t, a, fs, "[71]")
}

// A download that starts while the episode is copied to the archive holds the delete.
func TestDownloadStartedDuringCopyHoldsDelete(t *testing.T) {
	a, fs, _ := downloadingApp(t, "Futurama", 11, 10, 201)
	fs.queue = nil
	fs.onQueue = func() { // after the first answer
		fs.queue = []queueItem{download(201, 500)}
	}
	a.ProcessDue()
	if len(fs.calls) != 0 || len(a.Queue.Items()) != 1 {
		t.Fatalf("asked Sonarr for %v, queue %+v", fs.calls, a.Queue.Items())
	}
}

func TestDryRunWithRunningDownload(t *testing.T) {
	a, fs, _ := downloadingApp(t, "The Simpsons", 38, 2, 101)
	a.Config.DryRun = true
	before, err := os.ReadFile(a.Queue.path)
	if err != nil {
		t.Fatal(err)
	}
	wantWaiting(t, a, fs)
	if after, err := os.ReadFile(a.Queue.path); err != nil || string(after) != string(before) {
		t.Fatalf("the dry run changed the queue file: %s %v", after, err)
	}
	fs.queue = nil
	wantHandledAfterDryRun(t, a, 1)
}

const namedFile = "The.Simpsons.S38E05.1080p.mkv"

// namedDownloading is namedEpisodes while Sonarr downloads something for episodeID.
func namedDownloading(t *testing.T, rule string, episodeID int, files ...string) (*App, *fakeSonarr, string) {
	t.Helper()
	a, fs, dl := namedEpisodes(t, rule, files...)
	fs.queue = []queueItem{download(episodeID, 500)}
	return a, fs, dl
}

// importEpisodes is Sonarr's import of its download as file 99, for the given Simpsons S38 episode ids.
func importEpisodes(t *testing.T, fs *fakeSonarr, path string, ids ...int) {
	t.Helper()
	writeTestFile(t, path, "imported")
	fs.files[99] = SonarrEpisodeFile{ID: 99, Path: path, Size: 8}
	eps := fs.episodes[1]
	for i := range eps {
		if slices.Contains(ids, eps[i].ID) {
			eps[i].HasFile, eps[i].EpisodeFileID = true, 99
		}
	}
	fs.queue = nil
}

func wantArchived(t *testing.T, a *App, rule string, want map[string]string) {
	t.Helper()
	if !strings.Contains(strings.ToLower(rule), "archive") {
		want = map[string]string{}
	}
	if err := os.MkdirAll(a.Config.ArchiveDir, 0o755); err != nil { // nothing archived: it may not be there
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range filesBelow(t, a.Config.ArchiveDir) {
		data, err := os.ReadFile(filepath.Join(a.Config.ArchiveDir, f))
		if err != nil {
			t.Fatal(err)
		}
		got[filepath.Base(f)] = string(data)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("archive %v, want %v", got, want)
	}
}

// Sonarr has no file for the episode but downloads one: the file found by name waits, then both go (CUR-184).
func TestFileFoundByNameWaitsForDownload(t *testing.T) {
	const double = "The.Simpsons.S38E05-E06.1080p.mkv"
	for _, rule := range namedRules {
		for _, tc := range []struct {
			name, file  string
			downloading int
			imported    []int             // nil: the download is gone without an import
			archived    map[string]string // with an archive rule
			unmonitored string
		}{
			{"imported", namedFile, 105, []int{105}, map[string]string{"S38E05.mkv": "imported"}, "[105]"},
			{"double imported", double, 106, []int{105, 106}, map[string]string{"S38E05.mkv": "imported"}, "[105 106]"},
			{"half imported", double, 105, []int{105}, map[string]string{"S38E05.mkv": "imported", double: "x"}, "[106 105]"},
			{"gone", namedFile, 105, nil, map[string]string{namedFile: "x"}, "[105]"},
		} {
			for _, below := range []bool{false, true} { // whether SEARCH_DIRS has Sonarr's folder too
				t.Run(fmt.Sprint(rule, ", ", tc.name, ", ", below), func(t *testing.T) {
					a, fs, dl := namedDownloading(t, rule, tc.downloading, tc.file)
					wantWaiting(t, a, fs)
					if left := filesBelow(t, dl); len(left) != 1 {
						t.Fatalf("files %v, want the one found by name", left)
					}
					restarted, err := LoadQueue(a.Queue.path)
					if err != nil {
						t.Fatal(err)
					}
					a.Queue = restarted
					fs.queue = nil
					tv := t.TempDir()
					if below {
						tv = dl
					}
					deleted := "[]"
					if tc.imported != nil {
						importEpisodes(t, fs, filepath.Join(tv, "The Simpsons", "S38E05.mkv"), tc.imported...)
						deleted = "[99]"
					}
					wantHandled(t, a, fs, deleted)
					if left := append(filesBelow(t, dl), filesBelow(t, tv)...); len(left) != 0 {
						t.Errorf("files left %v", left)
					}
					if got := fmt.Sprint(fs.unmonitor); got != tc.unmonitored {
						t.Errorf("unmonitored %s, want %s", got, tc.unmonitored)
					}
					wantArchived(t, a, rule, tc.archived)
				})
			}
		}
		t.Run(rule+", no progress", func(t *testing.T) {
			a, fs, dl := namedDownloading(t, rule, 105, namedFile)
			now := time.Now()
			a.Now = func() time.Time { return now }
			wantWaiting(t, a, fs)
			now = now.Add(downloadWaitMax + time.Minute)
			wantHandled(t, a, fs, "[]")
			if left := filesBelow(t, dl); len(left) != 0 {
				t.Errorf("files left %v", left)
			}
			wantArchived(t, a, rule, map[string]string{namedFile: "x"})
		})
		t.Run(rule+", no answer", func(t *testing.T) {
			a, fs, dl := namedDownloading(t, rule, 105, namedFile)
			fs.queueStatus = http.StatusServiceUnavailable
			wantWaiting(t, a, fs)
			if left := filesBelow(t, dl); len(left) != 1 {
				t.Errorf("files %v, want the one found by name", left)
			}
		})
		t.Run(rule+", download for another episode", func(t *testing.T) {
			a, fs, _ := namedDownloading(t, rule, 107, namedFile)
			wantHandled(t, a, fs, "[]")
		})
	}
}

// When Sonarr's file can't be deleted yet, the next check goes on with it and doesn't archive a second copy.
func TestImportedFileStaysUntilSonarrDeletesIt(t *testing.T) {
	for _, rule := range namedRules {
		t.Run(rule, func(t *testing.T) {
			a, fs, dl := namedDownloading(t, rule, 105, namedFile)
			wantWaiting(t, a, fs)
			importEpisodes(t, fs, filepath.Join(t.TempDir(), "S38E05.mkv"), 105)
			fs.deleteStatus = http.StatusServiceUnavailable
			checkOften(a)
			if q := a.Queue.Items(); len(q) != 1 || q[0].Attempts != 0 || len(filesBelow(t, dl)) != 0 {
				t.Fatalf("queue %+v, files %v; want the item without attempts, no file", q, filesBelow(t, dl))
			}
			fs.deleteStatus = 0
			wantHandled(t, a, fs, "[99]")
			wantArchived(t, a, rule, map[string]string{"S38E05.mkv": "imported"})
		})
	}
}

// A dry run changes nothing, neither while the file found by name would wait nor after an import it waited for.
func TestDryRunWithDownloadForFileFoundByName(t *testing.T) {
	for _, rule := range namedRules {
		t.Run(rule, func(t *testing.T) {
			a, fs, dl := namedDownloading(t, rule, 105, namedFile)
			unchanged := func(when string, files int) {
				t.Helper()
				a.Config.DryRun, a.dryRunLogged = true, nil
				before, err := os.ReadFile(a.Queue.path)
				if err != nil {
					t.Fatal(err)
				}
				wantWaiting(t, a, fs)
				if after, err := os.ReadFile(a.Queue.path); err != nil || string(after) != string(before) {
					t.Errorf("%s: the dry run changed the queue file: %s %v", when, after, err)
				}
				if left := filesBelow(t, dl); len(left) != files {
					t.Errorf("%s: files %v, want %d", when, left, files)
				}
				a.Config.DryRun = false
			}
			unchanged("downloading", 1)
			wantWaiting(t, a, fs)
			importEpisodes(t, fs, filepath.Join(dl, "tv", "S38E05.mkv"), 105)
			unchanged("imported", 2)
			wantHandled(t, a, fs, "[99]")
		})
	}
}

// A download that starts while the file found by name is copied to the archive holds its removal.
func TestDownloadStartedDuringCopyHoldsFileFoundByName(t *testing.T) {
	a, fs, dl := namedEpisodes(t, "archive tag", namedFile)
	fs.onQueue = func() { fs.queue = []queueItem{download(105, 500)} } // after the first answer
	a.ProcessDue()
	if len(fs.calls) != 0 || len(a.Queue.Items()) != 1 || len(filesBelow(t, dl)) != 1 {
		t.Fatalf("asked Sonarr for %v, queue %+v, files %v", fs.calls, a.Queue.Items(), filesBelow(t, dl))
	}
}
