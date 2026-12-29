package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Simkl sync: dropped movies and dropped shows are hidden using Seerr's blocklist (it also refuses requests).
// Shows being watched, on hold or completed stay requestable, so their next seasons can be requested; blocks
// from the earlier policy are removed. A title curator blocked is unblocked once it is on no list (simkl_blocks.go).
// Completed movies remain requestable, including ones watched in the cinema.
// A watched mark is history, not an instruction to reject future downloads.
// The collection rule still avoids automatic duplicates of movies already owned.
// Downloading from Simkl lists is done by Sonarr/Radarr's own Simkl import lists.
// Auth: Simkl OAuth2 token file (device login once), renewed with its refresh token before it expires.

const simklServer = "api.simkl.com:443" // simklAPI's host:port, the default INTERNET_CHECK

var (
	simklAPI   = "https://api.simkl.com"
	hideMovies = map[string]bool{"dropped": true}
	hideShows  = map[string]bool{"dropped": true}
	wantMovies = map[string]bool{"plantowatch": true, "watching": true}
)

type simklToken struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	ObtainedAt   int64  `json:"obtained_at"`
	TokenType    string `json:"token_type,omitempty"`
	Scope        string `json:"scope,omitempty"`
}

type simklIDs struct {
	TMDB json.Number `json:"tmdb"`
}

type simklItem struct {
	Status        string `json:"status"`
	LastWatchedAt string `json:"last_watched_at"`
	AnimeType     string `json:"anime_type"` // anime entries only; "movie" is a film
	Movie         *struct {
		Title string   `json:"title"`
		IDs   simklIDs `json:"ids"`
	} `json:"movie"`
	Show *struct {
		Title string   `json:"title"`
		IDs   simklIDs `json:"ids"`
	} `json:"show"`
}

type simklAll struct {
	Movies []simklItem `json:"movies"`
	Shows  []simklItem `json:"shows"`
	Anime  []simklItem `json:"anime"`
}

type mediaKey struct {
	Type string // "movie" or "tv"
	TMDB int
}

// Simkl is a minimal client for the Simkl API with a self-renewing OAuth2 token.
type Simkl struct {
	ClientID  string
	TokenFile string
	Client    *http.Client
	Now       func() time.Time
}

func NewSimkl(clientID, tokenFile string) *Simkl {
	return &Simkl{ClientID: clientID, TokenFile: tokenFile, Client: &http.Client{Timeout: 120 * time.Second}, Now: time.Now}
}

// token returns a valid access token, renewing it when less than a day is left.
func (s *Simkl) token() (string, error) {
	data, err := os.ReadFile(s.TokenFile)
	if err != nil {
		return "", fmt.Errorf("simkl token file: %w", err)
	}
	var t simklToken
	if err := json.Unmarshal(data, &t); err != nil {
		return "", fmt.Errorf("simkl token file: %w", err)
	}
	expires := time.Unix(t.ObtainedAt+t.ExpiresIn, 0)
	if t.AccessToken != "" && s.Now().Before(expires.Add(-24*time.Hour)) {
		return t.AccessToken, nil
	}
	if t.RefreshToken == "" {
		return "", errors.New("simkl token expired and no refresh token: sign in again")
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t.RefreshToken}, "client_id": {s.ClientID}}
	req, _ := http.NewRequestWithContext(context.Background(), "POST", simklAPI+"/oauth2/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("simkl-api-key", s.ClientID)
	resp, err := s.Client.Do(req)
	if err != nil {
		return "", fmt.Errorf("simkl token refresh: %w", err)
	}
	defer resp.Body.Close()
	if !isSuccess(resp.StatusCode) {
		return "", fmt.Errorf("simkl token refresh: %s", resp.Status)
	}
	var nt simklToken
	if err := json.NewDecoder(resp.Body).Decode(&nt); err != nil || nt.AccessToken == "" {
		return "", fmt.Errorf("simkl token refresh: bad response")
	}
	if nt.RefreshToken == "" {
		nt.RefreshToken = t.RefreshToken
	}
	nt.ObtainedAt = s.Now().Unix()
	out, _ := json.Marshal(nt)
	if err := replaceFile(s.TokenFile, out, 0o600); err != nil {
		return "", err
	}
	log.Printf("Simkl: access token renewed")
	return nt.AccessToken, nil
}

func (s *Simkl) AllItems() (*simklAll, error) {
	tok, err := s.token()
	if err != nil {
		return nil, err
	}
	req, _ := http.NewRequestWithContext(context.Background(), "GET", simklAPI+"/sync/all-items/?extended=full", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("simkl-api-key", s.ClientID)
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("simkl all-items: %w", err)
	}
	defer resp.Body.Close()
	if !isSuccess(resp.StatusCode) {
		return nil, fmt.Errorf("simkl all-items: %s", resp.Status)
	}
	var all simklAll
	return &all, json.NewDecoder(resp.Body).Decode(&all)
}

// Seerr is a minimal client for the Seerr API.
type Seerr struct {
	BaseURL string
	APIKey  string
	UserID  int
	Client  *http.Client
}

func NewSeerr(baseURL, apiKey string, userID int) *Seerr {
	return &Seerr{BaseURL: baseURL, APIKey: apiKey, UserID: userID, Client: &http.Client{Timeout: 60 * time.Second}}
}

func (s *Seerr) do(method, path string, body, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, s.BaseURL+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Api-Key", s.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.Client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("seerr %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if !isSuccess(resp.StatusCode) {
		return resp.StatusCode, &arrStatusError{Code: resp.StatusCode, msg: fmt.Sprintf("seerr %s %s: %s", method, path, resp.Status)}
	}
	if out != nil {
		return resp.StatusCode, json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode, nil
}

// Blocklist returns all blocklisted titles.
func (s *Seerr) Blocklist() (map[mediaKey]bool, error) {
	set := map[mediaKey]bool{}
	for skip := 0; ; skip += 100 {
		var page struct {
			PageInfo struct {
				Results int `json:"results"`
			} `json:"pageInfo"`
			Results []struct {
				TMDB      int    `json:"tmdbId"`
				MediaType string `json:"mediaType"`
			} `json:"results"`
		}
		if _, err := s.do("GET", fmt.Sprintf("/api/v1/blocklist?take=100&skip=%d", skip), nil, &page); err != nil {
			return nil, err
		}
		for _, r := range page.Results {
			set[mediaKey{r.MediaType, r.TMDB}] = true
		}
		if len(page.Results) == 0 || skip+100 >= page.PageInfo.Results {
			return set, nil
		}
	}
}

// Block puts a title on the blocklist. It returns false when the title was on it already.
func (s *Seerr) Block(k mediaKey, title string) (bool, error) {
	code, err := s.do("POST", "/api/v1/blocklist", map[string]any{"tmdbId": k.TMDB, "mediaType": k.Type, "title": title, "user": s.UserID}, nil)
	if code == http.StatusPreconditionFailed { // already blocklisted
		return false, nil
	}
	return err == nil, err
}

// MovieAvailable reports whether Seerr knows the movie as available (Jellyfin library), with title and year.
func (s *Seerr) MovieAvailable(tmdb int) (bool, string, int, error) {
	var m struct {
		Title       string `json:"title"`
		ReleaseDate string `json:"releaseDate"`
		MediaInfo   *struct {
			Status int `json:"status"`
		} `json:"mediaInfo"`
	}
	if _, err := s.do("GET", fmt.Sprintf("/api/v1/movie/%d", tmdb), nil, &m); err != nil {
		return false, "", 0, err
	}
	year := 0
	if len(m.ReleaseDate) >= 4 {
		year, _ = strconv.Atoi(m.ReleaseDate[:4]) // stays 0 when the date is malformed
	}
	return m.MediaInfo != nil && m.MediaInfo.Status == 5, m.Title, year, nil // 5 = AVAILABLE
}

// CheckTMDB returns an error when Seerr can't get an answer from TMDB. It asks for the trending titles: Seerr answers
// 500 when that fails and caches them for only 5 minutes. Without a page it would send TMDB "NaN".
func (s *Seerr) CheckTMDB() error {
	_, err := s.do("GET", "/api/v1/discover/trending?page=1", nil, nil)
	return err
}

func (s *Seerr) Unblock(k mediaKey) error {
	_, err := s.do("DELETE", fmt.Sprintf("/api/v1/blocklist/%d?mediaType=%s", k.TMDB, k.Type), nil, nil)
	return err
}

// SimklSync applies the Simkl lists to Seerr's blocklist and Radarr (see the comment at the top). It returns false
// if the blocklist changes or the collection rule couldn't run in full (e.g. a service still starting), so the caller
// retries soon instead of a full interval later.
func (a *App) SimklSync() bool {
	if a.Simkl == nil || a.Seerr == nil {
		return true
	}
	all, err := a.Simkl.AllItems()
	if err != nil {
		log.Printf("Simkl: %v", err)
		return false
	}
	lists := sortSimklItems(all)
	managed, radarrMovies, err := a.managedMedia()
	if err != nil {
		log.Printf("Simkl: %v (retrying soon)", err)
		return false
	}
	current, err := a.Seerr.Blocklist()
	if err != nil {
		log.Printf("Simkl: %v (retrying soon)", err)
		return false
	}
	added, removed, unanswered := a.syncSeerrBlocklist(lists, current, managed)
	if unanswered > 0 {
		log.Printf("Simkl: blocklist incomplete: %d changes failed (retrying soon)", unanswered)
	}
	excluded, unmonitored, ruleErr := a.applyCollectionRule(lists.want, radarrMovies)
	if ruleErr != nil {
		log.Printf("Simkl: collection rule incomplete: %v (retrying soon)", ruleErr)
	}
	if added+removed+unmonitored+excluded > 0 || a.Config.Debug {
		log.Printf("Simkl: %d titles to hide; blocklisted %d, unblocked %d, excluded %d, unmonitored %d", len(lists.hide), added, removed, excluded, unmonitored)
	}
	return unanswered == 0 && ruleErr == nil
}

// simklLists is what the Simkl lists ask for: titles to hide (with their names), wanted movies, and titles that must
// stay requestable (completed movies and non-dropped shows must not retain legacy blocks). listed has every title on a
// list, whatever its status.
type simklLists struct {
	hide        map[mediaKey]string
	want        map[mediaKey]bool
	requestable map[mediaKey]bool
	listed      map[mediaKey]bool
}

// sortSimklItems sorts the Simkl items into hide, want and requestable; items without a TMDB ID are skipped.
// Anime films are skipped too: their TMDB ID is the film's own or the parent show's, and nothing says which.
// Anime seasons can share one TMDB ID: the show is hidden only when all its listed seasons are dropped.
func sortSimklItems(all *simklAll) simklLists {
	l := simklLists{hide: map[mediaKey]string{}, want: map[mediaKey]bool{}, requestable: map[mediaKey]bool{}, listed: map[mediaKey]bool{}}
	for _, it := range all.Movies {
		if it.Movie == nil {
			continue
		}
		id, err := it.Movie.IDs.TMDB.Int64()
		if err != nil || id == 0 {
			continue
		}
		k := mediaKey{"movie", int(id)}
		l.listed[k] = true
		switch {
		case hideMovies[it.Status]:
			l.hide[k] = it.Movie.Title
		case it.Status == "completed":
			l.requestable[k] = true
		case wantMovies[it.Status]:
			l.want[k] = true
			l.requestable[k] = true
		}
	}
	for _, it := range append(all.Shows, all.Anime...) {
		if it.Show == nil || it.AnimeType == "movie" {
			continue
		}
		id, err := it.Show.IDs.TMDB.Int64()
		if err != nil || id == 0 {
			continue
		}
		k := mediaKey{"tv", int(id)}
		l.listed[k] = true
		if hideShows[it.Status] {
			l.hide[k] = it.Show.Title
		} else {
			l.requestable[k] = true
		}
	}
	for k := range l.requestable {
		delete(l.hide, k)
	}
	return l
}

// syncSeerrBlocklist blocklists the titles to hide that Sonarr/Radarr don't manage. It takes requestable titles off the
// blocklist, and the ones curator blocked that are on no Simkl list any more; when the lists have no titles at all,
// something is wrong with the answer and those stay. It returns how many it added and removed, and how many changes
// failed because Seerr had an error or didn't answer. Titles Seerr refuses (4xx) aren't in that count: a retry soon
// would be refused again.
func (a *App) syncSeerrBlocklist(l simklLists, current, managed map[mediaKey]bool) (added, removed, unanswered int) {
	blocks := a.simklBlocks()
	if !a.Config.DryRun {
		blocks.keepOnly(current)
	}
	for k, title := range l.hide {
		if current[k] || managed[k] {
			continue
		}
		if a.Config.DryRun {
			log.Printf("[dry run] Simkl: would blocklist %s %q", k.Type, title)
			continue
		}
		// Recorded first and kept when Seerr doesn't answer: it may have blocked the title all the same. If it didn't,
		// the next sync forgets the title.
		blocks.add(k, title)
		blocked, err := a.Seerr.Block(k, title)
		if err != nil {
			log.Printf("Simkl: blocklist %q: %v", title, err)
			if !isRefusal(err) {
				unanswered++
				continue
			}
		}
		if !blocked {
			blocks.remove(k)
			continue
		}
		added++
	}
	for k := range current {
		reason := "requestable again"
		if !l.requestable[k] {
			if len(l.listed) == 0 || l.listed[k] || !blocks.has(k) {
				continue
			}
			reason = "on no Simkl list any more"
		}
		if a.Config.DryRun {
			log.Printf("[dry run] Simkl: would take %s %d off the blocklist (%s)", k.Type, k.TMDB, reason)
			continue
		}
		if err := a.Seerr.Unblock(k); err != nil {
			log.Printf("Simkl: unblock %s %d: %v", k.Type, k.TMDB, err)
			if !isRefusal(err) {
				unanswered++
			}
			continue
		}
		if blocks.has(k) {
			blocks.remove(k)
		}
		removed++
	}
	return added, removed, unanswered
}

// applyCollectionRule excludes and unmonitors movies already in the collection, once per movie. It returns how many
// of each. When Radarr's exclusions or the rule memory can't be read it changes nothing: without them it can't tell
// what the owner changed back. When the memory can't be saved it stops before the next movie. When Plex or Seerr can't
// say which movies are there, it handles the ones it could check and returns an error. It also returns one when Radarr
// had an error or didn't answer a change, after trying the other movies. A movie Radarr refuses (4xx) is only logged: a
// retry soon would be refused again.
func (a *App) applyCollectionRule(want map[mediaKey]bool, radarrMovies []map[string]any) (excluded, unmonitored int, err error) {
	if a.Radarr == nil {
		return 0, 0, nil
	}
	var excl []map[string]any
	if err := a.Radarr.do("GET", "/api/v3/exclusions", nil, &excl); err != nil {
		return 0, 0, fmt.Errorf("radarr exclusions: %w", err)
	}
	isExcluded := map[int]bool{}
	for _, e := range excl {
		if id := toInts([]any{e["tmdbId"]}); len(id) == 1 {
			isExcluded[id[0]] = true
		}
	}
	mem, err := loadRuleMemory(a.Config.SimklRulesFile, radarrMovies, isExcluded)
	if err != nil {
		return 0, 0, err
	}
	haveCopy, wanted, lookupErr := a.ownedMovies(want)
	excluded, unanswered, err := a.excludeOwnedMovies(wanted, isExcluded, mem)
	if err == nil {
		var n int
		unmonitored, n, err = a.unmonitorOwnedMovies(radarrMovies, haveCopy, mem)
		unanswered += n
	}
	var changeErr error
	if unanswered > 0 {
		changeErr = fmt.Errorf("%d changes in Radarr failed", unanswered)
	}
	return excluded, unmonitored, errors.Join(lookupErr, changeErr, err)
}

// ownedMovie is a wanted movie in the collection, as Seerr names it.
type ownedMovie struct {
	TMDB, Year int
	Title      string
}

// ownedMovies looks up which movies are already in the library (Plex's curated sections, or Seerr's view of
// Jellyfin). It returns all it found (haveCopy) and the wanted ones among them. The error says what it couldn't check;
// the results hold for the rest.
func (a *App) ownedMovies(want map[mediaKey]bool) (haveCopy map[int]bool, wanted []ownedMovie, err error) {
	haveCopy = map[int]bool{}
	var plexErr error
	if a.Plex != nil {
		var owned map[int]bool
		if owned, plexErr = a.Plex.CollectionMovies(); plexErr != nil {
			plexErr = fmt.Errorf("plex collection: %w", plexErr)
		}
		for id := range owned {
			haveCopy[id] = true
		}
	}
	// Seerr answers 500 when its TMDB lookup of a title fails, also for a title TMDB no longer has. That is only an
	// outage when no title gets an answer and Seerr can't get anything else from TMDB either.
	var lookupErr error
	failed, answered, down := 0, false, false
	for k := range want {
		avail, title, year, err := a.Seerr.MovieAvailable(k.TMDB)
		if isNotFound(err) {
			answered = true
			continue
		}
		if err != nil {
			failed++
			lookupErr = err
			down = down || !hasStatus(err, http.StatusInternalServerError)
			continue
		}
		answered = true
		if avail || haveCopy[k.TMDB] {
			haveCopy[k.TMDB] = true
			wanted = append(wanted, ownedMovie{TMDB: k.TMDB, Year: year, Title: title})
		}
	}
	if failed > 0 {
		lookupErr = fmt.Errorf("%d of %d movie lookups failed, one of them: %w", failed, len(want), lookupErr)
		if !down && (answered || a.Seerr.CheckTMDB() == nil) {
			log.Printf("Simkl: skipped titles Seerr can't look up: %v", lookupErr)
			lookupErr = nil
		}
	}
	return haveCopy, wanted, errors.Join(plexErr, lookupErr)
}

// excludeOwnedMovies applies the collection rule's first half: wanted movies that are already in the library get a
// Radarr exclusion, once per movie. It returns how many it excluded, and how many failed because Radarr was down.
func (a *App) excludeOwnedMovies(wanted []ownedMovie, isExcluded map[int]bool, mem *ruleMemory) (excluded, unanswered int, err error) {
	for _, m := range wanted {
		if isExcluded[m.TMDB] || mem.Excluded[m.TMDB] != "" {
			continue // excluded already, or the owner removed the exclusion: leave it
		}
		if a.Config.DryRun {
			log.Printf("[dry run] Simkl: would exclude %q in Radarr (already in the collection)", m.Title)
			continue
		}
		if err := mem.claim(mem.Excluded, m.TMDB, "collection"); err != nil {
			return excluded, unanswered, err
		}
		if err := a.Radarr.do("POST", "/api/v3/exclusions", map[string]any{"tmdbId": m.TMDB, "movieTitle": m.Title, "movieYear": m.Year}, nil); err != nil {
			log.Printf("Simkl: exclude %q: %v", m.Title, err)
			mem.release(mem.Excluded, m.TMDB)
			if errors.Is(err, errOutage) {
				unanswered++
			}
			continue
		}
		log.Printf("Simkl: excluded %q in Radarr (on the watchlist, but already in the collection)", m.Title)
		excluded++
	}
	return excluded, unanswered, nil
}

// unmonitorOwnedMovies applies the collection rule's second half: monitored Radarr movies without a file that are
// already in the collection get unmonitored, once per movie. It returns how many it unmonitored, and how many failed
// because Radarr was down.
func (a *App) unmonitorOwnedMovies(radarrMovies []map[string]any, haveCopy map[int]bool, mem *ruleMemory) (unmonitored, unanswered int, err error) {
	const reason = "already in the collection"
	for _, m := range radarrMovies {
		tmdb := toInts([]any{m["tmdbId"]})
		if len(tmdb) == 0 || m["monitored"] != true || m["hasFile"] == true || mem.Unmonitored[tmdb[0]] != "" {
			continue // a movie the rules handled before and the owner monitored again stays monitored
		}
		if !haveCopy[tmdb[0]] {
			continue
		}
		title, _ := m["title"].(string)
		if a.Config.DryRun {
			log.Printf("[dry run] Simkl: would unmonitor %q in Radarr (%s)", title, reason)
			continue
		}
		if err := mem.claim(mem.Unmonitored, tmdb[0], reason); err != nil {
			return unmonitored, unanswered, err
		}
		m["monitored"] = false
		id := toInts([]any{m["id"]})[0]
		if err := a.Radarr.do("PUT", fmt.Sprintf("/api/v3/movie/%d", id), m, nil); err != nil {
			log.Printf("Simkl: unmonitor %q: %v", title, err)
			mem.release(mem.Unmonitored, tmdb[0])
			if errors.Is(err, errOutage) {
				unanswered++
			}
			continue
		}
		log.Printf("Simkl: unmonitored %q in Radarr (%s)", title, reason)
		unmonitored++
	}
	return unmonitored, unanswered, nil
}

// managedMedia returns the titles Sonarr/Radarr manage and Radarr's movies (raw, for updates).
func (a *App) managedMedia() (map[mediaKey]bool, []map[string]any, error) {
	managed := map[mediaKey]bool{}
	var movies []map[string]any
	if a.Sonarr != nil {
		var series []map[string]any
		if err := a.Sonarr.do("GET", "/api/v3/series", nil, &series); err != nil {
			return nil, nil, err
		}
		for _, s := range series {
			if id := toInts([]any{s["tmdbId"]}); len(id) == 1 && id[0] != 0 {
				managed[mediaKey{"tv", id[0]}] = true
			}
		}
	}
	if a.Radarr != nil {
		if err := a.Radarr.do("GET", "/api/v3/movie", nil, &movies); err != nil {
			return nil, nil, err
		}
		for _, m := range movies {
			if id := toInts([]any{m["tmdbId"]}); len(id) == 1 && id[0] != 0 {
				managed[mediaKey{"movie", id[0]}] = true
			}
		}
	}
	return managed, movies, nil
}
