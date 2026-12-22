package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const gaveUpSeries = `curator_actions_total{action="cleanup_gave_up"}`

func counterValue(series string) float64 {
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	return metrics.counters[series]
}

// checkOften runs more checks than an item has attempts.
func checkOften(a *App) {
	for range maxAttempts + 2 {
		a.ProcessDue()
	}
}

// wantStillQueued fails unless one item is queued with no attempt used and nothing was given up since before.
func wantStillQueued(t *testing.T, a *App, before float64) {
	t.Helper()
	items := a.Queue.Items()
	if len(items) != 1 || items[0].Attempts != 0 {
		t.Fatalf("an outage must keep the item and its attempts: %+v", items)
	}
	if got := counterValue(gaveUpSeries); got != before {
		t.Fatalf("give-ups %v, want %v", got, before)
	}
}

func TestSonarrOutageKeepsEpisode(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for _, tc := range []struct {
		name string
		fail func(a *App, fs *fakeSonarr)
	}{
		{"answers 500", func(_ *App, fs *fakeSonarr) { fs.fail = true }},
		{"connection refused", func(a *App, _ *fakeSonarr) { a.Sonarr.BaseURL = closed.URL }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, fs := appWithSonarr(t)
			url, before := a.Sonarr.BaseURL, counterValue(gaveUpSeries)
			tc.fail(a, fs)
			watch(a, "The Simpsons", 38, 2, 25*time.Hour)
			checkOften(a)
			wantStillQueued(t, a, before)

			fs.fail, a.Sonarr.BaseURL = false, url
			a.ProcessDue()
			if len(a.Queue.Items()) != 0 || len(fs.deleted) != 1 {
				t.Fatalf("after the outage: queue %+v, deleted %v", a.Queue.Items(), fs.deleted)
			}
		})
	}
}

func TestRadarrOutageKeepsMovie(t *testing.T) {
	a, f, _ := movieApp(t)
	url, before := a.Radarr.BaseURL, counterValue(gaveUpSeries)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	a.Radarr.BaseURL = closed.URL
	watchMovie(a, "mallox", "Runner", 2026, 1377237, 25*time.Hour)
	checkOften(a)
	wantStillQueued(t, a, before)

	a.Radarr.BaseURL = url
	a.ProcessDue()
	if f.deletedIDs() != "1" || len(a.Queue.Items()) != 0 {
		t.Fatalf("after the outage: deleted %q, queue %+v", f.deletedIDs(), a.Queue.Items())
	}
}

func TestJellyfinOutageKeepsMovie(t *testing.T) {
	a, f, _ := movieApp(t)
	down, before := true, counterValue(gaveUpSeries)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`[]`)) // no users, no sessions
	}))
	defer srv.Close()
	a.Jellyfin = NewJellyfin(srv.URL, "k")
	a.Config.JellyfinArchiveUsers = []string{"mallox"}
	watchMovie(a, "mallox", "Runner", 2026, 1377237, 25*time.Hour)
	checkOften(a)
	wantStillQueued(t, a, before)

	down = false
	a.ProcessDue()
	if f.deletedIDs() != "1" || len(a.Queue.Items()) != 0 {
		t.Fatalf("after the outage: deleted %q, queue %+v", f.deletedIDs(), a.Queue.Items())
	}
}

func TestArchiveImporterOutageKeepsEpisode(t *testing.T) {
	a, fs := appWithSonarr(t)
	before := counterValue(gaveUpSeries)
	t.Setenv("ARCHIVE_IMPORT_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	watch(a, "Futurama", 11, 10, 25*time.Hour)
	checkOften(a)
	wantStillQueued(t, a, before)
	if len(fs.deleted) != 0 {
		t.Fatalf("deleted %v without a copy", fs.deleted)
	}
}

// A copy the archive refuses is the item's own failure: it uses up the attempts and the give-up is counted.
func TestRefusedArchiveCopyGivesUp(t *testing.T) {
	a, fs := appWithSonarr(t)
	before := counterValue(gaveUpSeries)
	dst := filepath.Join(a.Config.ArchiveDir, "Futurama", "Futurama - S11E10.mkv")
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("another file"), 0o644); err != nil {
		t.Fatal(err)
	}
	watch(a, "Futurama", 11, 10, 25*time.Hour)
	for range maxAttempts - 1 {
		a.ProcessDue()
	}
	if items := a.Queue.Items(); len(items) != 1 || items[0].Attempts != maxAttempts-1 {
		t.Fatalf("before the last attempt: %+v", items)
	}
	a.ProcessDue()
	if len(a.Queue.Items()) != 0 || len(fs.deleted) != 0 {
		t.Fatalf("queue %+v, deleted %v", a.Queue.Items(), fs.deleted)
	}
	if got := counterValue(gaveUpSeries); got != before+1 {
		t.Fatalf("give-ups %v, want %v", got, before+1)
	}
}

func TestArrErrorsThatAreOutages(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		status       int
		body         string
		outage       bool
	}{
		{"lookup 500", "GET", 500, "", true},
		{"lookup 404", "GET", 404, "", false},
		{"lookup 401", "GET", 401, "", false},
		{"answer breaks off", "GET", 200, `{"id":`, true},
		{"answer isn't JSON", "GET", 200, "<html>", false},
		{"delete 500: can't remove this file", "DELETE", 500, "", false},
		{"delete 503", "DELETE", 503, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			var out map[string]any
			err := NewArr(srv.URL, "k").do(tc.method, "/x", nil, &out)
			if err == nil || errors.Is(err, errOutage) != tc.outage {
				t.Fatalf("error %v, want outage %v", err, tc.outage)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		defer srv.Close()
		defer close(release)
		arr := NewArr(srv.URL, "k")
		arr.Client.Timeout = 20 * time.Millisecond
		if err := arr.do("GET", "/x", nil, nil); !errors.Is(err, errOutage) {
			t.Fatalf("error %v, want an outage", err)
		}
	})
}
