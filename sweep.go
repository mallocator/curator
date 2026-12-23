package main

import (
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Sweep removes completed torrents whose videos are all gone, e.g. after the last episode of a season pack was
// deleted (contentGone). Removing a torrent deletes whatever is left of its files. Paths are qBittorrent's own save
// paths, so curator must mount the downloads share at the same path as the qBittorrent container (/downloads).
func (a *App) Sweep() {
	root := filepath.Clean(a.Config.SweepRoot)
	if entries, err := os.ReadDir(root); err != nil || len(entries) == 0 {
		log.Printf("Sweep: %s is missing or empty (not mounted?), skipping", root)
		return
	}
	if err := a.Qbt.Login(); err != nil {
		log.Printf("Sweep: %v", err)
		return
	}
	torrents, err := a.Qbt.Torrents()
	if err != nil {
		log.Printf("Sweep: %v", err)
		return
	}

	var gone []Torrent
	eligible := 0
	for _, t := range torrents {
		if t.State == "moving" {
			continue // save_path is already the new folder while the files are still in the old one
		}
		if t.AmountLeft > 0 && t.State != "missingFiles" {
			continue // unfinished, also after an error: files may be in the incomplete folder or named .!qB
		}
		if slices.Contains(a.Config.SweepSkipCats, t.Category) {
			continue // Sonarr/Radarr remove their own torrents
		}
		save := filepath.Clean(t.SavePath)
		if save != root && !strings.HasPrefix(save, root+string(os.PathSeparator)) {
			continue // outside the share we can see
		}
		eligible++
		files, err := a.Qbt.Files(t.Hash)
		if err != nil {
			log.Printf("Sweep: files of %s: %v", t.Name, err)
			continue
		}
		if contentGone(save, files) {
			gone = append(gone, t)
			a.debugf("Sweep: nothing left of %s", t.Name)
		}
	}

	// Many torrents vanishing at once, and most of them, looks like a mount problem rather than cleanup.
	if len(gone) > a.Config.SweepMaxRemove && len(gone)*2 > eligible {
		log.Printf("Sweep: %d of %d torrents look deleted; refusing (mount problem?)", len(gone), eligible)
		return
	}
	a.debugf("Sweep: %d torrents, %d checked, %d with deleted files", len(torrents), eligible, len(gone))
	for _, t := range gone {
		if err := a.deletable(t.SavePath); err != nil {
			log.Printf("Sweep: refusing to remove %s: %v", t.Name, err)
			continue
		}
		if a.Config.DryRun {
			log.Printf("[dry run] Sweep: would remove torrent %s (files deleted)", t.Name)
			continue
		}
		if err := a.Qbt.Remove(t.Hash); err != nil {
			log.Printf("Sweep: removing %s: %v", t.Name, err)
			continue
		}
		log.Printf("Sweep: removed torrent %s (files deleted)", t.Name)
		metrics.Inc("curator_actions_total", "action", "torrent_swept")
	}
}

// contentGone reports whether none of a torrent's selected videos is left below save; without a selected video,
// whether none of its selected files is. A file that can't be checked counts as still there.
func contentGone(save string, files []TorrentFile) bool {
	var selected, videos []string
	for _, f := range files {
		if f.Priority == 0 {
			continue // not selected for download
		}
		selected = append(selected, f.Name)
		if slices.Contains(videoExts, strings.ToLower(filepath.Ext(f.Name))) {
			videos = append(videos, f.Name)
		}
	}
	if len(videos) > 0 {
		selected = videos
	}
	return len(selected) > 0 && !slices.ContainsFunc(selected, func(name string) bool {
		_, err := os.Stat(filepath.Join(save, name))
		return !os.IsNotExist(err)
	})
}
