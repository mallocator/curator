package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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

// allMovies lists every movie in every library. It asks as an administrator: without a user, /Items returns only
// some libraries (148 of 884 movies on nyx, the archive missing).
func (j *Jellyfin) allMovies(fields string, out any) error {
	j.adminMu.Lock()
	id := j.adminID
	j.adminMu.Unlock()
	if id == "" {
		var users []struct {
			ID     string `json:"Id"`
			Policy struct {
				IsAdministrator bool `json:"IsAdministrator"`
			} `json:"Policy"`
		}
		if err := j.get("/Users", &users); err != nil {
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

// FavoriteMovies returns the TMDB IDs of the movies the named users marked as favourite. A name Jellyfin doesn't have
// is an error (errNoSuchUser): that user's favourites would be missed.
func (j *Jellyfin) FavoriteMovies(users []string) (map[int]bool, error) {
	type jellyfinUser struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
	}
	var all []jellyfinUser
	if err := j.get("/Users", &all); err != nil {
		return nil, err
	}
	for _, n := range users {
		if !slices.ContainsFunc(all, func(u jellyfinUser) bool { return strings.EqualFold(n, u.Name) }) {
			return nil, fmt.Errorf("JELLYFIN_ARCHIVE_USERS: %w: %q", errNoSuchUser, n)
		}
	}
	ids := map[int]bool{}
	for _, u := range all {
		if !slices.ContainsFunc(users, func(n string) bool { return strings.EqualFold(n, u.Name) }) {
			continue
		}
		var items struct {
			Items []struct {
				ProviderIds map[string]string `json:"ProviderIds"`
			} `json:"Items"`
		}
		q := url.Values{"Recursive": {"true"}, "IncludeItemTypes": {"Movie"}, "Filters": {"IsFavorite"}, "Fields": {"ProviderIds"}}
		if err := j.get("/Users/"+u.ID+"/Items?"+q.Encode(), &items); err != nil {
			return nil, err
		}
		for _, it := range items.Items {
			for k, v := range it.ProviderIds {
				if strings.EqualFold(k, "tmdb") {
					if id, err := strconv.Atoi(v); err == nil {
						ids[id] = true
					}
				}
			}
		}
	}
	return ids, nil
}

// MergeArchiveVersions links the Jellyfin items of one film (TMDB id) below pathPrefix into one item with several
// versions; Jellyfin groups versions by itself only inside a per-movie folder, and the archive is flat. Groups of
// more than six items are refused (a broken filter or a mismatch, not versions). Returns the paths of the merged
// items, none when there are fewer than two.
func (j *Jellyfin) MergeArchiveVersions(tmdbID int, pathPrefix string) ([]string, error) {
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
		for k, v := range it.ProviderIds {
			if strings.EqualFold(k, "tmdb") && v == strconv.Itoa(tmdbID) {
				ids = append(ids, it.ID)
				paths = append(paths, it.Path)
			}
		}
	}
	if len(ids) < 2 {
		return nil, nil
	}
	if len(ids) > 6 {
		return nil, fmt.Errorf("%d items for tmdb %d, not merging", len(ids), tmdbID)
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
