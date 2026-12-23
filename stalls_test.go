package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// watchDownloads has curator check the downloads every hour for d, without rejecting anything, up to the current test time.
func watchDownloads(a *App, d time.Duration) {
	end, dry := a.now(), a.Config.DryRun
	a.Config.DryRun = true
	for at := end.Add(-d); at.Before(end); at = at.Add(time.Hour) {
		a.Now = func() time.Time { return at }
		a.CheckDownloads()
	}
	a.Now, a.Config.DryRun = func() time.Time { return end }, dry
}

// stallRig is one unfinished torrent that never received data, in qBittorrent and in Sonarr's queue.
type stallRig struct {
	t     *testing.T
	a     *App
	qbt   *fakeQbt
	queue *fakeQueue
	now   time.Time
}

func newStallRig(t *testing.T, state string) *stallRig {
	t.Helper()
	r := &stallRig{t: t, now: time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)}
	added := r.now.Add(-20 * time.Hour).Unix()
	qbt, qsrv := newFakeQbt(t, []Torrent{{Hash: "aaa", State: state, Progress: 0.1, AddedOn: added, LastActivity: added}}, nil)
	queue, ssrv := newFakeQueue(t, []map[string]any{
		{"id": 1, "title": "Download", "downloadId": "AAA", "protocol": "torrent", "trackedDownloadState": "downloading"},
	})
	r.qbt, r.queue, r.a = qbt, queue, newTestApp(t)
	r.a.Now = func() time.Time { return r.now }
	r.a.Config.StallTimeout, r.a.Config.StoppedTimeout = 12*time.Hour, 24*time.Hour
	r.a.Config.SweepMaxRemove = 5
	r.a.Config.StallStateFile = filepath.Join(t.TempDir(), "stalls.json")
	r.a.Qbt = newTestQbt(t, qsrv.URL, "", "")
	r.a.Sonarr = NewSonarr(ssrv.URL, "k")
	return r
}

// restart starts curator anew with the same settings and files.
func (r *stallRig) restart() {
	old := r.a
	r.a = &App{Config: old.Config, Queue: old.Queue, Qbt: old.Qbt, Sonarr: old.Sonarr, Now: old.Now}
}

// run checks every hour for the given hours, the first time right now.
func (r *stallRig) run(hours int) {
	for range hours {
		r.a.CheckDownloads()
		r.now = r.now.Add(time.Hour)
	}
}

func (r *stallRig) state(s string) {
	r.qbt.mu.Lock()
	defer r.qbt.mu.Unlock()
	r.qbt.torrents[0].State = s
}

func (r *stallRig) connection(s string) {
	r.qbt.mu.Lock()
	defer r.qbt.mu.Unlock()
	r.qbt.connection = s
}

func (r *stallRig) want(rejected bool, when string) {
	r.t.Helper()
	if got := len(r.queue.rejected) > 0; got != rejected {
		r.t.Fatalf("%s: rejected %v, want %v", when, got, rejected)
	}
}

// Time in which a torrent couldn't download doesn't count as stalling: it gets the full timeout once it can.
func TestStallClockStartsWhenTorrentCanDownload(t *testing.T) {
	for _, state := range []string{"metaDL", "stalledDL", "downloading"} {
		tests := map[string]func(r *stallRig){
			"waited in the queue":  func(r *stallRig) { r.state("queuedDL"); r.run(20) },
			"resumed by hand":      func(r *stallRig) { r.state("stoppedDL"); r.run(20) },
			"curator just started": func(*stallRig) {},
			"qBittorrent unreachable": func(r *stallRig) {
				up := r.a.Qbt
				r.a.Qbt = newTestQbt(r.t, "http://127.0.0.1:1", "", "")
				r.run(20)
				r.a.Qbt = up
			},
			"qBittorrent disconnected": func(r *stallRig) { r.connection("disconnected"); r.run(20); r.connection("connected") },
		}
		for name, before := range tests {
			t.Run(name+"/"+state, func(t *testing.T) {
				r := newStallRig(t, state)
				before(r)
				r.state(state)
				r.run(13) // the first check, then 12 hours
				r.want(false, "after exactly the timeout")
				r.run(1)
				r.want(true, "after more than the timeout")
			})
		}
	}
}

// Waiting pauses the count, it doesn't clear it: a torrent that loses its slot now and then is still rejected.
func TestStallClockPausesWhileWaiting(t *testing.T) {
	r := newStallRig(t, "stalledDL")
	r.run(9) // 8 hours
	r.state("queuedDL")
	r.run(10)
	r.connection("disconnected")
	r.run(10)
	r.connection("firewalled") // no incoming connections, but downloads work
	r.state("stalledDL")
	r.run(5) // 4 more
	r.want(false, "after 12 hours of downloading")
	r.run(1)
	r.want(true, "after 13 hours of downloading")
}

// A restart keeps the count, but not the time curator was off: otherwise frequent restarts would keep dead downloads.
func TestStallClockSurvivesRestart(t *testing.T) {
	r := newStallRig(t, "stalledDL")
	r.run(9) // 8 hours
	r.restart()
	r.now = r.now.Add(48 * time.Hour)
	r.run(5) // 4 more
	r.want(false, "after 12 hours seen")
	r.run(1)
	r.want(true, "after 13 hours seen")
}

// New data starts the count again, and so does stopping: a stopped download has its own timeout.
func TestStallClockStartsAgain(t *testing.T) {
	r := newStallRig(t, "stalledDL")
	r.run(12) // 11 hours
	r.qbt.torrents[0].LastActivity = r.now.Unix()
	r.run(13)
	r.want(false, "12 hours after new data")
	r.state("stoppedDL")
	r.run(25)
	r.want(false, "stopped for 24 hours")
	r.run(1)
	r.want(true, "stopped for 25 hours")
}

// When the connection status can't be read, nothing is rejected as stalled, but a fake still is.
func TestUnknownConnectionStillRejectsFakes(t *testing.T) {
	r := newStallRig(t, "stalledDL")
	watchDownloads(r.a, 13*time.Hour)
	r.connection("")
	r.run(1)
	r.want(false, "stalled, connection unknown")
	r.queue.items[0]["trackedDownloadState"] = "importPending"
	r.queue.items[0]["statusMessages"] = []map[string]any{{"messages": []string{"Caution: Found executable file with extension: '.exe'"}}}
	r.run(1)
	if got := strings.Join(r.queue.rejected, ","); got != "1" {
		t.Errorf("rejected %q, want the fake", got)
	}
}
