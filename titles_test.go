package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// testShow is a show in the fake Sonarr with one episode, S01E01.
type testShow struct {
	title string
	year  int
	alt   string
	tag   int // 7 delete-after-watch, 8 archive
}

// appWithShows returns an app whose Sonarr has these shows; show i has episode id 1000+i and file id 100+i.
func appWithShows(t *testing.T, shows ...testShow) (*App, *fakeSonarr) {
	t.Helper()
	a, fs := appWithSonarr(t)
	dir := t.TempDir()
	fs.series, fs.episodes, fs.files = nil, map[int][]SonarrEpisode{}, map[int]SonarrEpisodeFile{}
	for i, s := range shows {
		path := filepath.Join(dir, s.title, s.title+" - S01E01.mkv")
		writeTestFile(t, path, s.title)
		sr := map[string]any{"id": i + 1, "title": s.title, "year": s.year, "path": filepath.Dir(path), "tags": []int{s.tag}, "monitored": true}
		if s.alt != "" {
			sr["alternateTitles"] = []map[string]any{{"title": s.alt}}
		}
		fs.series = append(fs.series, sr)
		fs.episodes[i+1] = []SonarrEpisode{{ID: 1000 + i, SeasonNumber: 1, EpisodeNumber: 1, HasFile: true, EpisodeFileID: 100 + i}}
		fs.files[100+i] = SonarrEpisodeFile{ID: 100 + i, Path: path, Size: int64(len(s.title))}
	}
	return a, fs
}

func TestShowsWithTheSameName(t *testing.T) {
	anime := testShow{title: "One Piece", year: 1999, tag: 7}
	live := testShow{title: "One Piece (2023)", year: 2023, tag: 7}
	for name, tc := range map[string]struct {
		shows   []testShow
		watched string
		want    string // title of the show whose file is deleted; "" keeps every file
	}{
		"name with year":                      {[]testShow{anime, live}, "One Piece (2023)", "One Piece (2023)"},
		"year only in Sonarr's year field":    {[]testShow{anime, live}, "One Piece (1999)", "One Piece"},
		"name without year fits both":         {[]testShow{anime, live}, "One Piece", ""},
		"year of neither":                     {[]testShow{anime, live}, "One Piece (2010)", ""},
		"years unknown to Sonarr":             {[]testShow{{title: "One Piece", tag: 7}, {title: "One Piece (2023)", tag: 7}}, "One Piece (2023)", "One Piece (2023)"},
		"the other year unknown to Sonarr":    {[]testShow{{title: "One Piece", tag: 7}, {title: "One Piece (2023)", tag: 7}}, "One Piece (1999)", ""},
		"same alternate title":                {[]testShow{{title: "Dark", alt: "Night", tag: 7}, {title: "Noir", alt: "Night", tag: 7}}, "Night", ""},
		"only the other one is in Sonarr":     {[]testShow{anime}, "One Piece (2023)", ""},
		"only show, name with year":           {[]testShow{{title: "Dark Matter", tag: 7}}, "Dark Matter (2024)", "Dark Matter"},
		"only show, its year in Sonarr":       {[]testShow{{title: "Dark Matter", year: 2024, tag: 7}}, "Dark Matter (2024)", "Dark Matter"},
		"only show, year in Sonarr's title":   {[]testShow{live}, "One Piece", "One Piece (2023)"},
		"other non-Latin alternate title":     {[]testShow{{title: "Dark", alt: "ダーク", tag: 7}}, "進撃の巨人", ""},
		"non-Latin names with the same digit": {[]testShow{{title: "ワンピース 2", tag: 7}}, "進撃の巨人 2", ""},
		"same non-Latin name":                 {[]testShow{{title: "Attack on Titan", alt: "進撃の巨人", tag: 7}, {title: "Dark", alt: "ダーク", tag: 7}}, "進撃の巨人", "Attack on Titan"},
		"& written as and":                    {[]testShow{{title: "Love & Death", tag: 7}}, "Love and Death", "Love & Death"},
		"accent left out":                     {[]testShow{{title: "Pokémon", tag: 7}}, "Pokemon", "Pokémon"},
		"names of symbols only":               {[]testShow{{title: "???", tag: 7}}, "!!!", ""},
	} {
		for _, reversed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, reversed=%v", name, reversed), func(t *testing.T) {
				shows := slices.Clone(tc.shows)
				if reversed {
					slices.Reverse(shows)
				}
				a, fs := appWithShows(t, shows...)
				watch(a, tc.watched, 1, 1, 25*time.Hour)
				a.ProcessDue()
				wantDeleted, wantUnmonitored := "[]", "[]"
				if i := slices.IndexFunc(shows, func(s testShow) bool { return s.title == tc.want }); i >= 0 {
					wantDeleted, wantUnmonitored = fmt.Sprintf("[%d]", 100+i), fmt.Sprintf("[%d]", 1000+i)
				}
				if fmt.Sprint(fs.deleted) != wantDeleted || fmt.Sprint(fs.unmonitor) != wantUnmonitored {
					t.Errorf("deleted %v, unmonitored %v, want %s and %s", fs.deleted, fs.unmonitor, wantDeleted, wantUnmonitored)
				}
				if n := len(a.Queue.Items()); n != 0 {
					t.Errorf("%d entries left in the queue", n)
				}
			})
		}
	}
}

func TestAmbiguousShowIsLogged(t *testing.T) {
	a, _ := appWithShows(t, testShow{title: "One Piece", year: 1999, tag: 7}, testShow{title: "One Piece (2023)", year: 2023, tag: 7})
	out := captureLog(t)
	watch(a, "One Piece", 1, 1, 25*time.Hour)
	a.ProcessDue()
	if s := out.String(); !strings.Contains(s, "One Piece S01E01: can't tell which show") || !strings.Contains(s, "One Piece (1999), One Piece (2023)") {
		t.Errorf("log %q", s)
	}
}

func TestAmbiguousListedNameIsLogged(t *testing.T) {
	a, _ := appWithShows(t, testShow{title: "One Piece", year: 1999}, testShow{title: "One Piece (2023)", year: 2023})
	a.Config.ArchiveShows = []string{"One Piece"}
	out := captureLog(t)
	watch(a, "One Piece (2023)", 1, 1, 25*time.Hour)
	a.ProcessDue()
	if s := out.String(); !strings.Contains(s, "ARCHIVE_SHOWS/DELETE_SHOWS (One Piece), not using it: Sonarr has another show with this name") {
		t.Errorf("log %q", s)
	}
}

// ARCHIVE_SHOWS=One Piece fits both shows, so it is ignored and the watched show's own Sonarr tag decides.
func TestAmbiguousArchiveEntryFallsBackToTag(t *testing.T) {
	for name, tc := range map[string]struct {
		tag     int
		deleted bool
	}{
		"tagged delete": {7, true},
		"no tag":        {0, false},
	} {
		t.Run(name, func(t *testing.T) {
			a, fs := appWithShows(t, testShow{title: "One Piece", year: 1999}, testShow{title: "One Piece (2023)", year: 2023, tag: tc.tag})
			fs.episodes[2] = nil // Sonarr has no file for the watched show
			dl := t.TempDir()
			a.Config.SearchDirs, a.Config.ArchiveShows = []string{dl}, []string{"One Piece"}
			plain, dated := filepath.Join(dl, "One.Piece.1999.S01E01.mkv"), filepath.Join(dl, "One.Piece.2023.S01E01.mkv")
			writeTestFile(t, plain, "x")
			writeTestFile(t, dated, "x")
			watch(a, "One Piece (2023)", 1, 1, 25*time.Hour)
			a.ProcessDue()
			if _, err := os.Stat(dated); os.IsNotExist(err) != tc.deleted {
				t.Errorf("the watched show's file: %v, want deleted=%v", err, tc.deleted)
			}
			if _, err := os.Stat(plain); err != nil {
				t.Errorf("the 1999 file went: %v", err)
			}
			if len(fs.deleted) != 0 {
				t.Errorf("deleted in Sonarr: %v", fs.deleted)
			}
			if _, err := os.Stat(a.Config.ArchiveDir); !os.IsNotExist(err) {
				t.Errorf("something was archived: %v", err)
			}
		})
	}
}

func TestArchiveKeepsSameNamedShowsApart(t *testing.T) {
	for _, reversed := range []bool{false, true} {
		shows := []testShow{{title: "One Piece", year: 1999, tag: 8}, {title: "One Piece (2023)", year: 2023, tag: 8}}
		if reversed {
			slices.Reverse(shows)
		}
		a, _ := appWithShows(t, shows...)
		writeTestFile(t, filepath.Join(a.Config.ArchiveDir, "One Piece", "One Piece - S01E02.mkv"), "anime")
		watch(a, "One Piece (2023)", 1, 1, 25*time.Hour)
		a.ProcessDue()
		if data, err := os.ReadFile(filepath.Join(a.Config.ArchiveDir, "One Piece (2023)", "One Piece (2023) - S01E01.mkv")); string(data) != "One Piece (2023)" {
			t.Errorf("reversed=%v: archive copy %q %v", reversed, data, err)
		}
	}
}

func TestArchiveShowDirSameName(t *testing.T) {
	for name, tc := range map[string]struct {
		folders []string
		folder  string // Sonarr's
		year    int
		shared  bool
		want    string
	}{
		"folder without year":             {[]string{"Dark Matter"}, "Dark Matter (2024)", 2024, false, "Dark Matter"},
		"folder with year":                {[]string{"Dark Matter (2024)"}, "Dark Matter", 2024, false, "Dark Matter (2024)"},
		"folder of another year":          {[]string{"Dark Matter (2015)"}, "Dark Matter", 2024, false, "Dark Matter"},
		"the one with the year":           {[]string{"One Piece", "One Piece (2023)"}, "One Piece", 2023, false, "One Piece (2023)"},
		"the one without":                 {[]string{"One Piece", "One Piece (2023)"}, "One Piece", 1999, true, "One Piece"},
		"may be the other show's":         {[]string{"One Piece"}, "One Piece (2023)", 2023, true, "One Piece (2023)"},
		"two folders fit, year not known": {[]string{"One Piece (1999)", "One Piece (2023)"}, "One Piece", 0, false, "One Piece"},
		"folder with and for &":           {[]string{"Love and Death"}, "Love & Death", 2023, false, "Love and Death"},
		"other non-Latin name":            {[]string{"ワンピース"}, "進撃の巨人", 0, false, "進撃の巨人"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for _, f := range tc.folders {
				if err := os.Mkdir(filepath.Join(root, f), 0755); err != nil {
					t.Fatal(err)
				}
			}
			a := newTestApp(t)
			dir, err := a.archiveShowDir(root, &SonarrSeries{Path: "/tv/" + tc.folder, Year: tc.year}, tc.shared)
			if got := filepath.Base(dir); err != nil || got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestQueueKeepsSameNamedShowsApart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.json")
	// written by an earlier version
	saved := `[{"series":"One Piece (2023)","season":1,"episode":1,"source":"plex","watched_at":"2026-10-04T08:00:00Z"},
	 {"series":"進撃の巨人","season":1,"episode":1,"source":"plex","watched_at":"2026-10-04T09:00:00Z"}]`
	writeTestFile(t, path, saved)
	q, err := LoadQueue(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)
	for series, added := range map[string]bool{"One Piece (2023)": false, "進撃の巨人": false, "One Piece": true, "ワンピース": true, "!!!": true, "???": true} {
		if got := q.Add(WatchEvent{Series: series, Season: 1, Episode: 1, Source: "plex"}, at); got != added {
			t.Errorf("Add(%s) = %v, want %v", series, got, added)
		}
	}
	for _, it := range q.Items() {
		q.Remove(it)
	}
	if n := len(q.Items()); n != 0 {
		t.Errorf("%d entries can't be removed", n)
	}
}

func TestFileSearchKeepsSameNamedShowsApart(t *testing.T) {
	const plain, dated = "One.Piece.S01E01.1080p.mkv", "One.Piece.2023.S01E01.1080p.mkv"
	for name, tc := range map[string]struct {
		sonarr  []testShow
		listed  []string // DELETE_SHOWS
		files   []string
		watched string
		deleted []string
	}{
		"year in the file name":             {nil, []string{"One Piece (2023)"}, []string{plain, dated}, "One Piece (2023)", []string{dated}},
		"file of another year":              {nil, []string{"One Piece"}, []string{dated}, "One Piece (1999)", nil},
		"name without year, two shows":      {nil, []string{"One Piece"}, []string{plain, dated}, "One Piece", nil},
		"file without year, only one show":  {nil, []string{"One Piece"}, []string{plain}, "One Piece (2023)", []string{plain}},
		"both listed, name without year":    {nil, []string{"One Piece", "One Piece (2023)"}, []string{dated}, "One Piece", nil},
		"both listed, name with year":       {nil, []string{"One Piece", "One Piece (2023)"}, []string{plain, dated}, "One Piece (2023)", []string{dated}},
		"listed with another year":          {nil, []string{"One Piece (1999)"}, []string{plain}, "One Piece (2023)", nil},
		"file may be of Sonarr's show":      {[]testShow{{title: "One Piece", year: 1999, tag: 7}}, []string{"One Piece (2023)"}, []string{plain}, "One Piece (2023)", nil},
		"listed next to Sonarr's show":      {[]testShow{{title: "One Piece", year: 1999, tag: 7}}, []string{"One Piece (2023)"}, []string{plain, dated}, "One Piece (2023)", []string{dated}},
		"Sonarr can't tell, one is listed":  {[]testShow{{title: "One Piece", year: 1999, tag: 7}, {title: "One Piece (2023)", year: 2023, tag: 7}}, []string{"One Piece (2023)"}, []string{dated}, "One Piece", nil},
		"listed without year, two shows":    {[]testShow{{title: "One Piece", year: 1999}, {title: "One Piece (2023)", year: 2023}}, []string{"One Piece"}, []string{plain, dated}, "One Piece (2023)", nil},
		"listed with year, two shows":       {[]testShow{{title: "One Piece", year: 1999}, {title: "One Piece (2023)", year: 2023}}, []string{"One Piece (2023)"}, []string{plain, dated}, "One Piece (2023)", []string{dated}},
		"listed without year, other show":   {[]testShow{{title: "One Piece", year: 1999}}, []string{"One Piece"}, []string{plain, dated}, "One Piece (2023)", nil},
		"listed without year, only show":    {[]testShow{{title: "One Piece (2023)", year: 2023}}, []string{"One Piece"}, []string{dated}, "One Piece (2023)", []string{dated}},
		"non-Latin file name":               {nil, []string{"進撃の巨人"}, []string{"進撃の巨人.S01E01.mkv", "ワンピース.S01E01.mkv", "S01E01.mkv"}, "進撃の巨人", []string{"進撃の巨人.S01E01.mkv"}},
		"& written as and":                  {nil, []string{"Love & Death"}, []string{"Love.and.Death.S01E01.1080p.mkv", "Love.and.Death.2023.S01E01.mkv"}, "Love & Death (2023)", []string{"Love.and.Death.2023.S01E01.mkv"}},
		"& left out":                        {nil, []string{"Love & Death"}, []string{"Love.Death.S01E01.mkv"}, "Love & Death", []string{"Love.Death.S01E01.mkv"}},
		"& left out by the server":          {nil, []string{"Love & Death"}, []string{"Love.Death.S01E01.mkv"}, "Love Death", []string{"Love.Death.S01E01.mkv"}},
		"& in the file name only":           {nil, []string{"Love and Death"}, []string{"Love & Death S01E01.mkv"}, "Love and Death", []string{"Love & Death S01E01.mkv"}},
		"& in the folder name":              {nil, []string{"Love and Death"}, []string{"Love & Death S01/S01E01.mkv"}, "Love & Death", []string{"Love & Death S01/S01E01.mkv"}},
		"and is part of the name":           {nil, []string{"Love and Death"}, []string{"Love.Death.S01E01.mkv"}, "Love and Death", nil},
		"longer name with &":                {nil, []string{"Love & Death"}, []string{"Love.and.Death.and.Robots.S01E01.mkv", "Love.Android.Death.S01E01.mkv"}, "Love & Death", nil},
		"accent left out":                   {nil, []string{"Pokémon"}, []string{"Pokemon.S01E01.1080p.mkv", "Pokemon.Origins.S01E01.mkv"}, "Pokémon", []string{"Pokemon.S01E01.1080p.mkv"}},
		"accent as a combining mark":        {nil, []string{"Pokemon"}, []string{"Poke\u0301mon.S01E01.mkv"}, "Pokémon", []string{"Poke\u0301mon.S01E01.mkv"}},
		"marks of other scripts count":      {nil, []string{"и\u0306"}, []string{"и.S01E01.mkv"}, "и\u0306", nil},
		"& and and, two shows":              {[]testShow{{title: "Love and Death", year: 1975}}, []string{"Love & Death (2023)"}, []string{"Love.and.Death.S01E01.mkv"}, "Love & Death (2023)", nil},
		"show name in the folder, own year": {nil, []string{"One Piece"}, []string{"One Piece (2023) S01/S01E01.mkv", "One Piece (1999) S01/S01E01.mkv"}, "One Piece (2023)", []string{"One Piece (2023) S01/S01E01.mkv"}},
	} {
		t.Run(name, func(t *testing.T) {
			a, fs := appWithShows(t, tc.sonarr...)
			dl := t.TempDir()
			a.Config.SearchDirs, a.Config.DeleteShows = []string{dl}, tc.listed
			for _, f := range tc.files {
				writeTestFile(t, filepath.Join(dl, f), "x")
			}
			watch(a, tc.watched, 1, 1, 25*time.Hour)
			a.ProcessDue()
			for _, f := range tc.files {
				_, err := os.Stat(filepath.Join(dl, f))
				if gone := os.IsNotExist(err); gone != slices.Contains(tc.deleted, f) {
					t.Errorf("%s: deleted=%v", f, gone)
				}
			}
			if len(fs.deleted) != 0 {
				t.Errorf("deleted in Sonarr: %v", fs.deleted)
			}
		})
	}
}

// Sonarr knows both shows but has no file for the watched one: a file found by name must carry its year.
func TestTagOnFilesOfSameNamedShows(t *testing.T) {
	a, fs := appWithShows(t, testShow{title: "One Piece", year: 1999, tag: 7}, testShow{title: "One Piece (2023)", year: 2023, tag: 7})
	fs.episodes[2] = nil
	dl := t.TempDir()
	a.Config.SearchDirs = []string{dl}
	plain, dated := filepath.Join(dl, "One.Piece.S01E01.mkv"), filepath.Join(dl, "One.Piece.2023.S01E01.mkv")
	writeTestFile(t, plain, "x")
	watch(a, "One Piece (2023)", 1, 1, 25*time.Hour)
	a.ProcessDue()
	if _, err := os.Stat(plain); err != nil {
		t.Errorf("the file may be the other show's: %v", err)
	}
	writeTestFile(t, dated, "x")
	watch(a, "One Piece (2023)", 1, 1, 25*time.Hour)
	a.ProcessDue()
	if _, err := os.Stat(dated); !os.IsNotExist(err) {
		t.Errorf("the show's own file stayed: %v", err)
	}
	if _, err := os.Stat(plain); err != nil {
		t.Errorf("the other file went: %v", err)
	}
}

func TestWatchedEpisodes(t *testing.T) {
	w := watchedEpisodes{}
	w.add("One Piece (2023)", 1, 1)
	w.add("Severance", 1, 4)
	w.add("進撃の巨人", 1, 1)
	for _, tc := range []struct {
		title   string
		year    int
		episode int
		want    bool
	}{
		{"One Piece (2023)", 2023, 1, true},
		{"One Piece", 1999, 1, false},
		{"One Piece", 0, 1, true}, // the year isn't known: may be it
		{"Severance", 2022, 4, true},
		{"Severance", 2022, 5, false},
		{"ワンピース", 0, 1, false},
	} {
		if got := w.has(tc.title, tc.year, 1, tc.episode); got != tc.want {
			t.Errorf("has(%s, %d, E%d) = %v, want %v", tc.title, tc.year, tc.episode, got, tc.want)
		}
	}
}
