package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Jellyfin reads favourites: a movie a configured user marks as favourite (♥) is archived like one tagged in Radarr.
type Jellyfin struct {
	BaseURL string
	APIKey  string
	Client  *http.Client

	adminMu sync.Mutex
	adminID string
}

func NewJellyfin(baseURL, apiKey string) *Jellyfin {
	return &Jellyfin{BaseURL: baseURL, APIKey: apiKey, Client: &http.Client{Timeout: 60 * time.Second}}
}

func (j *Jellyfin) get(path string, out any) error {
	req, err := http.NewRequestWithContext(context.Background(), "GET", j.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", fmt.Sprintf("MediaBrowser Token=%q", j.APIKey))
	resp, err := j.Client.Do(req)
	if err != nil {
		return outage(fmt.Errorf("jellyfin GET %s: %w", path, err))
	}
	defer resp.Body.Close()
	if !isSuccess(resp.StatusCode) {
		err := fmt.Errorf("jellyfin GET %s: %s", path, resp.Status)
		if isOutageStatus(http.MethodGet, resp.StatusCode) {
			return outage(err)
		}
		return err
	}
	return decodeAnswer(resp.Body, out)
}

type jellyfinUser struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	Policy struct {
		IsAdministrator bool `json:"IsAdministrator"`
	} `json:"Policy"`
}

func (j *Jellyfin) users() ([]jellyfinUser, error) {
	var users []jellyfinUser
	err := j.get("/Users", &users)
	return users, err
}

// allMovies lists every movie in every library. It asks as an administrator: without a user, /Items returns only
// some libraries (148 of 884 movies on nyx, the archive missing).
func (j *Jellyfin) allMovies(fields string, out any) error {
	j.adminMu.Lock()
	id := j.adminID
	j.adminMu.Unlock()
	if id == "" {
		users, err := j.users()
		if err != nil {
			return err
		}
		for _, u := range users {
			if u.Policy.IsAdministrator {
				id = u.ID
				break
			}
		}
		if id == "" {
			return fmt.Errorf("jellyfin: no administrator user to list movies as")
		}
		j.adminMu.Lock()
		j.adminID = id
		j.adminMu.Unlock()
	}
	q := url.Values{"Recursive": {"true"}, "IncludeItemTypes": {"Movie"}, "Fields": {fields}}
	return j.get("/Users/"+id+"/Items?"+q.Encode(), out)
}

// errNoSuchUser marks a configured user name Jellyfin doesn't have. It is about the setting, not the queued movie, so
// ProcessDue keeps the movie without counting an attempt.
var errNoSuchUser = errors.New("no such Jellyfin user")

// tmdbID reads the TMDB id among an item's ProviderIds; 0 when Jellyfin has none.
func tmdbID(providerIDs map[string]string) int {
	for k, v := range providerIDs {
		if strings.EqualFold(k, "tmdb") {
			id, _ := strconv.Atoi(v)
			return id
		}
	}
	return 0
}

// isExtra reports whether Jellyfin lists an item as an extra (deleted scene, behind the scenes, ...).
func (j *Jellyfin) isExtra(userID, itemID string) (bool, error) {
	if userID == "" || itemID == "" {
		return false, errors.New("the webhook has no ItemId or no UserId")
	}
	var item struct {
		ID        string `json:"Id"`
		ExtraType string `json:"ExtraType"`
	}
	if err := j.get("/Users/"+url.PathEscape(userID)+"/Items/"+url.PathEscape(itemID), &item); err != nil {
		return false, err
	}
	if item.ID == "" {
		return false, errors.New("jellyfin answered without an item")
	}
	return item.ExtraType != "", nil
}

// markedMovie is a movie marked as favourite or played that Jellyfin didn't identify.
type markedMovie struct {
	Name string
	Year int
	Path string
}

func (f markedMovie) String() string {
	name := fmt.Sprintf("%q", f.Name)
	if f.Year != 0 {
		name += fmt.Sprintf(" (%d)", f.Year)
	}
	if f.Path != "" {
		name += " (" + f.Path + ")"
	}
	return name
}

// candidates returns the Radarr movies a mark can mean: those with its file name (the folders differ between
// containers), narrowed by title and year if there are several, else those with its title and year.
func (f markedMovie) candidates(movies []radarrMovie) []radarrMovie {
	title, year := splitYear(f.Name)
	if f.Year != 0 {
		year = f.Year
	}
	var byFile, byName, both []radarrMovie
	for _, m := range movies {
		file := f.Path != "" && m.MovieFile != nil && strings.EqualFold(filepath.Base(f.Path), filepath.Base(m.MovieFile.Path))
		name, _ := splitYear(m.Title)
		named := sameShow(name, title) && (year == 0 || m.Year == 0 || m.Year == year)
		if file {
			byFile = append(byFile, m)
		}
		if named {
			byName = append(byName, m)
		}
		if file && named {
			both = append(both, m)
		}
	}
	switch {
	case len(both) > 0:
		return both
	case len(byFile) > 0:
		return byFile
	}
	return byName
}

// markedMovies are the movies marked as favourite, or as played: by TMDB id, and those without one.
type markedMovies struct {
	tmdb         map[int]bool
	unidentified []markedMovie
}

// inRadarr returns the ids (Radarr's) of the marked movies, and for movies that only may be marked, because a
// mark without a TMDB id fits several, that mark.
func (f markedMovies) inRadarr(movies []radarrMovie) (marked map[int]bool, unclear map[int]markedMovie) {
	marked, unclear = map[int]bool{}, map[int]markedMovie{}
	for _, m := range movies {
		if f.tmdb[m.TmdbID] {
			marked[m.ID] = true
		}
	}
	for _, fav := range f.unidentified {
		found := fav.candidates(movies)
		for _, m := range found {
			if len(found) == 1 {
				marked[m.ID] = true
			} else {
				unclear[m.ID] = fav
			}
		}
	}
	for id := range marked {
		delete(unclear, id)
	}
	return marked, unclear
}

// errUnclearFavorite marks a movie that may be a favourite. ProcessDue keeps it, without counting an attempt, until
// Jellyfin has identified the favourite.
var errUnclearFavorite = errors.New("could mean several movies in Radarr; identify it in Jellyfin")

func unclearFavorite(f markedMovie) error {
	return fmt.Errorf("favourite %s %w", f, errUnclearFavorite)
}

// FavoriteMovies returns the movies the named users marked as favourite. A name Jellyfin doesn't have is an error
// (errNoSuchUser): that user's favourites would be missed.
func (j *Jellyfin) FavoriteMovies(users []string) (markedMovies, error) {
	all, err := j.users()
	if err != nil {
		return markedMovies{}, err
	}
	for _, n := range users {
		if !slices.ContainsFunc(all, func(u jellyfinUser) bool { return strings.EqualFold(n, u.Name) }) {
			return markedMovies{}, fmt.Errorf("JELLYFIN_ARCHIVE_USERS: %w: %q", errNoSuchUser, n)
		}
	}
	favs := markedMovies{tmdb: map[int]bool{}}
	for _, u := range all {
		if !slices.ContainsFunc(users, func(n string) bool { return strings.EqualFold(n, u.Name) }) {
			continue
		}
		if err := j.addMarkedMovies(&favs, u.ID, "Filters", "IsFavorite"); err != nil {
			return markedMovies{}, err
		}
	}
	return favs, nil
}

// addMarkedMovies adds the movies of a user's libraries that pass a filter of Jellyfin's item list. Only a Movie is
// asked for: extras are a Video, often with their film's title and year.
func (j *Jellyfin) addMarkedMovies(marks *markedMovies, userID, filter, value string) error {
	var items struct {
		Items []struct {
			Name        string            `json:"Name"`
			Year        int               `json:"ProductionYear"`
			Path        string            `json:"Path"`
			ProviderIds map[string]string `json:"ProviderIds"`
		} `json:"Items"`
	}
	q := url.Values{"Recursive": {"true"}, "IncludeItemTypes": {"Movie"}, filter: {value}, "Fields": {"ProviderIds,Path"}}
	if err := j.get("/Users/"+userID+"/Items?"+q.Encode(), &items); err != nil {
		return err
	}
	for _, it := range items.Items {
		if id := tmdbID(it.ProviderIds); id > 0 {
			marks.tmdb[id] = true
		} else {
			marks.unidentified = append(marks.unidentified, markedMovie{Name: it.Name, Year: it.Year, Path: it.Path})
		}
	}
	return nil
}

// MergeArchiveVersions links the Jellyfin items of one film (TMDB id) below pathPrefix into one item with several
// versions; Jellyfin groups versions by itself only inside a per-movie folder, and the archive is flat. Groups of
// more than six items are refused (a broken filter or a mismatch, not versions). Returns the paths of the merged
// items, none when there are fewer than two.
func (j *Jellyfin) MergeArchiveVersions(tmdb int, pathPrefix string) ([]string, error) {
	var items struct {
		Items []struct {
			ID          string            `json:"Id"`
			Path        string            `json:"Path"`
			ProviderIds map[string]string `json:"ProviderIds"`
		} `json:"Items"`
	}
	if err := j.allMovies("ProviderIds,Path", &items); err != nil {
		return nil, err
	}
	var ids, paths []string
	for _, it := range items.Items {
		if !strings.HasPrefix(it.Path, strings.TrimRight(pathPrefix, "/")+"/") {
			continue
		}
		if tmdb > 0 && tmdbID(it.ProviderIds) == tmdb {
			ids = append(ids, it.ID)
			paths = append(paths, it.Path)
		}
	}
	if len(ids) < 2 {
		return nil, nil
	}
	if len(ids) > 6 {
		return nil, fmt.Errorf("%d items for tmdb %d, not merging", len(ids), tmdb)
	}
	req, err := http.NewRequestWithContext(context.Background(), "POST", j.BaseURL+"/Videos/MergeVersions?ids="+strings.Join(ids, ","), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", fmt.Sprintf("MediaBrowser Token=%q", j.APIKey))
	resp, err := j.Client.Do(req)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	if !isSuccess(resp.StatusCode) {
		return nil, fmt.Errorf("jellyfin merge versions: %s", resp.Status)
	}
	return paths, nil
}
