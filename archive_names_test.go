package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestArchiveEpisodeName(t *testing.T) {
	for in, want := range map[string]string{
		"Barry - S01E01 - Chapter One WEBDL-1080p.mkv":      "Barry - S01E01 - Chapter One.mkv",
		"Loki - S02E03 - 1893 HDTV-720p Proper.mkv":         "Loki - S02E03 - 1893.mkv",
		"Show - S01E02 - Title Bluray-1080p Remux.mkv":      "Show - S01E02 - Title.mkv",
		"Futurama S14E01 1080p.mkv":                         "Futurama S14E01 1080p.mkv",
		"Invincible - S04E01 - Making the World Better.mkv": "Invincible - S04E01 - Making the World Better.mkv",
	} {
		if got := archiveEpisodeName(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestCleanArchiveTitle(t *testing.T) {
	for in, want := range map[string]string{
		"Mission: Impossible - The Final Reckoning":          "Mission Impossible - The Final Reckoning",
		"Avengers: Doomsday":                                 "Avengers - Doomsday",
		"Dr. Strangelove or: How I Learned to Stop Worrying": "Dr. Strangelove or How I Learned to Stop Worrying",
		"What If…?": "What If…",
	} {
		if got := cleanArchiveTitle(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

// filmsOf builds a collection from years; a film's TMDB id is its place in the list, counted from 1.
func filmsOf(years ...int) []collectionFilm {
	var out []collectionFilm
	for i, y := range years {
		out = append(out, collectionFilm{TmdbID: i + 1, Year: y})
	}
	return out
}

func TestSeriesTitleContinuesNumbering(t *testing.T) {
	mi := []archivedFilm{{"Mission Impossible 1 (1996)", 1996}, {"Mission Impossible 6 - Fallout (2018) [Commentary]", 2018},
		{"Mission Impossible 7 - Dead Reckoning (2023)", 2023}}
	miGap := []archivedFilm{{"Mission Impossible 5 - Rogue Nation (2015)", 2015}, mi[1]}
	miAll := filmsOf(1996, 2000, 2006, 2011, 2015, 2018, 2023, 2025)
	blade := []archivedFilm{{"Blade I (1998)", 1998}, {"Blade II (2002)", 2002}, {"Blade III - Trinity (2004)", 2004}}
	toy := []archivedFilm{{"Toy Story 2 (1999)", 1999}, {"Toy Story 3 (2010)", 2010}}
	toyAll := filmsOf(1995, 1999, 2010, 2019, 2026)
	deadpool := []archivedFilm{{"Deadpool (2016)", 2016}, {"Deadpool 2 (2018)", 2018}}
	dune := []archivedFilm{{"Dune 1 (2021)", 2021}}
	matrix := []archivedFilm{{"Matrix 1 (1999)", 1999}, {"Matrix 2 - Reloaded (2003)", 2003}}
	final := "Mission: Impossible - The Final Reckoning"
	for _, c := range []struct {
		name       string
		official   string
		tmdb, year int
		siblings   []archivedFilm
		collection []collectionFilm
		want       string
	}{
		{"next film", final, 8, 2025, mi, miAll, "Mission Impossible 8 - The Final Reckoning"},
		{"film missing in between", final, 8, 2025, miGap, miAll, "Mission Impossible 8 - The Final Reckoning"},
		{"undated film announced", final, 8, 2025, mi, append([]collectionFilm{{TmdbID: 99}}, miAll...), "Mission Impossible 8 - The Final Reckoning"},
		{"no collection data", final, 8, 2025, miGap, nil, "Mission Impossible - The Final Reckoning"},
		{"film not in the collection", final, 99, 2025, mi, miAll[:7], "Mission Impossible - The Final Reckoning"},
		{"archive counts differently", final, 8, 2025, mi, miAll[1:], "Mission Impossible - The Final Reckoning"},
		{"another film of the same year", final, 8, 2025, mi, append([]collectionFilm{{TmdbID: 99, Year: 2025}}, miAll...), "Mission Impossible - The Final Reckoning"},
		{"two films in the highest number's year", "The Matrix Resurrections", 4, 2021, matrix, filmsOf(1999, 2003, 2003, 2021), "The Matrix Resurrections"},
		{"roman numbers", "Blade", 4, 2027, blade, filmsOf(1998, 2002, 2004, 2027), "Blade IV"},
		{"older than the series", "Mission: Impossible - Prequel", 1, 1990, mi, filmsOf(1990, 1996), "Mission Impossible - Prequel"},
		{"series not numbered", "Furiosa: A Mad Max Saga", 5, 2024, []archivedFilm{{"Mad Max - Fury Road (2015)", 2015}},
			filmsOf(1979, 1981, 1985, 2015, 2024), "Furiosa - A Mad Max Saga"},
		{"nothing archived", "Heat", 1, 1995, nil, nil, "Heat"},
		{"own number after a gap", "Toy Story 5", 5, 2026, toy, toyAll, "Toy Story 5"},
		{"own number", "Toy Story 4", 4, 2019, toy, toyAll, "Toy Story 4"},
		{"own number in words", "Dune: Part Two", 2, 2024, dune, filmsOf(2021, 2024), "Dune - Part Two"},
		{"own roman number", "Blade IV: Return", 4, 2027, blade, filmsOf(1998, 2002, 2004, 2027), "Blade IV - Return"},
		{"title goes on after the series name", "Deadpool & Wolverine", 3, 2024, deadpool, filmsOf(2016, 2018, 2024),
			"Deadpool 3 - Deadpool & Wolverine"},
	} {
		if got := seriesTitle(c.official, c.tmdb, c.year, c.siblings, c.collection); got != c.want {
			t.Errorf("%s: %s: got %q, want %q", c.name, c.official, got, c.want)
		}
	}
}

// ramboPlex is a Plex server whose Rambo Collection has one archived film, "Rambo 1 (1982)".
func ramboPlex(t *testing.T) *httptest.Server {
	t.Helper()
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"4","type":"movie","Location":[{"path":"/volume1/Video/Movies"}]}]}}`))
		case "/library/sections/4/all":
			w.Write([]byte(`{"MediaContainer":{"size":0}}`))
		case "/library/sections/4/collections":
			w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"9","title":"Rambo Collection"},{"ratingKey":"8","title":"Other"}]}}`))
		case "/library/collections/9/children":
			w.Write([]byte(`{"MediaContainer":{"Metadata":[{"year":1982,"Media":[{"Part":[{"file":"/volume1/Video/Movies/Rambo 1 (1982).mp4"}]}]}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(plex.Close)
	return plex
}

func TestArchiveStemCountsTheWholeCollection(t *testing.T) {
	plex := ramboPlex(t)
	answer := `[{"title":"Rambo Collection","movies":[{"tmdbId":1368,"year":1982},{"tmdbId":1369,"year":1985},{"tmdbId":1370,"year":1988}]}]`
	radarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/collection" || r.URL.Query().Get("tmdbId") != "5039" || answer == "" {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		w.Write([]byte(answer))
	}))
	defer radarr.Close()
	a := newTestApp(t)
	a.Config.MovieArchiveDir = t.TempDir()
	a.Plex, a.Radarr = NewPlex(plex.URL, "/volume1/Video"), NewArr(radarr.URL, "k")
	var m radarrMovie
	if err := json.Unmarshal([]byte(`{"tmdbId":1370,"title":"Rambo: Third","year":1988,"collection":{"title":"Rambo Collection","tmdbId":5039},"movieFile":{}}`), &m); err != nil {
		t.Fatal(err)
	}
	m.MovieFile.Path = filepath.Join(t.TempDir(), "Rambo.mkv")
	writeTestFile(t, m.MovieFile.Path, "new")
	for _, c := range []struct{ answer, want string }{
		{answer, "Rambo 3 - Third (1988)"}, // the second film isn't in the archive
		{"[]", "Rambo - Third (1988)"},
		{"", "Rambo - Third (1988)"}, // Radarr fails
	} {
		answer = c.answer
		if stem, _, err := a.archiveStem(m); stem != c.want || err != nil {
			t.Errorf("answer %q: got %q %v, want %q", c.answer, stem, err, c.want)
		}
	}
}

func TestLabels(t *testing.T) {
	if l := languageLabel([]string{"German"}, "Italian"); l != "Deutsch" {
		t.Errorf("German dub of an Italian film: %q", l)
	}
	if l := languageLabel([]string{"German"}, "German"); l != "" {
		t.Errorf("original language gets no label: %q", l)
	}
	if l := languageLabel([]string{"German", "English"}, "Italian"); l != "" {
		t.Errorf("English audio gets no label: %q", l)
	}
	for in, want := range map[string]string{
		"Extended Edition": "Extended",
		"Directors Cut":    "Director's Cut",
		"Unrated":          "Unrated",
		"Remastered":       "Remastered",
		" IMAX ":           "IMAX",
		"IMAX/Open: Matte": "IMAX-Open - Matte",
		"?":                "",
	} {
		if got := editionLabel(in); got != want {
			t.Errorf("edition %q: got %q, want %q", in, got, want)
		}
	}
	if s := archiveMovieStem("Heat", 1995, []string{"", "Deutsch"}); s != "Heat (1995) [Deutsch]" {
		t.Errorf("stem %q", s)
	}
}

func TestArchiveStemAddsQualityForAnotherVersion(t *testing.T) {
	a := newTestApp(t)
	a.Config.MovieArchiveDir = t.TempDir()
	os.WriteFile(filepath.Join(a.Config.MovieArchiveDir, "Heat (1995).avi"), []byte("old"), 0644)
	var m radarrMovie
	json.Unmarshal([]byte(`{"tmdbId":949,"title":"Heat","year":1995,"movieFile":{"quality":{"quality":{"resolution":2160}}}}`), &m)
	m.MovieFile.Path = filepath.Join(t.TempDir(), "Heat.mkv")
	writeTestFile(t, m.MovieFile.Path, "new")
	stem, other, err := a.archiveStem(m)
	if stem != "Heat (1995) [4K]" || !other || err != nil {
		t.Fatalf("got %q other=%v err=%v", stem, other, err)
	}
	m.Title, m.TmdbID = "Ronin", 8195
	if stem, other, err := a.archiveStem(m); stem != "Ronin (1995)" || other || err != nil {
		t.Fatalf("got %q other=%v err=%v", stem, other, err)
	}
}

func TestEditionWithSlashStaysInArchiveFolder(t *testing.T) {
	a := newTestApp(t)
	a.Config.MovieArchiveDir = t.TempDir()
	var m radarrMovie
	json.Unmarshal([]byte(`{"title":"Heat","year":1995,"movieFile":{"edition":"IMAX/Open: Matte"}}`), &m)
	m.MovieFile.Path = filepath.Join(t.TempDir(), "Heat.mkv")
	writeTestFile(t, m.MovieFile.Path, "movie")
	stem, _, err := a.archiveStem(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := copyToArchive([]string{m.MovieFile.Path}, filepath.Join(a.Config.MovieArchiveDir, stem)); err != nil {
		t.Fatal(err)
	}
	wantArchive(t, a, "Heat (1995) [IMAX-Open - Matte].mkv=movie")
}

func TestArchiveShowDir(t *testing.T) {
	root := t.TempDir()
	os.Mkdir(filepath.Join(root, "Chapelle's Show"), 0755) // the owner's folder, spelled differently from Sonarr
	os.Mkdir(filepath.Join(root, "IT Crowd"), 0755)
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/sections":
			w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"6","type":"show","Location":[{"path":"/volume1/Video/Series"}]}]}}`))
		case "/library/sections/6/all":
			w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"5","guid":"plex://x","Guid":[{"id":"tvdb://75417"}]}]}}`))
		case "/library/metadata/5":
			w.Write([]byte(`{"MediaContainer":{"Metadata":[{"Location":[{"path":"/volume1/Video/Series/Chapelle's Show"}]}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer plex.Close()
	a := newTestApp(t)
	a.Plex = NewPlex(plex.URL, "/volume1/Video")
	if d, err := a.archiveShowDir(root, &SonarrSeries{TvdbID: 75417, Path: "Chappelle's Show"}, false); err != nil || d != filepath.Join(root, "Chapelle's Show") {
		t.Errorf("by TVDB id via Plex: %s %v", d, err)
	}
	if d, err := a.archiveShowDir(root, &SonarrSeries{TvdbID: 0, Path: "The IT Crowd"}, false); err != nil || d != filepath.Join(root, "IT Crowd") {
		t.Errorf("by name: %s %v", d, err)
	}
	if d, err := a.archiveShowDir(root, &SonarrSeries{TvdbID: 0, Path: "Severance"}, false); err != nil || d != filepath.Join(root, "Severance") {
		t.Errorf("new show: %s %v", d, err)
	}
}

// Plex can list several folders for a show, also of two entries, in any order: the one in the archive counts.
func TestArchiveShowDirWithSeveralPlexFolders(t *testing.T) {
	const downloads, series = "/volume1/downloads/tv/", "/volume1/Video/Series/"
	for _, tc := range []struct {
		name    string
		folders [][]string // per Plex entry of the show
		want    string
	}{
		{"archive second", [][]string{{downloads + "Chappelle's Show", series + "Chapelle's Show"}}, "Chapelle's Show"},
		{"archive in the second entry", [][]string{{downloads + "Chappelle's Show"}, {series + "Chapelle's Show"}}, "Chapelle's Show"},
		{"download named like another show", [][]string{{downloads + "Other Show", series + "Chapelle's Show"}}, "Chapelle's Show"},
		{"none in the archive", [][]string{{downloads + "Dave", series + "Gone"}}, "Chappelle's Show"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			os.Mkdir(filepath.Join(root, "Chapelle's Show"), 0755)
			os.Mkdir(filepath.Join(root, "Other Show"), 0755)
			plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var items []map[string]any
				for i, folders := range tc.folders {
					key := strconv.Itoa(i)
					if r.URL.Path == "/library/metadata/"+key {
						var locs []map[string]string
						for _, f := range folders {
							locs = append(locs, map[string]string{"path": f})
						}
						items = []map[string]any{{"Location": locs}}
						break
					}
					items = append(items, map[string]any{"ratingKey": key, "Guid": []map[string]string{{"id": "tvdb://75417"}}})
				}
				json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{
					"Directory": []map[string]any{{"key": "6", "type": "show", "Location": []map[string]string{{"path": "/volume1/downloads/tv"}, {"path": "/volume1/Video/Series"}}}},
					"Metadata":  items,
				}})
			}))
			defer plex.Close()
			a := newTestApp(t)
			a.Plex = NewPlex(plex.URL, "/volume1/Video")
			d, err := a.archiveShowDir(root, &SonarrSeries{TvdbID: 75417, Path: "/tv/Chappelle's Show"}, false)
			if err != nil || d != filepath.Join(root, tc.want) {
				t.Errorf("got %s %v, want %s", d, err, tc.want)
			}
		})
	}
}

func TestCollectionFilmsAndMergeVersions(t *testing.T) {
	plex := ramboPlex(t)
	films, err := NewPlex(plex.URL, "/volume1/Video").CollectionFilms("Rambo Collection")
	if err != nil || len(films) != 1 || films[0].Stem != "Rambo 1 (1982)" || films[0].Year != 1982 {
		t.Fatalf("films %+v %v", films, err)
	}

	var merged string
	n := 3
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users":
			json.NewEncoder(w).Encode([]map[string]any{{"Id": "kid", "Policy": map[string]any{"IsAdministrator": false}}, {"Id": "admin", "Policy": map[string]any{"IsAdministrator": true}}})
		case r.URL.Path == "/Users/admin/Items":
			var items []map[string]any
			for i := 0; i < n; i++ {
				items = append(items, map[string]any{"Id": string(rune('a' + i)), "Path": "/volume1/Video/Movies/Heat (1995).mkv", "ProviderIds": map[string]string{"Tmdb": "949"}})
			}
			items = append(items, map[string]any{"Id": "z", "Path": "/volume1/Downloads/ravi/movies/Heat.mkv", "ProviderIds": map[string]string{"Tmdb": "949"}},
				map[string]any{"Id": "y", "Path": "/volume1/Video/Movies/Ronin (1998).mkv", "ProviderIds": map[string]string{"Tmdb": "8195"}})
			json.NewEncoder(w).Encode(map[string]any{"Items": items})
		case r.URL.Path == "/Videos/MergeVersions" && r.Method == http.MethodPost:
			merged = r.URL.Query().Get("ids")
		default:
			http.NotFound(w, r)
		}
	}))
	defer jf.Close()
	j := NewJellyfin(jf.URL, "k")
	if got, err := j.MergeArchiveVersions(949, "/volume1/Video/Movies"); err != nil || len(got) != 3 || merged != "a,b,c" {
		t.Fatalf("merged %q (%q, %v): only the archive copies of this film", merged, got, err)
	}
	n, merged = 8, ""
	if _, err := j.MergeArchiveVersions(949, "/volume1/Video/Movies"); err == nil || merged != "" || !strings.Contains(err.Error(), "not merging") {
		t.Fatalf("eight items must be refused: %v %q", err, merged)
	}
}
