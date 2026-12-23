package main

import (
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
	for name, err := range map[string]error{"service": err, "archive importer": runArchiveImporter()} {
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
