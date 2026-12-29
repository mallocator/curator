package main

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
)

// Movies are deleted after watching (v2.18, owner 2026-10-29: "if I don't decide to archive it within 24 hours
// after watching, it can go"). A watched movie is queued like an episode; once the grace period has passed it is
// deleted through Radarr, files and all, with an import exclusion so no list or search brings it back. Only movies
// in the folders of MOVIE_DELETE_USERS (USER_FOLDERS keys) are touched, and only after that folder's owner watched
// them (WATCHERS, owners.go). Kept instead:
//   - movies tagged MOVIE_ARCHIVE_TAG or ♥'d by JELLYFIN_ARCHIVE_USERS (ArchiveMovies copies those to the archive),
//   - movies that may be ♥'d: Jellyfin has no TMDB id for the favourite and it fits several (they stay queued),
//   - movies Radarr doesn't manage (the archive, manual downloads),
//   - a movie that is playing when it comes due, or while Jellyfin or Plex doesn't say what it plays (retried on the
//     next run).
//
// Another copy that Radarr is still downloading goes with the movie (removeMovieDownloads).

// errPlaying keeps a queue entry without counting a failed attempt: the file is being played right now, or may be.
var errPlaying = errors.New("playing right now")

// waitWhilePlaying returns errPlaying if Jellyfin or Plex is playing one of the item's files, or doesn't say.
func (a *App) waitWhilePlaying(it PendingItem, paths ...string) error {
	playing, err := a.playingFiles()
	if err != nil {
		log.Printf("%s: can't tell whether it is playing, trying again later: %v", it, err)
		return errPlaying
	}
	for _, p := range paths {
		if playing[strings.ToLower(filepath.Base(p))] {
			a.debugf("%s: %s is playing, trying again later", it, p)
			return errPlaying
		}
	}
	return nil
}

// movieDeleteUser reports whether user (a USER_FOLDERS key) has movie deletion on.
func (a *App) movieDeleteUser(user string) bool {
	return slices.ContainsFunc(a.Config.MovieDeleteUsers, func(u string) bool { return a.meansUser(u, user) })
}

// findRadarrMovie returns the Radarr movie a queued movie refers to: by TMDB id, else by title (sameShow) and year when
// exactly one movie matches. nil if Radarr doesn't have it. Without a year from the server, the one in the title counts:
// it is the film's year, or part of its real title.
func findRadarrMovie(movies []radarrMovie, it PendingItem) *radarrMovie {
	if it.TmdbID != 0 {
		for i := range movies {
			if movies[i].TmdbID == it.TmdbID {
				return &movies[i]
			}
		}
		return nil
	}
	var found *radarrMovie
	title, titleYear := splitYear(it.Title)
	for i := range movies {
		m := &movies[i]
		name, nameYear := splitYear(m.Title)
		if !sameShow(name, title) || (it.Year != 0 && m.Year != it.Year) {
			continue
		}
		if it.Year == 0 && titleYear != 0 && m.Year != titleYear && nameYear != titleYear {
			continue
		}
		if found != nil {
			return nil // ambiguous: keep both
		}
		found = m
	}
	return found
}

// applyMovie handles one due movie. done=true: it can leave the queue.
func (a *App) applyMovie(it PendingItem) (bool, error) {
	if a.Radarr == nil || len(a.Config.MovieDeleteUsers) == 0 {
		return true, nil
	}
	var movies []radarrMovie
	if err := a.Radarr.do("GET", "/api/v3/movie", nil, &movies); err != nil {
		return false, err
	}
	m := findRadarrMovie(movies, it)
	if m == nil {
		log.Printf("%s: not in Radarr (archive or manual download), keeping", it)
		return true, nil
	}
	if !m.HasFile || m.MovieFile == nil {
		a.debugf("%s: no file in Radarr", it)
		return true, nil
	}
	path := m.MovieFile.Path
	if why, err := a.archiveMark(*m); err != nil {
		return false, err
	} else if why != "" {
		log.Printf("%s: %s, keeping it for the archive", it, why)
		return true, nil
	}
	owner := a.folderUser(path, a.Config.MovieSubdir)
	if owner == "" || !a.movieDeleteUser(owner) {
		log.Printf("%s: keeping %s: not in a folder with movie deletion (MOVIE_DELETE_USERS)", it, path)
		return true, nil
	}
	if len(a.Config.Watchers) == 0 || len(it.Watchers) == 0 {
		log.Printf("%s: keeping %s: can't tell who watched it (WATCHERS)", it, path)
		return true, nil
	}
	if err := a.ownerKeeps(it, path); err != nil {
		return false, err
	}
	if err := a.waitWhilePlaying(it, path); err != nil {
		return false, err
	}
	if err := a.deletable(path); err != nil {
		log.Printf("%s: refusing to delete: %v", it, err)
		return true, nil
	}
	if err := a.removeMovieDownloads(it.String(), m.ID); err != nil {
		return false, err
	}
	if a.Config.DryRun {
		log.Printf("[dry run] %s: would delete %s and remove the movie from Radarr with an exclusion", it, path)
		return false, errDryRun
	}
	if err := a.Radarr.do("DELETE", fmt.Sprintf("/api/v3/movie/%d?deleteFiles=true&addImportExclusion=true", m.ID), nil, nil); err != nil {
		return false, err
	}
	log.Printf("%s: watched, not archived: deleted %s and removed it from Radarr with an exclusion", it, path)
	metrics.Inc("curator_actions_total", "action", "movie_deleted")
	metrics.Add("curator_freed_bytes_total", float64(m.MovieFile.Size))
	return true, nil
}
