package main

import (
	"errors"
	"fmt"
	"log"
	"strings"
)

// Deleting after watching needs the folder's owner (WATCHERS, v2.17). A file in a user's folder (USER_FOLDERS) is
// deleted only after that user watched it; another person's viewing keeps it (owner, 2026-10-26: a show Ravi
// downloaded and Alice had already seen stays until he watched it). WATCHERS maps the accounts that report
// viewings to USER_FOLDERS keys: Jellyfin user names, Plex account titles (webhook) and "owner" (the Plex poll), e.g.
// "mallox=1-mallox,owner=1-mallox,alice=2-alice,alice42=2-alice". The grace period counts from the owner's
// viewing. Unchanged (any viewing counts): files outside every user folder, archiving (it keeps a copy), queue
// entries recorded before v2.17 (no viewers stored), and everything while WATCHERS is empty.

// errOwnerWait keeps a queue entry without counting a failed attempt: the owner watched, but within the grace period.
var errOwnerWait = errors.New("owner's grace period not over")

// errNotOwner keeps the file: its owner hasn't watched it. The queue entry goes, unless someone else watched meanwhile.
var errNotOwner = errors.New("not watched by the owner")

// watcherUser returns the USER_FOLDERS key an account belongs to, or "".
func (a *App) watcherUser(account string) string {
	n := normalizeTitle(account)
	if n == "" {
		return ""
	}
	for acc, u := range a.Config.Watchers {
		if normalizeTitle(acc) == n {
			return u
		}
	}
	return ""
}

// ownerCheck decides whether the watched file at path may be deleted now. ok: delete. wait: the owner watched it,
// less than the grace period ago. Neither: keep it for good (why says who watched it).
func (a *App) ownerCheck(it PendingItem, path string) (ok, wait bool, why string) {
	if len(a.Config.Watchers) == 0 || len(it.Watchers) == 0 {
		return true, false, ""
	}
	owner := a.folderUser(path, "")
	if owner == "" {
		return true, false, ""
	}
	var who []string
	for _, w := range it.Watchers {
		if u := a.watcherUser(w.User); u != "" && a.meansUser(u, owner) {
			if a.now().Sub(w.At) >= a.Config.GracePeriod {
				return true, false, ""
			}
			return false, true, ""
		}
		name := w.User
		if name == "" {
			name = "an unknown " + w.Source + " user"
		}
		who = append(who, name)
	}
	return false, false, fmt.Sprintf("it's in %s's folder and was watched only by %s", owner, strings.Join(who, ", "))
}

// ownerKeeps runs ownerCheck before a delete. An error keeps the file: errOwnerWait while the owner's grace period
// runs, else errNotOwner, logged and counted as kept_not_owner.
func (a *App) ownerKeeps(it PendingItem, path string) error {
	ok, wait, why := a.ownerCheck(it, path)
	if ok {
		return nil
	}
	if wait {
		return errOwnerWait
	}
	log.Printf("%s: keeping %s: %s", it, path, why)
	metrics.Inc("curator_actions_total", "action", "kept_not_owner")
	return errNotOwner
}
