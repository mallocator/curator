package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"
)

// WatchedPoll is the safety net for missed webhooks: it asks Jellyfin (every user) and Plex (the owner's account)
// which episodes are marked watched, and queues those marked since WATCHED_LOOKBACK that it hasn't seen yet.
// A server's watched mark is the truth, so an episode marked watched by hand counts too, and a viewing on one server
// counts without waiting for WatchState to sync it to the other.
//
// Safeguards: a server's first run only records what is already marked (baseline, nothing queued), and lasts until all
// its requests in one poll succeeded, so marks it couldn't report yet aren't taken for new ones; a mark that is already
// older than WATCHED_MAX_AGE when it first shows up is a synced one (WatchState copies the original date, often hours
// or days later, and has copied wrong marks) and is ignored; and a poll finding more than WATCHED_BURST_MAX new marks
// (a mass sync or a "mark season watched") queues none of them, so a faulty sync can't trigger mass deletion.
// MaxAge must cover a long playback, because Jellyfin dates a viewing from its start. Deletion rules are unchanged:
// Sonarr tag, then the grace period.
//
// Movies are polled too, because the servers show a loose episode file as a movie (movieOrEpisode): it counts as the
// episode. Real movies count only with MOVIE_DELETE_USERS (movie_cleanup.go); without it they are dropped first, so
// they don't add to the burst.
func (a *App) WatchedPoll() {
	since := a.now().Add(-a.Config.WatchedLookback)
	var found []polledWatch
	answered := map[string]bool{}
	ask := func(server string, requests ...func(time.Time) ([]polledWatch, error)) {
		answered[server] = true
		for _, request := range requests {
			w, err := request(since)
			if err != nil {
				log.Printf("Watched poll: %v", err)
				answered[server] = false
			}
			found = append(found, w...)
		}
	}
	if a.Jellyfin != nil {
		ask("jellyfin", a.Jellyfin.PlayedEpisodes, a.Jellyfin.PlayedMoviesSince)
	}
	if a.Plex != nil {
		ask("plex", a.Plex.WatchedEpisodes, a.Plex.WatchedMovies)
	}
	seen := a.seenWatched()
	baseline := map[string]int{} // marks recorded per server in its first run
	for _, server := range polledServers {
		if seen.Has(firstRunKey(server)) {
			baseline[server] = 0
		}
	}
	var fresh, stale []polledWatch
	for _, w := range found {
		if w.Movie {
			if e := movieOrEpisode(w.Source, w.Title); e.Type == "episode" {
				w.Movie, w.Series, w.Season, w.Episode = false, e.Series, e.Season, e.Episode
			} else if len(a.Config.MovieDeleteUsers) == 0 {
				continue
			}
		}
		if seen.Has(w.key()) {
			continue
		}
		seen.Add(w.key(), w.At)
		if _, first := baseline[w.Source]; first {
			baseline[w.Source]++
		} else if w.At.Before(a.now().Add(-a.Config.WatchedMaxAge)) {
			stale = append(stale, w)
		} else {
			fresh = append(fresh, w)
		}
	}
	for _, w := range stale {
		log.Printf("Watched poll: ignoring %s: marked %s ago, probably synced from the other server", w, a.now().Sub(w.At).Round(time.Minute))
	}
	metrics.Add("curator_watched_poll_stale_total", float64(len(stale)))
	for server := range baseline {
		if answered[server] {
			seen.Remove(firstRunKey(server))
		} else {
			seen.Add(firstRunKey(server), a.now()) // today's date keeps it from being pruned
		}
	}
	seen.Prune(since.Add(-24 * time.Hour))
	if err := seen.Save(); err != nil {
		log.Printf("Watched poll: saving %s: %v", seen.path, err)
		for server := range baseline {
			seen.Add(firstRunKey(server), a.now()) // a first run is over once its marks are saved
		}
	}
	for server, recorded := range baseline {
		if complete, polled := answered[server]; complete {
			log.Printf("Watched poll: first run for %s, recorded %d watched marks since %s as known (nothing queued)", server, recorded, since.Format(time.RFC3339))
		} else if polled {
			log.Printf("Watched poll: %s didn't answer in full; its marks are only recorded as known until it does (%d now)", server, recorded)
		}
	}
	if len(fresh) > a.Config.WatchedBurstMax {
		log.Printf("Watched poll: %d new watched marks at once (more than %d), probably a sync; not queuing them:", len(fresh), a.Config.WatchedBurstMax)
		for _, w := range fresh {
			log.Printf("  held: %s", w)
		}
		metrics.Add("curator_watched_poll_held_total", float64(len(fresh)))
		return
	}
	for _, w := range fresh {
		if w.Movie {
			a.watchedAt(WatchEvent{Source: w.Source + "-poll", Type: "movie", Title: w.Title, Year: w.Year,
				TmdbID: w.TmdbID, User: w.User}, w.At)
			continue
		}
		a.watchedAt(WatchEvent{Source: w.Source + "-poll", Type: "episode", Series: w.Series, Season: w.Season,
			Episode: w.Episode, Title: w.Title, User: w.User}, w.At)
	}
}

// polledWatch is an episode or movie a server reports as watched.
type polledWatch struct {
	Source  string // "jellyfin" or "plex"
	User    string
	ItemID  string
	Movie   bool
	Series  string
	Season  int
	Episode int
	Title   string
	Year    int       // movies
	TmdbID  int       // movies
	At      time.Time // when it was played or marked watched
}

// key identifies one watched mark; watching the episode again later is a new mark.
func (w polledWatch) key() string {
	return fmt.Sprintf("%s|%s|%s|%d", w.Source, w.User, w.ItemID, w.At.Unix())
}

func (w polledWatch) String() string {
	if w.Movie {
		return fmt.Sprintf("%s (%d) (%s %s, %s)", w.Title, w.Year, w.Source, w.User, w.At.Format("2006-01-02 15:04"))
	}
	return fmt.Sprintf("%s S%02dE%02d (%s %s, %s)", w.Series, w.Season, w.Episode, w.Source, w.User, w.At.Format("2006-01-02 15:04"))
}

// PlayedEpisodes returns the episodes each Jellyfin user marked played since the given time. One without a series (a
// loose file) counts when its title names the episode. It is never taken for a movie: its TMDB id is an episode's, and
// could be another film's.
func (j *Jellyfin) PlayedEpisodes(since time.Time) ([]polledWatch, error) {
	var users []struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
	}
	if err := j.get("/Users", &users); err != nil {
		return nil, err
	}
	var out []polledWatch
	for _, u := range users {
		for start := 0; ; start += 100 {
			var page struct {
				Items []struct {
					ID         string `json:"Id"`
					Name       string `json:"Name"`
					SeriesName string `json:"SeriesName"`
					Season     int    `json:"ParentIndexNumber"`
					Episode    int    `json:"IndexNumber"`
					UserData   struct {
						LastPlayedDate string `json:"LastPlayedDate"`
					} `json:"UserData"`
				} `json:"Items"`
			}
			q := url.Values{"Recursive": {"true"}, "IncludeItemTypes": {"Episode"}, "IsPlayed": {"true"},
				"SortBy": {"DatePlayed"}, "SortOrder": {"Descending"}, "EnableUserData": {"true"},
				"StartIndex": {strconv.Itoa(start)}, "Limit": {"100"}}
			if err := j.get("/Users/"+u.ID+"/Items?"+q.Encode(), &page); err != nil {
				return out, err
			}
			older := false
			for _, it := range page.Items {
				at, err := time.Parse(time.RFC3339Nano, it.UserData.LastPlayedDate)
				if err != nil {
					continue // marked played without a date: can't tell when, so it can't be "new"
				}
				if at.Before(since) {
					older = true
					break
				}
				if it.SeriesName == "" {
					e := movieOrEpisode("jellyfin", it.Name)
					if e.Type != "episode" {
						continue
					}
					it.SeriesName, it.Season, it.Episode = e.Series, e.Season, e.Episode
				}
				out = append(out, polledWatch{Source: "jellyfin", User: u.Name, ItemID: it.ID, Series: it.SeriesName,
					Season: it.Season, Episode: it.Episode, Title: it.Name, At: at})
			}
			if older || len(page.Items) < 100 {
				break
			}
		}
	}
	return out, nil
}

// PlayedMoviesSince returns the movies each Jellyfin user marked played since the given time, with the loose episode
// files Jellyfin lists as a plain Video. Other Videos, such as a film's extras, are left out (jellyfinItem).
func (j *Jellyfin) PlayedMoviesSince(since time.Time) ([]polledWatch, error) {
	var users []struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
	}
	if err := j.get("/Users", &users); err != nil {
		return nil, err
	}
	var out []polledWatch
	for _, u := range users {
		var page struct {
			Items []struct {
				ID          string            `json:"Id"`
				Type        string            `json:"Type"`
				Name        string            `json:"Name"`
				Year        int               `json:"ProductionYear"`
				ProviderIds map[string]string `json:"ProviderIds"`
				UserData    struct {
					LastPlayedDate string `json:"LastPlayedDate"`
				} `json:"UserData"`
			} `json:"Items"`
		}
		q := url.Values{"Recursive": {"true"}, "IncludeItemTypes": {"Movie,Video"}, "IsPlayed": {"true"},
			"SortBy": {"DatePlayed"}, "SortOrder": {"Descending"}, "EnableUserData": {"true"}, "Fields": {"ProviderIds"},
			"Limit": {"100"}}
		if err := j.get("/Users/"+u.ID+"/Items?"+q.Encode(), &page); err != nil {
			return out, err
		}
		for _, it := range page.Items {
			at, err := time.Parse(time.RFC3339Nano, it.UserData.LastPlayedDate)
			if err != nil {
				continue
			}
			if at.Before(since) {
				break
			}
			if jellyfinItem(it.Type, it.Name).Type == "video" {
				continue
			}
			out = append(out, polledWatch{Source: "jellyfin", User: u.Name, ItemID: it.ID, Movie: true, Title: it.Name,
				Year: it.Year, TmdbID: tmdbID(it.ProviderIds), At: at})
		}
	}
	return out, nil
}

// plexProgress tells a finished viewing from a started one: Plex sets lastViewedAt as soon as playback starts.
type plexProgress struct {
	ViewCount  int   `json:"viewCount"`  // finished viewings
	ViewOffset int64 `json:"viewOffset"` // where playback stopped, in ms; Plex drops it once the item is finished
}

// finished reports whether the latest viewing was finished: a finished item with an offset is being watched again.
func (p plexProgress) finished() bool {
	return p.ViewCount > 0 && p.ViewOffset == 0
}

// WatchedMovies returns the movies the Plex owner account finished since the given time.
func (p *Plex) WatchedMovies(since time.Time) ([]polledWatch, error) {
	var sections struct {
		MediaContainer struct {
			Directory []struct {
				Key  string `json:"key"`
				Type string `json:"type"`
			} `json:"Directory"`
		} `json:"MediaContainer"`
	}
	if err := p.get("/library/sections", &sections); err != nil {
		return nil, err
	}
	var out []polledWatch
	for _, d := range sections.MediaContainer.Directory {
		if d.Type != "movie" {
			continue
		}
		var items struct {
			MediaContainer struct {
				Metadata []struct {
					RatingKey  string `json:"ratingKey"`
					Type       string `json:"type"`
					Title      string `json:"title"`
					Year       int    `json:"year"`
					LastViewed int64  `json:"lastViewedAt"`
					plexProgress
					PlexGUID string `json:"guid"` // keeps "guid" (a string) out of Guid, see PlexWebhookPayload
					Guid     []struct {
						ID string `json:"id"`
					} `json:"Guid"`
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		path := fmt.Sprintf("/library/sections/%s/all?type=1&includeGuids=1&sort=lastViewedAt:desc&lastViewedAt%%3E%%3E=%d", d.Key, since.Unix())
		if err := p.get(path, &items); err != nil {
			return out, err
		}
		for _, m := range items.MediaContainer.Metadata {
			if m.LastViewed == 0 || !m.finished() || m.Type != "movie" {
				continue
			}
			var guids []string
			for _, g := range m.Guid {
				guids = append(guids, g.ID)
			}
			out = append(out, polledWatch{Source: "plex", User: "owner", ItemID: m.RatingKey, Movie: true, Title: m.Title,
				Year: m.Year, TmdbID: plexTmdbID(guids), At: time.Unix(m.LastViewed, 0)})
		}
	}
	return out, nil
}

// WatchedEpisodes returns the episodes the Plex owner account (the tokenless local API) finished since the given time.
// Other Plex accounts are covered by the media.scrobble webhook.
func (p *Plex) WatchedEpisodes(since time.Time) ([]polledWatch, error) {
	var sections struct {
		MediaContainer struct {
			Directory []struct {
				Key  string `json:"key"`
				Type string `json:"type"`
			} `json:"Directory"`
		} `json:"MediaContainer"`
	}
	if err := p.get("/library/sections", &sections); err != nil {
		return nil, err
	}
	var out []polledWatch
	for _, d := range sections.MediaContainer.Directory {
		if d.Type != "show" {
			continue
		}
		var items struct {
			MediaContainer struct {
				Metadata []struct {
					RatingKey  string `json:"ratingKey"`
					Title      string `json:"title"`
					Series     string `json:"grandparentTitle"`
					Season     int    `json:"parentIndex"`
					Episode    int    `json:"index"`
					LastViewed int64  `json:"lastViewedAt"`
					plexProgress
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		path := fmt.Sprintf("/library/sections/%s/all?type=4&sort=lastViewedAt:desc&lastViewedAt%%3E%%3E=%d", d.Key, since.Unix())
		if err := p.get(path, &items); err != nil {
			return out, err
		}
		for _, m := range items.MediaContainer.Metadata {
			if m.LastViewed == 0 || !m.finished() || m.Series == "" {
				continue
			}
			out = append(out, polledWatch{Source: "plex", User: "owner", ItemID: m.RatingKey, Series: m.Series,
				Season: m.Season, Episode: m.Episode, Title: m.Title, At: time.Unix(m.LastViewed, 0)})
		}
	}
	return out, nil
}

// polledServers are the values of polledWatch.Source.
var polledServers = []string{"jellyfin", "plex"}

// firstRunKey is in the seen set as long as the server's first run isn't over. A file without it, such as one from
// before first runs were kept per server, means that it is over.
func firstRunKey(server string) string { return "first run|" + server }

// seenSet remembers the watched marks already handled (key -> unix time of the mark), persisted next to the queue.
type seenSet struct {
	mu    sync.Mutex
	path  string
	marks map[string]int64
}

func (a *App) seenWatched() *seenSet {
	a.seenOnce.Do(func() {
		a.seen = &seenSet{path: a.Config.WatchedSeenFile, marks: map[string]int64{}}
		var marks map[string]int64
		data, err := os.ReadFile(a.seen.path)
		if err == nil {
			err = json.Unmarshal(data, &marks)
		}
		if err == nil && marks == nil {
			err = errors.New("the file holds null instead of the known marks")
		}
		if err == nil {
			a.seen.marks = marks
			return
		}
		for _, server := range polledServers {
			a.seen.Add(firstRunKey(server), a.now())
		}
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("Watched poll: reading %s: %v; recording the current marks as known, as on a first run", a.seen.path, err)
		}
	})
	return a.seen
}

func (s *seenSet) Has(k string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.marks[k]
	return ok
}

func (s *seenSet) Add(k string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marks[k] = at.Unix()
}

func (s *seenSet) Remove(k string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.marks, k)
}

func (s *seenSet) Prune(before time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, t := range s.marks {
		if t < before.Unix() {
			delete(s.marks, k)
		}
	}
}

func (s *seenSet) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.Marshal(s.marks)
	if err != nil {
		return err
	}
	return replaceFile(s.path, data, 0o644)
}
