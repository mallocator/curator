package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCopyFileNeverReplacesArchive(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "archive")
	os.WriteFile(src, []byte("new-content"), 0600)
	os.WriteFile(dst, []byte("original"), 0600)
	if err := copyFile(src, dst, 11); err == nil {
		t.Fatal("copy replaced an existing archive file")
	}
	got, _ := os.ReadFile(dst)
	if string(got) != "original" {
		t.Fatalf("archive changed to %q", got)
	}
}

func TestArchiveImporterBoundary(t *testing.T) {
	dir := t.TempDir()
	source, dest, outside := filepath.Join(dir, "downloads"), filepath.Join(dir, "archive"), filepath.Join(dir, "outside")
	for _, d := range []string{source, dest, outside} {
		os.Mkdir(d, 0700)
	}
	os.WriteFile(filepath.Join(source, "movie"), []byte("abc"), 0600)
	os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0600)
	os.Symlink(outside, filepath.Join(source, "escape"))
	os.Symlink(outside, filepath.Join(dest, "escape"))
	importer, err := newArchiveImporter(source, []string{dest})
	if err != nil {
		t.Fatal(err)
	}
	defer importer.Close()
	for _, tc := range []struct {
		name, src, dst string
		size           int64
		ok             bool
	}{
		{"copy", filepath.Join(source, "movie"), filepath.Join(dest, "show", "episode"), 3, true},
		{"idempotent", filepath.Join(source, "movie"), filepath.Join(dest, "show", "episode"), 3, true},
		{"outside source", filepath.Join(outside, "secret"), filepath.Join(dest, "secret"), 6, false},
		{"source symlink", filepath.Join(source, "escape", "secret"), filepath.Join(dest, "secret"), 6, false},
		{"outside destination", filepath.Join(source, "movie"), filepath.Join(outside, "movie"), 3, false},
		{"destination symlink", filepath.Join(source, "movie"), filepath.Join(dest, "escape", "movie"), 3, false},
		{"size mismatch", filepath.Join(source, "movie"), filepath.Join(dest, "bad"), 99, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := importer.Copy(tc.src, tc.dst, tc.size)
			if (err == nil) != tc.ok {
				t.Fatalf("Copy error %v, want success %v", err, tc.ok)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(outside, "movie")); !os.IsNotExist(err) {
		t.Fatal("escaped archive root")
	}
	if _, err := os.Stat(filepath.Join(dest, "bad")); !os.IsNotExist(err) {
		t.Fatal("published incomplete copy")
	}
	os.WriteFile(filepath.Join(source, "larger"), []byte("changed"), 0600)
	if err := importer.Copy(filepath.Join(source, "larger"), filepath.Join(dest, "show", "episode"), 7); err == nil {
		t.Fatal("overwrote archive")
	}
	got, _ := os.ReadFile(filepath.Join(dest, "show", "episode"))
	if string(got) != "abc" {
		t.Fatal("existing archive changed")
	}
}

// socketPath returns an unused path for a unix socket, in a folder removed after the test.
func socketPath(t *testing.T) string {
	t.Helper()
	// macOS's UNIX socket path limit is shorter than Go's test temp paths.
	dir, err := os.MkdirTemp("/tmp", "curator-socket-") //nolint:usetesting // macOS socket paths must fit sockaddr_un; t.TempDir paths exceed it.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "import.sock")
}

// serveImporter runs the importer on a unix socket until the test ends, and returns the socket's path.
func serveImporter(t *testing.T, a *archiveImporter) string {
	t.Helper()
	return serveSocket(t, archiveImportHandler(a))
}

func serveSocket(t *testing.T, handler http.Handler) string {
	t.Helper()
	socket := socketPath(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Close() })
	return socket
}

func TestArchiveImportSocket(t *testing.T) {
	dir := t.TempDir()
	source, dest := filepath.Join(dir, "downloads"), filepath.Join(dir, "archive")
	os.Mkdir(source, 0700)
	os.Mkdir(dest, 0700)
	src := filepath.Join(source, "movie")
	os.WriteFile(src, []byte("abc"), 0600)
	a, err := newArchiveImporter(source, []string{dest})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	socket := serveImporter(t, a)
	t.Setenv("ARCHIVE_IMPORT_SOCKET", socket)
	if err := copyFile(src, filepath.Join(dest, "movie"), 3); err != nil {
		t.Fatal(err)
	}
	// Equal size is insufficient to delete a download: require identical archived bytes.
	os.WriteFile(src, []byte("xyz"), 0600)
	if err := copyFile(src, filepath.Join(dest, "movie"), 3); err == nil {
		t.Fatal("accepted different content as already archived")
	}
	client := archiveHTTPClient(socket)
	defer client.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodDelete, "http://archive/copy", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE: %s", resp.Status)
	}
}

func TestRemoveStaleStaging(t *testing.T) {
	dir := t.TempDir()
	source, dest, outside := filepath.Join(dir, "downloads"), filepath.Join(dir, "archive"), filepath.Join(dir, "outside")
	for _, d := range []string{source, filepath.Join(dest, "show"), outside} {
		os.MkdirAll(d, 0700)
	}
	stale := filepath.Join(dest, "show", ".curator-import-H4HLMONQ62LHUL6OXJDDRQX3TD")
	linked := filepath.Join(dest, ".curator-import-AAAAAAAAAAAAAAAAAAAAAAAAAA")
	published := filepath.Join(dest, "movie.mkv")
	lookalike := filepath.Join(dest, ".curator-import-notmine")
	symlink := filepath.Join(dest, ".curator-import-BBBBBBBBBBBBBBBBBBBBBBBBBB")
	staleDir := filepath.Join(dest, ".curator-import-CCCCCCCCCCCCCCCCCCCCCCCCCC")
	victim := filepath.Join(outside, ".curator-import-DDDDDDDDDDDDDDDDDDDDDDDDDD")
	for _, f := range []string{stale, published, lookalike, victim} {
		os.WriteFile(f, []byte("abc"), 0600)
	}
	os.Link(published, linked) // killed after publishing, before the deferred Remove
	os.Symlink(victim, symlink)
	os.Mkdir(staleDir, 0700)
	os.Symlink(outside, filepath.Join(dest, "escape"))
	importer, err := newArchiveImporter(source, []string{dest})
	if err != nil {
		t.Fatal(err)
	}
	defer importer.Close()
	importer.RemoveStaleStaging()
	for _, f := range []string{stale, linked} {
		if _, err := os.Lstat(f); !os.IsNotExist(err) {
			t.Errorf("%s not removed", f)
		}
	}
	for _, f := range []string{published, lookalike, symlink, staleDir, victim} {
		if _, err := os.Lstat(f); err != nil {
			t.Errorf("%s removed: %v", f, err)
		}
	}
}

func TestRemoveStandaloneStaging(t *testing.T) {
	dir := t.TempDir()
	shows, movies, outside := filepath.Join(dir, "archive"), filepath.Join(dir, "movies"), filepath.Join(dir, "outside")
	for _, d := range []string{filepath.Join(shows, "show"), movies, outside} {
		os.MkdirAll(d, 0700)
	}
	stale := filepath.Join(shows, "show", ".curator-import-H4HLMONQ62LHUL6OXJDDRQX3TD")
	staleMovie := filepath.Join(movies, ".curator-import-EEEEEEEEEEEEEEEEEEEEEEEEEE")
	published := filepath.Join(shows, "show", "S01E01.mkv")
	lookalike := filepath.Join(shows, ".curator-import-notmine")
	symlink := filepath.Join(movies, ".curator-import-BBBBBBBBBBBBBBBBBBBBBBBBBB")
	victim := filepath.Join(outside, ".curator-import-DDDDDDDDDDDDDDDDDDDDDDDDDD")
	for _, f := range []string{stale, staleMovie, published, lookalike, victim} {
		os.WriteFile(f, []byte("abc"), 0600)
	}
	os.Symlink(victim, symlink)
	cfg := Config{ArchiveDir: shows, AnimeArchiveDir: filepath.Join(dir, "missing"), MovieArchiveDir: movies}

	t.Setenv("ARCHIVE_IMPORT_SOCKET", filepath.Join(dir, "import.sock"))
	removeStandaloneStaging(cfg)
	for _, f := range []string{stale, staleMovie} {
		if _, err := os.Lstat(f); err != nil {
			t.Fatalf("removed %s although the importer owns the archive: %v", f, err)
		}
	}

	t.Setenv("ARCHIVE_IMPORT_SOCKET", "")
	dry, logs := cfg, captureLog(t)
	dry.DryRun = true
	removeStandaloneStaging(dry)
	for _, f := range []string{stale, staleMovie} {
		if _, err := os.Lstat(f); err != nil {
			t.Fatalf("dry run removed %s: %v", f, err)
		}
		if want := "[dry run] Staging cleanup: would remove " + f + "\n"; !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
	if n := strings.Count(logs.String(), "Staging cleanup"); n != 2 {
		t.Errorf("dry run logged %d files, want 2:\n%s", n, logs)
	}

	removeStandaloneStaging(cfg)
	for _, f := range []string{stale, staleMovie} {
		if _, err := os.Lstat(f); !os.IsNotExist(err) {
			t.Errorf("%s not removed", f)
		}
	}
	for _, f := range []string{published, lookalike, symlink, victim} {
		if _, err := os.Lstat(f); err != nil {
			t.Errorf("%s removed: %v", f, err)
		}
	}
}

// importerEnv sets the archive importer's settings to new folders and socket, and returns the three paths.
func importerEnv(t *testing.T) (source, dest, socket string) {
	t.Helper()
	source, dest, socket = t.TempDir(), t.TempDir(), socketPath(t)
	t.Setenv("ARCHIVE_SOURCE_DIR", source)
	t.Setenv("ARCHIVE_DIR", dest)
	t.Setenv("ANIME_ARCHIVE_DIR", "")
	t.Setenv("MOVIE_ARCHIVE_DIR", "")
	t.Setenv("ARCHIVE_IMPORT_SOCKET", socket)
	return source, dest, socket
}

// startImporter runs the archive importer as main does, until the test ends, and waits until it is healthy.
func startImporter(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runArchiveImporter(ctx) }()
	for deadline := time.Now().Add(10 * time.Second); archiveImportHealthcheck() != 0; time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-done:
			cancel()
			t.Fatalf("importer stopped: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("importer not healthy after 10 s")
		}
	}
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("importer ended with %v", err)
		}
	})
}

func TestArchiveImporterStartCopiesAFile(t *testing.T) {
	source, dest, socket := importerEnv(t)
	// A killed importer leaves its socket behind.
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	stale.Close()
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("no leftover socket to replace: %v", err)
	}

	startImporter(t)
	st, err := os.Lstat(socket)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode() != os.ModeSocket|0660 {
		t.Errorf("socket mode %v, want %v", st.Mode(), os.ModeSocket|0660)
	}
	src, dst := filepath.Join(source, "movie"), filepath.Join(dest, "show", "movie")
	os.WriteFile(src, []byte("abc"), 0600)
	if err := requestArchiveCopy(socket, src, dst, 3); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "abc" {
		t.Fatalf("archived file %q, %v", got, err)
	}
}

func TestArchiveImporterStartRefusesBadSocketPath(t *testing.T) {
	_, _, socket := importerEnv(t)
	// A start that wrongly succeeds ends with another error instead of hanging.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	t.Setenv("ARCHIVE_IMPORT_SOCKET", "")
	if err := runArchiveImporter(ctx); err == nil || !strings.Contains(err.Error(), "ARCHIVE_IMPORT_SOCKET required") {
		t.Errorf("no socket set: error %v", err)
	}

	t.Setenv("ARCHIVE_IMPORT_SOCKET", socket)
	os.WriteFile(socket, []byte("keep"), 0600)
	if err := runArchiveImporter(ctx); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("normal file at the socket path: error %v", err)
	}
	if got, err := os.ReadFile(socket); err != nil || string(got) != "keep" {
		t.Errorf("normal file is now %q, %v", got, err)
	}
}

func TestArchiveImportHealthcheck(t *testing.T) {
	importerEnv(t)
	if got := archiveImportHealthcheck(); got != 1 {
		t.Errorf("no socket: %d, want 1", got)
	}
	startImporter(t)
	if got := archiveImportHealthcheck(); got != 0 {
		t.Errorf("importer running: %d, want 0", got)
	}
	t.Setenv("ARCHIVE_IMPORT_SOCKET", serveSocket(t, http.NotFoundHandler()))
	if got := archiveImportHealthcheck(); got != 1 {
		t.Errorf("answer 404: %d, want 1", got)
	}
}
