package main

import (
	"fmt"
	"path/filepath"
	"strings"
)

// The archive (Video/Series, Video/Anime, Video/Movies) belongs to the owner: nothing automatic deletes or moves files
// there. inArchive names the archive directory or PROTECTED_DIRS entry that contains path; routing, the
// upgrade search, import checks and better versions leave those items alone (an upgrade deletes the old file).
func (a *App) inArchive(path string) (dir string, ok bool) {
	for _, d := range append([]string{a.Config.ArchiveDir, a.Config.AnimeArchiveDir, a.Config.MovieArchiveDir}, a.Config.ProtectedDirs...) {
		if d != "" && within(filepath.Clean(path), d) {
			return d, true
		}
	}
	return "", false
}

// Every deletion curator makes, directly or through Sonarr/Radarr/qBittorrent, first passes deletable: the path must
// be below one of DELETE_ROOTS (the downloads share) and outside the archive (inArchive).
func (a *App) deletable(path string) error {
	p := filepath.Clean(path)
	if d, ok := a.inArchive(p); ok {
		return fmt.Errorf("%s is in the archive (%s), which only the owner changes", p, d)
	}
	if len(a.Config.DeleteRoots) == 0 {
		return fmt.Errorf("%s: DELETE_ROOTS names no folder, so curator deletes nowhere", p)
	}
	for _, r := range a.Config.DeleteRoots {
		if within(p, r) {
			return nil
		}
	}
	return fmt.Errorf("%s is outside %s, the only places curator deletes in", p, strings.Join(a.Config.DeleteRoots, ", "))
}

// within says whether p is dir or below it; "/" contains every absolute path.
func within(p, dir string) bool {
	dir = filepath.Clean(dir)
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}
