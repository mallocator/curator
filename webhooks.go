package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// App wires the webhook server, the pending queue and the external services.
type App struct {
	Config   Config
	Queue    *Queue
	Sonarr   *Sonarr
	Qbt      *Qbittorrent
	Radarr   *Arr
	Simkl    *Simkl
	Seerr    *Seerr
	Plex     *Plex
	Jellyfin *Jellyfin
	Now      func() time.Time // for tests

	seen     *seenSet // watched marks the poll already handled (watched_poll.go)
	seenOnce sync.Once

	upgrades     *upgradeLog // upgrade search state (upgrade.go)
	upgradesOnce sync.Once
	groups       *groupStats // measured MB/min per release group (imports.go)
	groupsOnce   sync.Once

	simklBlocked     *simklBlocks // titles the Simkl sync blocked in Seerr (simkl_blocks.go)
	simklBlockedOnce sync.Once

	stalls     *stallClock // how long each torrent has gone without data (stalls.go)
	stallsOnce sync.Once

	seerrUpgrades     *seerrUpgradeLog // better versions through Seerr issues (seerr_upgrades.go)
	seerrUpgradesOnce sync.Once

	merges     *mergeLog // archived movies to merge in Jellyfin once it has scanned them (movies.go)
	mergesOnce sync.Once

	archiveWaits map[int]movieWait // movies for the archive that wait for a download (movie_downloads.go); only its loop uses it

	unmonitored unmonitoredEpisodes // episodes to read back in Sonarr (unmonitored.go)

	dryRunLogged map[string]bool // queue keys whose action a dry run has logged (policy.go); only ProcessDue uses it
}

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// WatchEvent is a finished viewing reported by Plex or Jellyfin.
type WatchEvent struct {
	Source  string // "plex" or "jellyfin"
	Type    string // "episode", "movie" or "video" (neither: logged, never queued)
	Series  string // episodes only
	Season  int
	Episode int
	Title   string // episode or movie title
	Year    int    // movies
	TmdbID  int    // movies, when the server reports it
	User    string // account that watched: Jellyfin user, Plex account title, "owner" (Plex poll); "" if unknown
}

// PlexWebhookPayload holds the fields of a Plex webhook we use.
type PlexWebhookPayload struct {
	Event   string `json:"event"`
	Account struct {
		Title string `json:"title"`
	} `json:"Account"`
	Metadata struct {
		Type             string `json:"type"`
		Title            string `json:"title"`
		Year             int    `json:"year"`
		GrandparentTitle string `json:"grandparentTitle"`
		ParentIndex      int    `json:"parentIndex"`
		Index            int    `json:"index"`
		// Plex sends "guid" (a string) next to "Guid"; without its own field encoding/json would put
		// "guid" into Guid (keys match case-insensitively) and reject every payload.
		PlexGUID string `json:"guid"`
		Guid     []struct {
			ID string `json:"id"` // "tmdb://603", "imdb://tt0133093"
		} `json:"Guid"`
	} `json:"Metadata"`
}

// plexTmdbID returns the TMDB id among Plex guids ("tmdb://603"), or 0.
func plexTmdbID(guids []string) int {
	for _, g := range guids {
		if v, ok := strings.CutPrefix(g, "tmdb://"); ok {
			if id, err := strconv.Atoi(v); err == nil {
				return id
			}
		}
	}
	return 0
}

// JellyfinWebhookPayload holds the fields of the Jellyfin Webhook plugin's default template we use.
type JellyfinWebhookPayload struct {
	Event       string `json:"Event"`
	ItemType    string `json:"ItemType"`
	MediaStatus struct {
		PlayedToCompletion bool `json:"PlayedToCompletion"`
	} `json:"MediaStatus"`
	PlayedToCompletion bool   `json:"PlayedToCompletion"` // top level in the plugin's default template
	NotificationType   string `json:"NotificationType"`
	Username           string `json:"NotificationUsername"`
	Title              string `json:"Name"`
	ItemID             string `json:"ItemId"`
	UserID             string `json:"UserId"`
	SeriesName         string `json:"SeriesName"`
	SeasonNumber       int    `json:"SeasonNumber"`
	EpisodeNumber      int    `json:"EpisodeNumber"`
	Year               int    `json:"Year"`
	ProviderTmdb       string `json:"Provider_tmdb"` // with "send all properties"
}

// MarkerData is the marker file format (kept compatible with the Tautulli-based version).
type MarkerData struct {
	FullTitle        string  `json:"full_title"`
	ParentMediaIndex int     `json:"parent_media_index"`
	MediaIndex       int     `json:"media_index"`
	WatchedStatus    float64 `json:"watched_status"`
	PercentComplete  int     `json:"percent_complete"`
}

func (a *App) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/plex", a.handlePlex)
	mux.HandleFunc("/jellyfin", a.handleJellyfin)
	// Sonarr/Radarr "Connect" webhooks (On Series/Movie Add): route new items right away.
	arrHook := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // the payload is unused; a broken body still triggers routing
		go a.Route()
		okResponse(w)
	}
	mux.HandleFunc("/sonarr", arrHook)
	mux.HandleFunc("/radarr", arrHook)
	mux.HandleFunc("/metrics", a.handleMetrics)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("/pending", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.Queue.Items())
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		// Older setups post both kinds to "/": tell them apart by content type.
		ct := r.Header.Get("Content-Type")
		switch {
		case strings.Contains(ct, "multipart/form-data"):
			a.handlePlex(w, r)
		case strings.Contains(ct, "application/json"):
			a.handleJellyfin(w, r)
		default:
			http.Error(w, "Unable to determine webhook type", http.StatusBadRequest)
		}
	})
	return mux
}

func (a *App) handlePlex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		http.Error(w, "Error parsing form", http.StatusBadRequest)
		return
	}
	var p PlexWebhookPayload
	if err := json.Unmarshal([]byte(r.FormValue("payload")), &p); err != nil {
		http.Error(w, "Error parsing payload", http.StatusBadRequest)
		return
	}
	// media.scrobble is Plex's "watched" event (sent once when playback passes the watched threshold).
	if p.Event != "media.scrobble" {
		a.debugf("Ignoring Plex event %s", p.Event)
		okResponse(w)
		return
	}
	switch p.Metadata.Type {
	case "episode":
		a.Watched(WatchEvent{Source: "plex", Type: "episode", Series: p.Metadata.GrandparentTitle,
			Season: p.Metadata.ParentIndex, Episode: p.Metadata.Index, Title: p.Metadata.Title, User: p.Account.Title})
	case "movie":
		e := movieOrEpisode("plex", p.Metadata.Title)
		e.User = p.Account.Title
		if e.Type == "movie" {
			var guids []string
			for _, g := range p.Metadata.Guid {
				guids = append(guids, g.ID)
			}
			e.Year, e.TmdbID = p.Metadata.Year, plexTmdbID(guids)
		}
		a.Watched(e)
	default:
		log.Printf("Ignoring Plex scrobble of %s (type %s)", p.Metadata.Title, p.Metadata.Type)
	}
	okResponse(w)
}

// movieOrEpisode turns a watched "movie" into an episode when its title is a release name ("Show S17E01 ..."):
// loose episode files in a download folder show up as movies in Jellyfin's mixed libraries and Plex movie libraries.
func movieOrEpisode(source, title string) WatchEvent {
	if show, season, episode, _, ok := parseRelease(title); ok && show != "" {
		return WatchEvent{Source: source, Type: "episode", Series: releaseShowName(title), Season: season, Episode: episode, Title: title}
	}
	return WatchEvent{Source: source, Type: "movie", Title: title}
}

// jellyfinItem is movieOrEpisode for a Jellyfin item: only a Movie is a movie. Jellyfin lists extras as Video, often with
// their film's title and year, and the TMDB id of an Episode is an episode's: either could match a film nobody watched.
// An episode's extra is a Video named after the episode; one that its title gives away doesn't count as the episode.
func jellyfinItem(itemType, title string) WatchEvent {
	e := movieOrEpisode("jellyfin", title)
	if e.Type == "movie" && itemType != "Movie" || itemType == "Video" && hasExtraSuffix(title) {
		return WatchEvent{Source: "jellyfin", Type: "video", Title: title}
	}
	return e
}

// extraSuffixes end the file names of extras (VideoExtraRules in Jellyfin's NamingOptions.cs).
var extraSuffixes = []string{"-trailer", ".trailer", "_trailer", "- trailer", "-sample", ".sample", "_sample", "- sample",
	"-scene", "-clip", "-interview", "-behindthescenes", "-deleted", "-deletedscene", "-featurette", "-short", "-extra", "-other"}

// hasExtraSuffix reports whether a title ends like an extra's file name, also numbered ("-deleted2").
func hasExtraSuffix(title string) bool {
	title = strings.ToLower(strings.TrimRight(title, "0123456789"))
	return slices.ContainsFunc(extraSuffixes, func(s string) bool { return strings.HasSuffix(title, s) })
}

// jellyfinWebhookItem is jellyfinItem for a webhook. The payload doesn't say whether a Video is an extra, and the title
// may not either (Jellyfin cuts it at the first release tag), so Jellyfin is asked. Without an answer the Video doesn't
// count: the watched poll finds a loose episode later, a deleted episode doesn't come back.
func (a *App) jellyfinWebhookItem(p JellyfinWebhookPayload) WatchEvent {
	e := jellyfinItem(p.ItemType, p.Title)
	if p.ItemType != "Video" || e.Type != "episode" || a.Jellyfin == nil {
		return e
	}
	extra, err := a.Jellyfin.isExtra(p.UserID, p.ItemID)
	if err != nil {
		log.Printf("Jellyfin: can't tell whether %s is an extra, leaving it to the watched poll: %v", p.Title, err)
	}
	if extra || err != nil {
		return WatchEvent{Source: "jellyfin", Type: "video", Title: p.Title}
	}
	return e
}

func (a *App) handleJellyfin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Error reading request body", http.StatusBadRequest)
		return
	}
	var p JellyfinWebhookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		http.Error(w, "Error parsing payload", http.StatusBadRequest)
		return
	}
	if p.Event != "playback.stop" && p.NotificationType != "PlaybackStop" {
		a.debugf("Ignoring Jellyfin event %s/%s", p.Event, p.NotificationType)
		okResponse(w)
		return
	}
	if !p.PlayedToCompletion && !p.MediaStatus.PlayedToCompletion {
		log.Printf("Jellyfin: playback of %s stopped before the end", p.Title)
		okResponse(w)
		return
	}
	switch {
	case p.ItemType == "Episode" && p.SeriesName != "":
		a.Watched(WatchEvent{Source: "jellyfin", Type: "episode", Series: p.SeriesName,
			Season: p.SeasonNumber, Episode: p.EpisodeNumber, Title: p.Title, User: p.Username})
	case p.ItemType == "Movie" || p.ItemType == "Video" || p.ItemType == "Episode":
		e := a.jellyfinWebhookItem(p)
		e.User = p.Username
		if e.Type == "movie" {
			e.Year = p.Year
			e.TmdbID, _ = strconv.Atoi(strings.TrimSpace(p.ProviderTmdb))
		}
		a.Watched(e)
	default:
		log.Printf("Jellyfin: ignoring %s (item type %s)", p.Title, p.ItemType)
	}
	okResponse(w)
}

// Watched records a finished viewing: marker file, and episodes (and movies, with MOVIE_DELETE_USERS) go into the
// grace-period queue.
func (a *App) Watched(e WatchEvent) { a.watchedAt(e, a.now()) }

// watchedAt is Watched for a viewing at a known time (the poll): the grace period counts from then.
func (a *App) watchedAt(e WatchEvent, at time.Time) {
	metrics.Inc("curator_watched_total", "source", e.Source)
	a.writeMarker(e)
	if e.Type == "episode" {
		if a.Queue.Add(e, at) {
			log.Printf("Queued %s S%02dE%02d (watched in %s by %s), due in %s", e.Series, e.Season, e.Episode, e.Source,
				watcherName(Watcher{User: e.User}), a.Config.GracePeriod)
		}
	}
	if e.Type == "movie" && len(a.Config.MovieDeleteUsers) > 0 && e.Title != "" {
		if a.Queue.Add(e, at) {
			it := PendingItem{Kind: "movie", Title: e.Title, Year: e.Year}
			log.Printf("Queued movie %s (watched in %s by %s), due in %s", it, e.Source, watcherName(Watcher{User: e.User}),
				a.Config.GracePeriod)
		}
	}
}

func (a *App) writeMarker(e WatchEvent) {
	if a.Config.OutputDir == "" {
		if e.Type == "episode" {
			log.Printf("Watched in %s: %s S%02dE%02d", e.Source, e.Series, e.Season, e.Episode)
		} else {
			log.Printf("Watched in %s: %s", e.Source, e.Title)
		}
		return
	}
	var name string
	m := MarkerData{WatchedStatus: 1, PercentComplete: 100}
	if e.Type == "episode" {
		m.FullTitle = e.Series + " - " + e.Title
		m.ParentMediaIndex, m.MediaIndex = e.Season, e.Episode
		name = fmt.Sprintf("%s - S%dE%d.json", m.FullTitle, e.Season, e.Episode)
	} else {
		m.FullTitle = e.Title
		name = e.Title + ".json"
	}
	// Titles are webhook input: replace the separators of every OS the release builds for, and Base keeps it one name.
	name = filepath.Base(strings.NewReplacer("/", "-", `\`, "-").Replace(name))
	if !filepath.IsLocal(name) {
		log.Printf("Skipped marker with an unsafe name: %q", name)
		return
	}
	data, _ := json.MarshalIndent(m, "", "  ")
	if err := os.MkdirAll(a.Config.OutputDir, 0755); err != nil {
		log.Printf("Error creating output directory: %v", err)
		return
	}
	// os.Root refuses a name that leaves OutputDir, also through a symlink in it.
	root, err := os.OpenRoot(a.Config.OutputDir)
	if err != nil {
		log.Printf("Error opening output directory: %v", err)
		return
	}
	defer func() { _ = root.Close() }()
	if err := root.WriteFile(name, data, 0644); err != nil {
		log.Printf("Error writing marker %s: %v", name, err)
		return
	}
	log.Printf("Watched in %s: %s", e.Source, name)
}

func (a *App) debugf(format string, args ...any) {
	if a.Config.Debug {
		log.Printf(format, args...)
	}
}

func okResponse(w http.ResponseWriter) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}
