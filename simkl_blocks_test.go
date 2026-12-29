package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	simklDropped = `{"movies":[{"status":"dropped","movie":{"title":"Dropped It","ids":{"tmdb":102}}}],
		"shows":[{"status":"dropped","show":{"title":"Bad Show","ids":{"tmdb":205}}}]}`
	simklOthers = `{"movies":[{"status":"completed","movie":{"title":"Seen It","ids":{"tmdb":101}}}]}`
)

// blocksApp is simklApp with an empty blocklist, a record file and the dropped movie 102 and show 205 on Simkl.
func blocksApp(t *testing.T) (*App, *fakeSimkl, *fakeServices) {
	t.Helper()
	a, fsimkl, fsvc, _ := simklApp(t, time.Now())
	a.Config.SimklBlocksFile = filepath.Join(t.TempDir(), "blocks.json")
	fsimkl.items = simklDropped
	fsvc.blocklist = map[string]bool{}
	return a, fsimkl, fsvc
}

func wantBlocked(t *testing.T, step string, fsvc *fakeServices, want ...string) {
	t.Helper()
	got := []string{}
	for k := range fsvc.blocklist {
		got = append(got, k)
	}
	sort.Strings(got)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s: Seerr blocks %v, want %v", step, got, want)
	}
}

func TestSimklUnblocksTitlesTakenOffTheLists(t *testing.T) {
	a, fsimkl, fsvc := blocksApp(t)
	fsvc.blocklist["movie:900"] = true // by hand, or before there was a record
	a.SimklSync()
	wantBlocked(t, "dropped", fsvc, "movie:102", "movie:900", "tv:205")

	a = restart(a)
	for name, items := range map[string]string{
		"no titles":            `{}`,
		"null":                 `null`,
		"no usable title":      `{"movies":[{"status":"dropped","movie":{"title":"Dropped It","ids":{}}}]}`,
		"broken off":           simklOthers[:len(simklOthers)-2],
		"on an unknown status": strings.Replace(simklDropped, "dropped", "new-status", 1),
	} {
		fsimkl.items = items
		a.SimklSync()
		wantBlocked(t, name, fsvc, "movie:102", "movie:900", "tv:205")
	}

	fsimkl.items = simklOthers
	if !a.SimklSync() {
		t.Error("SimklSync returned false")
	}
	wantBlocked(t, "on no list", fsvc, "movie:900")

	// Blocked by hand afterwards: not curator's any more.
	fsvc.blocklist["movie:102"] = true
	restart(a).SimklSync()
	wantBlocked(t, "blocked again by hand", fsvc, "movie:102", "movie:900")
}

// The owner unblocks a title curator blocked and later blocks it by hand: that block is the owner's.
func TestSimklForgetsBlocksRemovedInSeerr(t *testing.T) {
	a, fsimkl, fsvc := blocksApp(t)
	a.SimklSync()
	fsvc.blocklist = map[string]bool{}
	fsimkl.items = simklOthers
	a.SimklSync()
	fsvc.blocklist["movie:102"] = true
	a.SimklSync()
	wantBlocked(t, "blocked by hand", fsvc, "movie:102")
}

func TestSimklBlockAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		code int  // 0: no answer
		kept bool // the block, once the title is on no list
	}{
		"blocked by hand just before": {http.StatusPreconditionFailed, true},
		"refused":                     {http.StatusConflict, true},
		"blocked without an answer":   {0, false},
	} {
		t.Run(name, func(t *testing.T) {
			a, fsimkl, fsvc := blocksApp(t)
			services := a.Seerr.BaseURL
			a.Seerr = NewSeerr(failingProxy(t, services, tc.code, func(r *http.Request) bool {
				return r.Method == http.MethodPost
			}), "k", 1)
			a.SimklSync()
			fsvc.blocklist["movie:102"] = true // it's on the blocklist all the same
			a = restart(a)
			a.Seerr = NewSeerr(services, "k", 1)
			fsimkl.items = simklOthers
			a.SimklSync()
			if fsvc.blocklist["movie:102"] != tc.kept {
				t.Errorf("still blocked: %v, want %v", !tc.kept, tc.kept)
			}
		})
	}
}

func TestSimklRetriesFailedUnblock(t *testing.T) {
	for code, done := range map[int]bool{503: false, 500: false, 0: false, 403: true} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			a, fsimkl, fsvc := blocksApp(t)
			a.SimklSync()
			fsimkl.items = simklOthers
			services := a.Seerr.BaseURL
			a.Seerr = NewSeerr(failingProxy(t, services, code, func(r *http.Request) bool {
				return r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/102")
			}), "k", 1)
			if got := a.SimklSync(); got != done {
				t.Errorf("SimklSync returned %v, want %v", got, done)
			}
			wantBlocked(t, "failed", fsvc, "movie:102")
			a = restart(a)
			a.Seerr = NewSeerr(services, "k", 1)
			a.SimklSync()
			wantBlocked(t, "next sync", fsvc)
		})
	}
}

func TestSimklBlocksFileMissingOrDamaged(t *testing.T) {
	for name, content := range map[string]string{"missing": "", "damaged": `{"movie:102": "Dro`, "null": "null"} {
		t.Run(name, func(t *testing.T) {
			a, fsimkl, fsvc := blocksApp(t)
			a.SimklSync()
			if err := os.Remove(a.Config.SimklBlocksFile); err != nil {
				t.Fatal(err)
			}
			if content != "" {
				if err := os.WriteFile(a.Config.SimklBlocksFile, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			a = restart(a)
			fsimkl.items = simklOthers
			a.SimklSync()
			wantBlocked(t, "without the record", fsvc, "movie:102", "tv:205")

			// Blocks made from then on are recorded again.
			fsimkl.items = strings.ReplaceAll(simklDropped, "102", "112")
			a.SimklSync()
			fsimkl.items = simklOthers
			a.SimklSync()
			wantBlocked(t, "new block", fsvc, "movie:102", "tv:205")
		})
	}
}

func TestSimklBlocksDryRun(t *testing.T) {
	a, fsimkl, fsvc := blocksApp(t)
	a.Config.DryRun = true
	a.SimklSync()
	if _, err := os.Stat(a.Config.SimklBlocksFile); !os.IsNotExist(err) {
		t.Errorf("dry run made the file: %v", err)
	}
	a.Config.DryRun = false
	a.SimklSync()
	before, err := os.ReadFile(a.Config.SimklBlocksFile)
	if err != nil {
		t.Fatal(err)
	}
	a.Config.DryRun = true
	fsimkl.items = simklOthers
	delete(fsvc.blocklist, "tv:205")
	a.SimklSync()
	wantBlocked(t, "dry run", fsvc, "movie:102")
	if after, _ := os.ReadFile(a.Config.SimklBlocksFile); string(after) != string(before) {
		t.Errorf("dry run changed the file from %s to %s", before, after)
	}
}
