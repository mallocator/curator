package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseRelease(t *testing.T) {
	cases := []struct {
		name          string
		show          string
		season, epnum int
	}{
		{"futurama.s14e10.1080p.web.h264-cakes[EZTVx.to].mkv", "futurama", 14, 10},
		{"Star.Trek.Strange.New.Worlds.S04E08.1080p.WEB.h264-ETHEL[EZTVx.to].mkv", "startrekstrangenewworlds", 4, 8},
		{"The Great British Bake Off S17E01 Cake Week 1080p ALL4 WEB-DL AAC2 0 H 264-RAWR[EZTVx.to].mkv", "greatbritishbakeoff", 17, 1},
		{"Futurama.S14E01.mkv", "futurama", 14, 1},
		{"Lanterns - S01E02 - Trust Fall.mkv", "lanterns", 1, 2},
		{"Hells.Kitchen.US.S25E01.1080p.HEVC.x265-MeGusta.mkv", "hellskitchenus", 25, 1},
		{"Futurama - 1x01 - Space Pilot 3000.avi", "futurama", 1, 1},
		{"Family.Guy.S25E00.Happy.Hell-o-ween.1080p.WEB.H264-RVKD[EZTVx.to].mkv", "familyguy", 25, 0},
		{"One.Piece.S21E1085.1080p.WEB.mkv", "onepiece", 21, 1085},
		{"One.Piece.S21E1085E1086.1080p.WEB.mkv", "onepiece", 21, 1085},
		{"One Piece - 21x1085 - x.mkv", "onepiece", 21, 1085},
		{"MythBusters.S2009E05.1080p.WEB.mkv", "mythbusters", 2009, 5},
		{"MythBusters - 2009x05 - x.mkv", "mythbusters", 2009, 5},
		{"One.Piece.1920x1080.S21E1085.mkv", "onepiece1920x1080", 21, 1085},
		{"Show.Name.S01E05v2.1080p.mkv", "showname", 1, 5},
		{"show.name.s01e05V2.mkv", "showname", 1, 5},
		{"Show.Name.1x05v2.mkv", "showname", 1, 5},
	}
	for _, c := range cases {
		show, s, e, _, ok := parseRelease(c.name)
		if show = normalizeTitle(show); !ok || show != c.show || s != c.season || e != c.epnum {
			t.Errorf("parseRelease(%q) = %q %d %d %v, want %q %d %d", c.name, show, s, e, ok, c.show, c.season, c.epnum)
		}
	}
	for _, name := range []string{
		"Coyote vs Acme 2026 2160p iT WEB-DL.mkv",
		"Snatch 1920x1080.mkv",
		"Snatch.1920x800.x264.mkv",
		"Snatch 2048x858.mkv",
		"Snatch.720x480.mkv",
		"Snatch.2000x264.mkv", // a year and a codec
	} {
		if show, s, e, _, ok := parseRelease(name); ok {
			t.Errorf("movie %q was read as %q season %d episode %d", name, show, s, e)
		}
		if got := releaseShowName(name); got != name {
			t.Errorf("releaseShowName(%q) = %q, want it unchanged", name, got)
		}
	}
}

func TestLongNumbersFoundByName(t *testing.T) {
	names := []string{
		"One.Piece.S21E108.1080p.mkv", "One.Piece.S21E1085.1080p.mkv", "One Piece - 21x1085 - x.mkv",
		"One Piece S21E1085 1080p/S21E1085.mkv", "MythBusters.S2009E05.1080p.mkv", "MythBusters.S20E09.1080p.mkv",
		"MythBusters - 2009x05 - x.mkv", "MythBusters S2009/S2009E05.mkv",
	}
	for _, tc := range []struct {
		show            string
		season, episode int
		deleted         []int
	}{
		{"One Piece", 21, 1085, []int{1, 2, 3}},
		{"One Piece", 21, 108, []int{0}},
		{"MythBusters", 2009, 5, []int{4, 6, 7}},
		{"MythBusters", 20, 9, []int{5}},
	} {
		a, dl := nameRuleApp(t)
		a.Config.DeleteShows = []string{"One Piece", "MythBusters"}
		for _, name := range names {
			writeTestFile(t, filepath.Join(dl, name), "x")
		}
		watch(a, tc.show, tc.season, tc.episode, 25*time.Hour)
		a.ProcessDue()
		for i, name := range names {
			_, err := os.Stat(filepath.Join(dl, name))
			if deleted := os.IsNotExist(err); deleted != slices.Contains(tc.deleted, i) {
				t.Errorf("%s S%dE%d watched: %s deleted: %v", tc.show, tc.season, tc.episode, name, deleted)
			}
		}
	}
}

func TestLastEpisode(t *testing.T) {
	for name, want := range map[string]int{
		"Futurama.S14E01-E02.1080p.mkv":           2,
		"Futurama.S14E01E02.1080p.mkv":            2,
		"Futurama.S14E01-02.1080p.mkv":            2,
		"Futurama.S14E01-E03.1080p.mkv":           3,
		"Futurama.S14E01E02E03.1080p.mkv":         3,
		"Futurama.S14E01-02-03.1080p.mkv":         3,
		"Futurama S14E01 - E02.mkv":               2,
		"Futurama.S14E01-S14E02.mkv":              2,
		"Futurama - 14x01-02 - Title.mkv":         2,
		"Futurama - 14x01-14x02.mkv":              2,
		"Futurama.S02E01-S02E02-S02E03.mkv":       3,
		"[GRP] Futurama - S14E01-E02 [1080p].mkv": 2,
		"One.Piece.S21E1085-1086.mkv":             1086,
		"Futurama.S14E01.1080p.mkv":               1,
		"Futurama.S14E01-1080p.mkv":               1,
		"Futurama.S14E01-1080.mkv":                1,
		"Futurama.S14E01 02 Title.mkv":            1,
		"Futurama.S14E01 - 02 Title.mkv":          1,
		"Futurama.S14E01.2024.mkv":                1,
		"Futurama.S14E01-2024.mkv":                1,
		"Futurama.S14E01-02-2024.mkv":             2,
		"Futurama.S14E01-10bit.mkv":               1,
		"Futurama.S14E01-5.1.mkv":                 1,
		"Futurama.S14E05-E02.mkv":                 5,
		"Futurama.S14E01-S15E02.mkv":              1,
		"Futurama.S14E01-1920x1080.mkv":           1,
		"Futurama.S14E01v2.1080p.mkv":             1,
		"Futurama.S14E01-E02v2.1080p.mkv":         2,
		"Futurama.S14E01v2-E02v2.1080p.mkv":       2,
		"Futurama.S14E01E02v2.mkv":                2,
		"Futurama.S14E01-02v2.mkv":                2,
	} {
		if _, _, _, last, ok := parseRelease(name); !ok || last != want {
			t.Errorf("parseRelease(%q): last episode %d %v, want %d", name, last, ok, want)
		}
	}
}

// Watching any episode of a file with several takes the file, like for files known to Sonarr.
func TestDoubleEpisodeByName(t *testing.T) {
	for _, tc := range []struct {
		episodes string
		watched  int
		found    bool
	}{
		{"S14E01-E02", 1, true}, {"S14E01-E02", 2, true}, {"S14E01-E02", 3, false},
		{"S14E01E02", 1, true}, {"S14E01E02", 2, true}, {"S14E01E02", 3, false},
		{"S14E01-02", 1, true}, {"S14E01-02", 2, true}, {"S14E01-02", 3, false},
		{"S14E01-E03", 2, true}, {"S14E01-E03", 3, true}, {"S14E01-E03", 4, false},
		{"S14E01E03", 2, true}, {"S14E01E03", 4, false},
		{"S14E01-03", 2, true}, {"S14E01-03", 4, false},
		{"S14E02-E03", 1, false},
	} {
		for _, action := range []string{"archive", "delete"} {
			a, dl := nameRuleApp(t)
			a.Config.ArchiveShows, a.Config.DeleteShows = []string{"Futurama"}, nil
			if action == "delete" {
				a.Config.ArchiveShows, a.Config.DeleteShows = nil, []string{"Futurama"}
			}
			file := "Futurama." + tc.episodes + ".1080p.mkv"
			writeTestFile(t, filepath.Join(dl, file), "x")
			watch(a, "Futurama", 14, tc.watched, 25*time.Hour)
			a.ProcessDue()
			if gone := len(filesBelow(t, dl)) == 0; gone != tc.found {
				t.Errorf("%s, E%02d watched, %s: file gone: %v", file, tc.watched, action, gone)
			}
			_, err := os.Stat(filepath.Join(a.Config.ArchiveDir, "Futurama", file))
			if archived := err == nil; archived != (tc.found && action == "archive") {
				t.Errorf("%s, E%02d watched, %s: archived: %v", file, tc.watched, action, archived)
			}
		}
	}
}

func TestSampleOfYearSeason(t *testing.T) {
	dir := t.TempDir()
	episode, sample := filepath.Join(dir, "MythBusters.S2009E05.mkv"), filepath.Join(dir, "MythBusters.S2009E05.sample.mkv")
	writeTestFile(t, episode, "the whole episode")
	writeTestFile(t, sample, "s")
	episodes, samples := splitSamples(PendingItem{Series: "MythBusters", Season: 2009, Episode: 5}, []string{episode, sample})
	if !slices.Equal(episodes, []string{episode}) || !slices.Equal(samples, []string{sample}) {
		t.Errorf("episodes %v, samples %v", episodes, samples)
	}
}

func TestFindEpisodeFiles(t *testing.T) {
	root := t.TempDir()
	mk := func(p string) string {
		full := filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(full), 0755)
		os.WriteFile(full, []byte("x"), 0644)
		return full
	}
	want := mk("ravi/futurama.s14e10.1080p.web.h264-cakes[EZTVx.to].mkv")
	mk("ravi/futurama.s14e09.1080p.web.h264-cakes.mkv")          // other episode
	mk("ravi/futurama.s14e10.1080p.web.h264-cakes.nfo")          // not a video
	mk("ravi/@eaDir/futurama.s14e10.1080p.web.h264-cakes.mkv")   // Synology thumbnails
	mk("ravi/Futurama Revisited S14E10.mkv")                     // different show
	nested := mk("alice/Futurama S14 1080p/Futurama.S14E10.mkv") // inside a season pack folder
	got, unclear := findEpisodeFiles([]string{filepath.Join(root, "ravi"), filepath.Join(root, "alice")},
		PendingItem{Series: "Futurama", Season: 14, Episode: 10}, watchedShow{})
	if len(got) != 2 || got[0] != want || got[1] != nested || len(unclear) != 0 {
		t.Fatalf("found %v, unclear %v", got, unclear)
	}
}

func TestFindEpisodeFilesByFolder(t *testing.T) {
	for folder, match := range map[string]bool{
		"Dark S01":                true,
		"Dark Season 1":           true,
		"Dark - Season 01":        true,
		"Dark (2017)":             true,
		"Dark.2017.S01.1080p":     true,
		"Dark.S01E01-E10.1080p":   true,
		"Dark (2017) [1080p]":     true,
		"Dark (2017) {tvdb-1234}": true,
		"Dark":                    true,
		"Dark Seasons 1-3":        true,
		"Dark S01-S03 COMPLETE":   true,
		"Dark {imdb-tt5753856}":   true,
		"Dark.S01.2160p.NF.WEB-DL.DDP5.1.Atmos.HDR.H.265-NTb": true,
		"Dark.S01.1080p.WEB.h264-CAKES[EZTVx.to]":             true,
		"Dark S21E1085 1080p":                                 true,
		"Dark S21E1085-E1090":                                 true,
		"Dark S2009-S2011":                                    true,
		"Dark S2009E05-E06":                                   true,
		"Dark S01E02v2 1080p":                                 true,
		"Dark S01E01v2-E02v2":                                 true,
		"Dark Matter S01":                                     false,
		"Dark Matter (2024)":                                  false,
		"Dark.Matter.2024.S01":                                false,
		"Dark 2017 Matter S01":                                false,
		"Dark Web S01":                                        false,
		"Darks 01":                                            false,
		"Dark S01mething":                                     false,
		"Darkness":                                            false,
		"Dark S01 22":                                         false,
		"Dark S01 Matter":                                     false,
		"Dark S01E02v2 Matter":                                false,
		"Dark S01-Matter":                                     false,
		"Dark S01 1080p Matter":                               false,
		"Dark.S01.x265-GRP Matter":                            false,
		"Dark IMDb Originals S01":                             false,
		"Dark IMDb":                                           false,
		"Dark TVDB S01":                                       false,
		"Dark S01 (2024)":                                     false, // a year here is not compared with the show's, so the file stays
		"Dark S01-2017":                                       false,
		"Dark S01E01-2017":                                    false,
		"Dark Season 1-2017":                                  false,
		"Dark Season 2017":                                    false, // or a show called "Dark Season" from 2017
	} {
		dir := t.TempDir()
		file := filepath.Join(dir, folder, "S01E02.mkv")
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
		files, unclear := findEpisodeFiles([]string{dir}, PendingItem{Series: "Dark", Season: 1, Episode: 2}, watchedShow{})
		if (len(files) == 1) != match || len(unclear) != 0 {
			t.Errorf("folder %q: found %v, unclear %v, want match %v", folder, files, unclear, match)
		}
	}
}

func nameRuleApp(t *testing.T) (*App, string) {
	a := newTestApp(t)
	dl := t.TempDir()
	a.Config.SearchDirs = []string{dl}
	a.Config.ArchiveShows = []string{"Futurama"}
	a.Config.DeleteShows = []string{"Hell's Kitchen (US)"}
	return a, dl
}

func TestArchiveShowWithOtherSpelling(t *testing.T) {
	for show, file := range map[string]string{
		"Love & Death": "Love.and.Death.S01E01.1080p.mkv",
		"Pokémon":      "Pokemon.S01E01.1080p.mkv",
	} {
		a, dl := nameRuleApp(t)
		a.Config.ArchiveShows = []string{show}
		src := filepath.Join(dl, file)
		writeTestFile(t, src, "episode")
		watch(a, show, 1, 1, 25*time.Hour)
		a.ProcessDue()
		if data, err := os.ReadFile(filepath.Join(a.Config.ArchiveDir, show, file)); string(data) != "episode" {
			t.Errorf("%s: archive: %q %v", show, data, err)
		}
		if _, err := os.Stat(src); !os.IsNotExist(err) {
			t.Errorf("%s: the download should be gone: %v", show, err)
		}
	}
}

// Only show names are folded: accounts decide whose files may be deleted.
func TestAccountsWithAccentsStayApart(t *testing.T) {
	a := newTestApp(t)
	a.Config.Watchers = map[string]string{"rené": "1-rene"}
	if u := a.watcherUser("rene"); u != "" {
		t.Errorf("rene is taken for %s", u)
	}
}

func TestArchiveShowByName(t *testing.T) {
	a, dl := nameRuleApp(t)
	src := filepath.Join(dl, "futurama.s14e10.1080p.web.h264-cakes[EZTVx.to].mkv")
	os.WriteFile(src, []byte("episode"), 0644)
	watch(a, "Futurama", 14, 10, 25*time.Hour)
	a.ProcessDue()
	dst := filepath.Join(a.Config.ArchiveDir, "Futurama", "futurama.s14e10.1080p.web.h264-cakes[EZTVx.to].mkv")
	if data, err := os.ReadFile(dst); err != nil || string(data) != "episode" {
		t.Fatalf("archive: %q %v", data, err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("download copy should be removed after archiving")
	}
	if len(a.Queue.Items()) != 0 {
		t.Fatalf("queue %+v", a.Queue.Items())
	}
}

func TestDeleteShowByName(t *testing.T) {
	a, dl := nameRuleApp(t)
	src := filepath.Join(dl, "Hells.Kitchen.US.S25E01.1080p.HEVC.x265-MeGusta.mkv")
	keep := filepath.Join(dl, "Hells.Kitchen.US.S25E02.1080p.HEVC.x265-MeGusta.mkv")
	os.WriteFile(src, []byte("x"), 0644)
	os.WriteFile(keep, []byte("x"), 0644)
	watch(a, "Hell's Kitchen (US)", 25, 1, 25*time.Hour)
	a.ProcessDue()
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("watched episode should be deleted")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("other episode must stay")
	}
}

// A corrected release has its version attached to the episode number.
func TestVersionedEpisodeByName(t *testing.T) {
	a, dl := nameRuleApp(t)
	writeFiles(t, dl, map[string]string{
		"Hells.Kitchen.US.S25E01v2.1080p.mkv": "watched", "Hells.Kitchen.US.S25E02v2.1080p.mkv": "other",
		"futurama.s14e10V2.mkv": "episode", "futurama.s14e10V2.en.srt": "en", "futurama.14x11v2.mkv": "next",
	})
	watch(a, "Hell's Kitchen (US)", 25, 1, 25*time.Hour)
	watch(a, "Futurama", 14, 10, 25*time.Hour)
	watch(a, "Futurama", 14, 11, 25*time.Hour)
	a.ProcessDue()
	wantFiles(t, dl, map[string]string{"Hells.Kitchen.US.S25E02v2.1080p.mkv": "other"})
	wantFiles(t, filepath.Join(a.Config.ArchiveDir, "Futurama"), map[string]string{
		"futurama.s14e10V2.mkv": "episode", "futurama.s14e10V2.en.srt": "en", "futurama.14x11v2.mkv": "next",
	})
}

func TestUnlistedShowIsKept(t *testing.T) {
	a, dl := nameRuleApp(t)
	src := filepath.Join(dl, "MobLand.S02E03.1080p.mkv")
	os.WriteFile(src, []byte("x"), 0644)
	watch(a, "MobLand", 2, 3, 25*time.Hour)
	a.ProcessDue()
	if _, err := os.Stat(src); err != nil {
		t.Fatal("unlisted show must not be touched")
	}
	if len(a.Queue.Items()) != 0 {
		t.Fatalf("queue %+v", a.Queue.Items())
	}
}

func TestNameRulesDryRun(t *testing.T) {
	a, dl := nameRuleApp(t)
	a.Config.DryRun = true
	src := filepath.Join(dl, "futurama.s14e10.mkv")
	os.WriteFile(src, []byte("x"), 0644)
	del := filepath.Join(dl, "Hells.Kitchen.US.S25E01.mkv")
	os.WriteFile(del, []byte("x"), 0644)
	watch(a, "Futurama", 14, 10, 25*time.Hour)
	watch(a, "Hell's Kitchen (US)", 25, 1, 25*time.Hour)
	a.ProcessDue()
	for _, f := range []string{src, del} {
		if _, err := os.Stat(f); err != nil {
			t.Fatal("dry run must not move or delete")
		}
	}
	if _, err := os.Stat(filepath.Join(a.Config.ArchiveDir, "Futurama")); !os.IsNotExist(err) {
		t.Fatal("dry run must not archive")
	}
	wantHandledAfterDryRun(t, a, 2)
	for _, f := range []string{src, del} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("after the dry run: %s is still there", f)
		}
	}
}

// Two copies of an episode, one in the folder of a user whose grace period still runs: the item waits, and the dry run
// logs the other copy once, with the first check at which both are due.
func TestNameRulesDryRunLogsOnceWhileOwnerWaits(t *testing.T) {
	a, dl := nameRuleApp(t)
	a.Config.DryRun = true
	a.Config.UserFolders = map[string]string{"1-mallox": filepath.Join(dl, "ravi")}
	a.Config.Watchers = houseWatchers
	writeFiles(t, dl, map[string]string{"Hells.Kitchen.US.S25E01.mkv": "x"})
	writeFiles(t, filepath.Join(dl, "ravi"), map[string]string{"Hells.Kitchen.US.S25E01.mkv": "x"})
	watchBy(a, "Alice", "Hell's Kitchen (US)", 25, 1, 25*time.Hour)
	watchBy(a, "mallox", "Hell's Kitchen (US)", 25, 1, time.Hour)
	logs := captureLog(t)
	checkOften(a)
	later := a.now().Add(24 * time.Hour)
	a.Now = func() time.Time { return later }
	checkOften(a)
	if n := strings.Count(logs.String(), "[dry run]"); n != 2 {
		t.Errorf("want one line per copy, got %d:\n%s", n, logs)
	}
}

func TestSonarrShowTakesPrecedenceOverNameRules(t *testing.T) {
	a, fs := appWithSonarr(t)
	dl := t.TempDir()
	a.Config.SearchDirs = []string{dl}
	a.Config.ArchiveShows = []string{"The Simpsons"} // conflicting name rule must be ignored for Sonarr shows
	os.WriteFile(filepath.Join(dl, "The.Simpsons.S38E02.mkv"), []byte("x"), 0644)
	watch(a, "The Simpsons", 38, 2, 25*time.Hour)
	a.ProcessDue()
	if len(fs.deleted) != 1 {
		t.Fatalf("Sonarr rule not applied: deleted %v", fs.deleted)
	}
	if _, err := os.Stat(filepath.Join(dl, "The.Simpsons.S38E02.mkv")); err != nil {
		t.Fatal("file outside Sonarr must be untouched")
	}
}

func TestNameRuleAppliesWhenSonarrHasNoFile(t *testing.T) {
	a, fs := appWithSonarr(t)
	dl := t.TempDir()
	a.Config.SearchDirs = []string{dl}
	a.Config.ArchiveDir = t.TempDir()
	a.Config.ArchiveShows = []string{"The Simpsons"} // in Sonarr (delete tag), but this episode came from an RSS rule
	src := filepath.Join(dl, "The.Simpsons.S38E09.1080p.mkv")
	os.WriteFile(src, []byte("x"), 0644)
	watch(a, "The Simpsons", 38, 9, 25*time.Hour)
	a.ProcessDue()
	if len(fs.deleted) != 0 {
		t.Fatalf("nothing to delete in Sonarr, got %v", fs.deleted)
	}
	if _, err := os.Stat(filepath.Join(a.Config.ArchiveDir, "The Simpsons", "The.Simpsons.S38E09.1080p.mkv")); err != nil {
		t.Fatalf("name rule not applied: %v", err)
	}
	if len(a.Queue.Items()) != 0 {
		t.Fatal("item should leave the queue")
	}
}

func TestSonarrTagAppliesToFilesFoundByName(t *testing.T) {
	a, fs := appWithSonarr(t)
	dl := t.TempDir()
	a.Config.SearchDirs = []string{dl}
	a.Config.ArchiveDir = t.TempDir()
	a.Config.AnimeArchiveDir = t.TempDir()
	// downloaded by RSS rules before the shows moved to Sonarr: Sonarr has no file for these episodes
	for _, n := range []string{"The.Simpsons.S38E05.1080p.mkv", "Futurama S14E01 1080p.mkv", "Frieren.S02E03.1080p.mkv", "Greys.Anatomy.S23E01.mkv"} {
		os.WriteFile(filepath.Join(dl, n), []byte("x"), 0644)
	}
	watch(a, "The Simpsons", 38, 5, 25*time.Hour) // delete-after-watch
	watch(a, "Futurama", 14, 1, 25*time.Hour)     // archive
	watch(a, "Frieren", 2, 3, 25*time.Hour)       // archive, anime
	watch(a, "Grey's Anatomy", 23, 1, 25*time.Hour)
	a.ProcessDue()
	if _, err := os.Stat(filepath.Join(dl, "Greys.Anatomy.S23E01.mkv")); err != nil {
		t.Error("unmonitored show (tags from an import list): file must be kept")
	}
	if _, err := os.Stat(filepath.Join(dl, "The.Simpsons.S38E05.1080p.mkv")); !os.IsNotExist(err) {
		t.Error("tagged delete-after-watch: file should be deleted")
	}
	if _, err := os.Stat(filepath.Join(a.Config.ArchiveDir, "Futurama", "Futurama S14E01 1080p.mkv")); err != nil {
		t.Errorf("tagged archive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.Config.AnimeArchiveDir, "Frieren", "Frieren.S02E03.1080p.mkv")); err != nil {
		t.Errorf("anime goes to the anime archive: %v", err)
	}
	if len(fs.deleted) != 0 || len(a.Queue.Items()) != 0 {
		t.Errorf("sonarr deletes %v, queue %v", fs.deleted, a.Queue.Items())
	}
}

func TestReleaseShowName(t *testing.T) {
	for in, want := range map[string]string{
		"The Great British Bake Off S17E01 Cake Week":              "The Great British Bake Off",
		"Bad.Monkey.2024.S01E09.1080p.ATVP.WEB-DL":                 "Bad Monkey (2024)",
		"star.trek.strange.new.worlds.s04e05.1080p.web.h264-cakes": "star trek strange new worlds",
		"Lanterns - S01E02 - Trust Fall":                           "Lanterns",
		"1883 S01E01":                                              "1883",
		"Some Movie (2010)":                                        "Some Movie (2010)",
		"Show.Name.S01E05v2.1080p":                                 "Show Name",
		"Show.Name.1x05V2":                                         "Show Name",
		"Show.Name.S01E05[1080p]":                                  "Show Name",
		"Show.Name.S01E05(1080p)":                                  "Show Name",
		"Show Name (US) [S01E05] [1080p]":                          "Show Name (US)",
	} {
		if got := releaseShowName(in); got != want {
			t.Errorf("releaseShowName(%q) = %q, want %q", in, got, want)
		}
	}
	for _, tc := range []struct {
		release, want string
		year          int
		ok            bool
	}{
		{"badmonkey2024", "badmonkey", 2024, true},
		{"love and death 2023", "Love & Death", 2023, true},
		{"love death 2023", "Love & Death", 2023, true},
		{"badmonkey2024", "bad", 0, false},
		{"lucky", "lucky", 0, true},
		{"1883", "1883", 0, true},
		{"badmonkey2024s01", "badmonkey", 0, false},
		{"badmonkey", "", 0, false},
	} {
		if year, ok := releaseYear(tc.release, tc.want); year != tc.year || ok != tc.ok {
			t.Errorf("releaseYear(%q, %q) = %d %v", tc.release, tc.want, year, ok)
		}
	}
}

// A sample is not the episode: it never reaches the archive, and leaves the downloads with the episode, because the
// torrent sweep keeps a torrent while one of its videos is left.
func TestSamplesByName(t *testing.T) {
	const (
		episode = "the whole episode"
		futu    = "Futurama.S14E10.1080p.WEB.h264-GRP"
		kitchen = "Hells.Kitchen.US.S25E01.1080p-GRP"
	)
	for _, tc := range []struct {
		name     string
		show     string // default Futurama S14E10, listed in ARCHIVE_SHOWS
		files    map[string]string
		archived []string // base names
		left     []string // in the downloads
	}{
		{name: "episode's name plus -sample",
			files:    map[string]string{futu + "/" + futu + ".mkv": episode, futu + "/Sample/" + futu + "-sample.mkv": "s"},
			archived: []string{futu + ".mkv"}},
		{name: "same name as the episode",
			files:    map[string]string{futu + "/" + futu + ".mkv": episode, futu + "/Sample/" + futu + ".mkv": "s"},
			archived: []string{futu + ".mkv"}},
		{name: "next to the episode, another name",
			files:    map[string]string{"x/" + futu + ".mkv": episode, "x/futurama.s14e10.sample.mkv": "s"},
			archived: []string{futu + ".mkv"}},
		{name: "two copies of the episode",
			files:    map[string]string{"a/" + futu + ".mkv": episode, "b/Futurama.S14E10.720p.mkv": episode, "b/samples/" + futu + ".mkv": "s"},
			archived: []string{futu + ".mkv", "Futurama.S14E10.720p.mkv"}},
		{name: "only the sample folder's video",
			files: map[string]string{futu + "/Sample/" + futu + ".mkv": "s"},
			left:  []string{futu + "/Sample/" + futu + ".mkv"}},
		{name: "sample in the episode's title",
			files:    map[string]string{"Futurama.S14E10.The.Sample.1080p.mkv": episode},
			archived: []string{"Futurama.S14E10.The.Sample.1080p.mkv"}},
		{name: "sample in the episode's title, next to a smaller video",
			files:    map[string]string{"Futurama.S14E10.The.Sample.1080p.mkv": episode, "Futurama.S14E10.Trailer.mkv": "t"},
			archived: []string{"Futurama.S14E10.The.Sample.1080p.mkv", "Futurama.S14E10.Trailer.mkv"}},
		{name: "show called Sample", show: "Sample",
			files:    map[string]string{"Sample/Sample.S14E10.mkv": episode, "Sample/Sample.S14E10-sample.mkv": "s"},
			archived: []string{"Sample.S14E10.mkv"}},
		{name: "deleted with the episode", show: "Hell's Kitchen (US)",
			files: map[string]string{kitchen + "/" + kitchen + ".mkv": episode, kitchen + "/Sample/" + kitchen + "-sample.mkv": "s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, dl := nameRuleApp(t)
			a.Config.ArchiveDir = t.TempDir()
			a.Config.ArchiveShows = append(a.Config.ArchiveShows, "Sample")
			for name, content := range tc.files {
				path := filepath.Join(dl, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			show, season, number := tc.show, 14, 10
			if show == "" {
				show = "Futurama"
			} else if show != "Sample" {
				season, number = 25, 1
			}
			watch(a, show, season, number, 25*time.Hour)
			a.ProcessDue()
			var archived []string
			for _, f := range filesBelow(t, a.Config.ArchiveDir) {
				archived = append(archived, filepath.Base(f))
				if data, err := os.ReadFile(filepath.Join(a.Config.ArchiveDir, f)); err != nil || string(data) == "s" {
					t.Errorf("archive has the sample as %s (%v)", f, err)
				}
			}
			if !slices.Equal(archived, tc.archived) {
				t.Errorf("archive has %v, want %v", archived, tc.archived)
			}
			if left := filesBelow(t, dl); !slices.Equal(left, tc.left) {
				t.Errorf("downloads have %v, want %v", left, tc.left)
			}
			if items := a.Queue.Items(); len(items) != 0 {
				t.Errorf("queue %+v", items)
			}
		})
	}
}

// filesBelow returns the paths of the files below dir, relative to it and sorted.
func filesBelow(t *testing.T, dir string) (files []string) {
	t.Helper()
	err := fs.WalkDir(os.DirFS(dir), ".", func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// While the copy fails, the sample stays with its episode.
func TestSampleStaysWhileArchivingFails(t *testing.T) {
	a, dl := nameRuleApp(t)
	for name, content := range map[string]string{"Futurama.S14E10.mkv": "episode", "Futurama.S14E10-sample.mkv": "s"} {
		if err := os.WriteFile(filepath.Join(dl, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	taken := filepath.Join(a.Config.ArchiveDir, "Futurama", "Futurama.S14E10.mkv")
	if err := os.MkdirAll(filepath.Dir(taken), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(taken, []byte("another file"), 0o644); err != nil {
		t.Fatal(err)
	}
	watch(a, "Futurama", 14, 10, 25*time.Hour)
	a.ProcessDue()
	if left := filesBelow(t, dl); len(left) != 2 {
		t.Errorf("downloads have %v, want both files", left)
	}
	if items := a.Queue.Items(); len(items) != 1 || items[0].Attempts != 1 {
		t.Errorf("queue %+v, want one failed attempt", items)
	}
}
