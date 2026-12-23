package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSeriesEscapesLabels(t *testing.T) {
	got := series("m", "a", `x"y`, "b", `c\d`)
	if want := `m{a="x\"y",b="c\\d"}`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if series("m") != "m" {
		t.Fatal("no labels should render the bare name")
	}
}

func TestMetricsWrite(t *testing.T) {
	m := &metricSet{counters: map[string]float64{}, gauges: map[string]map[string]float64{}, help: map[string]string{}}
	m.Help("x_total", "help text")
	m.Inc("x_total", "action", "a")
	m.Inc("x_total", "action", "a")
	m.SetGroup("g", map[string]float64{series("y", "state", "old"): 3})
	m.SetGroup("g", map[string]float64{series("y", "state", "new"): 1}) // replaces the old label set
	var b strings.Builder
	m.Write(&b)
	out := b.String()
	for _, want := range []string{"# HELP x_total help text", "# TYPE x_total counter", `x_total{action="a"} 2`, "# TYPE y gauge", `y{state="new"} 1`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "old") {
		t.Errorf("stale gauge left over:\n%s", out)
	}
}

func TestCollectStreams(t *testing.T) {
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"MediaContainer":{"Metadata":[{},{"TranscodeSession":{"videoDecision":"transcode","transcodeHwRequested":true}},{"TranscodeSession":{"videoDecision":"copy"}}]}}`))
	}))
	defer plex.Close()
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"NowPlayingItem":{"Name":"a"},"PlayState":{"PlayMethod":"Transcode"},"TranscodingInfo":{"IsVideoDirect":false,"HardwareAccelerationType":"none"}},
			{"NowPlayingItem":{"Name":"b"},"PlayState":{"PlayMethod":"DirectPlay"}},{"PlayState":{}}]`))
	}))
	defer jf.Close()
	a := &App{Plex: NewPlex(plex.URL, "/"), Jellyfin: NewJellyfin(jf.URL, "k")}
	if err := a.collectPlexStreams(); err != nil {
		t.Fatal(err)
	}
	if err := a.collectJellyfinStreams(); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	metrics.Write(&b)
	out := b.String()
	for _, want := range []string{
		`curator_streams{server="plex",kind="direct"} 2`, `curator_streams{server="plex",kind="transcode_hw"} 1`,
		`curator_streams{server="jellyfin",kind="transcode_sw"} 1`, `curator_streams{server="jellyfin",kind="direct"} 1`,
		`curator_streams{server="jellyfin",kind="transcode_hw"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestCollectArr(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/queue":
			w.Write([]byte(`{"records":[{"trackedDownloadState":"downloading"},{"trackedDownloadState":"downloading"},{}]}`))
		case "/api/v3/wanted/missing":
			w.Write([]byte(`{"totalRecords":7}`))
		case "/api/v3/series":
			w.Write([]byte(`[{"statistics":{"sizeOnDisk":100,"episodeFileCount":2}},{"statistics":{"sizeOnDisk":50,"episodeFileCount":1}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if err := collectArr("sonarr", NewArr(srv.URL, "k")); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	metrics.Write(&b)
	out := b.String()
	for _, want := range []string{
		`curator_arr_queue_items{app="sonarr",state="downloading"} 2`, `curator_arr_queue_items{app="sonarr",state="unknown"} 1`,
		`curator_arr_missing{app="sonarr"} 7`, `curator_arr_library_bytes{app="sonarr"} 150`, `curator_arr_library_files{app="sonarr"} 3`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// fakeStats answers for every stats source under /<source>, with numbers that follow n.
type fakeStats struct {
	n    atomic.Int64
	down atomic.Value // name of the source that answers 500, "" for none
}

func (f *fakeStats) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	source, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if source == f.down.Load() {
		http.Error(w, "down", http.StatusInternalServerError)
		return
	}
	n := int(f.n.Load())
	list := func(item string) string { return "[" + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + "]" }
	switch path {
	case "api/v2/auth/login":
		w.WriteHeader(http.StatusNoContent)
	case "api/v2/torrents/info":
		fmt.Fprint(w, list(`{"state":"downloading"},{"state":"stalledUP"},{"state":"stalledUP"}`))
	case "api/v2/transfer/info":
		fmt.Fprintf(w, `{"dl_info_speed":%d,"up_info_speed":%d}`, n*5_000_000, n*300)
	case "api/v3/queue":
		fmt.Fprint(w, `{"records":[]}`)
	case "api/v3/wanted/missing":
		fmt.Fprintf(w, `{"totalRecords":%d}`, n)
	case "api/v3/series", "api/v3/movie":
		fmt.Fprint(w, `[]`)
	case "status/sessions":
		fmt.Fprintf(w, `{"MediaContainer":{"Metadata":%s}}`, list(`{}`))
	case "Sessions":
		fmt.Fprint(w, list(`{"NowPlayingItem":{"Name":"a"},"PlayState":{"PlayMethod":"DirectPlay"}}`))
	default:
		http.NotFound(w, r)
	}
}

// statsApp has every stats source on one fake server. The test starts without gauges and puts the package's back after
// it, so neither it nor another test sees what the other collected.
func statsApp(t *testing.T) (*App, *fakeStats) {
	t.Helper()
	metrics.mu.Lock()
	old := metrics.gauges
	metrics.gauges = map[string]map[string]float64{}
	metrics.mu.Unlock()
	t.Cleanup(func() {
		metrics.mu.Lock()
		defer metrics.mu.Unlock()
		metrics.gauges = old
	})
	f := &fakeStats{}
	f.n.Store(1)
	f.down.Store("")
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	a := newTestApp(t)
	a.Qbt = newTestQbt(t, srv.URL+"/qbittorrent", "admin", "secret")
	a.Sonarr, a.Radarr = NewSonarr(srv.URL+"/sonarr", "k"), NewArr(srv.URL+"/radarr", "k")
	a.Plex, a.Jellyfin = NewPlex(srv.URL+"/plex", "/"), NewJellyfin(srv.URL+"/jellyfin", "k")
	return a, f
}

// metricsPage reads /metrics into series -> value.
func metricsPage(t *testing.T, a *App) map[string]float64 {
	t.Helper()
	w := httptest.NewRecorder()
	a.handleMetrics(w, httptest.NewRequest("GET", "/metrics", nil))
	if got, want := w.Header().Get("Content-Type"), "text/plain; version=0.0.4"; w.Code != http.StatusOK || got != want {
		t.Errorf("status %d, content type %q, want 200 and %q", w.Code, got, want)
	}
	page := map[string]float64{}
	for line := range strings.Lines(w.Body.String()) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndex(line, " ")
		v, err := strconv.ParseFloat(line[i+1:], 64)
		if i < 1 || err != nil {
			t.Fatalf("not a sample: %q", line)
		}
		page[line[:i]] = v
	}
	return page
}

func wantSample(t *testing.T, page map[string]float64, series string, want float64) {
	t.Helper()
	if got, ok := page[series]; !ok || got != want {
		t.Errorf("%s = %v (on the page: %v), want %v", series, got, ok, want)
	}
}

func lastSuccess(source string) string {
	return series("curator_stats_last_success_timestamp_seconds", "source", source)
}

func TestCollectStatsPage(t *testing.T) {
	a, f := statsApp(t)
	for e := 1; e <= 2; e++ {
		a.Queue.Add(WatchEvent{Source: "plex", Type: "episode", Series: "Show", Season: 1, Episode: e}, a.now())
	}
	a.CollectStats()
	page := metricsPage(t, a)
	wantSample(t, page, `curator_pending_items`, 2)
	wantSample(t, page, `curator_qbittorrent_torrents{state="downloading"}`, 1)
	wantSample(t, page, `curator_qbittorrent_torrents{state="stalledUP"}`, 2)
	wantSample(t, page, `curator_qbittorrent_speed_bytes{direction="down"}`, 5_000_000)
	wantSample(t, page, `curator_qbittorrent_speed_bytes{direction="up"}`, 300)

	f.n.Store(0) // no torrents left: their states leave the page
	a.CollectStats()
	page = metricsPage(t, a)
	for _, state := range []string{"downloading", "stalledUP"} {
		if v, ok := page[series("curator_qbittorrent_torrents", "state", state)]; ok {
			t.Errorf("state %s still on the page with %v", state, v)
		}
	}
	wantSample(t, page, `curator_qbittorrent_speed_bytes{direction="down"}`, 0)
}

// One failing source keeps its numbers and its earlier last success; the others update.
func TestCollectStatsSourceFails(t *testing.T) {
	gauges := map[string]string{ // one series per source whose value is n
		"qbittorrent": `curator_qbittorrent_torrents{state="downloading"}`,
		"sonarr":      `curator_arr_missing{app="sonarr"}`,
		"radarr":      `curator_arr_missing{app="radarr"}`,
		"plex":        `curator_streams{server="plex",kind="direct"}`,
		"jellyfin":    `curator_streams{server="jellyfin",kind="direct"}`,
	}
	for down := range gauges {
		t.Run(down, func(t *testing.T) {
			a, f := statsApp(t)
			first := a.now()
			a.CollectStats()
			page := metricsPage(t, a)
			for source, gauge := range gauges {
				wantSample(t, page, gauge, 1)
				wantSample(t, page, lastSuccess(source), float64(first.Unix()))
			}

			second := first.Add(5 * time.Minute)
			a.Now = func() time.Time { return second }
			f.n.Store(2)
			f.down.Store(down)
			a.CollectStats()
			page = metricsPage(t, a)
			for source, gauge := range gauges {
				n, at := 2.0, second
				if source == down {
					n, at = 1, first
				}
				wantSample(t, page, gauge, n)
				wantSample(t, page, lastSuccess(source), float64(at.Unix()))
			}
		})
	}
}
