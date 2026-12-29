package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
)

// Arr is a minimal client for the Sonarr/Radarr v3 API (same conventions in both).
type Arr struct {
	BaseURL string
	APIKey  string
	Client  *http.Client
}

func NewArr(baseURL, apiKey string) *Arr {
	return &Arr{BaseURL: baseURL, APIKey: apiKey, Client: &http.Client{Timeout: 30 * time.Second}}
}

// Sonarr adds the episode lookups curator needs.
type Sonarr struct{ Arr }

func (s *Sonarr) arr() *Arr { return &s.Arr }

type SonarrSeries struct {
	ID              int    `json:"id"`
	Title           string `json:"title"`
	Year            int    `json:"year"`
	CleanTitle      string `json:"cleanTitle"`
	Path            string `json:"path"`
	SeriesType      string `json:"seriesType"` // standard, daily, anime
	TvdbID          int    `json:"tvdbId"`
	TmdbID          int    `json:"tmdbId"`
	Monitored       bool   `json:"monitored"`
	Tags            []int  `json:"tags"`
	AlternateTitles []struct {
		Title string `json:"title"`
	} `json:"alternateTitles"`
}

type SonarrEpisode struct {
	ID            int  `json:"id"`
	SeasonNumber  int  `json:"seasonNumber"`
	EpisodeNumber int  `json:"episodeNumber"`
	Monitored     bool `json:"monitored"`
	HasFile       bool `json:"hasFile"`
	EpisodeFileID int  `json:"episodeFileId"`
}

type SonarrEpisodeFile struct {
	ID   int    `json:"id"`
	Path string `json:"path"`
	Size int64  `json:"size"`

	SceneName         string `json:"sceneName"` // the release it came from
	CustomFormatScore int    `json:"customFormatScore"`
}

type SonarrTag struct {
	ID    int    `json:"id"`
	Label string `json:"label"`
}

func NewSonarr(baseURL, apiKey string) *Sonarr {
	return &Sonarr{Arr: *NewArr(baseURL, apiKey)}
}

// TagMap returns tag labels by ID.
func (s *Arr) TagMap() (map[int]string, error) {
	var tags []SonarrTag
	if err := s.do("GET", "/api/v3/tag", nil, &tags); err != nil {
		return nil, err
	}
	m := map[int]string{}
	for _, t := range tags {
		m[t.ID] = t.Label
	}
	return m, nil
}

// arrStatusError is an answer from Sonarr, Radarr or Seerr with a status other than 2xx.
type arrStatusError struct {
	Code int
	msg  string
}

func (e *arrStatusError) Error() string { return e.msg }

// hasStatus reports whether Sonarr, Radarr or Seerr answered with this status.
func hasStatus(err error, code int) bool {
	var status *arrStatusError
	return errors.As(err, &status) && status.Code == code
}

// isNotFound reports whether they answered 404: the item is gone.
func isNotFound(err error) bool { return hasStatus(err, http.StatusNotFound) }

// isRefusal reports whether they answered 4xx: the app works but won't do this one thing.
func isRefusal(err error) bool {
	var status *arrStatusError
	return errors.As(err, &status) && status.Code/100 == 4
}

func (s *Arr) do(method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, s.BaseURL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", s.APIKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return outage(fmt.Errorf("%s %s %s: %w", s.BaseURL, method, path, err))
	}
	defer resp.Body.Close()
	if !isSuccess(resp.StatusCode) {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		err := &arrStatusError{Code: resp.StatusCode, msg: fmt.Sprintf("%s %s %s: %s %s", s.BaseURL, method, path, resp.Status, bytes.TrimSpace(msg))}
		if isOutageStatus(method, resp.StatusCode) {
			return outage(err)
		}
		return err
	}
	if out != nil {
		return decodeAnswer(resp.Body, out)
	}
	return nil
}

// FindSeries matches a show name from Plex/Jellyfin against Sonarr's titles and alternate titles (pickSeries).
func (s *Sonarr) FindSeries(name string) (match *SonarrSeries, others []*SonarrSeries, err error) {
	var all []SonarrSeries
	if err := s.do("GET", "/api/v3/series", nil, &all); err != nil {
		return nil, nil, err
	}
	match, others = pickSeries(all, name)
	return match, others, nil
}

// TagLabels returns the labels of the given tag IDs.
func (s *Sonarr) TagLabels(ids []int) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var tags []SonarrTag
	if err := s.do("GET", "/api/v3/tag", nil, &tags); err != nil {
		return nil, err
	}
	byID := map[int]string{}
	for _, t := range tags {
		byID[t.ID] = t.Label
	}
	var labels []string
	for _, id := range ids {
		if l, ok := byID[id]; ok {
			labels = append(labels, l)
		}
	}
	return labels, nil
}

func (s *Sonarr) SeasonEpisodes(seriesID, season int) ([]SonarrEpisode, error) {
	var eps []SonarrEpisode
	err := s.do("GET", fmt.Sprintf("/api/v3/episode?seriesId=%d&seasonNumber=%d", seriesID, season), nil, &eps)
	return eps, err
}

func (s *Sonarr) FindEpisode(seriesID, season, episode int) (*SonarrEpisode, error) {
	ep, _, err := s.FindEpisodeAndFileMates(seriesID, season, episode)
	return ep, err
}

// FindEpisodeAndFileMates also returns the IDs of all episodes in the episode's file, its own included: a double
// episode (S01E01-E02) is one file. Sonarr keeps a file's episodes within one season. Without a file there are none.
func (s *Sonarr) FindEpisodeAndFileMates(seriesID, season, episode int) (*SonarrEpisode, []int, error) {
	eps, err := s.SeasonEpisodes(seriesID, season)
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(eps, func(e SonarrEpisode) bool { return e.SeasonNumber == season && e.EpisodeNumber == episode })
	if i < 0 {
		return nil, nil, nil
	}
	var inFile []int
	for _, e := range eps {
		if e.EpisodeFileID != 0 && e.EpisodeFileID == eps[i].EpisodeFileID {
			inFile = append(inFile, e.ID)
		}
	}
	return &eps[i], inFile, nil
}

func (s *Sonarr) EpisodeFile(id int) (*SonarrEpisodeFile, error) {
	var f SonarrEpisodeFile
	if err := s.do("GET", fmt.Sprintf("/api/v3/episodefile/%d", id), nil, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

func (s *Sonarr) DeleteEpisodeFile(id int) error {
	return s.do("DELETE", fmt.Sprintf("/api/v3/episodefile/%d", id), nil, nil)
}

func (s *Sonarr) Unmonitor(episodeIDs []int) error {
	return s.do("PUT", "/api/v3/episode/monitor", map[string]any{"episodeIds": episodeIDs, "monitored": false}, nil)
}

func isSuccess(code int) bool { return code >= 200 && code < 300 }
