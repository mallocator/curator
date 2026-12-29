package main

import (
	"fmt"
	"log"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Sonarr's series refresh writes back the episodes it read when it started. An unmonitor call in between is lost: the
// watched episode is monitored again, without a file, and gets downloaded again (CUR-174). So curator reads the
// episodes it unmonitored back on the following checks.

// unmonitorCheckFor is how long an episode is read back: longer than a refresh takes (2 minutes for 1,000 episodes).
const unmonitorCheckFor = 30 * time.Minute

// unmonitoredEpisodes holds the episodes to read back: Sonarr's id -> when curator unmonitored it. It is kept in
// memory only: a restart within that half hour skips the check.
type unmonitoredEpisodes struct {
	mu sync.Mutex
	at map[int]time.Time
}

func (u *unmonitoredEpisodes) add(ids []int, at time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.at == nil {
		u.at = map[int]time.Time{}
	}
	for _, id := range ids {
		u.at[id] = at
	}
}

func (u *unmonitoredEpisodes) remove(id int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.at, id)
}

// all returns a copy.
func (u *unmonitoredEpisodes) all() map[int]time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	return maps.Clone(u.at)
}

// unmonitorNamed unmonitors the episodes that lose their file when curator removes path, a video found by name: a
// monitored episode without a file is downloaded again (CUR-177). An episode with another file in Sonarr stays
// monitored. It does nothing for a show Sonarr doesn't have.
func (a *App) unmonitorNamed(it PendingItem, show watchedShow, path string) error {
	if show.SeriesID == 0 {
		return nil
	}
	ids, err := a.monitoredInFile(show.SeriesID, path)
	if err == nil && len(ids) > 0 {
		err = a.Sonarr.Unmonitor(ids)
	}
	if err != nil {
		return fmt.Errorf("keeping %s until Sonarr stops monitoring the episode: %w", path, err)
	}
	if len(ids) > 0 {
		a.unmonitored.add(ids, a.now())
		log.Printf("%s: unmonitored %d episode(s) of %s in Sonarr", it, len(ids), path)
	}
	return nil
}

// monitoredInFile returns the ids of the series' monitored episodes that the name of path covers and for which Sonarr
// has no file, or path itself.
func (a *App) monitoredInFile(seriesID int, path string) ([]int, error) {
	_, season, _, _, _ := parseRelease(filepath.Base(path))
	eps, err := a.Sonarr.SeasonEpisodes(seriesID, season)
	if err != nil {
		return nil, err
	}
	return a.onlyInFile(slices.DeleteFunc(eps, func(e SonarrEpisode) bool { return !e.Monitored }), path)
}

// onlyInFile returns the ids of the episodes that the name of path covers and for which Sonarr has no file, or path
// itself.
func (a *App) onlyInFile(eps []SonarrEpisode, path string) ([]int, error) {
	_, season, first, last, _ := parseRelease(filepath.Base(path))
	var ids []int
	for _, e := range eps {
		if e.SeasonNumber != season || e.EpisodeNumber < first || e.EpisodeNumber > last {
			continue
		}
		if e.HasFile && e.EpisodeFileID != 0 {
			file, err := a.Sonarr.EpisodeFile(e.EpisodeFileID)
			if err != nil {
				return nil, err
			}
			if filepath.Clean(file.Path) != filepath.Clean(path) {
				continue
			}
		}
		ids = append(ids, e.ID)
	}
	return ids, nil
}

// CheckUnmonitored unmonitors the episodes again that Sonarr monitors again shortly after curator unmonitored them.
// It does so once per episode: after that, one that is monitored again was the owner's choice. An episode is read back
// at least once after unmonitorCheckFor; while Sonarr doesn't answer, it stays on the list.
func (a *App) CheckUnmonitored() {
	episodes := a.unmonitored.all()
	for _, id := range slices.Sorted(maps.Keys(episodes)) {
		again, err := a.unmonitorAgain(id)
		if err != nil && !isNotFound(err) {
			log.Printf("Checking that Sonarr episode %d stays unmonitored: %v (will retry)", id, err)
			continue
		}
		if again {
			log.Printf("Sonarr monitored episode %d again after curator unmonitored it, probably a series refresh: unmonitored it again", id)
		}
		if again || err != nil || a.now().Sub(episodes[id]) >= unmonitorCheckFor {
			a.unmonitored.remove(id)
		}
	}
}

// unmonitorAgain unmonitors the episode if Sonarr monitors it, and reports whether it did.
func (a *App) unmonitorAgain(id int) (bool, error) {
	var ep SonarrEpisode
	if err := a.Sonarr.do("GET", fmt.Sprintf("/api/v3/episode/%d", id), nil, &ep); err != nil || !ep.Monitored {
		return false, err
	}
	err := a.Sonarr.Unmonitor([]int{id})
	return err == nil, err
}
