package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Shows that Sonarr doesn't manage (e.g. still downloaded by qBittorrent RSS rules) can be handled by name:
// ARCHIVE_SHOWS / DELETE_SHOWS list show names, and the watched episode's file is found in SEARCH_DIRS by its
// release name ("Show.Name.S14E10...", "show name 1x10 ...").

var videoExts = []string{".mkv", ".mp4", ".avi", ".m4v", ".ts", ".mov", ".wmv"}

// Season and episode numbers in names. A season can be a year ("S2009E05"). "2009x05" then takes two episode digits
// only: "1920x800" is a resolution, "2009x264" a year and a codec.
const (
	yearNumber    = `(?:19|20)\d{2}`
	seasonNumber  = `(?:` + yearNumber + `|\d{1,2})`
	episodeNumber = `\d{1,4}`
	crossNumber   = `(?:\d{1,2}x\d{2,4}|` + yearNumber + `x\d{2})`
	fileVersion   = `(?:v\d)?` // after the number: "S01E05v2" is a corrected release
)

// episodeToken finds "s14e10" / "s14.e10" / "14x10" in a normalized (lowercase, space-separated) name.
var episodeToken = regexp.MustCompile(`(?:^|\s)(?:s(` + seasonNumber + `)\s?e(` + episodeNumber + `)|(` + crossNumber + `))` + fileVersion + `(?:\s|e\d|$)`)

// nextEpisode finds a further episode right after an episode number in a lowercase name: "e02", "-e02", "-s14e02",
// "-14x02", or "-02", where only a dash without spaces tells it from a number in the title.
var nextEpisode = regexp.MustCompile(`^` + fileVersion + `(?:[\s._-]{0,3}(?:s(` + seasonNumber + `)[\s._]?)?e(\d{2,4})|-(?:(` + seasonNumber + `)x)?(\d{2,4}))` + fileVersion + `(?:[\W_]|e\d|$)`)

// maxBareStep is how far "-03" may be from the episode before it: "S14E01-1080" and "S14E01-2024" are no episodes.
const maxBareStep = 3

// lastEpisode returns the last episode of a file with several, or episode. rest is the lowercase name after it.
func lastEpisode(rest string, season, episode int) int {
	for {
		m := nextEpisode.FindStringSubmatchIndex(rest)
		if m == nil {
			return episode
		}
		seasonAt, numberAt, step := m[2:4], m[4:6], math.MaxInt16
		if numberAt[0] < 0 {
			seasonAt, numberAt, step = m[6:8], m[8:10], maxBareStep
		}
		if seasonAt[0] >= 0 {
			if n, _ := strconv.Atoi(rest[seasonAt[0]:seasonAt[1]]); n != season {
				return episode
			}
		}
		next, _ := strconv.Atoi(rest[numberAt[0]:numberAt[1]])
		if next <= episode || next > episode+step {
			return episode
		}
		episode, rest = next, rest[numberAt[1]:]
	}
}

// parseRelease splits a release file name into the show name (lowercase, space-separated), season, episode and, for a
// file with several, its last episode (else the same).
func parseRelease(name string) (show string, season, episode, last int, ok bool) {
	// The file extension stays: it can't match episodeToken, and in a title ("Futurama.S14E01") the last part isn't one.
	base := strings.ToLower(name)
	norm := " "
	ends := []int{0} // for each byte of norm, where its character ends in base
	for i, r := range base {
		c := " "
		if isTitleRune(r) || r == '\'' || r == '&' {
			c = string(r)
		} else if strings.HasSuffix(norm, " ") {
			continue
		}
		norm += c
		for range len(c) {
			ends = append(ends, i+len(c))
		}
	}
	m := episodeToken.FindStringSubmatchIndex(norm)
	if m == nil {
		return "", 0, 0, 0, false
	}
	sub := func(i int) string {
		if m[2*i] < 0 {
			return ""
		}
		return norm[m[2*i]:m[2*i+1]]
	}
	s, e, end := sub(1), sub(2), m[5]
	if s == "" {
		s, e, _ = strings.Cut(sub(3), "x")
		end = m[7]
	}
	season, _ = strconv.Atoi(s)
	episode, _ = strconv.Atoi(e)
	return strings.TrimSpace(norm[:m[0]]), season, episode, lastEpisode(base[ends[end-1]:], season, episode), true
}

// releaseToken finds the episode token in an unnormalized release name, for releaseShowName.
var releaseToken = regexp.MustCompile(`(?i)(?:[\s._-]+[\[({]?|[\[({])(?:s` + seasonNumber + `[\s._]?e` + episodeNumber + `|` + crossNumber + `)` + fileVersion + `(?:[\W_]|e\d|$)`)

// trailingYear matches a release year after a show name ("Bad Monkey 2024").
var trailingYear = regexp.MustCompile(`\s+\(?((?:19|20)\d{2})\)?$`)

// releaseShowName returns the readable show name before the episode token: "The.Great.British.Bake.Off.S17E01" ->
// "The Great British Bake Off". A release year is written like in Sonarr's titles: "Bad Monkey (2024)".
func releaseShowName(name string) string {
	loc := releaseToken.FindStringIndex(name)
	if loc == nil {
		return name
	}
	show := strings.Join(strings.Fields(strings.NewReplacer(".", " ", "_", " ").Replace(name[:loc[0]])), " ")
	show = strings.Trim(show, " -")
	return trailingYear.ReplaceAllString(show, " ($1)")
}

// watchedShow is what tells the watched show from others with its name, and where Sonarr has it.
type watchedShow struct {
	Year     int  // 0 if not known
	Shared   bool // Sonarr or the name rules have another show with this name
	SeriesID int  // Sonarr's id, 0 if it doesn't have the show
}

// yearOnly matches what may follow the show name in a normalized name: a release year.
var yearOnly = regexp.MustCompile(`^(?:19|20)\d{2}$`)

// releaseYear compares a file's show name with the wanted one like sameShow, allowing a release year after it
// ("bad monkey 2024"), which it returns (0: none).
func releaseYear(release, want string) (year int, ok bool) {
	if want == "" {
		return 0, false
	}
	names, wanted := showSpellings(release), showSpellings(want)
	for i, name := range names {
		rest, ok := strings.CutPrefix(name, wanted[i])
		if ok && yearOnly.MatchString(rest) {
			year, _ = strconv.Atoi(rest)
			return year, true
		}
		if ok && rest == "" {
			return 0, true
		}
	}
	return 0, false
}

// What may follow the show name and year in a folder name. The first detail must be one that can't be part of a show
// name: "web" there would take "Dark Web" for "Dark". A bare year after "Season" or a dash can be the release year, so
// only "S2009" is a season.
const (
	folderSep    = `[\s._\-\[\](){}]+`
	folderCodec  = `(?:[xh][. ]?26[45]|hevc|avc|av1|xvid)`
	folderMarker = `(?:s` + seasonNumber + `(?:[\s._]?e` + episodeNumber + `)?` + fileVersion + `(?:-(?:s` + seasonNumber + `|e` + episodeNumber + `|\d{1,3})` + fileVersion + `)?|` +
		`(?:seasons?|series)[\s._-]*\d{1,2}(?:-\d{1,2})?|\d{3,4}p|4k|uhd|blu-?ray|web-?dl|` +
		`webrip|hdtv|` + folderCodec + `|(?:tvdb|tmdb)(?:id)?[-=\s]?\d+|imdb(?:id)?[-=\s]?tt\d+)`
	folderDetail = `(?:` + folderMarker + `|web|bdrip|brrip|dvdrip|hdrip|remux|proper|repack|internal|complete|` +
		`hdr(?:10)?(?:\+|plus)?|dv|dovi|sdr|(?:8|10)-?bit|amzn|nf|dsnp|hmax|hulu|atvp|pcok|multi|` +
		`(?:ddp?|dd\+|aac|e?ac3|dts(?:-?hd)?(?:[\s.-]?ma)?|truehd|atmos|flac|opus)(?:[\s.]?\d\.\d)?|\d\.\d)`
	folderGroup = folderCodec + `-\w+(?:\[[\w.]+\])?` // the release group: "x264-NTb[site]"
)

// folderName splits a folder name into the show name with its year and the details after it, up to the end.
var folderName = regexp.MustCompile(`(?i)^(.+?)` + folderSep + folderMarker + `(?:` + folderSep + folderDetail + `)*(?:` +
	folderSep + folderGroup + `)?(?:` + folderSep + `)?$`)

// folderShowName returns the show name, with its year, of a folder: "Dark (2017) S01 1080p" -> "Dark (2017)".
// Any other word after the name stays in it ("Dark S01 Matter"), so the folder doesn't match the show "Dark".
func folderShowName(folder string) string {
	if m := folderName.FindStringSubmatch(folder); m != nil {
		return m[1]
	}
	return folder
}

// findEpisodeFiles returns the video files below dirs whose release name matches the show and episode, also
// as one of several in the file. unclear are those that may be, or are, of another show with the same name.
func findEpisodeFiles(dirs []string, it PendingItem, show watchedShow) (files, unclear []string) {
	want, _ := splitYear(it.Series)
	var found []string
	var years []int
	for _, dir := range dirs {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // an unreadable entry is skipped, the walk goes on
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), "@") || strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir // Synology @eaDir, hidden folders
				}
				return nil
			}
			if !slices.Contains(videoExts, strings.ToLower(filepath.Ext(path))) {
				return nil
			}
			if slices.Contains(found, path) {
				return nil // dirs can lie inside each other
			}
			name, s, first, last, ok := parseRelease(d.Name())
			if !ok || s != it.Season || it.Episode < first || it.Episode > last {
				return nil
			}
			if name == "" { // the show name is in the parent folder only ("Show S01/S01E02.mkv")
				name = folderShowName(filepath.Base(filepath.Dir(path)))
			}
			if year, ok := releaseYear(name, want); ok {
				found, years = append(found, path), append(years, year)
			}
			return nil
		})
	}
	same := sameYear(show.Year, years, show.Shared)
	for i, f := range found {
		if slices.Contains(same, i) {
			files = append(files, f)
		} else {
			unclear = append(unclear, f)
		}
	}
	return files, unclear
}

var (
	sampleFolder = regexp.MustCompile(`(?i)^samples?$`)
	// sampleName matches a file name with the word "sample" after the episode number; before it, it is the show's.
	sampleName = regexp.MustCompile(`(?i)(?:s` + seasonNumber + `[\W_]*e` + episodeNumber + `|` + crossNumber + `).*[\W_]samples?(?:[\W_]|$)`)
)

// splitSamples separates an episode's videos from their samples. A video in a "Sample" folder is one, unless the show
// is called that. "sample" in the file name can be from the episode's title, so there it takes another video of the
// episode that is at least as large.
func splitSamples(it PendingItem, found []string) (episodes, samples []string) {
	size := func(path string) int64 {
		if st, err := os.Stat(path); err == nil {
			return st.Size()
		}
		return 0
	}
	largest := int64(-1)
	var named []string
	for _, f := range found {
		folder := filepath.Base(filepath.Dir(f))
		switch {
		case sampleFolder.MatchString(folder) && titleLetters(folder) != normalizeTitle(it.Series):
			samples = append(samples, f)
		case sampleName.MatchString(filepath.Base(f)):
			named = append(named, f)
		default:
			episodes = append(episodes, f)
			largest = max(largest, size(f))
		}
	}
	for _, f := range named {
		if size(f) <= largest {
			samples = append(samples, f)
		} else {
			episodes = append(episodes, f)
		}
	}
	return episodes, samples
}

// applyByName handles a show listed in ARCHIVE_SHOWS or DELETE_SHOWS. Returns handled=false if it isn't listed, or if
// the listed names don't tell whether it is.
func (a *App) applyByName(it PendingItem, show watchedShow) (handled bool, err error) {
	watched, _ := splitYear(it.Series)
	var names, actions []string // ARCHIVE_SHOWS first: it wins
	var years []int
	list := func(shows []string, action string) {
		for _, s := range shows {
			if n, y := splitYear(s); sameShow(n, watched) {
				names, actions, years = append(names, s), append(actions, action), append(years, y)
			}
		}
	}
	list(a.Config.ArchiveShows, "archive")
	list(a.Config.DeleteShows, "delete")
	if len(names) == 0 {
		return false, nil
	}
	same := sameYear(show.Year, years, show.Shared)
	if len(same) == 0 {
		why := ""
		if show.Shared {
			why = ": Sonarr has another show with this name, only an entry with the watched show's year counts"
		}
		log.Printf("%s: can't tell whether this is the show in ARCHIVE_SHOWS/DELETE_SHOWS (%s), not using it%s", it, strings.Join(names, ", "), why)
		return false, nil
	}
	name, action := names[same[0]], actions[same[0]]
	if show.Year == 0 {
		show.Year = years[same[0]]
	}
	show.Shared = show.Shared || slices.ContainsFunc(years, func(y int) bool { return y != years[same[0]] })
	return true, a.applyToFiles(it, show, action, func(f string) (string, error) {
		return filepath.Join(a.Config.ArchiveDir, name, archiveEpisodeName(filepath.Base(f))), nil
	})
}

// applyToFiles deletes, or moves to archiveDst(file) with its subtitles, the episode's videos found by release name in SEARCH_DIRS.
// While one of them is playing, or may be, all wait for a later check. Samples are never archived; they are deleted with
// the last of the episode's videos, and without one a sample stays when archiving.
// Before a video goes, Sonarr stops monitoring its episodes (unmonitorNamed); while that fails, the video stays.
// While Sonarr downloads a copy of an episode in them, they wait too; after the import Sonarr's file is handled the same
// way, and when archiving it is the one that is kept (download_wait.go).
// It returns errNotOwner if one stays because its owner hasn't watched it; the others are handled all the same.
// A dry run logs what it would do and returns errDryRun, which keeps the item queued until DRY_RUN is off.
func (a *App) applyToFiles(it PendingItem, show watchedShow, action string, archiveDst func(string) (string, error)) error {
	files, unclear := findEpisodeFiles(a.Config.SearchDirs, it, show)
	files, episodes, imported, err := a.namedInSonarr(it, show, files)
	if err != nil {
		return err
	}
	it.Named = episodes
	if len(files)+len(imported) > 0 {
		paths := slices.Clone(files)
		for _, im := range imported {
			paths = append(paths, im.file.Path)
		}
		if err := a.waitWhilePlaying(it, paths...); err != nil {
			return err
		}
	}
	if err := a.waitNamed(it); err != nil {
		return err
	}
	for _, f := range unclear {
		log.Printf("%s: keeping %s: it may be of another show with this name", it, f)
	}
	if len(files) == 0 && len(unclear) == 0 && len(imported) == 0 {
		log.Printf("%s: no file found in %s (already moved or deleted?)", it, strings.Join(a.Config.SearchDirs, ", "))
		return nil
	}
	var kept error
	var samples []string
	var would []string // logged after the loops: an error on a later file repeats the check
	if action == "archive" {
		if len(imported) > 0 {
			if files, would, err = a.deleteImported(it, show, files); err != nil {
				return err
			}
		}
		files, samples = splitSamples(it, files)
		if len(files) == 0 {
			for _, f := range samples {
				log.Printf("%s: keeping %s: it's a sample, and the episode isn't there", it, f)
			}
		}
	}
	for i, f := range files {
		if err := a.deletable(f); err != nil {
			log.Printf("%s: refusing to %s: %v", it, action, err)
			continue
		}
		if action != "archive" {
			err := a.ownerKeeps(it, f)
			if errors.Is(err, errNotOwner) {
				kept = err
				continue
			}
			if err != nil {
				return err
			}
		}
		if action == "archive" {
			dst, err := archiveDst(f)
			if err != nil {
				return err
			}
			var extra []string
			if i == len(files)-1 {
				extra = samples
			}
			if a.Config.DryRun {
				would = append(would, fmt.Sprintf("would move %s to %s", f, dst))
				for _, s := range extra {
					would = append(would, "would delete the sample "+s)
				}
				continue
			}
			if err := a.moveToArchive(it, show, f, dst, extra); err != nil {
				return err
			}
		} else {
			if a.Config.DryRun {
				would = append(would, "would delete "+f)
				continue
			}
			if err := a.unmonitorNamed(it, show, f); err != nil {
				return err
			}
			if err := deleteNamed(it, f); err != nil {
				return err
			}
		}
	}
	dryRun := false
	for _, im := range imported { // last: while one is there, the next check knows that the files above are second copies
		switch err := a.applyImported(it, im, action, archiveDst); {
		case errors.Is(err, errNotOwner):
			kept = err
		case errors.Is(err, errDryRun):
			dryRun = true
		case err != nil:
			return err
		}
	}
	for _, w := range would {
		log.Printf("[dry run] %s: %s", it, w)
	}
	if dryRun || len(would) > 0 {
		return errDryRun // before errNotOwner: the files it would handle are handled once DRY_RUN is off
	}
	return kept
}

// deleteNamed deletes the video f, found by name.
func deleteNamed(it PendingItem, f string) error {
	var size int64
	if st, err := os.Stat(f); err == nil {
		size = st.Size()
	}
	if err := os.Remove(f); err != nil {
		return err
	}
	log.Printf("%s: deleted %s", it, f)
	metrics.Inc("curator_actions_total", "action", "file_deleted")
	metrics.Add("curator_freed_bytes_total", float64(size))
	return nil
}

// moveToArchive copies the video f to dst and its subtitles next to it, then removes them and the samples from the
// downloads. The video goes last: while it is there, the next check finds it and finishes a removal that failed.
func (a *App) moveToArchive(it PendingItem, show watchedShow, f, dst string, samples []string) error {
	files, err := archiveEpisode(f, dst, 0)
	if err != nil {
		return fmt.Errorf("archiving to %s: %w", dst, err)
	}
	if err := a.waitWhilePlaying(it, f); err != nil { // the copy can take minutes: ask again
		return err
	}
	if err := a.waitNamed(it); err != nil {
		return err
	}
	if err := a.unmonitorNamed(it, show, f); err != nil {
		return err
	}
	slices.Reverse(files)
	for _, src := range slices.Concat(samples, files) {
		if err := a.deletable(src); err != nil {
			log.Printf("%s: archived, but refusing to delete: %v", it, err)
			continue
		}
		st, err := os.Stat(src)
		if err != nil {
			return err
		}
		if err := os.Remove(src); err != nil {
			return err
		}
		metrics.Add("curator_freed_bytes_total", float64(st.Size()))
	}
	log.Printf("%s: moved %s to %s (%d file(s)), deleted %d sample(s)", it, f, dst, len(files), len(samples))
	metrics.Inc("curator_actions_total", "action", "file_archived")
	return nil
}
