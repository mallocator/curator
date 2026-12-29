package main

import "fmt"

// simklBlocks remembers which titles the Simkl sync blocked in Seerr (SIMKL_BLOCKS_FILE), to tell them from the ones
// blocked there by hand: only curator's own blocks are removed once the title is on no Simkl list.
type simklBlocks struct {
	path   string
	titles map[string]string // mediaKey.String() -> title
}

func (k mediaKey) String() string { return fmt.Sprintf("%s:%d", k.Type, k.TMDB) }

func (a *App) simklBlocks() *simklBlocks {
	a.simklBlockedOnce.Do(func() {
		a.simklBlocked = &simklBlocks{path: a.Config.SimklBlocksFile}
		readState("Simkl", a.simklBlocked.path, &a.simklBlocked.titles)
		if a.simklBlocked.titles == nil {
			a.simklBlocked.titles = map[string]string{}
		}
	})
	return a.simklBlocked
}

func (b *simklBlocks) has(k mediaKey) bool {
	_, ok := b.titles[k.String()]
	return ok
}

func (b *simklBlocks) add(k mediaKey, title string) {
	b.titles[k.String()] = title
	b.save()
}

func (b *simklBlocks) remove(k mediaKey) {
	delete(b.titles, k.String())
	b.save()
}

// keepOnly forgets the titles that aren't on Seerr's blocklist any more: a later block is someone else's.
func (b *simklBlocks) keepOnly(current map[mediaKey]bool) {
	blocked := map[string]bool{}
	for k := range current {
		blocked[k.String()] = true
	}
	before := len(b.titles)
	for k := range b.titles {
		if !blocked[k] {
			delete(b.titles, k)
		}
	}
	if len(b.titles) != before {
		b.save()
	}
}

func (b *simklBlocks) save() { writeState("Simkl", b.path, b.titles) }
