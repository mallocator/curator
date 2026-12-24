package main

import (
	"fmt"
	"log"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Per-user download folders. Seerr tags every request with the requester ("2-alice"; older versions "2 - alice").
// USER_FOLDERS maps users to a base folder ("2-alice=/downloads/alice"; the key may also be just the name);
// shows go to <base>/<TV_SUBDIR>, movies to <base>/<MOVIE_SUBDIR>.
//   - An item with a mapped user tag outside that user's folder is moved there, unless it is in the archive (guard.go).
//   - An item without a user tag inside a user's folder (added or imported directly in Sonarr/Radarr) gets that
//     user's tag, so every item ends up tagged by owner. The tag label is the USER_FOLDERS key.
//   - An item with only an unmapped user's tag stays as it is.
// Everything else is left alone.

var userTagLabel = regexp.MustCompile(`^(\d+)\s?-\s?(.+)$`)

// userID is a Seerr user id, "" for a plain name, and the normalized user name.
type userID struct{ num, name string }

// parseUser reads a Seerr tag label or USER_FOLDERS key ("2-alice", "2 - alice", "alice").
func parseUser(label string) userID {
	if m := userTagLabel.FindStringSubmatch(label); m != nil {
		return userID{m[1], normalizeTitle(m[2])}
	}
	return userID{"", normalizeTitle(label)}
}

// userKey returns the USER_FOLDERS key a tag label or setting means: the one with the same number and name, else the
// only one with the same name where the key or the label has no number. "" if there is none, or more than one.
func (a *App) userKey(label string) string {
	want := parseUser(label)
	var byName []string
	for _, key := range slices.Sorted(maps.Keys(a.Config.UserFolders)) {
		id := parseUser(key)
		if id == want {
			return key
		}
		if id.name == want.name && (id.num == "" || want.num == "") {
			byName = append(byName, key)
		}
	}
	if len(byName) != 1 {
		return ""
	}
	return byName[0]
}

// meansUser reports whether label means the user of this USER_FOLDERS key.
func (a *App) meansUser(label, key string) bool {
	k := a.userKey(label)
	return k != "" && parseUser(k) == parseUser(key)
}

// userBase returns the USER_FOLDERS key and base folder for the first tag that names a mapped user.
func (a *App) userBase(labels []string) (user, base string) {
	for _, l := range labels {
		if !userTagLabel.MatchString(l) {
			continue
		}
		if u := a.userKey(l); u != "" {
			return u, a.Config.UserFolders[u]
		}
	}
	return "", ""
}

// folderUser returns the USER_FOLDERS key of the innermost folder that contains path, or "" if path isn't below that
// folder's <subdir>. Of two users with the same folder the first key in alphabetical order counts.
func (a *App) folderUser(path, subdir string) string {
	path = filepath.Clean(path)
	var user, base string
	for u, b := range a.Config.UserFolders {
		b = filepath.Clean(b)
		if strings.HasPrefix(path, b+"/") && (len(b) > len(base) || b == base && u < user) {
			user, base = u, b
		}
	}
	if user == "" || !strings.HasPrefix(path, filepath.Join(base, subdir)+"/") {
		return ""
	}
	return user
}

var routeMu sync.Mutex

// Route moves Seerr-requested shows and movies into their requester's folder. Runs on Sonarr/Radarr webhooks and
// periodically as a fallback.
func (a *App) Route() {
	if len(a.Config.UserFolders) == 0 {
		return
	}
	routeMu.Lock()
	defer routeMu.Unlock()
	if a.Sonarr != nil {
		if err := a.routeArr(a.Sonarr.arr(), "series", a.Config.TVSubdir); err != nil {
			log.Printf("Route (Sonarr): %v", err)
		}
	}
	if a.Radarr != nil {
		if err := a.routeArr(a.Radarr, "movie", a.Config.MovieSubdir); err != nil {
			log.Printf("Route (Radarr): %v", err)
		}
	}
}

func (a *App) routeArr(c *Arr, kind, subdir string) error {
	tags, err := c.TagMap()
	if err != nil {
		return err
	}
	var items []map[string]any
	if err := c.do("GET", "/api/v3/"+kind, nil, &items); err != nil {
		return err
	}
	for _, it := range items {
		var labels []string
		for _, id := range toInts(it["tags"]) {
			labels = append(labels, tags[id])
		}
		user, base := a.userBase(labels)
		if user == "" {
			if !slices.ContainsFunc(labels, userTagLabel.MatchString) {
				a.tagByFolder(c, kind, subdir, it, tags)
			}
			continue
		}
		root := filepath.Join(base, subdir)
		path, _ := it["path"].(string)
		title, _ := it["title"].(string)
		if path == "" || strings.HasPrefix(filepath.Clean(path), root+"/") {
			continue // already there
		}
		if _, ok := a.inArchive(path); ok {
			continue
		}
		dst := filepath.Join(root, filepath.Base(path))
		if a.Config.DryRun {
			log.Printf("[dry run] Route: would move %s %q to %s (requested by %s)", kind, title, dst, user)
			continue
		}
		it["path"], it["rootFolderPath"] = dst, root
		id := toInts([]any{it["id"]})[0]
		if err := c.do("PUT", fmt.Sprintf("/api/v3/%s/%d?moveFiles=true", kind, id), it, nil); err != nil {
			log.Printf("Route: moving %s %q to %s: %v", kind, title, dst, err)
			continue
		}
		log.Printf("Route: moved %s %q to %s (requested by %s)", kind, title, dst, user)
		metrics.Inc("curator_actions_total", "action", "routed")
	}
	return nil
}

// tagByFolder gives an item without a user tag in a user's folder that user's tag (creating the tag if needed).
func (a *App) tagByFolder(c *Arr, kind, subdir string, it map[string]any, tags map[int]string) {
	path, _ := it["path"].(string)
	title, _ := it["title"].(string)
	user := a.folderUser(path, subdir)
	if user == "" {
		return
	}
	label := strings.ToLower(user)
	if !userTagLabel.MatchString(label) {
		return // a plain name key can route, but isn't a Seerr tag label to create
	}
	if a.Config.DryRun {
		log.Printf("[dry run] Route: would tag %s %q with %s (in %s's folder)", kind, title, label, user)
		return
	}
	id := -1
	for tid, l := range tags {
		if l == label {
			id = tid
		}
	}
	if id < 0 {
		var t SonarrTag
		if err := c.do("POST", "/api/v3/tag", map[string]string{"label": label}, &t); err != nil {
			log.Printf("Route: creating tag %s: %v", label, err)
			return
		}
		id = t.ID
		tags[id] = label
	}
	ids := append(toInts(it["tags"]), id)
	it["tags"] = ids
	itemID := toInts([]any{it["id"]})[0]
	if err := c.do("PUT", fmt.Sprintf("/api/v3/%s/%d", kind, itemID), it, nil); err != nil {
		log.Printf("Route: tagging %s %q: %v", kind, title, err)
		return
	}
	log.Printf("Route: tagged %s %q with %s (in %s's folder)", kind, title, label, user)
	metrics.Inc("curator_actions_total", "action", "tagged")
}

// toInts converts JSON numbers (float64) to ints.
func toInts(v any) []int {
	list, _ := v.([]any)
	out := make([]int, 0, len(list))
	for _, x := range list {
		if f, ok := x.(float64); ok {
			out = append(out, int(f))
		}
	}
	return out
}
