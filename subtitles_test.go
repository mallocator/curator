package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

// wantFiles checks that dir holds exactly these files.
func wantFiles(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		got[e.Name()] = string(b)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) { // fmt sorts map keys
		t.Errorf("%s has %v, want %v", dir, got, want)
	}
}

// futuramaFile gives the archive-tagged episode a file name with Sonarr's quality suffix, and returns its folder.
func futuramaFile(t *testing.T, fs *fakeSonarr) string {
	t.Helper()
	f := fs.files[21]
	dir := filepath.Dir(f.Path)
	path := filepath.Join(dir, "Futurama - S11E10 - Title WEBDL-1080p.mkv")
	if err := os.Rename(f.Path, path); err != nil {
		t.Fatal(err)
	}
	f.Path = path
	fs.files[21] = f
	return dir
}

func TestArchiveTakesSubtitles(t *testing.T) {
	a, fs := appWithSonarr(t)
	writeFiles(t, futuramaFile(t, fs), map[string]string{
		"Futurama - S11E10 - Title WEBDL-1080p.en.srt":        "en",
		"Futurama - S11E10 - Title WEBDL-1080p.de.forced.ass": "de",
		"Futurama - S11E10 - Title WEBDL-1080p.nfo":           "junk",
	})
	watch(a, "Futurama", 11, 10, 25*time.Hour)
	a.ProcessDue()
	wantFiles(t, filepath.Join(a.Config.ArchiveDir, "Futurama"), map[string]string{
		"Futurama - S11E10 - Title.mkv":           "futurama!",
		"Futurama - S11E10 - Title.en.srt":        "en",
		"Futurama - S11E10 - Title.de.forced.ass": "de",
	})
	if fmt.Sprint(fs.deleted) != "[21]" {
		t.Errorf("deleted %v", fs.deleted)
	}
}

// The subtitle in the archive differs, by size or only by content: it stays, and so does the episode in Sonarr, until
// the owner has sorted it out. The next check then finishes with the video copy that is there.
func TestArchiveSubtitleClashKeepsEpisode(t *testing.T) {
	for _, old := range []string{"other", "EN"} {
		t.Run(old, func(t *testing.T) {
			a, fs := appWithSonarr(t)
			writeFiles(t, futuramaFile(t, fs), map[string]string{"Futurama - S11E10 - Title WEBDL-1080p.en.srt": "en"})
			archive := filepath.Join(a.Config.ArchiveDir, "Futurama")
			srt := "Futurama - S11E10 - Title.en.srt"
			writeFiles(t, archive, map[string]string{srt: old})
			watch(a, "Futurama", 11, 10, 25*time.Hour)
			a.ProcessDue()
			if b, _ := os.ReadFile(filepath.Join(archive, srt)); string(b) != old {
				t.Errorf("subtitle in the archive changed to %q", b)
			}
			if len(fs.calls) != 0 || len(a.Queue.Items()) != 1 {
				t.Fatalf("Sonarr calls %v, queue %v; want the episode kept and queued", fs.calls, a.Queue.Items())
			}
			if err := os.Remove(filepath.Join(archive, srt)); err != nil {
				t.Fatal(err)
			}
			a.ProcessDue()
			wantFiles(t, archive, map[string]string{"Futurama - S11E10 - Title.mkv": "futurama!", srt: "en"})
			if fmt.Sprint(fs.deleted) != "[21]" || len(a.Queue.Items()) != 0 {
				t.Errorf("deleted %v, queue %v", fs.deleted, a.Queue.Items())
			}
		})
	}
}

// A file that isn't as big as Sonarr says is not archived, nor deleted.
func TestArchiveSizeMismatchKeepsEpisode(t *testing.T) {
	a, fs := appWithSonarr(t)
	writeFiles(t, filepath.Dir(fs.files[21].Path), map[string]string{"Futurama - S11E10.mkv": "futu"})
	watch(a, "Futurama", 11, 10, 25*time.Hour)
	a.ProcessDue()
	wantFiles(t, filepath.Join(a.Config.ArchiveDir, "Futurama"), map[string]string{})
	if len(fs.calls) != 0 || len(a.Queue.Items()) != 1 {
		t.Fatalf("Sonarr calls %v, queue %v", fs.calls, a.Queue.Items())
	}
}

func TestArchiveByNameMovesSubtitles(t *testing.T) {
	a, dl := nameRuleApp(t)
	a.Config.DeleteRoots = []string{dl}
	writeFiles(t, dl, map[string]string{
		"futurama.s14e10.1080p.mkv":    "episode",
		"futurama.s14e10.1080p.en.srt": "en",
		"futurama.s14e11.1080p.en.srt": "next",
	})
	archive := filepath.Join(a.Config.ArchiveDir, "Futurama")
	writeFiles(t, archive, map[string]string{"futurama.s14e10.1080p.en.srt": "XX"}) // the first copy fails
	watch(a, "Futurama", 14, 10, 25*time.Hour)
	a.ProcessDue()
	for _, f := range []string{"futurama.s14e10.1080p.mkv", "futurama.s14e10.1080p.en.srt"} {
		if _, err := os.Stat(filepath.Join(dl, f)); err != nil {
			t.Fatalf("%s must stay in the downloads until every copy worked: %v", f, err)
		}
	}
	if err := os.Remove(filepath.Join(archive, "futurama.s14e10.1080p.en.srt")); err != nil {
		t.Fatal(err)
	}
	a.ProcessDue()
	wantFiles(t, archive, map[string]string{"futurama.s14e10.1080p.mkv": "episode", "futurama.s14e10.1080p.en.srt": "en"})
	wantFiles(t, dl, map[string]string{"futurama.s14e11.1080p.en.srt": "next"})
}

// Only what deletable allows goes: a protected subtitle is copied but stays.
func TestArchiveByNameKeepsProtectedSubtitle(t *testing.T) {
	a, dl := nameRuleApp(t)
	srt := filepath.Join(dl, "futurama.s14e10.en.srt")
	a.Config.DeleteRoots, a.Config.ProtectedDirs = []string{dl}, []string{srt}
	writeFiles(t, dl, map[string]string{"futurama.s14e10.mkv": "episode", "futurama.s14e10.en.srt": "en"})
	watch(a, "Futurama", 14, 10, 25*time.Hour)
	a.ProcessDue()
	wantFiles(t, filepath.Join(a.Config.ArchiveDir, "Futurama"), map[string]string{"futurama.s14e10.mkv": "episode", "futurama.s14e10.en.srt": "en"})
	wantFiles(t, dl, map[string]string{"futurama.s14e10.en.srt": "en"})
}

func TestDeleteAndDryRunLeaveSubtitles(t *testing.T) {
	a, dl := nameRuleApp(t)
	writeFiles(t, dl, map[string]string{
		"futurama.s14e10.mkv": "f", "futurama.s14e10.en.srt": "en",
		"Hells.Kitchen.US.S25E01.mkv": "h", "Hells.Kitchen.US.S25E01.en.srt": "en",
	})
	a.Config.DryRun = true
	watch(a, "Futurama", 14, 10, 25*time.Hour)
	a.ProcessDue()
	a.Queue.Remove(a.Queue.Items()[0]) // else it is archived once dry run is off
	a.Config.DryRun = false
	watch(a, "Hell's Kitchen (US)", 25, 1, 25*time.Hour)
	a.ProcessDue()
	wantFiles(t, dl, map[string]string{
		"futurama.s14e10.mkv": "f", "futurama.s14e10.en.srt": "en", "Hells.Kitchen.US.S25E01.en.srt": "en",
	})
	wantFiles(t, a.Config.ArchiveDir, map[string]string{})
}

func TestVideoFiles(t *testing.T) {
	dir := t.TempDir()
	all := map[string]string{}
	for _, n := range []string{
		"Show - S01E01.mkv", "Show - S01E01.srt", "Show - S01E01.en.srt", "Show - S01E01.pt-BR.forced.ASS", "Show - S01E01.nfo",
		"Show - S01E010.en.srt", "Show - S01E01-E02.en.srt", "Show - S01E01 Extra.en.srt", "Show - S01E01.S01E02.en.srt",
		"Show - S01E01v2.en.srt", "Show - S01E01.S01E01v2.en.srt", "Show - S01E01.S01E02[1080p].en.srt",
		"Show - S01E01.Extended.mkv", "Show - S01E01.Extended.en.srt", // belongs to the longer video name
		"Show - S01E02.en.srt", "Other - S01E01.en.srt",
	} {
		all[n] = "x"
	}
	writeFiles(t, dir, all)
	for video, want := range map[string][]string{
		"Show - S01E01.mkv":          {"Show - S01E01.mkv", "Show - S01E01.en.srt", "Show - S01E01.pt-BR.forced.ASS", "Show - S01E01.srt"},
		"Show - S01E01.Extended.mkv": {"Show - S01E01.Extended.mkv", "Show - S01E01.Extended.en.srt"},
	} {
		files, err := videoFiles(filepath.Join(dir, video))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, f := range files {
			got = append(got, filepath.Base(f))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", video, got, want)
		}
	}
}

func TestArchiveMovieLeavesOtherMoviesSubtitles(t *testing.T) {
	a, gone := retryApp(t, 0)
	writeFiles(t, a.Config.DeleteRoots[0], map[string]string{
		"Heat (1995) (Bluray-1080p).srt": "plain", "Heat (1995) (Bluray-1080p).en.forced.srt": "forced",
		"Heat (1995) (Bluray-1080p)s.mkv": "other", "Heat (1995) (Bluray-1080p)s.en.srt": "other",
		"Heat (1995) (Bluray-1080p).Extended.mkv": "longer", "Heat (1995) (Bluray-1080p).Extended.en.srt": "longer",
	})
	a.ArchiveMovies()
	wantArchive(t, a, "Heat (1995).en.forced.srt=forced", "Heat (1995).en.srt=sub", "Heat (1995).mkv=movie", "Heat (1995).srt=plain")
	if !gone() {
		t.Error("still in Radarr")
	}
}

func TestArchiveSubtitlesThroughImporter(t *testing.T) {
	a, fs := appWithSonarr(t)
	dir := futuramaFile(t, fs)
	writeFiles(t, dir, map[string]string{"Futurama - S11E10 - Title WEBDL-1080p.en.srt": "en"})
	if err := os.MkdirAll(a.Config.ArchiveDir, 0755); err != nil {
		t.Fatal(err)
	}
	importer, err := newArchiveImporter(dir, []string{a.Config.ArchiveDir})
	if err != nil {
		t.Fatal(err)
	}
	defer importer.Close()
	t.Setenv("ARCHIVE_IMPORT_SOCKET", serveImporter(t, importer))
	watch(a, "Futurama", 11, 10, 25*time.Hour)
	a.ProcessDue()
	wantFiles(t, filepath.Join(a.Config.ArchiveDir, "Futurama"), map[string]string{
		"Futurama - S11E10 - Title.mkv": "futurama!", "Futurama - S11E10 - Title.en.srt": "en",
	})
	if fmt.Sprint(fs.deleted) != "[21]" {
		t.Errorf("deleted %v", fs.deleted)
	}
}

// A watched episode whose file is in the archive already is left alone and leaves the queue at once: no second copy
// under the archive name, nothing deleted or counted, and a dry run doesn't announce anything else.
func TestEpisodeInArchiveIsNotCopiedAgain(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, a *App, media string){
		"archive":       func(_ *testing.T, a *App, media string) { a.Config.ArchiveDir = media },
		"anime archive": func(_ *testing.T, a *App, media string) { a.Config.AnimeArchiveDir = media },
		"movie archive": func(_ *testing.T, a *App, media string) { a.Config.MovieArchiveDir = media },
		"protected":     func(_ *testing.T, a *App, media string) { a.Config.ProtectedDirs = []string{media} },
		"dry run":       func(_ *testing.T, a *App, media string) { a.Config.ArchiveDir, a.Config.DryRun = media, true },
		"delete tag, dry run": func(_ *testing.T, a *App, media string) {
			a.Config.ArchiveDir, a.Config.ArchiveTag, a.Config.DeleteTag, a.Config.DryRun = media, "other", "archive", true
		},
		"importer": func(t *testing.T, a *App, media string) {
			a.Config.ArchiveDir = media
			importer, err := newArchiveImporter(t.TempDir(), []string{media})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(importer.Close)
			t.Setenv("ARCHIVE_IMPORT_SOCKET", serveImporter(t, importer))
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, fs := appWithSonarr(t)
			dir := futuramaFile(t, fs) // <media>/Futurama/Season 11
			media := filepath.Dir(filepath.Dir(dir))
			setup(t, a, media)
			before, logs := counterValue(archivedSeries), captureLog(t)
			watch(a, "Futurama", 11, 10, 25*time.Hour)
			a.ProcessDue()
			wantFiles(t, dir, map[string]string{"Futurama - S11E10 - Title WEBDL-1080p.mkv": "futurama!"})
			wantFiles(t, filepath.Dir(dir), map[string]string{"Season 11": ""})
			if a.Config.ArchiveDir != media {
				wantFiles(t, a.Config.ArchiveDir, map[string]string{})
			}
			if len(fs.calls) != 0 || len(a.Queue.Items()) != 0 {
				t.Errorf("Sonarr changes %v, queue %+v", fs.calls, a.Queue.Items())
			}
			if got := counterValue(archivedSeries); got != before {
				t.Errorf("episode_archived %v, want %v", got, before)
			}
			if out := logs.String(); !strings.Contains(out, "already in the archive") || strings.Contains(out, "would ") {
				t.Errorf("log: %s", out)
			}
		})
	}
}
