package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Archive layout (owner, 2026-10-19; LOCA-26 in the home-network repo): Video/Movies is one flat folder of
// "<Title> (<Year>) [Label] [Label].ext" files, shows are flat folders of episodes (no season folders, no quality
// suffix). Labels come from a fixed vocabulary: edition, language (only when the audio is neither English nor the
// film's original language), and quality only when the same title and labels already exist, numbered from the second
// file with that quality label on ("[SD 2]"). A film of a series the owner numbers ("Mission Impossible 7 - Dead
// Reckoning") continues that numbering, so the series sorts together.

type archivedFilm struct {
	Stem string // file name without extension
	Year int
}

// collectionFilm is a film of a TMDB collection as Radarr lists it, also when Radarr doesn't have the film.
type collectionFilm struct {
	TmdbID int `json:"tmdbId"`
	Year   int `json:"year"` // 0 when unknown
}

var (
	sonarrQualityRe = regexp.MustCompile(`(?i)\s+\[?(Bluray|WEBDL|WEBRip|HDTV|SDTV|DVD|Raw-HD|Remux)(-\d{3,4}p)?( Remux)?\]?( Proper| REAL| v\d)*$`)
	numberedRe      = regexp.MustCompile(`^(.+?) (\d+|[IVX]+)(?: - .+)? \((\d{4})\)`)
	ownNumberRe     = regexp.MustCompile(`\b(\d+|[IVX]+|(?i:part|chapter|episode|volume|vol\.?) (?i:one|two|three|four|five|six|seven|eight|nine|ten))\b`)
	romanValues     = map[string]int{"I": 1, "II": 2, "III": 3, "IV": 4, "V": 5, "VI": 6, "VII": 7, "VIII": 8, "IX": 9, "X": 10}
	languageLabels  = map[string]string{"german": "Deutsch", "french": "Français", "italian": "Italiano", "portuguese": "Português", "danish": "Dansk", "spanish": "Español"}
)

// archiveEpisodeName drops Sonarr's quality suffix ("… - S01E02 - Title WEBDL-1080p.mkv").
func archiveEpisodeName(base string) string {
	ext := filepath.Ext(base)
	return sonarrQualityRe.ReplaceAllString(strings.TrimSuffix(base, ext), "") + ext
}

// cleanArchiveTitle makes a title or edition safe for SMB/Windows clients, with Radarr-like colon handling.
func cleanArchiveTitle(t string) string {
	t = strings.NewReplacer("Mission: Impossible", "Mission Impossible", " or: ", " or ", ": ", " - ", ":", "-", "/", "-", `\`, "-",
		"?", "", "*", "", `"`, "'", "<", "", ">", "", "|", "").Replace(t)
	return strings.TrimRight(strings.Join(strings.Fields(t), " "), ".")
}

// editionLabel is the archive label of a Radarr edition; one outside the vocabulary keeps its own name.
func editionLabel(e string) string {
	l := strings.ToLower(strings.TrimSpace(e))
	switch {
	case l == "":
		return ""
	case strings.HasPrefix(l, "extended"):
		return "Extended"
	case strings.Contains(l, "director"):
		return "Director's Cut"
	case strings.HasPrefix(l, "unrated"):
		return "Unrated"
	case strings.HasPrefix(l, "remastered"):
		return "Remastered"
	}
	return cleanArchiveTitle(e)
}

// languageLabel names the audio language when the file has neither English nor the film's original language.
func languageLabel(fileLangs []string, original string) string {
	if len(fileLangs) == 0 {
		return ""
	}
	for _, l := range fileLangs {
		if strings.EqualFold(l, "English") || strings.EqualFold(l, original) || strings.EqualFold(l, "Unknown") {
			return ""
		}
	}
	if l, ok := languageLabels[strings.ToLower(fileLangs[0])]; ok {
		return l
	}
	return fileLangs[0]
}

func resolutionLabel(res int) string {
	switch {
	case res >= 2160:
		return "4K"
	case res >= 1080:
		return "1080p"
	case res >= 720:
		return "720p"
	}
	return "SD"
}

func archiveMovieStem(title string, year int, labels []string) string {
	s := fmt.Sprintf("%s (%d)", title, year)
	for _, l := range labels {
		if l != "" {
			s += " [" + l + "]"
		}
	}
	return s
}

// seriesTitle continues the owner's numbering of a film series: siblings are the archived films of the same TMDB
// collection, collection is every film TMDB lists in it. If the siblings share a numbered prefix ("Mission Impossible
// 6 - Fallout (2018)") and the new film is newer than all of them, it becomes "<prefix> <position> - <subtitle>". The
// official title stays when it has a number itself or when the position isn't certain (seriesPosition).
func seriesTitle(official string, tmdbID, year int, siblings []archivedFilm, collection []collectionFilm) string {
	title := cleanArchiveTitle(official)
	prefixes := map[string]int{}
	maxNum, numYear, maxYear, roman := 0, 0, 0, false
	for _, s := range siblings {
		maxYear = max(maxYear, s.Year)
		m := numberedRe.FindStringSubmatch(s.Stem)
		if m == nil {
			continue
		}
		prefixes[m[1]]++
		n, err := strconv.Atoi(m[2])
		if err != nil {
			n, roman = romanValues[m[2]], true
		}
		y, _ := strconv.Atoi(m[3])
		y = max(y, s.Year)
		if n > maxNum {
			maxNum, numYear = n, y
		}
		maxYear = max(maxYear, y)
	}
	prefix, best := "", 0
	for p, c := range prefixes {
		if c > best || (c == best && p < prefix) {
			prefix, best = p, c
		}
	}
	if maxNum == 0 || year <= maxYear {
		return title
	}
	rest, named := title, false
	if len(title) >= len(prefix) && strings.EqualFold(title[:len(prefix)], prefix) {
		rest, named = title[len(prefix):], true
	}
	if ownNumberRe.MatchString(rest) {
		return title
	}
	pos := seriesPosition(tmdbID, year, maxNum, numYear, collection)
	if pos == 0 {
		return title
	}
	num := strconv.Itoa(pos)
	if roman {
		for r, v := range romanValues {
			if v == pos {
				num = r
			}
		}
	}
	if named && rest == "" {
		return prefix + " " + num
	}
	if sub, ok := strings.CutPrefix(rest, " - "); named && ok {
		return prefix + " " + num + " - " + sub
	}
	return prefix + " " + num + " - " + title // "Deadpool 3 - Deadpool & Wolverine"
}

// seriesPosition is the film's place in its collection by year, or 0 when it isn't certain: the collection doesn't
// list the film, lists another one of the same year, or the archive counts differently (its highest number isn't the
// count of films up to that one's year).
func seriesPosition(tmdbID, year, maxNum, numYear int, collection []collectionFilm) int {
	listed, upToMax, before := false, 0, 0
	for _, f := range collection {
		switch {
		case f.TmdbID == tmdbID:
			listed = true
			continue
		case f.Year == 0: // announced, without a date
			continue
		case f.Year == year:
			return 0
		}
		if f.Year <= numYear {
			upToMax++
		}
		if f.Year < year {
			before++
		}
	}
	if !listed || upToMax != maxNum {
		return 0
	}
	return before + 1
}

// archiveStemTaken reports whether a file with this stem (any extension, case-insensitive) is in dir.
func archiveStemTaken(dir, stem string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && strings.EqualFold(strings.TrimSuffix(n, filepath.Ext(n)), stem) {
			return true
		}
	}
	return false
}

// archiveShowDir is the show's folder in an archive root: the first folder Plex has for this TVDB id that exists
// there, else an existing folder with the same normalised name and no other year, else the Sonarr folder name. With
// shared (Sonarr has another show with this name) an existing folder must carry the show's year. When Plex can't say,
// the error is an errOutage: the episode waits, because a copy in a wrong folder is never corrected.
func (a *App) archiveShowDir(root string, sr *SonarrSeries, shared bool) (string, error) {
	if a.Plex != nil && sr.TvdbID > 0 {
		folders, err := a.Plex.ShowFolders(sr.TvdbID)
		if err != nil {
			return "", outage(fmt.Errorf("can't tell the show's folder in Plex: %w", err))
		}
		for _, f := range folders {
			dir := filepath.Join(root, filepath.Base(f))
			if st, err := os.Stat(dir); err == nil && st.IsDir() {
				return dir, nil
			}
		}
	}
	sonarrFolder := filepath.Base(sr.Path)
	name, year := splitYear(sonarrFolder)
	if year == 0 {
		year = sr.year()
	}
	var dirs []string
	var years []int
	if entries, err := os.ReadDir(root); err == nil {
		for _, e := range entries {
			if n, y := splitYear(e.Name()); e.IsDir() && sameShow(n, name) {
				dirs, years = append(dirs, e.Name()), append(years, y)
			}
		}
	}
	if same := sameYear(year, years, shared); len(same) > 0 {
		return filepath.Join(root, dirs[same[0]]), nil
	}
	return filepath.Join(root, sonarrFolder), nil
}
