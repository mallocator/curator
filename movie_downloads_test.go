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
	"testing"
	"time"
)

// movieDownload is a torrent in Radarr's queue; its queue ID is 10 times the movie's.
func movieDownload(movieID int, left float64) queueItem {
	return queueItem{ID: movieID * 10, Title: fmt.Sprintf("Better.Copy.%d", movieID), DownloadID: fmt.Sprintf("ABC%d", movieID), MovieID: movieID, SizeLeft: left}
}

// fakeTorrents is a qBittorrent with these torrents; it answers 503 while they are nil.
func fakeTorrents(t *testing.T, torrents *[]Torrent) *Qbittorrent {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if *torrents == nil {
			http.Error(w, "boom", http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(*torrents)
	}))
	t.Cleanup(srv.Close)
	return newTestQbt(t, srv.URL, "", "")
}

// movieDownloadApp is movieApp with downloads for Runner (1, watched and due), Keeper (2, tagged for the archive) and
// Masterplan (4, neither). qBittorrent has them all, in the downloads.
func movieDownloadApp(t *testing.T) (a *App, f *fakeRadarrMovies, torrents *[]Torrent, now *time.Time) {
	t.Helper()
	a, f, dl := movieApp(t)
	start := a.now()
	now = &start
	a.Now = func() time.Time { return *now }
	a.Config.MovieArchiveDir = t.TempDir()
	a.Config.ArchiveWaitStateFile = filepath.Join(t.TempDir(), "archive-waits.json")
	torrents = &[]Torrent{}
	for _, id := range []int{1, 2, 4} {
		f.queue = append(f.queue, movieDownload(id, 500))
		*torrents = append(*torrents, Torrent{Hash: fmt.Sprintf("abc%d", id), SavePath: filepath.Join(dl, "torrents")})
	}
	a.Qbt = fakeTorrents(t, torrents)
	watchMovie(a, "mallox", "Runner", 2026, 1377237, 25*time.Hour)
	return a, f, torrents, now
}

func (f *fakeRadarrMovies) want(t *testing.T, when, movies, downloads string) {
	t.Helper()
	if got := f.deletedIDs(); got != movies {
		t.Errorf("%s: movies %q left Radarr, want %q", when, got, movies)
	}
	if got := strings.Join(f.removed, ","); got != downloads {
		t.Errorf("%s: removed downloads %q, want %q", when, got, downloads)
	}
}

func TestWatchedMovieGoesWithItsDownload(t *testing.T) {
	a, f, _, _ := movieDownloadApp(t)
	a.ProcessDue()
	f.want(t, "due", "1", "10")
	if len(a.Queue.Items()) != 0 {
		t.Errorf("still queued: %+v", a.Queue.Items())
	}
}

func TestMovieStaysWhileItsDownloadCannotBeRemoved(t *testing.T) {
	for name, tc := range map[string]struct {
		breaks   func(*fakeRadarrMovies, *[]Torrent)
		attempts int
	}{
		"Radarr doesn't answer the queue call": {func(f *fakeRadarrMovies, _ *[]Torrent) { f.queueStatus = 503 }, 0},
		"qBittorrent doesn't answer":           {func(_ *fakeRadarrMovies, ts *[]Torrent) { *ts = nil }, 0},
		"Radarr goes away before the removal":  {func(f *fakeRadarrMovies, _ *[]Torrent) { f.removeStatus = 503 }, 0},
		"Radarr can't remove it":               {func(f *fakeRadarrMovies, _ *[]Torrent) { f.removeStatus = 500 }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			a, f, torrents, _ := movieDownloadApp(t)
			working := *torrents
			tc.breaks(f, torrents)
			a.ProcessDue()
			f.want(t, "failing", "", "")
			if q := a.Queue.Items(); len(q) != 1 || q[0].Attempts != tc.attempts {
				t.Fatalf("queue %+v, want the movie with %d attempts", q, tc.attempts)
			}
			f.queueStatus, f.removeStatus, *torrents = 0, 0, working
			a.ProcessDue()
			f.want(t, "working again", "1", "10")
		})
	}
}

// curator removes only torrents it knows to be in DELETE_ROOTS; the movie goes as it did without a download.
func TestDownloadLeftAlone(t *testing.T) {
	for name, change := range map[string]func(*App, *fakeRadarrMovies, *[]Torrent){
		"outside DELETE_ROOTS": func(_ *App, _ *fakeRadarrMovies, ts *[]Torrent) { (*ts)[0].SavePath = "/elsewhere" },
		"not in qBittorrent":   func(_ *App, _ *fakeRadarrMovies, ts *[]Torrent) { *ts = (*ts)[1:] },
		"without qBittorrent":  func(a *App, _ *fakeRadarrMovies, _ *[]Torrent) { a.Qbt = nil },
		"only held back":       func(_ *App, f *fakeRadarrMovies, _ *[]Torrent) { f.queue[0].DownloadID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			a, f, torrents, _ := movieDownloadApp(t)
			change(a, f, torrents)
			a.ProcessDue()
			f.want(t, "due", "1", "")
		})
	}
}

// wantArchiveWaiting runs the archive step twice: nothing may change.
func wantArchiveWaiting(t *testing.T, a *App, f *fakeRadarrMovies) {
	t.Helper()
	a.ArchiveMovies()
	a.ArchiveMovies()
	wantArchive(t, a)
	f.want(t, "waiting", "", "")
}

func TestArchiveWaitsForDownload(t *testing.T) {
	a, f, _, _ := movieDownloadApp(t)
	wantArchiveWaiting(t, a, f)

	better := filepath.Join(filepath.Dir(f.movies[1]["movieFile"].(map[string]any)["path"].(string)), "Keeper better.mkv")
	writeTestFile(t, better, "better")
	f.movies[1]["movieFile"] = map[string]any{"path": better, "size": 6}
	f.queue = slices.Delete(f.queue, 1, 2)
	a.ArchiveMovies()
	wantArchive(t, a, "Keeper (2025).mkv=better")
	f.want(t, "imported", "2", "")
}

func TestArchiveGoesOnWhenDownloadIsGone(t *testing.T) {
	a, f, _, _ := movieDownloadApp(t)
	wantArchiveWaiting(t, a, f)
	f.queue = nil
	a.ArchiveMovies()
	wantArchive(t, a, "Keeper (2025).mkv=movie")
	f.want(t, "gone", "2", "")
}

func TestArchiveStopsWaitingWithoutProgress(t *testing.T) {
	a, f, torrents, now := movieDownloadApp(t)
	logs := captureLog(t)
	wantArchiveWaiting(t, a, f)
	*now = now.Add(2 * 24 * time.Hour)
	f.queue[1].SizeLeft = 0 // complete, but its import is stuck: the 3 days start again
	wantArchiveWaiting(t, a, f)
	*now = now.Add(2 * 24 * time.Hour)
	f.queue[1].DownloadID, (*torrents)[1].Hash = "NEW", "new" // another release: they start again too
	wantArchiveWaiting(t, a, f)
	a.archiveWaits = nil // a restart doesn't start them again
	*now = now.Add(3 * 24 * time.Hour)
	wantArchiveWaiting(t, a, f)

	*now = now.Add(time.Minute)
	f.queueStatus = 503 // Radarr is down: it stays
	wantArchiveWaiting(t, a, f)
	f.queueStatus = 0
	a.ArchiveMovies()
	wantArchive(t, a, "Keeper (2025).mkv=movie")
	if n := strings.Count(logs.String(), "no progress for 3 days"); n != 1 {
		t.Errorf("logged the end of the wait %d times, want once:\n%s", n, logs)
	}
	if data, err := os.ReadFile(a.Config.ArchiveWaitStateFile); err != nil || string(data) != "{}" {
		t.Errorf("state %s %v, want it empty again", data, err)
	}
}

// The stuck download goes before the movie does; while it can't be removed, the movie stays.
func TestArchiveRemovesStuckDownload(t *testing.T) {
	a, f, _, now := movieDownloadApp(t)
	wantArchiveWaiting(t, a, f)
	*now = now.Add(3*24*time.Hour + time.Minute)
	f.removeStatus = 500
	a.ArchiveMovies()
	f.want(t, "can't remove the download", "", "")
	f.removeStatus = 0
	a.ArchiveMovies()
	wantArchive(t, a, "Keeper (2025).mkv=movie")
	f.want(t, "after 3 days", "2", "20")
}

func TestDryRunWithMovieDownload(t *testing.T) {
	a, f, _, _ := movieDownloadApp(t)
	a.Config.DryRun = true
	wantArchiveWaiting(t, a, f)
	if _, err := os.Stat(a.Config.ArchiveWaitStateFile); !os.IsNotExist(err) {
		t.Errorf("the dry run wrote its state file: %v", err)
	}
	a.ProcessDue()
	f.want(t, "dry run", "", "")
	wantHandledAfterDryRun(t, a, 1)
	f.want(t, "after the dry run", "1", "10")
}
