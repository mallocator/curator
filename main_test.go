package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSearchDirsDefaultToUserFolders(t *testing.T) {
	t.Setenv("USER_FOLDERS", "2-alice=/downloads/alice,1-mallox=/downloads/bob/,bob=/downloads/bob")
	t.Setenv("SEARCH_DIRS", "")
	if got, want := mustLoadConfig(t).SearchDirs, []string{"/downloads/alice", "/downloads/bob"}; !slices.Equal(got, want) {
		t.Errorf("SearchDirs = %v, want %v", got, want)
	}
}

func TestSearchDirsSetWinsOverUserFolders(t *testing.T) {
	t.Setenv("USER_FOLDERS", "2-alice=/downloads/alice")
	t.Setenv("SEARCH_DIRS", "/media/a, /media/b")
	if got, want := mustLoadConfig(t).SearchDirs, []string{"/media/a", "/media/b"}; !slices.Equal(got, want) {
		t.Errorf("SearchDirs = %v, want %v", got, want)
	}
}

func mustLoadConfig(t *testing.T) Config {
	t.Helper()
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestYesNoSettings(t *testing.T) {
	for value, want := range map[string]bool{
		"true": true, "True": true, "TRUE": true, "1": true, "yes": true, "On": true, " true ": true,
		"false": false, "False": false, "0": false, "no": false, "OFF": false, "": false, " ": false,
	} {
		t.Setenv("DRY_RUN", value)
		t.Setenv("DEBUG", value)
		if c := mustLoadConfig(t); c.DryRun != want || c.Debug != want {
			t.Errorf("%q: DryRun = %v, Debug = %v, want %v", value, c.DryRun, c.Debug, want)
		}
	}
}

func TestReadableAndEmptySettings(t *testing.T) {
	t.Setenv("GRACE_PERIOD", "168h")
	t.Setenv("SWEEP_INTERVAL", "0")
	t.Setenv("SWEEP_MAX_REMOVE", "7")
	t.Setenv("STALL_TIMEOUT", "")
	t.Setenv("PORT", "")
	c := mustLoadConfig(t)
	if c.GracePeriod != 168*time.Hour || c.SweepInterval != 0 || c.SweepMaxRemove != 7 {
		t.Errorf("set values: grace %s, sweep %s, max remove %d", c.GracePeriod, c.SweepInterval, c.SweepMaxRemove)
	}
	if c.StallTimeout != 12*time.Hour || c.Port != 3333 {
		t.Errorf("empty values: stall timeout %s, port %d, want the defaults", c.StallTimeout, c.Port)
	}
}

// Every unreadable setting stops the start, for the service and the archive importer, and all are named at once.
func TestUnreadableSettingsStopTheStart(t *testing.T) {
	t.Setenv("DRY_RUN", "maybe")
	t.Setenv("GRACE_PERIOD", "7d")
	t.Setenv("SWEEP_MAX_REMOVE", "five")
	_, err := loadConfig()
	for name, err := range map[string]error{"service": err, "archive importer": runArchiveImporter(t.Context())} {
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		for _, want := range []string{`DRY_RUN="maybe"`, `GRACE_PERIOD="7d"`, "168h", `SWEEP_MAX_REMOVE="five"`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q doesn't contain %s", name, err, want)
			}
		}
	}
}

// A main loop without a pause, or a negative time or count, stops the start; all are named at once.
func TestOutOfRangeSettingsStopTheStart(t *testing.T) {
	bad := map[string]string{
		"CHECK_INTERVAL": "0", "GRACE_PERIOD": "-24h", "WATCHED_MAX_AGE": "-4h", "SWEEP_INTERVAL": "-15m",
		"SWEEP_MAX_REMOVE": "-1", "SEERR_UPGRADE_DAYS": "-14",
	}
	for key, value := range bad {
		t.Setenv(key, value)
	}
	_, err := loadConfig()
	if err == nil {
		t.Fatal("no error")
	}
	for key, value := range bad {
		if want := fmt.Sprintf("%s=%q", key, value); !strings.Contains(err.Error(), want) {
			t.Errorf("error %q doesn't contain %s", err, want)
		}
	}
	t.Setenv("CHECK_INTERVAL", "-5m")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), `CHECK_INTERVAL="-5m"`) {
		t.Errorf("negative CHECK_INTERVAL: error %v", err)
	}
}

// 0 disables these, acts at once (GRACE_PERIOD) or never gives up (SEERR_UPGRADE_DAYS).
func TestZeroSettings(t *testing.T) {
	for _, key := range []string{
		"GRACE_PERIOD", "SIMKL_INTERVAL", "SWEEP_INTERVAL", "STALL_TIMEOUT", "STOPPED_TIMEOUT", "UPGRADE_INTERVAL",
		"UPGRADE_LATE_INTERVAL", "STATS_INTERVAL", "SEERR_RECONCILE_INTERVAL", "SEERR_UPGRADE_INTERVAL",
		"SEERR_UPGRADE_DAYS", "WATCHED_POLL_INTERVAL",
	} {
		t.Setenv(key, "0")
	}
	c := mustLoadConfig(t)
	for _, d := range []time.Duration{
		c.GracePeriod, c.SimklInterval, c.SweepInterval, c.StallTimeout, c.StoppedTimeout, c.UpgradeInterval,
		c.UpgradeLateInterval, c.StatsInterval, c.SeerrReconcile, c.SeerrUpgradeInterval, c.WatchedPoll,
	} {
		if d != 0 {
			t.Errorf("a setting of 0 was read as %s", d)
		}
	}
	if c.SeerrUpgradeDays != 0 {
		t.Errorf("SeerrUpgradeDays = %d, want 0", c.SeerrUpgradeDays)
	}
}

func TestMapSettings(t *testing.T) {
	folders := map[string]string{"alice": "/downloads/alice", "mallox": "/downloads/ravi"}
	for value, want := range map[string]map[string]string{
		" alice=/downloads/alice/ , mallox = /downloads/ravi": folders,
		",alice=/downloads/alice,, mallox=/downloads/ravi, ,": folders,
		"": {}, " ": {}, " , ,": {},
	} {
		t.Setenv("USER_FOLDERS", value)
		t.Setenv("WATCHERS", value)
		if c := mustLoadConfig(t); !maps.Equal(c.UserFolders, want) || !maps.Equal(c.Watchers, want) {
			t.Errorf("%q: UserFolders = %v, Watchers = %v, want %v", value, c.UserFolders, c.Watchers, want)
		}
	}
}

// Without Jellyfin nobody would see the favourites, and movies marked ♥ would be deleted after watching.
func TestArchiveUsersNeedJellyfin(t *testing.T) {
	for _, tc := range []struct {
		users, url, key string
		missing         []string
	}{
		{"mallox", "", "k", []string{"JELLYFIN_URL"}},
		{"mallox", "http://jellyfin:8096", "", []string{"JELLYFIN_API_KEY"}},
		{"mallox", "", "", []string{"JELLYFIN_URL", "JELLYFIN_API_KEY"}},
		{"mallox", "http://jellyfin:8096", "k", nil},
		{"", "", "", nil},
		{" ,", "", "", nil}, // names nobody
	} {
		t.Setenv("JELLYFIN_ARCHIVE_USERS", tc.users)
		t.Setenv("JELLYFIN_URL", tc.url)
		t.Setenv("JELLYFIN_API_KEY", tc.key)
		var got []string
		_, err := loadConfig()
		for _, key := range []string{"JELLYFIN_URL", "JELLYFIN_API_KEY"} {
			if err != nil && strings.Contains(err.Error(), "missing setting "+key) {
				got = append(got, key)
			}
		}
		if !slices.Equal(got, tc.missing) || (err != nil) != (tc.missing != nil) {
			t.Errorf("users %q, URL %q, key %q: error %v, want missing %v", tc.users, tc.url, tc.key, err, tc.missing)
		}
	}
}

// A dropped entry could switch off the rule that only the folder's owner's viewing deletes (owners.go).
func TestBadMapEntriesStopTheStart(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		bad        []string
	}{
		{"WATCHERS", "mallox:1-mallox", []string{"mallox:1-mallox"}},
		{"USER_FOLDERS", "1-mallox:/d/ravi,2-alice=/d/alice", []string{"1-mallox:/d/ravi"}},
		{"USER_FOLDERS", "1-mallox=/d/ravi, =/d/alice ,2-alice= ,3-bob=/", []string{"=/d/alice", "2-alice=", "3-bob=/"}},
	} {
		t.Run(tc.key+" "+tc.value, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			_, err := loadConfig()
			if err == nil {
				t.Fatal("no error")
			}
			if got := strings.Count(err.Error(), "invalid entry"); got != len(tc.bad) {
				t.Errorf("%d entries reported, want %d: %v", got, len(tc.bad), err)
			}
			for _, bad := range tc.bad {
				if want := fmt.Sprintf("invalid entry %q in setting %s", bad, tc.key); !strings.Contains(err.Error(), want) {
					t.Errorf("error %q doesn't contain %s", err, want)
				}
			}
		})
	}
}

// Without a folder nothing would say where curator may delete; unset or empty means the default.
func TestDeleteRoots(t *testing.T) {
	for value, want := range map[string][]string{
		"": {"/downloads"}, "/downloads": {"/downloads"}, ",/media/a, /media/b,": {"/media/a", "/media/b"},
	} {
		t.Setenv("DELETE_ROOTS", value)
		if got := mustLoadConfig(t).DeleteRoots; !slices.Equal(got, want) {
			t.Errorf("%q: DeleteRoots = %v, want %v", value, got, want)
		}
	}
	for _, value := range []string{",", " ", " , ,", "/", "//", "/downloads/..", "/downloads,/"} {
		t.Setenv("DELETE_ROOTS", value)
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("DELETE_ROOTS=%q", value)) {
			t.Errorf("%q: error %v, want one naming the setting", value, err)
		}
	}
}

// A value that can't protect anything would let curator delete where its owner forbade it; unset or empty means none.
func TestProtectedDirs(t *testing.T) {
	for value, want := range map[string][]string{
		"": nil, "/": {"/"}, ",/media/a, /media/b/,": {"/media/a", "/media/b/"},
	} {
		t.Setenv("PROTECTED_DIRS", value)
		if got := mustLoadConfig(t).ProtectedDirs; !slices.Equal(got, want) {
			t.Errorf("%q: ProtectedDirs = %v, want %v", value, got, want)
		}
	}
	for _, value := range []string{",", " ", "relative/x", "/media/a,relative/x"} {
		t.Setenv("PROTECTED_DIRS", value)
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("PROTECTED_DIRS=%q", value)) {
			t.Errorf("%q: error %v, want one naming the setting", value, err)
		}
	}
}
