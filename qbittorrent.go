package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"time"
)

// Qbittorrent is a minimal client for the qBittorrent WebUI API.
type Qbittorrent struct {
	BaseURL  string
	Username string
	Password string
	Client   *http.Client
}

type Torrent struct {
	Hash         string  `json:"hash"`
	Name         string  `json:"name"`
	AmountLeft   int64   `json:"amount_left"`
	Size         int64   `json:"size"`     // bytes of the selected files: 0 when every file is skipped (e.g. an .exe excluded by qBittorrent)
	Progress     float64 `json:"progress"` // 0..1; amount_left is 0 while metadata is missing
	State        string  `json:"state"`
	Category     string  `json:"category"`
	SavePath     string  `json:"save_path"`
	AddedOn      int64   `json:"added_on"`      // unix time
	LastActivity int64   `json:"last_activity"` // unix time of the last data transfer
	Tags         string  `json:"tags"`          // comma-separated, e.g. "keep, other"
}

func (t Torrent) hasTag(tag string) bool {
	for _, have := range strings.Split(t.Tags, ",") {
		if strings.TrimSpace(have) == tag {
			return true
		}
	}
	return false
}

type TorrentFile struct {
	Name     string `json:"name"`
	Priority int    `json:"priority"`
}

// NewQbittorrent checks the WebUI's certificate against the system roots, or only against the PEM certificates in
// caFile when it is set (a self-signed WebUI certificate; its names must include the host in baseURL).
func NewQbittorrent(baseURL, user, pass, caFile string) (*Qbittorrent, error) {
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 30 * time.Second}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("qbittorrent CA file: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("qbittorrent CA file %s: no PEM certificate", caFile)
		}
		client.Transport = &http.Transport{
			Proxy:           http.ProxyFromEnvironment,
			TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		}
	}
	return &Qbittorrent{BaseURL: baseURL, Username: user, Password: pass, Client: client}, nil
}

// Login authenticates if credentials are configured (subnets on qBittorrent's auth whitelist need none).
// qBittorrent 5 answers a successful login with 204 No Content.
func (q *Qbittorrent) Login() error {
	if q.Username == "" {
		return nil
	}
	resp, err := q.postForm("/api/v2/auth/login", url.Values{"username": {q.Username}, "password": {q.Password}})
	if err != nil {
		return fmt.Errorf("qbittorrent login: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 100))
	if !isSuccess(resp.StatusCode) || strings.TrimSpace(string(body)) == "Fails." {
		return fmt.Errorf("qbittorrent login failed: %s", resp.Status)
	}
	return nil
}

func (q *Qbittorrent) postForm(path string, form url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.Background(), "POST", q.BaseURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return q.Client.Do(req)
}

func (q *Qbittorrent) get(path string, out any) error {
	req, err := http.NewRequestWithContext(context.Background(), "GET", q.BaseURL+path, nil)
	if err != nil {
		return err
	}
	resp, err := q.Client.Do(req)
	if err != nil {
		return fmt.Errorf("qbittorrent GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	if !isSuccess(resp.StatusCode) {
		return fmt.Errorf("qbittorrent GET %s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (q *Qbittorrent) Torrents() ([]Torrent, error) {
	var t []Torrent
	return t, q.get("/api/v2/torrents/info", &t)
}

// Connected reports whether qBittorrent listens on a network ("connected" or "firewalled"). It stops when its network
// interface or VPN goes away, but not when only the line behind the router is down.
func (q *Qbittorrent) Connected() (bool, error) {
	var info struct {
		Status string `json:"connection_status"`
	}
	err := q.get("/api/v2/transfer/info", &info)
	return err == nil && info.Status != "disconnected", err
}

func (q *Qbittorrent) Files(hash string) ([]TorrentFile, error) {
	var f []TorrentFile
	return f, q.get("/api/v2/torrents/files?hash="+url.QueryEscape(hash), &f)
}

// Remove deletes a torrent together with whatever is left of its files.
func (q *Qbittorrent) Remove(hash string) error {
	resp, err := q.postForm("/api/v2/torrents/delete", url.Values{"hashes": {hash}, "deleteFiles": {"true"}})
	if err != nil {
		return fmt.Errorf("qbittorrent delete: %w", err)
	}
	defer resp.Body.Close()
	if !isSuccess(resp.StatusCode) {
		return fmt.Errorf("qbittorrent delete: %s", resp.Status)
	}
	return nil
}
