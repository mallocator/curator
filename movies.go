package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Movies tagged MOVIE_ARCHIVE_TAG (default "archive") in Radarr, or marked as favourite in Jellyfin by one of
// JELLYFIN_ARCHIVE_USERS, go into the archive: the movie file and its subtitles are copied into MOVIE_ARCHIVE_DIR
// (Video/Movies, one flat folder) under the archive name (archive_names.go: "<Title> (<Year>) [labels]", continuing
// the owner's series numbering), then the movie is deleted in Radarr with its download files and an import
// exclusion, so no list adds it again. A movie that is playing, or while Jellyfin or Plex doesn't say what it plays,
// waits for a later run, also while Plex can't list its library or Radarr is downloading another copy
// (movie_downloads.go). A film that already has a version in the archive gets
// its versions merged in Jellyfin once Jellyfin has scanned the new file.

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
		Title  string `json:"title"`
		TmdbID int    `json:"tmdbId"`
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

// archiveMark says why a movie is marked for the archive: its tag or a favourite in Jellyfin; "" when it isn't. A
// favourite that only may be this movie is an error (errUnclearFavorite).
func (a *App) archiveMark(m radarrMovie) (string, error) {
	tags, err := a.Radarr.TagMap()
	if err != nil {
		return "", err
	}
	for _, id := range m.Tags {
		if strings.EqualFold(tags[id], a.Config.MovieArchiveTag) {
			return "tagged " + a.Config.MovieArchiveTag, nil
		}
	}
	if a.Jellyfin != nil && len(a.Config.JellyfinArchiveUsers) > 0 {
		fav, err := a.Jellyfin.FavoriteMovies(a.Config.JellyfinArchiveUsers)
		if err != nil {
			return "", fmt.Errorf("jellyfin favourites: %w", err) // a ♥ must never be missed
		}
		movies := []radarrMovie{m}
		if len(fav.unidentified) > 0 && !fav.tmdb[m.TmdbID] { // the others tell whether such a favourite is this one
			movies = nil
			if err := a.Radarr.do("GET", "/api/v3/movie", nil, &movies); err != nil {
				return "", err
			}
		}
		marked, unclear := fav.inRadarr(movies)
		if marked[m.ID] {
			return "favourite in Jellyfin", nil
		}
		if f, ok := unclear[m.ID]; ok {
			return "", unclearFavorite(f)
		}
	}
	return "", nil
}

// archiveStem is the archive name of a Radarr movie (archive_names.go). A movie file that is in the archive already,
// because an earlier run copied it and then failed, keeps the name it has there. other reports that this is another
// version of a film in the archive. When Plex can't list its library, that is an error: the name or other would be a
// guess, and once the movie is archived nothing corrects it.
func (a *App) archiveStem(m radarrMovie) (stem string, other bool, err error) {
	title := cleanArchiveTitle(m.Title)
	if a.Plex != nil && m.Collection != nil && m.Collection.Title != "" {
		films, err := a.Plex.CollectionFilms(m.Collection.Title)
		if err != nil {
			return "", false, fmt.Errorf("can't tell its series in Plex, trying again later: %w", err)
		}
		if len(films) > 0 {
			all, err := a.collectionFilms(m.Collection.TmdbID)
			if err != nil {
				log.Printf("Archive: %s: radarr collection lookup: %v", m.Title, err)
			}
			title = seriesTitle(m.Title, m.TmdbID, m.Year, films, all)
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
		quality := resolutionLabel(m.MovieFile.Quality.Quality.Resolution)
		stem = archiveMovieStem(title, m.Year, append(labels, quality))
		for n := 2; archiveStemTaken(a.Config.MovieArchiveDir, stem); n++ {
			stem = archiveMovieStem(title, m.Year, append(labels, fmt.Sprintf("%s %d", quality, n)))
		}
		return stem, true, nil
	}
	if a.Plex == nil {
		return stem, false, nil
	}
	owned, err := a.Plex.CollectionMovies()
	if err != nil {
		return "", false, fmt.Errorf("can't tell whether Plex has it already, trying again later: %w", err)
	}
	return stem, owned[m.TmdbID], nil
}

// collectionFilms returns every film of a TMDB collection, also those Radarr doesn't have.
func (a *App) collectionFilms(tmdbID int) ([]collectionFilm, error) {
	var cols []struct {
		Movies []collectionFilm `json:"movies"`
	}
	if err := a.Radarr.do("GET", fmt.Sprintf("/api/v3/collection?tmdbId=%d", tmdbID), nil, &cols); err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, nil
	}
	return cols[0].Movies, nil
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

// pendingMerge is an archived movie file with another version in the archive, to be merged in Jellyfin.
type pendingMerge struct {
	TmdbID int       `json:"tmdb_id"`
	Since  time.Time `json:"since"`
}

// mergeLog persists the merges that wait for Jellyfin to scan the new file (MERGE_STATE_FILE).
type mergeLog struct {
	mu    sync.Mutex
	path  string
	items map[string]pendingMerge // by file name in the archive
}

func (a *App) mergeLog() *mergeLog {
	a.mergesOnce.Do(func() {
		a.merges = &mergeLog{path: a.Config.MergeStateFile, items: map[string]pendingMerge{}}
		readState("Archive", a.merges.path, &a.merges.items)
	})
	return a.merges
}

func (l *mergeLog) saveLocked() { writeState("Archive", l.path, l.items) }

// mergePendingVersions asks Jellyfin to merge the versions of recently archived films. An entry goes once a merge
// included its file, or after a day; a merge of only older versions doesn't finish it.
func (a *App) mergePendingVersions() {
	if a.Jellyfin == nil || a.Config.DryRun {
		return
	}
	l := a.mergeLog()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.items) == 0 {
		return
	}
	defer l.saveLocked()
	films := map[int]bool{}
	for _, p := range l.items {
		films[p.TmdbID] = true
	}
	for id := range films {
		merged, err := a.Jellyfin.MergeArchiveVersions(id, a.Config.MovieArchiveHostPath)
		if err != nil {
			log.Printf("Archive: jellyfin version merge for tmdb %d: %v", id, err)
		} else if len(merged) > 0 {
			log.Printf("Archive: merged %d versions of tmdb %d in Jellyfin", len(merged), id)
		}
		for _, path := range merged {
			delete(l.items, filepath.Base(path))
		}
	}
	for file, p := range l.items {
		if a.now().Sub(p.Since) > 24*time.Hour {
			log.Printf("Archive: giving up on merging %s in Jellyfin: not merged within a day", file)
			delete(l.items, file)
		}
	}
}

// videoFiles returns a movie's or episode's video and its subtitles: the video's name, a dot, then anything but an
// episode ("S01E01.en.srt", not "S01E010.en.srt" or "S01E01-E02.en.srt"). A folder can hold many videos, so a subtitle
// that fits another one's longer name ("S01E01.Extended.en.srt") is that one's.
func videoFiles(video string) ([]string, error) {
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
	files := []string{video}
	for _, e := range entries {
		name := e.Name()
		rest, ok := strings.CutPrefix(name, prefix)
		if ok && !e.IsDir() && slices.Contains(subtitleExts, strings.ToLower(filepath.Ext(name))) &&
			!releaseToken.MatchString("."+rest) &&
			!slices.ContainsFunc(longer, func(other string) bool { return strings.HasPrefix(name, other) }) {
			files = append(files, filepath.Join(filepath.Dir(video), name))
		}
	}
	return files, nil
}

// archivePick is a movie ArchiveMovies looks at: one to archive and why, or a favourite that can't be told apart.
type archivePick struct {
	movie   radarrMovie
	why     string
	unclear error
}

// ArchiveMovies moves the Radarr movies tagged for the archive. Runs every CHECK_INTERVAL.
func (a *App) ArchiveMovies() {
	if a.Radarr == nil || a.Config.MovieArchiveDir == "" {
		return
	}
	a.mergePendingVersions()
	picks, err := a.archivePicks()
	if err != nil {
		log.Printf("Archive: %v", err)
		return
	}
	playing := sync.OnceValues(a.playingFiles) // asked once per run, when there is a movie to archive
	for _, p := range picks {
		if p.unclear != nil {
			log.Printf("Archive: %s (%d): %v", p.movie.Title, p.movie.Year, p.unclear)
			continue
		}
		if err := a.archiveMovie(p.movie, p.why, playing); err != nil {
			log.Printf("Archive: can't tell what is playing, trying again later: %v", err)
			return
		}
	}
}

// archivePicks returns the movies tagged for the archive or marked as favourites in Jellyfin, in Radarr's order.
func (a *App) archivePicks() ([]archivePick, error) {
	tags, err := a.Radarr.TagMap()
	if err != nil {
		return nil, err
	}
	tagID := -1
	for id, label := range tags {
		if strings.EqualFold(label, a.Config.MovieArchiveTag) {
			tagID = id
		}
	}
	var favorites markedMovies
	if a.Jellyfin != nil && len(a.Config.JellyfinArchiveUsers) > 0 {
		if favorites, err = a.Jellyfin.FavoriteMovies(a.Config.JellyfinArchiveUsers); err != nil {
			log.Printf("Archive: jellyfin favourites: %v", err)
		}
	}
	if tagID < 0 && len(favorites.tmdb) == 0 && len(favorites.unidentified) == 0 {
		return nil, nil
	}
	var movies []radarrMovie
	if err := a.Radarr.do("GET", "/api/v3/movie", nil, &movies); err != nil {
		return nil, err
	}
	marked, unclear := favorites.inRadarr(movies)
	var picks []archivePick
	for _, m := range movies {
		if slices.Contains(m.Tags, tagID) {
			picks = append(picks, archivePick{movie: m, why: "tagged " + a.Config.MovieArchiveTag})
		} else if marked[m.ID] {
			picks = append(picks, archivePick{movie: m, why: "favourite in Jellyfin"})
		} else if f, ok := unclear[m.ID]; ok {
			picks = append(picks, archivePick{movie: m, unclear: unclearFavorite(f)})
		}
	}
	return picks, nil
}

// archiveMovie copies one movie to the archive, then removes it from Radarr. It logs what keeps this movie back; the
// error is playing's, which stops the whole run.
func (a *App) archiveMovie(m radarrMovie, why string, playing func() (map[string]bool, error)) error {
	name := fmt.Sprintf("%s (%d)", m.Title, m.Year)
	if !m.HasFile || m.MovieFile == nil {
		a.debugf("Archive: %s has no file yet", name)
		return nil
	}
	if err := a.deletable(m.MovieFile.Path); err != nil {
		log.Printf("Archive: refusing %s: %v", name, err)
		return nil
	}
	inUse, err := playing()
	if err != nil {
		return err
	}
	file := strings.ToLower(filepath.Base(m.MovieFile.Path))
	if inUse[file] {
		log.Printf("Archive: %s is playing, trying again later", name)
		return nil
	}
	if waits, err := a.archiveWaitsForDownload(name, m.ID); err != nil {
		log.Printf("Archive: %s: can't tell whether Radarr is downloading another copy, trying again later: %v", name, err)
		return nil
	} else if waits {
		return nil
	}
	files, err := videoFiles(m.MovieFile.Path)
	if err != nil {
		log.Printf("Archive: %s: %v", name, err)
		return nil
	}
	stem, other, err := a.archiveStem(m)
	if err != nil {
		log.Printf("Archive: %s: %v", name, err)
		return nil
	}
	if a.Config.DryRun {
		log.Printf("[dry run] Archive: would copy %d file(s) of %s (%s) to %s as %q and remove it from Radarr", len(files), name, why, a.Config.MovieArchiveDir, stem)
		return nil
	}
	if err := copyToArchive(files, filepath.Join(a.Config.MovieArchiveDir, stem)); err != nil {
		log.Printf("Archive: %s: %v", name, err)
		return nil
	}
	// The copy can take minutes: ask again before the file goes. The next run finds the copy (archivedCopy).
	if now, err := a.playingFiles(); err != nil {
		log.Printf("Archive: %s copied, but can't tell whether it is playing, removing it later: %v", name, err)
		return nil
	} else if now[file] {
		log.Printf("Archive: %s copied, but it is playing, removing it later", name)
		return nil
	}
	// What is left is stuck, or started during the copy, which is in the archive for good.
	if err := a.removeMovieDownloads(name, m.ID); err != nil {
		log.Printf("Archive: %s copied, but its download can't be removed, removing both later: %v", name, err)
		return nil
	}
	if other { // before the removal: once the movie is out of Radarr, no later run would note it
		l := a.mergeLog()
		l.mu.Lock()
		l.items[archiveName(files[:1], files[0], stem)] = pendingMerge{TmdbID: m.TmdbID, Since: a.now()}
		l.saveLocked()
		l.mu.Unlock()
	}
	if err := a.Radarr.do("DELETE", fmt.Sprintf("/api/v3/movie/%d?deleteFiles=true&addImportExclusion=true", m.ID), nil, nil); err != nil {
		log.Printf("Archive: %s copied, but removing it from Radarr failed: %v", name, err)
		return nil
	}
	a.setMovieWait(m.ID, movieWait{})
	log.Printf("Archive: moved %s (%s) to %s as %q (%d file(s)); removed from Radarr with an exclusion", name, why, a.Config.MovieArchiveDir, stem, len(files))
	metrics.Inc("curator_actions_total", "action", "movie_archived")
	return nil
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
			return fmt.Errorf("not copying %s: %s already exists in the archive with a different size", filepath.Base(f), filepath.Base(dst))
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
