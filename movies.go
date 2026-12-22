package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Movies tagged MOVIE_ARCHIVE_TAG (default "archive") in Radarr, or marked as favourite in Jellyfin by one of
// JELLYFIN_ARCHIVE_USERS, go into the archive: the movie file and its subtitles are copied into MOVIE_ARCHIVE_DIR
// (Video/Movies, one flat folder) under the archive name (archive_names.go: "<Title> (<Year>) [labels]", continuing
// the owner's series numbering), then the movie is deleted in Radarr with its download files and an import
// exclusion, so no list adds it again. A movie that is playing, or while Jellyfin or Plex doesn't say what it plays,
// waits for a later run. A film that already has a version in the archive gets its versions merged in Jellyfin once
// Jellyfin has scanned the new file.

var subtitleExts = []string{".srt", ".ass", ".ssa", ".sub", ".idx", ".vtt"}

type radarrMovie struct {
	ID               int    `json:"id"`
	TmdbID           int    `json:"tmdbId"`
	Title            string `json:"title"`
	Year             int    `json:"year"`
	Tags             []int  `json:"tags"`
	HasFile          bool   `json:"hasFile"`
	OriginalLanguage struct {
		Name string `json:"name"`
	} `json:"originalLanguage"`
	Collection *struct {
		Title string `json:"title"`
	} `json:"collection"`
	MovieFile *struct {
		Path      string    `json:"path"`
		Size      int64     `json:"size"`
		DateAdded time.Time `json:"dateAdded"`
		Edition   string    `json:"edition"`
		Languages []struct {
			Name string `json:"name"`
		} `json:"languages"`
		Quality struct {
			Quality struct {
				Resolution int `json:"resolution"`
			} `json:"quality"`
		} `json:"quality"`
	} `json:"movieFile"`
}

// archiveMark says why a movie is marked for the archive: its tag or a favourite in Jellyfin; "" when it isn't.
func (a *App) archiveMark(m radarrMovie) (string, error) {
	tags, err := a.Radarr.TagMap()
	if err != nil {
		return "", err
	}
	for _, id := range m.Tags {
		if tags[id] == a.Config.MovieArchiveTag {
			return "tagged " + a.Config.MovieArchiveTag, nil
		}
	}
	if a.Jellyfin != nil && len(a.Config.JellyfinArchiveUsers) > 0 {
		fav, err := a.Jellyfin.FavoriteMovies(a.Config.JellyfinArchiveUsers)
		if err != nil {
			return "", fmt.Errorf("jellyfin favourites: %w", err) // a ♥ must never be missed
		}
		if fav[m.TmdbID] {
			return "favourite in Jellyfin", nil
		}
	}
	return "", nil
}

// archiveStem is the archive name of a Radarr movie (archive_names.go). A movie file that is in the archive already,
// because an earlier run copied it and then failed, keeps the name it has there. other reports that this is another
// version of a film in the archive.
func (a *App) archiveStem(m radarrMovie) (stem string, other bool, err error) {
	title := cleanArchiveTitle(m.Title)
	if a.Plex != nil && m.Collection != nil && m.Collection.Title != "" {
		if films, err := a.Plex.CollectionFilms(m.Collection.Title); err == nil {
			title = seriesTitle(m.Title, m.Year, films)
		} else {
			log.Printf("Archive: %s: plex collection lookup: %v", m.Title, err)
		}
	}
	var langs []string
	for _, l := range m.MovieFile.Languages {
		langs = append(langs, l.Name)
	}
	labels := []string{editionLabel(m.MovieFile.Edition), languageLabel(langs, m.OriginalLanguage.Name)}
	stem = archiveMovieStem(title, m.Year, labels)
	copied, err := archivedCopy(a.Config.MovieArchiveDir, m.MovieFile.Path, stem)
	if err != nil {
		return "", false, err
	}
	switch {
	case copied != "" && !strings.EqualFold(copied, stem):
		return copied, true, nil
	case copied != "":
		stem = copied
	case archiveStemTaken(a.Config.MovieArchiveDir, stem):
		return archiveMovieStem(title, m.Year, append(labels, resolutionLabel(m.MovieFile.Quality.Quality.Resolution))), true, nil
	}
	return stem, a.Plex != nil && a.ownedInPlex(m.TmdbID), nil
}

// archivedCopy returns the name without extension of the file in dir with the same content as the movie file at path,
// or "" if there is none; the name stem wins when several match. It looks at every name, because a retry can compute
// another one (a series' numbering changes once Plex has scanned the copy). Only files of the same extension and size
// are read, and nothing is written: the archive can be mounted read-only here.
func archivedCopy(dir, path, stem string) (string, error) {
	src, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil // the first copy creates it
	} else if err != nil {
		return "", err
	}
	ext, found := filepath.Ext(path), ""
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ext)
		if !e.Type().IsRegular() || filepath.Ext(e.Name()) != ext || (found != "" && !strings.EqualFold(name, stem)) {
			continue
		}
		st, err := e.Info()
		if err != nil {
			return "", err
		}
		if st.Size() != src.Size() {
			continue
		}
		same, err := sameFileContent(path, filepath.Join(dir, e.Name()))
		if err != nil {
			return "", err
		}
		if same {
			found = name
		}
	}
	return found, nil
}

func sameFileContent(a, b string) (bool, error) {
	left, err := os.Open(a)
	if err != nil {
		return false, err
	}
	defer left.Close()
	right, err := os.Open(b)
	if err != nil {
		return false, err
	}
	defer right.Close()
	return sameContent(left, right)
}

func (a *App) ownedInPlex(tmdbID int) bool {
	owned, err := a.Plex.CollectionMovies()
	return err == nil && owned[tmdbID]
}

// mergePendingVersions asks Jellyfin to merge the versions of recently archived films; entries go after a success
// or a day.
func (a *App) mergePendingVersions() {
	if a.Jellyfin == nil {
		return
	}
	a.mergeMu.Lock()
	defer a.mergeMu.Unlock()
	for id, since := range a.pendingMerges {
		n, err := a.Jellyfin.MergeArchiveVersions(id, a.Config.MovieArchiveHostPath)
		switch {
		case err != nil:
			log.Printf("Archive: jellyfin version merge for tmdb %d: %v", id, err)
		case n > 1:
			log.Printf("Archive: merged %d versions of tmdb %d in Jellyfin", n, id)
			delete(a.pendingMerges, id)
			continue
		}
		if a.now().Sub(since) > 24*time.Hour {
			delete(a.pendingMerges, id)
		}
	}
}

// movieFiles returns the movie file and the subtitles next to it that share its name.
func movieFiles(path string) ([]string, error) {
	files := []string{path}
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && n != filepath.Base(path) && strings.HasPrefix(n, stem) &&
			slices.Contains(subtitleExts, strings.ToLower(filepath.Ext(n))) {
			files = append(files, filepath.Join(filepath.Dir(path), n))
		}
	}
	return files, nil
}

// episodeFiles returns the episode's video and its subtitles: the video's name, a dot, then anything but another
// episode ("S01E01.en.srt", not "S01E010.en.srt" or "S01E01-E02.en.srt"). A show's folder holds many videos, so a
// subtitle that fits another one's longer name ("S01E01.Extended.en.srt") is that one's.
func episodeFiles(video string) ([]string, error) {
	files, err := movieFiles(video)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Dir(video))
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSuffix(filepath.Base(video), filepath.Ext(video)) + "."
	var longer []string
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if other := strings.TrimSuffix(e.Name(), ext) + "."; slices.Contains(videoExts, strings.ToLower(ext)) &&
			other != prefix && strings.HasPrefix(other, prefix) {
			longer = append(longer, other)
		}
	}
	own := files[:1]
	for _, f := range files[1:] {
		name := filepath.Base(f)
		rest, ok := strings.CutPrefix(name, prefix)
		if ok && !releaseToken.MatchString("."+rest) &&
			!slices.ContainsFunc(longer, func(other string) bool { return strings.HasPrefix(name, other) }) {
			own = append(own, f)
		}
	}
	return own, nil
}

// ArchiveMovies moves the Radarr movies tagged for the archive. Runs every CHECK_INTERVAL.
func (a *App) ArchiveMovies() {
	if a.Radarr == nil || a.Config.MovieArchiveDir == "" {
		return
	}
	a.mergePendingVersions()
	tags, err := a.Radarr.TagMap()
	if err != nil {
		log.Printf("Archive: %v", err)
		return
	}
	tagID := -1
	for id, label := range tags {
		if label == a.Config.MovieArchiveTag {
			tagID = id
		}
	}
	favorites := map[int]bool{}
	if a.Jellyfin != nil && len(a.Config.JellyfinArchiveUsers) > 0 {
		if favorites, err = a.Jellyfin.FavoriteMovies(a.Config.JellyfinArchiveUsers); err != nil {
			log.Printf("Archive: jellyfin favourites: %v", err)
			favorites = map[int]bool{}
		}
	}
	if tagID < 0 && len(favorites) == 0 {
		return
	}
	var movies []radarrMovie
	if err := a.Radarr.do("GET", "/api/v3/movie", nil, &movies); err != nil {
		log.Printf("Archive: %v", err)
		return
	}
	var playing map[string]bool // asked once per run, when there is a movie to archive
	for _, m := range movies {
		why := "tagged " + a.Config.MovieArchiveTag
		switch {
		case slices.Contains(m.Tags, tagID):
		case favorites[m.TmdbID]:
			why = "favourite in Jellyfin"
		default:
			continue
		}
		name := fmt.Sprintf("%s (%d)", m.Title, m.Year)
		if !m.HasFile || m.MovieFile == nil {
			a.debugf("Archive: %s has no file yet", name)
			continue
		}
		if err := a.deletable(m.MovieFile.Path); err != nil {
			log.Printf("Archive: refusing %s: %v", name, err)
			continue
		}
		if playing == nil {
			if playing, err = a.playingFiles(); err != nil {
				log.Printf("Archive: can't tell what is playing, trying again later: %v", err)
				return
			}
		}
		file := strings.ToLower(filepath.Base(m.MovieFile.Path))
		if playing[file] {
			log.Printf("Archive: %s is playing, trying again later", name)
			continue
		}
		files, err := movieFiles(m.MovieFile.Path)
		if err != nil {
			log.Printf("Archive: %s: %v", name, err)
			continue
		}
		stem, other, err := a.archiveStem(m)
		if err != nil {
			log.Printf("Archive: %s: %v", name, err)
			continue
		}
		if a.Config.DryRun {
			log.Printf("[dry run] Archive: would copy %d file(s) of %s (%s) to %s as %q and remove it from Radarr", len(files), name, why, a.Config.MovieArchiveDir, stem)
			continue
		}
		if err := copyToArchive(files, filepath.Join(a.Config.MovieArchiveDir, stem)); err != nil {
			log.Printf("Archive: %s: %v", name, err)
			continue
		}
		// The copy can take minutes: ask again before the file goes. The next run finds the copy (archivedCopy).
		if now, err := a.playingFiles(); err != nil {
			log.Printf("Archive: %s copied, but can't tell whether it is playing, removing it later: %v", name, err)
			continue
		} else if now[file] {
			log.Printf("Archive: %s copied, but it is playing, removing it later", name)
			continue
		}
		if err := a.Radarr.do("DELETE", fmt.Sprintf("/api/v3/movie/%d?deleteFiles=true&addImportExclusion=true", m.ID), nil, nil); err != nil {
			log.Printf("Archive: %s copied, but removing it from Radarr failed: %v", name, err)
			continue
		}
		log.Printf("Archive: moved %s (%s) to %s as %q (%d file(s)); removed from Radarr with an exclusion", name, why, a.Config.MovieArchiveDir, stem, len(files))
		if other {
			a.mergeMu.Lock()
			if a.pendingMerges == nil {
				a.pendingMerges = map[int]time.Time{}
			}
			a.pendingMerges[m.TmdbID] = a.now()
			a.mergeMu.Unlock()
		}
		metrics.Inc("curator_actions_total", "action", "movie_archived")
	}
}

// archiveName is the archive path for f: the video (files[0]) becomes stem+ext, its subtitles keep their suffix after
// the video's old name (".en.srt").
func archiveName(files []string, f, stem string) string {
	old := strings.TrimSuffix(filepath.Base(files[0]), filepath.Ext(files[0]))
	return stem + strings.TrimPrefix(filepath.Base(f), old)
}

// copyToArchive copies a video and its subtitles into the archive as stem (a path without extension). An existing file
// of a different size is a name clash: nothing is copied then, so the owner can sort it out.
func copyToArchive(files []string, stem string) error {
	for _, f := range files {
		dst := archiveName(files, f, stem)
		st, err := os.Stat(f)
		if err != nil {
			return err
		}
		if d, err := os.Stat(dst); err == nil && d.Size() != st.Size() {
			return fmt.Errorf("%s already exists in the archive with a different size", filepath.Base(f))
		}
	}
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			return err
		}
		if err := copyFile(f, archiveName(files, f, stem), st.Size()); err != nil {
			return err
		}
	}
	return nil
}
