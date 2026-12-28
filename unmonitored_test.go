package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
